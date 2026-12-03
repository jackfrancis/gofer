#!/usr/bin/env bash
# The identity-grant half of `make aei-check`: before gofer is deployed, confirm that
# the AgentProviderClass gofer's runs dispatch to grants gofer the identity every run
# asks for. From agent-execution-interface PR #32 on, AEI mints a run credential with
# an audience, scopes or a subject only under an administrator's grant on the class
# for that exact namespace and app; without one, every gofer dispatch is refused
# (403) and no run ever starts, while the web pod still turns Ready.
#
# An AEI whose AgentProviderClass CRD has no identityGrants field predates grants:
# there is nothing to check, and the script passes, unless gofer would run with
# AGENT_REQUIRE_ORIGIN=true, which such an AEI's tokens, carrying no origin, would all
# fail: the deploy's AGENT_REQUIRE_ORIGIN (GOFER_RAW_AGENT_REQUIRE_ORIGIN, as data), or
# when it gives none, the value gofer-config already holds, which the deploy keeps, read
# as gofer reads it. An explicit AGENT_REQUIRE_ORIGIN=false recovers from a stored true.
#
# With GRANT_APPLY=1 (`make aei-grant`, an AEI administrator's action) it also writes
# the grant gofer needs when the class has none for gofer's namespace and app: exactly
# the entry the check prints, added with a JSON patch guarded by the class's
# resourceVersion, then checked again. It never edits a grant that exists, which an
# administrator may have narrowed on purpose, and it acts only on a class named
# explicitly (GRANT_CLASS).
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
# The class is read as JSON and judged with jq, comparing whole strings as AEI does, so
# a value holding a newline or tab (a YAML block scalar can end in one) is never
# mistaken for the one gofer needs. With no class named, the grants come from the same
# list that finds the default, so 'list' alone suffices there.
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

# parse_bool, shared with hack/deploycheck/config.sh: values read as gofer reads them.
# shellcheck source=hack/deploycheck/lib.sh
source "${BASH_SOURCE[0]%/*}/../deploycheck/lib.sh"

# gofer dispatches runs only for "github:<numeric id>" subjects (ingest.GitHubSubject,
# internal/auth); a subject prefix covers all of them when it is a prefix of this.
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
    if [[ ${GRANT_APPLY:-} == 1 ]]; then
        echo "ERROR: this AEI predates identity grants (its AgentProviderClass CRD has no" >&2
        echo "       identityGrants field), so there is nothing to grant: its runs need none." >&2
        exit 1
    fi
    # The deploy's value (raw, as data; params-check refuses a malformed one), or when
    # it gives none, the value gofer-config holds and the deploy keeps, read as gofer
    # reads it (strconv.ParseBool after trimming), so a stored "1" counts as true.
    require=$(parse_bool "${GOFER_RAW_AGENT_REQUIRE_ORIGIN:-}" 2>/dev/null || true)
    from="AGENT_REQUIRE_ORIGIN=true"
    if [[ -z ${GOFER_RAW_AGENT_REQUIRE_ORIGIN:-} ]]; then
        ns=$deploy_namespace
        stored=$(live_config AGENT_REQUIRE_ORIGIN) || exit 1
        if ! require=$(parse_bool "$stored"); then
            echo "ERROR: gofer-config holds an AGENT_REQUIRE_ORIGIN gofer cannot read as true or false, so it" >&2
            echo "       would not start. Deploy with AGENT_REQUIRE_ORIGIN=false (or true) to replace it." >&2
            echo "       Nothing was applied." >&2
            exit 1
        fi
        from="gofer-config holds AGENT_REQUIRE_ORIGIN=true, which this deploy keeps, but"
    fi
    if [[ $require == true ]]; then
        if [[ $from == AGENT_REQUIRE_ORIGIN=true ]]; then
            echo "ERROR: AGENT_REQUIRE_ORIGIN=true, but this AEI predates identity grants and origin" >&2
        else
            echo "ERROR: $from this AEI predates identity grants and origin" >&2
        fi
        echo "       claims (its AgentProviderClass CRD has no identityGrants field): none of its" >&2
        echo "       run credentials carries an origin, so gofer would refuse every run. Deploy" >&2
        echo "       with AGENT_REQUIRE_ORIGIN=false, or upgrade AEI first. Nothing was applied." >&2
        exit 1
    fi
    exit 0 # an AEI from before identity grants: runs need none
fi

if [[ ${GRANT_APPLY:-} == 1 && -z $class ]]; then
    echo "ERROR: name the AgentProviderClass to grant on: make aei-grant AGENT_PROVIDER_CLASS=<class>." >&2
    exit 1
fi

command -v jq >/dev/null 2>&1 || {
    echo "ERROR: the identity-grant check needs jq (README, \"Deploy to another cluster\")." >&2
    exit 1
}

# With no class named, AEI dispatches to the class annotated as the cluster default.
# AEI takes whichever such class its list returns first, in no promised order, so every
# class so annotated must grant gofer. Either way, $classes ends up a JSON array of the
# class objects to judge.
if [[ -n $class ]]; then
    if ! one=$("${kubectl[@]}" get agentproviderclass "$class" -o json 2>"$errfile"); then
        echo "ERROR: could not read AgentProviderClass $class:" >&2
        sed 's/^/         /' "$errfile" >&2
        if grep -q NotFound "$errfile"; then
            echo "       gofer's AgentApp dispatches to this class (AGENT_PROVIDER_CLASS). Install it on" >&2
            echo "       the AEI side, or pass the name of a class that exists." >&2
        else
            echo "       The deploying identity needs 'get' on agentproviderclasses/$class (README," >&2
            echo "       \"Deploy permissions\")." >&2
        fi
        exit 1
    fi
    classes=$(jq -c '[.]' <<<"$one") || { echo "ERROR: AgentProviderClass $class did not read as JSON." >&2; exit 1; }
else
    if ! listed=$("${kubectl[@]}" get agentproviderclasses -o json 2>"$errfile"); then
        echo "ERROR: gofer's AgentApp names no provider class, so AEI uses the cluster default, and" >&2
        echo "       listing AgentProviderClasses to find it failed:" >&2
        sed 's/^/         /' "$errfile" >&2
        echo "       Pass AGENT_PROVIDER_CLASS=<class>, or give the deploying identity 'list' on" >&2
        echo "       agentproviderclasses (README, \"Deploy permissions\"). Nothing was applied." >&2
        exit 1
    fi
    classes=$(jq -c '[.items[]? | select(.metadata.annotations["agents.x-k8s.io/is-default-class"]? == "true")]' <<<"$listed") ||
        { echo "ERROR: the AgentProviderClass list did not read as JSON." >&2; exit 1; }
    names=$(jq -r '[.[].metadata.name] | join(" ")' <<<"$classes")
    if [[ -z $names ]]; then
        echo "ERROR: gofer's AgentApp names no provider class and no AgentProviderClass is annotated" >&2
        echo "       agents.x-k8s.io/is-default-class: \"true\", so AEI refuses every gofer run. Pass" >&2
        echo "       AGENT_PROVIDER_CLASS=<class>, or have an AEI administrator mark a default." >&2
        echo "       Nothing was applied." >&2
        exit 1
    fi
    if [[ $names == *" "* ]]; then
        echo "WARNING: several AgentProviderClasses are marked as the cluster default ($names);" >&2
        echo "         AEI may dispatch gofer's runs to any of them, so each must grant gofer." >&2
    fi
fi

# One "<class><TAB><problem>" line per problem: missing, duplicate, audience,
# scope <s>, nousers, someusers; nothing for a class that covers every gofer run.
# Strings are compared whole, as AEI compares them, and never normalized. A subject
# prefix that is a prefix of "github:" covers every gofer user; a longer prefix of
# digits under it, or an exact "github:<digits>" subject, covers some, provided its
# digits do not start with 0 (sign-in writes the ID in decimal, "github:42", so
# "github:00042" matches no one); anything else (no subjects, only the workload-only
# "", a login such as "github:octocat", other providers' principals) covers no
# subject gofer dispatches, and AEI refuses every run.
problems=$(jq -r --arg ns "$namespace" --arg app "$app" --arg aud "$audience" \
    --arg scopes "$scopes" --arg root "$subject_root" '
    def strs: if type == "array" then map(select(type == "string")) else [] end;
    def gofer_id: type == "string" and test("\\Agithub:[1-9][0-9]*\\z");
    .[] | .metadata.name as $c
    | [(.spec.identityGrants? // [])[]? | select(.namespace == $ns and ((.app // "") == $app))] as $g
    | if ($g | length) == 0 then "\($c)\tmissing"
      elif ($g | length) > 1 then "\($c)\tduplicate"
      else $g[0] as $x
        | ($x.audiences | strs) as $auds
        | ($x.maxScopes | strs) as $granted
        | ($x.subjectPrefixes | strs) as $prefixes
        | ($x.subjects | strs) as $subjects
        | (if ($auds | index([$aud])) == null then "\($c)\taudience" else empty end),
          ($scopes | split(" ") | map(select(. != ""))[] as $s
            | if ($granted | index([$s])) == null then "\($c)\tscope \($s)" else empty end),
          (if any($prefixes[]; . as $p | $p != "" and ($root | startswith($p))) then empty
           elif any($prefixes[]; gofer_id) or any($subjects[]; gofer_id) then "\($c)\tsomeusers"
           else "\($c)\tnousers" end)
      end' <<<"$classes") || { echo "ERROR: could not judge the identity grants (jq failed)." >&2; exit 1; }

# make aei-grant: add the missing grant, then check again. A grant that exists but
# falls short is reported below and left for an administrator to edit.
apply_refused=0
if [[ ${GRANT_APPLY:-} == 1 && -z $problems ]]; then
    echo "AgentProviderClass $class already grants $namespace/$app what gofer's runs ask for; nothing to do." >&2
    exit 0
fi
if [[ ${GRANT_APPLY:-} == 1 && -n $problems ]]; then
    if grep -q $'\tmissing$' <<<"$problems"; then
        rv=$(jq -r '.[0].metadata.resourceVersion // empty' <<<"$classes")
        entry=$(jq -nc --arg ns "$namespace" --arg app "$app" --arg aud "$audience" --arg scopes "$scopes" --arg root "$subject_root" \
            '{namespace: $ns, app: $app, audiences: [$aud], maxScopes: ($scopes | split(" ") | map(select(. != ""))), subjectPrefixes: [$root]}')
        if [[ $(jq -r '.[0].spec.identityGrants == null' <<<"$classes") == true ]]; then
            add=$(jq -nc --argjson e "$entry" '{op: "add", path: "/spec/identityGrants", value: [$e]}')
        else
            add=$(jq -nc --argjson e "$entry" '{op: "add", path: "/spec/identityGrants/-", value: $e}')
        fi
        [[ -n $rv ]] || { echo "ERROR: AgentProviderClass $class has no resourceVersion to guard the write with." >&2; exit 1; }
        ops=$(jq -nc --arg rv "$rv" --argjson add "$add" '[{op: "test", path: "/metadata/resourceVersion", value: $rv}, $add]')
        if ! "${kubectl[@]}" patch agentproviderclass "$class" --type=json -p "$ops" >/dev/null 2>"$errfile"; then
            echo "ERROR: could not add the identity grant to AgentProviderClass $class:" >&2
            sed 's/^/         /' "$errfile" >&2
            echo "       (a failed resourceVersion test means the class changed since it was read:" >&2
            echo "       run make aei-grant again). Writing the class takes 'patch' on" >&2
            echo "       agentproviderclasses/$class: an AEI administrator's right." >&2
            exit 1
        fi
        echo "Added the identity grant for $namespace/$app to AgentProviderClass $class; checking it." >&2
        rm -f "$errfile"
        exec env GRANT_APPLY= bash "$0" "$@"
    fi
    apply_refused=1
fi

failed=""
missing=""
while IFS=$'\t' read -r c p; do
    case $p in
    "") ;;
    missing)
        echo "ERROR: AgentProviderClass $c has no identity grant for $namespace/$app." >&2
        missing="$missing $c" ;;
    duplicate)
        echo "ERROR: AgentProviderClass $c has more than one identity grant for $namespace/$app;" >&2
        echo "       AEI treats that as malformed and refuses every run." >&2 ;;
    audience)
        echo "ERROR: the identity grant for $namespace/$app on $c does not list audience $audience." >&2 ;;
    "scope "*)
        echo "ERROR: the identity grant for $namespace/$app on $c does not list scope ${p#scope }." >&2 ;;
    nousers)
        echo "ERROR: the identity grant for $namespace/$app on $c authorizes no subject gofer dispatches:" >&2
        echo "       every run acts for \"$subject_root<numeric id>\", and it lists none (a login such as" >&2
        echo "       $subject_root""octocat or a zero-padded ID never matches; an empty subject is a workload-only token, which" >&2
        echo "       gofer refuses)." >&2 ;;
    someusers)
        # Exact subjects are a legitimate, narrower grant: only the users listed can
        # run anything. Say so, but deploy.
        echo "WARNING: the identity grant for $namespace/$app on $c has no subject prefix covering" >&2
        echo "         every \"$subject_root<id>\" subject; only the users it names can start runs." >&2
        continue ;;
    esac
    [[ -z $p || " $failed " == *" $c "* ]] || failed="$failed $c"
done <<<"$problems"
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
if [[ $apply_refused -eq 1 ]]; then
    echo "       make aei-grant only adds a missing grant: it never edits one that exists, which" >&2
    echo "       an administrator may have narrowed on purpose. Edit it on the class." >&2
else
    # make aei-grant only adds a grant a class lacks; suggest it only there.
    for c in $missing; do
        echo "       An administrator can add it to $c with: make aei-grant AGENT_PROVIDER_CLASS=$c" >&2
        echo "       (with the cluster flags), which writes exactly this entry." >&2
    done
    for c in $failed; do
        [[ " $missing " == *" $c "* ]] && continue
        echo "       On $c the grant exists but falls short: an administrator edits it there by hand" >&2
        echo "       (make aei-grant never edits an existing grant)." >&2
    done
fi
echo "       (README, \"AEI identity grant\"). Nothing was applied." >&2
exit 1
