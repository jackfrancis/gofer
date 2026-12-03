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
# Inputs (environment): GRANT_CLASS (the AgentApp's providerClassName; empty means the
# cluster default, which AEI resolves as the class annotated
# agents.x-k8s.io/is-default-class: "true"), GRANT_NAMESPACE (the namespace the
# manifests give gofer's AgentApp), GRANT_POD_NAMESPACE (the one they give its
# StatefulSet, whose ServiceAccount dispatches), GRANT_DEPLOY_NAMESPACE (KUBE_NS, the
# namespace the deploy targets), GRANT_APP (AEI_APP), GRANT_AUDIENCE (AGENT_AUDIENCE,
# the AgentApp's audience), GRANT_SCOPES (the scopes gofer's runs request, space
# separated). Arguments: kubectl and its cluster-selection flags.
#
# Keep kubectl and its cluster-selection flags as separate arguments; never eval a
# command string. macOS ships bash 3.2: no case-changing expansions, and no expansion
# of an empty array under set -u.
set -euo pipefail

class=${GRANT_CLASS:-}
namespace=${GRANT_NAMESPACE:-}
pod_namespace=${GRANT_POD_NAMESPACE:-}
deploy_namespace=${GRANT_DEPLOY_NAMESPACE:-}
app=${GRANT_APP:-}
audience=${GRANT_AUDIENCE:-}
scopes=${GRANT_SCOPES:-}
for v in GRANT_NAMESPACE GRANT_POD_NAMESPACE GRANT_DEPLOY_NAMESPACE GRANT_APP GRANT_AUDIENCE GRANT_SCOPES; do
    [[ -n ${!v:-} ]] || { echo "ERROR: the identity-grant check needs $v." >&2; exit 1; }
done
[[ $# -gt 0 ]] || { echo "ERROR: pass kubectl and its cluster-selection flags." >&2; exit 1; }
kubectl=("$@")

# AEI keys the grant on the namespace gofer actually dispatches from: its
# StatefulSet's, which must be its AgentApp's. The manifests name it; KUBE_NS only says
# where the deploy looks. Never ask for a grant to a namespace gofer will not run in.
if [[ $namespace != "$pod_namespace" ]]; then
    echo "ERROR: the manifests put gofer's AgentApp in namespace $namespace but its StatefulSet in" >&2
    echo "       $pod_namespace. AEI admits dispatch only from the app's own namespace; make them agree." >&2
    exit 1
fi
if [[ $deploy_namespace != "$namespace" ]]; then
    echo "ERROR: KUBE_NS=$deploy_namespace, but the manifests deploy gofer's StatefulSet and AgentApp to" >&2
    echo "       namespace $namespace (deploy/k8s/base/statefulset.yaml, deploy/k8s/overlays/dev/agentapp.yaml)." >&2
    echo "       gofer would run, and need AEI's identity grant, in $namespace, not $deploy_namespace." >&2
    echo "       Deploy with KUBE_NS=$namespace, or change the manifests' namespace too. Nothing was applied." >&2
    exit 1
fi

errfile=$(mktemp)
trap 'rm -f "$errfile"' EXIT

# Gofer's subjects are "github:<numeric id>" (internal/auth); a subject prefix covers
# all of them when it is a prefix of this.
subject_root="github:"

if ! field=$("${kubectl[@]}" get crd agentproviderclasses.agents.x-k8s.io \
    -o jsonpath='{.spec.versions[?(@.name=="v1alpha1")].schema.openAPIV3Schema.properties.spec.properties.identityGrants.type}' 2>"$errfile"); then
    echo "ERROR: could not read the agentproviderclasses.agents.x-k8s.io CRD:" >&2
    sed 's/^/         /' "$errfile" >&2
    echo "       gofer reads it on every deploy, whatever AEI version is installed, to learn" >&2
    echo "       whether AEI enforces identity grants. The deploying identity needs 'get' on" >&2
    echo "       customresourcedefinitions/agentproviderclasses.agents.x-k8s.io (README," >&2
    echo "       \"Deploy permissions\")." >&2
    exit 1
fi
if [[ -z $field ]]; then
    exit 0 # an AEI from before identity grants: runs need none
fi

# With no class named, AEI dispatches to the class annotated as the cluster default.
# AEI takes whichever such class its list returns first, in no promised order, so every
# class so annotated must grant gofer.
if [[ -n $class ]]; then
    classes=$class
else
    if ! listed=$("${kubectl[@]}" get agentproviderclasses \
        -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.annotations.agents\.x-k8s\.io/is-default-class}{"\n"}{end}' 2>"$errfile"); then
        echo "ERROR: gofer's AgentApp names no provider class, so AEI uses the cluster default, and" >&2
        echo "       listing AgentProviderClasses to find it failed:" >&2
        sed 's/^/         /' "$errfile" >&2
        echo "       Pass AGENT_PROVIDER_CLASS=<class>, or give the deploying identity 'list' on" >&2
        echo "       agentproviderclasses (README, \"Deploy permissions\"). Nothing was applied." >&2
        exit 1
    fi
    classes=$(awk -F'\t' '$2 == "true" { print $1 }' <<<"$listed")
    if [[ -z $classes ]]; then
        echo "ERROR: gofer's AgentApp names no provider class and no AgentProviderClass is annotated" >&2
        echo "       agents.x-k8s.io/is-default-class: \"true\", so AEI refuses every gofer run. Pass" >&2
        echo "       AGENT_PROVIDER_CLASS=<class>, or have an AEI administrator mark a default." >&2
        echo "       Nothing was applied." >&2
        exit 1
    fi
    if [[ $(wc -l <<<"$classes") -gt 1 ]]; then
        echo "WARNING: several AgentProviderClasses are marked as the cluster default ($(tr '\n' ' ' <<<"$classes" | sed 's/ $//'));" >&2
        echo "         AEI may dispatch gofer's runs to any of them, so each must grant gofer." >&2
    fi
fi

# check_class reports what one class's grant for gofer lacks, and returns non-zero
# when AEI would refuse gofer's runs on it.
check_class() {
    local c=$1 grants problems p fatal=0
    # One line per grant, then one per list entry: kind<TAB>value. jsonpath prints an
    # explicit empty subject ("") as an empty value, which a workload-only grant uses.
    if ! grants=$("${kubectl[@]}" get agentproviderclass "$c" -o jsonpath='{range .spec.identityGrants[*]}{"grant\t"}{.namespace}{"\t"}{.app}{"\n"}{range .audiences[*]}{"aud\t"}{@}{"\n"}{end}{range .maxScopes[*]}{"scope\t"}{@}{"\n"}{end}{range .subjects[*]}{"sub\t"}{@}{"\n"}{end}{range .subjectPrefixes[*]}{"prefix\t"}{@}{"\n"}{end}{end}' 2>"$errfile"); then
        echo "ERROR: could not read AgentProviderClass $c:" >&2
        sed 's/^/         /' "$errfile" >&2
        if grep -q NotFound "$errfile"; then
            echo "       gofer's AgentApp dispatches to this class (AGENT_PROVIDER_CLASS). Install it on" >&2
            echo "       the AEI side, or pass the name of a class that exists." >&2
        else
            echo "       The deploying identity needs 'get' on agentproviderclasses/$c (README," >&2
            echo "       \"Deploy permissions\")." >&2
        fi
        return 2
    fi

    # One problem per line ("missing", "duplicate", "audience", "scope <s>", "nousers",
    # "someusers"); nothing when the grant covers every gofer run. A subject prefix of
    # "github:" covers every user; a longer prefix under it, or an exact "github:<id>"
    # subject, covers some; anything else (no subjects, only "", other providers'
    # principals) covers no gofer user, and AEI refuses every run.
    problems=$(awk -F'\t' -v ns="$namespace" -v app="$app" -v aud="$audience" -v scopes="$scopes" -v root="$subject_root" '
        function under(s) { return index(s, root) == 1 && length(s) > length(root) }
        $1 == "grant" { mine = ($2 == ns && $3 == app); if (mine) found++; next }
        !mine || found > 1 { next }
        $1 == "aud" && $2 == aud { has_aud = 1 }
        $1 == "scope" { granted[$2] = 1 }
        $1 == "prefix" && $2 != "" && index(root, $2) == 1 { covered = 1 }
        $1 == "prefix" && under($2) { some = 1 }
        $1 == "sub" && under($2) { some = 1 }
        END {
            if (!found) { print "missing"; exit }
            if (found > 1) { print "duplicate"; exit }
            if (!has_aud) print "audience"
            n = split(scopes, want, " ")
            for (i = 1; i <= n; i++) if (!(want[i] in granted)) print "scope " want[i]
            if (!covered) print (some ? "someusers" : "nousers")
        }' <<<"$grants")

    while IFS= read -r p; do
        case $p in
        "") ;;
        missing)
            echo "ERROR: AgentProviderClass $c has no identity grant for $namespace/$app." >&2
            fatal=1 ;;
        duplicate)
            echo "ERROR: AgentProviderClass $c has more than one identity grant for $namespace/$app;" >&2
            echo "       AEI treats that as malformed and refuses every run." >&2
            fatal=1 ;;
        audience)
            echo "ERROR: the identity grant for $namespace/$app on $c does not list audience $audience." >&2
            fatal=1 ;;
        "scope "*)
            echo "ERROR: the identity grant for $namespace/$app on $c does not list scope ${p#scope }." >&2
            fatal=1 ;;
        nousers)
            echo "ERROR: the identity grant for $namespace/$app on $c authorizes no gofer user: every run" >&2
            echo "       acts for a \"$subject_root<id>\" subject, and it lists none (an empty subject is a" >&2
            echo "       workload-only token, which gofer refuses)." >&2
            fatal=1 ;;
        someusers)
            # Exact subjects are a legitimate, narrower grant: only the users listed can
            # run anything. Say so, but deploy.
            echo "WARNING: the identity grant for $namespace/$app on $c has no subject prefix covering" >&2
            echo "         every \"$subject_root<id>\" subject; only the users it names can start runs." >&2 ;;
        esac
    done <<<"$problems"
    return $fatal
}

failed=""
while IFS= read -r c; do
    status=0
    check_class "$c" || status=$?
    case $status in
    0) ;;
    1) failed="$failed $c" ;;
    *) exit 1 ;; # the class could not be read: already explained
    esac
done <<<"$classes"
[[ -n $failed ]] || exit 0

echo "       AEI refuses every gofer run until an AEI administrator grants it. On" >&2
echo "       AgentProviderClass${failed}, spec.identityGrants needs exactly one entry:" >&2
echo "" >&2
echo "         - namespace: $namespace" >&2
echo "           app: $app" >&2
echo "           audiences: [$audience]" >&2
echo "           maxScopes: [${scopes// /, }]" >&2
echo "           subjectPrefixes: [\"$subject_root\"]" >&2
echo "" >&2
echo "       (README, \"AEI identity grant\"). Nothing was applied." >&2
exit 1
