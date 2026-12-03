#!/usr/bin/env bash
# The gofer-config settings `make deploy` writes that the base manifest leaves out:
# ALLOWED_GITHUB_LOGINS, GITHUB_CLIENT_KIND, GITHUB_WRITE_TOKENS, AGENT_REQUIRE_ORIGIN.
# Each is written only when given and kept across later deploys that omit it.
#
#   config.sh values                 refuse a value gofer would not start with
#   config.sh writetokens <kubectl>  with GITHUB_WRITE_TOKENS on (given, or kept from
#                                    an earlier deploy), refuse a deploy gofer would
#                                    not start after: no write client in gofer-secrets,
#                                    or a base URL that is neither https nor loopback
#   config.sh seed <kubectl>         write the given settings into gofer-config BEFORE
#                                    the base is applied, creating the ConfigMap if
#                                    this is the first deploy, so no pod ever starts
#                                    without them (a later `kubectl apply` of the base
#                                    keeps keys it does not manage)
#
# Values arrive as environment variables (the Makefile exports them), never pasted into
# shell source, so a mistaken value is only ever data. No value is printed: someone may
# have put a credential in the wrong variable, and this output lands in CI logs.
# KUBE_NS names the namespace. Keep kubectl and its cluster-selection flags as separate
# arguments; never eval a command string. macOS ships bash 3.2.
set -euo pipefail

mode=${1:-}
shift || true

kind=${GITHUB_CLIENT_KIND:-}
tokens=${GITHUB_WRITE_TOKENS:-}
origin=${AGENT_REQUIRE_ORIGIN:-}
logins=${ALLOWED_GITHUB_LOGINS:-}
ns=${KUBE_NS:-}

need_kubectl() {
    [[ $# -gt 0 ]] || { echo "ERROR: pass kubectl and its cluster-selection flags." >&2; exit 1; }
    [[ -n $ns ]] || { echo "ERROR: KUBE_NS is not set." >&2; exit 1; }
}

# live KEY prints gofer-config's stored value of KEY, or nothing when the ConfigMap or
# the key is absent. Any other failure stops the caller: an unreadable value is not
# an absent one.
live() {
    local key=$1 out err
    err=$(mktemp)
    if out=$("${kubectl[@]}" -n "$ns" get configmap gofer-config -o "jsonpath={.data.$key}" 2>"$err"); then
        rm -f "$err"
        printf '%s' "$out"
        return 0
    fi
    if grep -q NotFound "$err"; then
        rm -f "$err"
        return 0
    fi
    echo "ERROR: could not read gofer-config in namespace $ns:" >&2
    sed 's/^/         /' "$err" >&2
    rm -f "$err"
    exit 1
}

# secure_or_loopback mirrors config.SecureOrLoopback: https anywhere, or http to
# localhost, a *.localhost name, 127.0.0.0/8 or [::1].
secure_or_loopback() {
    local u=$1 hostport host
    case $u in
    https://?*) return 0 ;;
    http://?*) ;;
    *) return 1 ;;
    esac
    hostport=${u#http://}
    hostport=${hostport%%/*}
    hostport=${hostport%%\?*}
    hostport=${hostport##*@}
    case $hostport in
    \[*\]*) host=${hostport%%]*}]; host=${host#[}; host=${host%]} ;;
    *) host=${hostport%%:*} ;;
    esac
    host=$(printf '%s' "$host" | tr '[:upper:]' '[:lower:]')
    case $host in
    localhost | *.localhost | ::1) return 0 ;;
    esac
    [[ $host =~ ^127\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}$ ]]
}

case $mode in
values)
    case $kind in "" | oauth-app | github-app) ;; *)
        echo "ERROR: GITHUB_CLIENT_KIND must be oauth-app or github-app (ADR 0007). Nothing was applied." >&2
        exit 1 ;;
    esac
    case $tokens in "" | true | false) ;; *)
        echo "ERROR: GITHUB_WRITE_TOKENS must be true or false (ADR 0011). Nothing was applied." >&2
        exit 1 ;;
    esac
    case $origin in "" | true | false) ;; *)
        echo "ERROR: AGENT_REQUIRE_ORIGIN must be true or false. Nothing was applied." >&2
        exit 1 ;;
    esac
    ;;

writetokens)
    need_kubectl "$@"
    kubectl=("$@")
    effective=$tokens
    [[ -n $effective ]] || effective=$(live GITHUB_WRITE_TOKENS)
    [[ $effective == true ]] || exit 0
    for key in GITHUB_WRITE_CLIENT_ID GITHUB_WRITE_CLIENT_SECRET; do
        v=$("${kubectl[@]}" -n "$ns" get secret gofer-secrets -o "jsonpath={.data.$key}" 2>/dev/null || true)
        [[ -n $v ]] || {
            echo "ERROR: GITHUB_WRITE_TOKENS is on, but gofer-secrets has no $key: gofer refuses to start" >&2
            echo "       with tokens allowed and no commenting app (ADR 0011). Add the write client to" >&2
            echo "       gofer-secrets, or deploy with GITHUB_WRITE_TOKENS=false. Nothing was applied." >&2
            exit 1
        }
    done
    # The base URL gofer will run with: what this deploy writes (BASE_URL, else
    # https://TLS_HOST), else what gofer-config holds, else the base manifest's.
    url=${BASE_URL:-}
    [[ -n $url || -z ${TLS_HOST:-} ]] || url="https://$TLS_HOST"
    [[ -n $url ]] || url=$(live BASE_URL)
    [[ -n $url ]] || url="http://localhost:8080"
    secure_or_loopback "${url%/}" || {
        echo "ERROR: GITHUB_WRITE_TOKENS is on, but gofer's base URL is neither https nor loopback:" >&2
        echo "       gofer refuses to start, since a pasted token would cross the network in" >&2
        echo "       cleartext (ADR 0011). Deploy with TLS_HOST (or an https BASE_URL), or with" >&2
        echo "       GITHUB_WRITE_TOKENS=false. Nothing was applied." >&2
        exit 1
    }
    ;;

seed)
    need_kubectl "$@"
    kubectl=("$@")
    command -v jq >/dev/null 2>&1 || { echo "ERROR: deploying gofer needs jq." >&2; exit 1; }
    if ! patch=$(jq -nc --arg logins "$logins" --arg kind "$kind" --arg tokens "$tokens" --arg origin "$origin" \
        '{ALLOWED_GITHUB_LOGINS: $logins, GITHUB_CLIENT_KIND: $kind, GITHUB_WRITE_TOKENS: $tokens, AGENT_REQUIRE_ORIGIN: $origin}
         | with_entries(select(.value != "")) | if . == {} then empty else {data: .} end'); then
        echo "ERROR: could not build gofer-config's settings (jq failed). Nothing was applied." >&2
        exit 1
    fi
    [[ -n $patch ]] || exit 0
    err=$(mktemp)
    if ! "${kubectl[@]}" -n "$ns" get configmap gofer-config -o name >/dev/null 2>"$err"; then
        if ! grep -q NotFound "$err"; then
            echo "ERROR: could not read gofer-config in namespace $ns:" >&2
            sed 's/^/         /' "$err" >&2
            rm -f "$err"
            exit 1
        fi
        # The first deploy: create it empty, recording an empty last-applied state, so
        # the base apply that follows merges into it and keeps these settings.
        "${kubectl[@]}" -n "$ns" create configmap gofer-config --save-config >/dev/null
    fi
    rm -f "$err"
    "${kubectl[@]}" -n "$ns" patch configmap gofer-config --type=merge -p "$patch" >/dev/null
    ;;

*)
    echo "usage: config.sh values | writetokens <kubectl...> | seed <kubectl...>" >&2
    exit 2
    ;;
esac
