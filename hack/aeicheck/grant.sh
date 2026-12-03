#!/usr/bin/env bash
# The identity-grant half of `make aei-check`: before gofer is deployed, confirm that
# the AgentProviderClass gofer's runs dispatch to grants gofer the identity every run
# asks for. From agent-execution-interface PR #32 on, AEI mints a run credential with
# an audience, scopes or a subject only under an administrator's grant on the class
# for that exact namespace and app; without one, every gofer dispatch is refused
# (403) and no run ever starts, while the web pod still turns Ready.
#
# An AEI whose AgentProviderClass CRD has no identityGrants field predates grants:
# there is nothing to check, and the script passes.
#
# Inputs (environment): GRANT_CLASS (the AgentApp's providerClassName), GRANT_NAMESPACE
# (gofer's namespace), GRANT_APP (AEI_APP), GRANT_AUDIENCE (AGENT_AUDIENCE, the
# AgentApp's audience), GRANT_SCOPES (the scopes gofer's runs request, space
# separated). Arguments: kubectl and its cluster-selection flags.
#
# Keep kubectl and its cluster-selection flags as separate arguments; never eval a
# command string.
set -euo pipefail

class=${GRANT_CLASS:-}
namespace=${GRANT_NAMESPACE:-}
app=${GRANT_APP:-}
audience=${GRANT_AUDIENCE:-}
scopes=${GRANT_SCOPES:-}
# macOS ships bash 3.2: no case-changing expansions here.
for v in GRANT_NAMESPACE GRANT_APP GRANT_AUDIENCE GRANT_SCOPES; do
    [[ -n ${!v:-} ]] || { echo "ERROR: the identity-grant check needs $v." >&2; exit 1; }
done
[[ $# -gt 0 ]] || { echo "ERROR: pass kubectl and its cluster-selection flags." >&2; exit 1; }
kubectl=("$@")

errfile=$(mktemp)
trap 'rm -f "$errfile"' EXIT

# Gofer's subjects are "github:<numeric id>" (internal/auth); a subject prefix covers
# all of them when it is a prefix of this.
subject_root="github:"

forbidden_help() {
    echo "       gofer checks AEI's identity grant before it deploys. The deploying identity" >&2
    echo "       needs 'get' on customresourcedefinitions/agentproviderclasses.agents.x-k8s.io" >&2
    echo "       and on agentproviderclasses/$class (README, \"Deploy permissions\")." >&2
}

if ! field=$("${kubectl[@]}" get crd agentproviderclasses.agents.x-k8s.io \
    -o jsonpath='{.spec.versions[?(@.name=="v1alpha1")].schema.openAPIV3Schema.properties.spec.properties.identityGrants.type}' 2>"$errfile"); then
    echo "ERROR: could not read the agentproviderclasses.agents.x-k8s.io CRD:" >&2
    sed 's/^/         /' "$errfile" >&2
    forbidden_help
    exit 1
fi
if [[ -z $field ]]; then
    exit 0 # an AEI from before identity grants: runs need none
fi

if [[ -z $class ]]; then
    echo "WARNING: gofer's AgentApp names no provider class (the cluster default is used), so" >&2
    echo "         its identity grant cannot be checked. Pass AGENT_PROVIDER_CLASS to check it." >&2
    exit 0
fi

# One line per grant, then one per list entry: kind<TAB>value. jsonpath prints an
# explicit empty subject ("") as an empty value, which a workload-only grant uses.
if ! grants=$("${kubectl[@]}" get agentproviderclass "$class" -o jsonpath='{range .spec.identityGrants[*]}{"grant\t"}{.namespace}{"\t"}{.app}{"\n"}{range .audiences[*]}{"aud\t"}{@}{"\n"}{end}{range .maxScopes[*]}{"scope\t"}{@}{"\n"}{end}{range .subjects[*]}{"sub\t"}{@}{"\n"}{end}{range .subjectPrefixes[*]}{"prefix\t"}{@}{"\n"}{end}{end}' 2>"$errfile"); then
    echo "ERROR: could not read AgentProviderClass $class:" >&2
    sed 's/^/         /' "$errfile" >&2
    if grep -q NotFound "$errfile"; then
        echo "       gofer's AgentApp dispatches to this class (AGENT_PROVIDER_CLASS). Install it on" >&2
        echo "       the AEI side, or pass the name of a class that exists." >&2
    else
        forbidden_help
    fi
    exit 1
fi

# Prints one problem per line ("missing", "duplicate", "audience", "scope <s>",
# "subjects"), nothing when the grant covers every gofer run.
problems=$(awk -F'\t' -v ns="$namespace" -v app="$app" -v aud="$audience" -v scopes="$scopes" -v root="$subject_root" '
    $1 == "grant" { mine = ($2 == ns && $3 == app); if (mine) found++; next }
    !mine || found > 1 { next }
    $1 == "aud" && $2 == aud { has_aud = 1 }
    $1 == "scope" { granted[$2] = 1 }
    $1 == "prefix" && $2 != "" && index(root, $2) == 1 { covered = 1 }
    END {
        if (!found) { print "missing"; exit }
        if (found > 1) { print "duplicate"; exit }
        if (!has_aud) print "audience"
        n = split(scopes, want, " ")
        for (i = 1; i <= n; i++) if (!(want[i] in granted)) print "scope " want[i]
        if (!covered) print "subjects"
    }' <<<"$grants")

[[ -n $problems ]] || exit 0

fatal=0
while IFS= read -r p; do
    case $p in
    missing)
        echo "ERROR: AgentProviderClass $class has no identity grant for $namespace/$app." >&2
        fatal=1 ;;
    duplicate)
        echo "ERROR: AgentProviderClass $class has more than one identity grant for $namespace/$app;" >&2
        echo "       AEI treats that as malformed and refuses every run." >&2
        fatal=1 ;;
    audience)
        echo "ERROR: the identity grant for $namespace/$app on $class does not list audience $audience." >&2
        fatal=1 ;;
    "scope "*)
        echo "ERROR: the identity grant for $namespace/$app on $class does not list scope ${p#scope }." >&2
        fatal=1 ;;
    subjects)
        # Exact subjects are a legitimate, narrower grant: only the users listed can
        # run anything. Say so, but deploy.
        echo "WARNING: the identity grant for $namespace/$app on $class has no subject prefix covering" >&2
        echo "         every \"$subject_root<id>\" subject; only users it lists exactly can start runs." >&2 ;;
    esac
done <<<"$problems"
[[ $fatal -eq 1 ]] || exit 0

echo "       AEI refuses every gofer run until an AEI administrator grants it. On" >&2
echo "       AgentProviderClass $class, spec.identityGrants needs exactly one entry:" >&2
echo "" >&2
echo "         - namespace: $namespace" >&2
echo "           app: $app" >&2
echo "           audiences: [$audience]" >&2
echo "           maxScopes: [${scopes// /, }]" >&2
echo "           subjectPrefixes: [\"$subject_root\"]" >&2
echo "" >&2
echo "       (README, \"AEI identity grant\"). Nothing was applied." >&2
exit 1
