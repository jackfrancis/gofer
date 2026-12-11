#!/usr/bin/env bash
# The provider-class half of `make aei-check`: before gofer is deployed, confirm that
# the AgentProviderClass gofer's runs dispatch to lets gofer use it at all, and grants
# gofer the identity every run asks for. Without either, every gofer dispatch is
# refused and no run ever starts, while the web pod still turns Ready.
#
#   - Tenants (agent-execution-interface PR #41 on): a class refuses every namespace
#     and app its spec.tenants does not list. An entry admits gofer when its
#     namespace is gofer's or "*" and its app is gofer's or "*"; one with no app
#     admits only the namespace's declarative AgentRuns, never gofer.
#   - Identity grants (PR #32 on): AEI mints a run credential with an audience,
#     scopes or a subject only under an administrator's grant on the class for that
#     exact namespace and app.
#
# Each is checked only when the AgentProviderClass CRD has its field: an AEI that
# predates both has nothing to check, and the script passes.
#
# Inputs (environment): GRANT_CLASS (the AgentApp's providerClassName; empty means the
# cluster default, which AEI resolves as the class annotated
# agents.x-k8s.io/is-default-class: "true"), GRANT_NAMESPACE (the namespace the
# manifests give gofer's AgentApp), GRANT_POD_NAMESPACE (the one they give its
# StatefulSet, whose ServiceAccount dispatches), GRANT_DEPLOY_NAMESPACE (KUBE_NS, the
# namespace the deploy targets), GRANT_APP (AEI_APP), GRANT_AUDIENCE (AGENT_AUDIENCE,
# the AgentApp's audience), GRANT_SCOPES (the scopes gofer's runs request, space
# separated), GRANT_KUBECONFIG (the absolute kubeconfig make was given, if any) and
# GRANT_CONTEXT (the context it selects, if any) and GRANT_KUBECTL_OVERRIDE (set when
# make was given its own KUBECTL), which pin the allow-tenant command it prints to the
# cluster it read. Arguments: kubectl and its cluster-selection flags.
#
# One target serves every read and the command printed: the context make selected,
# or else the kubeconfig's current context, read once before anything else and then
# passed to every read, so a context switch while the check runs cannot split them.
#
# A class being deleted is unavailable, as AEI resolves it: one named explicitly is
# refused, and a terminating default is skipped.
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

# The target, pinned before the first read. Make's own kubectl already carries
# --context when make selected one; otherwise the kubeconfig's current context is read
# once and added. A KUBECTL given to make is used as given: its target is its own, so
# no command is printed for it (below).
context=""
if [[ -z ${GRANT_KUBECTL_OVERRIDE:-} ]]; then
    context=${GRANT_CONTEXT:-}
    if [[ -z $context ]]; then
        context=$("${kubectl[@]}" config current-context 2>/dev/null) || context=""
        [[ -z $context ]] || kubectl+=(--context "$context")
    fi
fi

# gofer dispatches runs only for "github:<numeric id>" subjects (ingest.GitHubSubject,
# internal/auth); a subject prefix covers all of them when it is a prefix of this.
subject_root="github:"

# One read gives both fields' types, "<identityGrants>/<tenants>": "array" where the
# CRD has the field, empty where it does not.
if ! fields=$("${kubectl[@]}" get crd agentproviderclasses.agents.x-k8s.io \
    -o jsonpath='{.spec.versions[?(@.name=="v1alpha1")].schema.openAPIV3Schema.properties.spec.properties.identityGrants.type}/{.spec.versions[?(@.name=="v1alpha1")].schema.openAPIV3Schema.properties.spec.properties.tenants.type}' 2>"$errfile"); then
    echo "ERROR: could not read the agentproviderclasses.agents.x-k8s.io CRD:" >&2
    sed 's/^/         /' "$errfile" >&2
    echo "       gofer reads it on every deploy, whatever AEI version is installed, to learn" >&2
    echo "       whether AEI enforces class tenants and identity grants. The deploying identity needs 'get' on" >&2
    echo "       customresourcedefinitions/agentproviderclasses.agents.x-k8s.io (README," >&2
    echo "       \"Deploy permissions\")." >&2
    exit 1
fi
grants_on=false
tenants_on=false
[[ -z ${fields%%/*} ]] || grants_on=true
[[ -z ${fields#*/} ]] || tenants_on=true
if [[ $grants_on == false && $tenants_on == false ]]; then
    exit 0 # an AEI from before class tenants and identity grants: runs need neither
fi

command -v jq >/dev/null 2>&1 || {
    echo "ERROR: the provider-class check needs jq (README, \"Deploy to another cluster\")." >&2
    exit 1
}

# With no class named, AEI dispatches to the class annotated as the cluster default.
# AEI takes whichever such class its list returns first, in no promised order, so every
# class so annotated must grant gofer. Either way, $classes ends up a JSON array of the
# class objects to judge.
if [[ -n $class ]]; then
    if ! one=$("${kubectl[@]}" get agentproviderclasses.agents.x-k8s.io "$class" -o json 2>"$errfile"); then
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
    if [[ $(jq -r '.[0].metadata.deletionTimestamp? // ""' <<<"$classes") != "" ]]; then
        echo "ERROR: AgentProviderClass $class is being deleted, and AEI refuses every run to a class" >&2
        echo "       being deleted. Pass AGENT_PROVIDER_CLASS=<a class that is not>, or wait for an AEI" >&2
        echo "       administrator to recreate it. Nothing was applied." >&2
        exit 1
    fi
else
    if ! listed=$("${kubectl[@]}" get agentproviderclasses.agents.x-k8s.io -o json 2>"$errfile"); then
        echo "ERROR: gofer's AgentApp names no provider class, so AEI uses the cluster default, and" >&2
        echo "       listing AgentProviderClasses to find it failed:" >&2
        sed 's/^/         /' "$errfile" >&2
        echo "       Pass AGENT_PROVIDER_CLASS=<class>, or give the deploying identity 'list' on" >&2
        echo "       agentproviderclasses (README, \"Deploy permissions\"). Nothing was applied." >&2
        exit 1
    fi
    # AEI skips a default that is being deleted.
    classes=$(jq -c '[.items[]? | select(.metadata.annotations["agents.x-k8s.io/is-default-class"]? == "true" and (.metadata.deletionTimestamp? // null) == null)]' <<<"$listed") ||
        { echo "ERROR: the AgentProviderClass list did not read as JSON." >&2; exit 1; }
    names=$(jq -r '[.[].metadata.name] | join(" ")' <<<"$classes")
    if [[ -z $names ]]; then
        echo "ERROR: gofer's AgentApp names no provider class and no AgentProviderClass is annotated" >&2
        echo "       agents.x-k8s.io/is-default-class: \"true\" (or each one so marked is being deleted)," >&2
        echo "       so AEI refuses every gofer run. Pass" >&2
        echo "       AGENT_PROVIDER_CLASS=<class>, or have an AEI administrator mark a default." >&2
        echo "       Nothing was applied." >&2
        exit 1
    fi
    if [[ $names == *" "* ]]; then
        echo "WARNING: several AgentProviderClasses are marked as the cluster default ($names);" >&2
        echo "         AEI may dispatch gofer's runs to any of them, so each must admit and grant gofer." >&2
    fi
fi

# One "<class><TAB><problem>" line per problem: notenants or tenant (the class does
# not admit gofer), and missing, duplicate, audience, scope <s>, nousers, someusers
# (its identity grant); nothing for a class that covers every gofer run. Each half is
# judged only when the CRD has its field.
# Strings are compared whole, as AEI compares them, and never normalized. A subject
# prefix that is a prefix of "github:" covers every gofer user; a longer prefix of
# digits under it, or an exact "github:<digits>" subject, covers some, provided its
# digits do not start with 0 (sign-in writes the ID in decimal, "github:42", so
# "github:00042" matches no one); anything else (no subjects, only the workload-only
# "", a login such as "github:octocat", other providers' principals) covers no
# subject gofer dispatches, and AEI refuses every run.
problems=$(jq -r --arg ns "$namespace" --arg app "$app" --arg aud "$audience" \
    --arg scopes "$scopes" --arg root "$subject_root" \
    --argjson grants_on "$grants_on" --argjson tenants_on "$tenants_on" '
    def strs: if type == "array" then map(select(type == "string")) else [] end;
    def gofer_id: type == "string" and test("\\Agithub:[1-9][0-9]*\\z");
    .[] | .metadata.name as $c
    | ((.spec.tenants? // []) | if type == "array" then . else [] end) as $t
    | (if $tenants_on | not then empty
       elif any($t[]?; (.namespace? == "*" or .namespace? == $ns) and ((.app? // "") == "*" or (.app? // "") == $app)) then empty
       elif ($t | length) == 0 then "\($c)\tnotenants"
       else "\($c)\ttenant" end),
      (if $grants_on | not then empty else .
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
      end end)' <<<"$classes") || { echo "ERROR: could not judge the identity grants (jq failed)." >&2; exit 1; }

failed=""
failed_tenant=""
while IFS=$'\t' read -r c p; do
    case $p in
    "") ;;
    notenants|tenant)
        if [[ $p == notenants ]]; then
            echo "ERROR: AgentProviderClass $c lists no tenants, so AEI refuses every run that uses it," >&2
            echo "       gofer's included." >&2
        else
            echo "ERROR: AgentProviderClass $c does not list $namespace/$app as a tenant, so AEI refuses" >&2
            echo "       every gofer run. (An entry for namespace $namespace with no app admits only its" >&2
            echo "       declarative AgentRuns, not gofer.)" >&2
        fi
        [[ " $failed_tenant " == *" $c "* ]] || failed_tenant="$failed_tenant $c"
        continue ;;
    missing)
        echo "ERROR: AgentProviderClass $c has no identity grant for $namespace/$app." >&2 ;;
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
[[ -n $failed || -n $failed_tenant ]] || exit 0

# The cluster this check read, for AEI's Makefile: always the absolute kubeconfig and
# the pinned context, KUBECONFIG=<file> KUBE_CONTEXT=<context>, on the command line,
# where they beat anything exported (AEI takes KUBECONFIG only from its command line,
# and an exported KUBE_CONTEXT would otherwise choose the context, even beside
# KIND_CLUSTER). Empty when the cluster cannot be named that way: a KUBECTL given to
# make, no context, a list of kubeconfig files, or a value AEI's Makefile refuses.
grant_target() {
    local ctx=$context kc=${GRANT_KUBECONFIG:-} plain='^[A-Za-z0-9._:@/+=,-]+$'
    [[ -z ${GRANT_KUBECTL_OVERRIDE:-} ]] || return 0
    [[ $ctx =~ $plain ]] || return 0
    if [[ -z $kc ]]; then
        kc=${KUBECONFIG:-$HOME/.kube/config}
        [[ $kc != *:* ]] || return 0 # a list of files: AEI takes one
        [[ $kc == /* ]] || kc="$PWD/$kc"
    fi
    [[ $kc =~ $plain ]] || return 0
    printf 'KUBECONFIG=%s KUBE_CONTEXT=%s' "$kc" "$ctx"
}
target=""
[[ -z $failed_tenant ]] || target=$(grant_target)
for c in $failed_tenant; do
    echo "       An AEI administrator lets gofer use $c by adding, to spec.tenants:" >&2
    echo "" >&2
    echo "         - namespace: $namespace" >&2
    echo "           app: $app" >&2
    echo "" >&2
    if [[ -n $target ]]; then
        echo "       From an agent-execution-interface checkout, on the cluster this check read:" >&2
        echo "         make allow-tenant $target CLASS=$c TENANT_NS=$namespace TENANT_APP=$app" >&2
    else
        echo "       From an agent-execution-interface checkout, run make allow-tenant CLASS=$c" >&2
        echo "       TENANT_NS=$namespace TENANT_APP=$app, naming this cluster as AEI's Makefile does" >&2
        echo "       (KUBECONFIG=<file> KUBE_CONTEXT=<context>): this check could not name it that way" >&2
        echo "       (a KUBECTL given to make, no current context, a list of kubeconfig files, or a" >&2
        echo "       name with characters AEI's Makefile refuses)." >&2
    fi
    echo "       (README, \"AEI class tenant\")." >&2
done
if [[ -z $failed ]]; then
    echo "       Nothing was applied." >&2
    exit 1
fi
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
