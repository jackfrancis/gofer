#!/usr/bin/env bash
# gofer-config's deploy settings. Four are outside the base manifest and kept across
# deploys that omit them: ALLOWED_GITHUB_LOGINS, GITHUB_CLIENT_KIND,
# GITHUB_WRITE_TOKENS, AGENT_REQUIRE_ORIGIN. Two are in the base and follow the
# transport: BASE_URL (BASE_URL, else https://TLS_HOST, else the base's default) and
# COOKIE_SECURE (true with TLS_HOST, else the base's default).
#
#   config.sh values                 refuse a given value gofer would not start with
#   config.sh prereqs <kubectl>      refuse a deploy gofer would not start after, given
#                                    the settings it will run with (given or kept): a
#                                    kept value gofer cannot parse; GITHUB_WRITE_TOKENS
#                                    on without a usable write client, or with a base
#                                    URL that is neither https nor loopback; a write
#                                    client gofer refuses (validateGitHubWrite)
#   config.sh render <kubectl>       read the rendered base on stdin and write it to
#                                    stdout with every setting above written into the
#                                    gofer-config ConfigMap the base apply sends: a key
#                                    the apply sends is one it can never delete, and
#                                    the first pod starts with the final values
#   config.sh url URL                exit 0 when URL passes config.SecureOrLoopback
#                                    (for internal/config's cross-check)
#
# The Makefile exports each value raw (GOFER_RAW_<NAME>, make's $(value)), so a value
# is only ever data: never expanded by make, never pasted into shell source. No value
# or secret is printed: someone may have put a credential in the wrong variable, and
# this output lands in CI logs. KUBE_NS names the namespace. Keep kubectl and its
# cluster-selection flags as separate arguments; never eval a command string.
set -euo pipefail

here=${BASH_SOURCE[0]%/*}
# shellcheck source=hack/deploycheck/lib.sh
source "$here/lib.sh"

mode=${1:-}
shift || true

kind=${GOFER_RAW_GITHUB_CLIENT_KIND:-}
tokens=${GOFER_RAW_GITHUB_WRITE_TOKENS:-}
origin=${GOFER_RAW_AGENT_REQUIRE_ORIGIN:-}
logins=${GOFER_RAW_ALLOWED_GITHUB_LOGINS:-}
base_url=${GOFER_RAW_BASE_URL:-}
tls_host=${GOFER_RAW_TLS_HOST:-}
ns=${KUBE_NS:-}

need_kubectl() {
    [[ $# -gt 0 ]] || { echo "ERROR: pass kubectl and its cluster-selection flags." >&2; exit 1; }
    [[ -n $ns ]] || { echo "ERROR: KUBE_NS is not set." >&2; exit 1; }
    kubectl=("$@")
}

# The base manifest's BASE_URL, which a deploy giving neither BASE_URL nor TLS_HOST
# leaves in place.
base_default_url() {
    sed -n 's|^ *BASE_URL: *"\([^"]*\)".*|\1|p' "$here/../../deploy/k8s/base/configmap.yaml" | head -1
}

# effective_url prints the BASE_URL the pod will run with.
effective_url() {
    if [[ -n $base_url ]]; then
        printf '%s' "$base_url"
    elif [[ -n $tls_host ]]; then
        printf 'https://%s' "$tls_host"
    else
        base_default_url
    fi
}

# secret KEY prints gofer-secrets' KEY decoded (never shown), or nothing.
secret() {
    local v
    v=$("${kubectl[@]}" -n "$ns" get secret gofer-secrets -o "jsonpath={.data.$1}" 2>/dev/null || true)
    [[ -z $v ]] || printf '%s' "$v" | base64 --decode 2>/dev/null || true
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
    case $logins in *'$('* | *'${'*) # an unexpanded make reference: never a login list
        echo "ERROR: ALLOWED_GITHUB_LOGINS holds a make variable reference, not a login list. Nothing was applied." >&2
        exit 1 ;;
    esac
    ;;

prereqs)
    need_kubectl "$@"
    # Kept values gofer will read on its next start: refuse one it cannot parse, with
    # the way out (give the setting, which replaces it). A failed read stops here (live_config
    # runs in a subshell, so its exit status is checked).
    stored_kind=$(live_config GITHUB_CLIENT_KIND) || exit 1
    stored_origin=$(live_config AGENT_REQUIRE_ORIGIN) || exit 1
    stored_tokens=$(live_config GITHUB_WRITE_TOKENS) || exit 1
    if [[ -z $kind ]] && ! parse_client_kind "$stored_kind"; then
        echo "ERROR: gofer-config holds a GITHUB_CLIENT_KIND gofer refuses to start with. Deploy with" >&2
        echo "       GITHUB_CLIENT_KIND=oauth-app or github-app to replace it. Nothing was applied." >&2
        exit 1
    fi
    if [[ -z $origin ]] && ! parse_bool "$stored_origin" >/dev/null; then
        echo "ERROR: gofer-config holds an AGENT_REQUIRE_ORIGIN gofer cannot read as true or false, so it" >&2
        echo "       would not start. Deploy with AGENT_REQUIRE_ORIGIN=true or false to replace it." >&2
        echo "       Nothing was applied." >&2
        exit 1
    fi
    effective=$tokens
    if [[ -z $effective ]]; then
        if ! effective=$(parse_bool "$stored_tokens"); then
            echo "ERROR: gofer-config holds a GITHUB_WRITE_TOKENS gofer cannot read as true or false, so it" >&2
            echo "       would not start. Deploy with GITHUB_WRITE_TOKENS=true or false to replace it." >&2
            echo "       Nothing was applied." >&2
            exit 1
        fi
    fi
    # The write client, as validateGitHubWrite judges it (the write pair trimmed).
    wid=$(trim "$(secret GITHUB_WRITE_CLIENT_ID)")
    wsecret=$(trim "$(secret GITHUB_WRITE_CLIENT_SECRET)")
    if [[ -z $wid && -z $wsecret ]]; then
        if [[ $effective == true ]]; then
            echo "ERROR: GITHUB_WRITE_TOKENS is on, but gofer-secrets has no GITHUB_WRITE_CLIENT_ID and" >&2
            echo "       GITHUB_WRITE_CLIENT_SECRET: gofer refuses to start with tokens allowed and no" >&2
            echo "       commenting app (ADR 0011). Add the write client to gofer-secrets, or deploy with" >&2
            echo "       GITHUB_WRITE_TOKENS=false. Nothing was applied." >&2
            exit 1
        fi
    else
        if [[ -z $wid || -z $wsecret ]]; then
            echo "ERROR: gofer-secrets has only one of GITHUB_WRITE_CLIENT_ID and GITHUB_WRITE_CLIENT_SECRET;" >&2
            echo "       gofer needs both or neither. Nothing was applied." >&2
            exit 1
        fi
        sid=$(secret GITHUB_CLIENT_ID)
        ssecret=$(secret GITHUB_CLIENT_SECRET)
        if [[ -z $sid || -z $ssecret ]]; then
            echo "ERROR: gofer-secrets has the write client but not GitHub sign-in (GITHUB_CLIENT_ID and" >&2
            echo "       GITHUB_CLIENT_SECRET): the write grant is connected by a signed-in GitHub user, so" >&2
            echo "       gofer refuses to start (ADR 0009). Nothing was applied." >&2
            exit 1
        fi
        if [[ $wid == "$sid" ]]; then
            echo "ERROR: gofer-secrets' GITHUB_WRITE_CLIENT_ID names the same app as GITHUB_CLIENT_ID: the" >&2
            echo "       write grant must come from a different OAuth app, or the read-only sign-in token" >&2
            echo "       vended to runs would carry write scope, so gofer refuses to start (ADR 0009)." >&2
            echo "       Nothing was applied." >&2
            exit 1
        fi
    fi
    if [[ $effective == true ]] && ! secure_or_loopback "$(effective_url)"; then
        echo "ERROR: GITHUB_WRITE_TOKENS is on, but the base URL gofer will run with is neither https nor" >&2
        echo "       loopback (it is BASE_URL if given, else https://TLS_HOST, else the base manifest's)," >&2
        echo "       so gofer refuses to start: a pasted token would cross the network in cleartext" >&2
        echo "       (ADR 0011). Deploy with TLS_HOST (or an https BASE_URL), or with" >&2
        echo "       GITHUB_WRITE_TOKENS=false. Nothing was applied." >&2
        exit 1
    fi
    ;;

render)
    need_kubectl "$@"
    command -v jq >/dev/null 2>&1 || { echo "ERROR: deploying gofer needs jq." >&2; exit 1; }
    # KEY<TAB>JSON-string, one per setting to write.
    pairs=
    add() {
        local q
        q=$(printf '%s' "$2" | jq -Rs .) || { echo "ERROR: could not render gofer-config's settings (jq failed). Nothing was applied." >&2; exit 1; }
        pairs+="$1"$'\t'"$q"$'\n'
    }
    for key in ALLOWED_GITHUB_LOGINS GITHUB_CLIENT_KIND GITHUB_WRITE_TOKENS AGENT_REQUIRE_ORIGIN; do
        case $key in
        ALLOWED_GITHUB_LOGINS) v=$logins ;;
        GITHUB_CLIENT_KIND) v=$kind ;;
        GITHUB_WRITE_TOKENS) v=$tokens ;;
        AGENT_REQUIRE_ORIGIN) v=$origin ;;
        esac
        [[ -n $v ]] || v=$(live_config "$key") || exit 1 # kept from an earlier deploy
        [[ -z $v ]] || add "$key" "$v"
    done
    [[ -z $base_url && -z $tls_host ]] || add BASE_URL "$(effective_url)"
    [[ -z $tls_host ]] || add COOKIE_SECURE true
    PAIRS=$pairs awk '
        BEGIN {
            n = split(ENVIRON["PAIRS"], rows, "\n")
            for (i = 1; i <= n; i++) {
                if (rows[i] == "") continue
                t = index(rows[i], "\t")
                k = substr(rows[i], 1, t - 1); keys[++nk] = k; val[k] = substr(rows[i], t + 1)
            }
        }
        function flush(   m, l, i, out, k, inserted) {
            if (doc != "") {
                if (has_cm && has_name) {
                    found++
                    if (!data) bad = "no data"
                    m = split(doc, l, "\n"); out = ""
                    for (i = 1; i < m; i++) {
                        if (l[i] ~ /^  [A-Z_][A-Z0-9_]*: /) {
                            k = substr(l[i], 3, index(l[i], ":") - 3)
                            if (k in val) {
                                if (l[i] ~ /^  [A-Z_][A-Z0-9_]*: *[|>]/) bad = "block scalar"
                                done[k] = 1
                                out = out "  " k ": " val[k] "\n"
                                continue
                            }
                        }
                        out = out l[i] "\n"
                        if (l[i] == "data:") {
                            # Keys the base does not carry go right after data:.
                            for (j = 1; j <= nk; j++) if (!(keys[j] in present)) out = out "  " keys[j] ": " val[keys[j]] "\n"
                        }
                    }
                    doc = out
                }
                printf "%s", doc
            }
            doc = ""; has_cm = has_name = data = 0; delete present
        }
        /^---$/ { flush(); print; next }
        {
            doc = doc $0 "\n"
            if ($0 == "kind: ConfigMap") has_cm = 1
            if ($0 == "  name: gofer-config") has_name = 1
            if ($0 == "data:") data = 1
            if ($0 ~ /^  [A-Z_][A-Z0-9_]*: /) present[substr($0, 3, index($0, ":") - 3)] = 1
        }
        END { flush(); if (found != 1 || bad != "") exit 3 }
    ' || {
        echo "ERROR: the rendered base has no single gofer-config ConfigMap with a data section to write" >&2
        echo "       the deploy settings into (or a setting is a block scalar). Nothing was applied." >&2
        exit 1
    }
    ;;

url)
    secure_or_loopback "${1-}"
    ;;

*)
    echo "usage: config.sh values | prereqs <kubectl...> | render <kubectl...> | url URL" >&2
    exit 2
    ;;
esac
