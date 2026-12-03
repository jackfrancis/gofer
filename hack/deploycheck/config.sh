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
#                                    client gofer refuses (validateGitHubWrite); or
#                                    GITHUB_WRITE_TOKENS on while gofer is reachable
#                                    over plain HTTP (PUBLIC_SERVICE, or a gofer-public
#                                    Service left from an earlier deploy, without
#                                    TLS_HOST), since the token form posts to whatever
#                                    address the browser used
#   config.sh render <kubectl>       read the rendered base on stdin and write it to
#                                    stdout with every setting above written into the
#                                    gofer-config ConfigMap the base apply sends: a key
#                                    the apply sends is one it can never delete, and
#                                    the first pod starts with the final values. It
#                                    reads gofer-config once and sends that revision's
#                                    resourceVersion, so a change made meanwhile makes
#                                    the apply fail rather than be overwritten
#   config.sh unpublish <kubectl>    with TLS_HOST, remove the plain-HTTP gofer-public
#                                    Service and confirm it is gone, before the base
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
public=${GOFER_RAW_PUBLIC_SERVICE:-}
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

# read_config sets config_json to gofer-config, one revision of it (empty when there is
# none yet). A read that fails for any other reason stops the script: an unreadable
# ConfigMap is not an absent one.
read_config() {
    local err
    err=$(mktemp)
    if config_json=$("${kubectl[@]}" -n "$ns" get configmap gofer-config -o json 2>"$err"); then
        rm -f "$err"
        return 0
    fi
    config_json=
    if grep -q NotFound "$err"; then
        rm -f "$err"
        return 0
    fi
    echo "ERROR: could not read gofer-config in namespace $ns:" >&2
    sed 's/^/         /' "$err" >&2
    rm -f "$err"
    exit 1
}

# stored KEY prints the value of KEY in the revision read_config read, or nothing.
stored() {
    [[ -n $config_json ]] || return 0
    jq -r --arg k "$1" '.data[$k] // empty' <<<"$config_json" ||
        { echo "ERROR: could not read gofer-config's $1 (jq failed). Nothing was applied." >&2; return 1; }
}

# read_secrets sets secrets_json to gofer-secrets, read once. Any failure stops the
# script, NotFound included (gofer does not start without it); the Secret is never
# printed.
read_secrets() {
    local err
    err=$(mktemp)
    if ! secrets_json=$("${kubectl[@]}" -n "$ns" get secret gofer-secrets -o json 2>"$err"); then
        echo "ERROR: could not read gofer-secrets in namespace $ns:" >&2
        sed 's/^/         /' "$err" >&2
        rm -f "$err"
        exit 1
    fi
    rm -f "$err"
}

# secret KEY prints gofer-secrets' KEY decoded, or nothing when the Secret has no KEY;
# a value that is not base64 stops the script (jq's own error, which would quote the
# value, is discarded).
secret() {
    local v
    if ! v=$(jq -r --arg k "$1" '.data[$k] // empty | @base64d' <<<"$secrets_json" 2>/dev/null); then
        echo "ERROR: gofer-secrets' $1 is not valid base64; gofer could not read it. Nothing was applied." >&2
        exit 1
    fi
    printf '%s' "$v"
}

# check_settings refuses what gofer would not start with on the settings it will run
# with, given or kept: it reads gofer-config (one revision, kept in config_json, which
# render then writes and guards with that revision's resourceVersion, so the revision
# checked is the revision applied) and gofer-secrets.
check_settings() {
    command -v jq >/dev/null 2>&1 || { echo "ERROR: deploying gofer needs jq." >&2; exit 1; }
    # Kept values gofer will read on its next start, from one read of gofer-config:
    # refuse one it cannot parse, with the way out (give the setting, which replaces it).
    read_config
    stored_kind=$(stored GITHUB_CLIENT_KIND) || exit 1
    stored_origin=$(stored AGENT_REQUIRE_ORIGIN) || exit 1
    stored_tokens=$(stored GITHUB_WRITE_TOKENS) || exit 1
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
    # The write client, as validateGitHubWrite judges it (the write pair trimmed), from
    # one read of gofer-secrets.
    read_secrets
    wid=$(secret GITHUB_WRITE_CLIENT_ID) || exit 1
    wsecret=$(secret GITHUB_WRITE_CLIENT_SECRET) || exit 1
    wid=$(trim "$wid")
    wsecret=$(trim "$wsecret")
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
        sid=$(secret GITHUB_CLIENT_ID) || exit 1
        ssecret=$(secret GITHUB_CLIENT_SECRET) || exit 1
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
    # The token form posts to whatever address the browser used, not to BASE_URL, so the
    # loopback exception holds only while nothing serves gofer over plain HTTP: no
    # PUBLIC_SERVICE, and no gofer-public Service left from an earlier deploy (a deploy
    # with TLS_HOST removes it).
    if [[ $effective == true && -z $tls_host ]]; then
        exposed=
        if [[ $public == true ]]; then
            exposed="PUBLIC_SERVICE=true publishes it"
        else
            err=$(mktemp)
            if out=$("${kubectl[@]}" -n "$ns" get service gofer-public -o name 2>"$err"); then
                [[ -z $out ]] || exposed="the gofer-public Service publishes it"
            elif ! grep -q NotFound "$err"; then
                echo "ERROR: could not read Service gofer-public in namespace $ns:" >&2
                sed 's/^/         /' "$err" >&2
                rm -f "$err"
                exit 1
            fi
            rm -f "$err"
        fi
        if [[ -n $exposed ]]; then
            echo "ERROR: GITHUB_WRITE_TOKENS is on, but gofer is reachable over plain HTTP ($exposed):" >&2
            echo "       the token form posts to whatever address the browser used, so a pasted token" >&2
            echo "       would cross the network in cleartext (ADR 0011). Deploy with TLS_HOST (which" >&2
            echo "       replaces gofer-public), or with GITHUB_WRITE_TOKENS=false. Nothing was applied." >&2
            exit 1
        fi
    fi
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
    # TLS_HOST names the Ingress's host and the callback's: a host Kubernetes accepts for
    # an Ingress rule (a lowercase DNS-1123 subdomain, not an IP address), checked before
    # anything is written (make and the shell see it too, so it must read the same to both).
    if [[ -n $tls_host ]] && ! [[ ${#tls_host} -le 253 && $tls_host =~ ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$ && ! $tls_host =~ ^[0-9.]+$ ]]; then
        echo "ERROR: TLS_HOST must be a lowercase DNS name (letters, digits, hyphens and dots), not an IP" >&2
        echo "       address: Kubernetes accepts nothing else as an Ingress host. Nothing was applied." >&2
        exit 1
    fi
    case $public in "" | true | false) ;; *)
        echo "ERROR: PUBLIC_SERVICE must be true or false. Nothing was applied." >&2
        exit 1 ;;
    esac
    case $base_url in *'$('* | *'${'*)
        echo "ERROR: BASE_URL holds a make variable reference, not a URL. Nothing was applied." >&2
        exit 1 ;;
    esac
    case $logins in *'$('* | *'${'*) # an unexpanded make reference: never a login list
        echo "ERROR: ALLOWED_GITHUB_LOGINS holds a make variable reference, not a login list. Nothing was applied." >&2
        exit 1 ;;
    esac
    ;;

prereqs)
    need_kubectl "$@"
    check_settings
    ;;

render)
    need_kubectl "$@"
    # One revision of gofer-config, checked here just as prereqs checks it (a value
    # changed since prereqs ran is judged too), supplies the kept values, and its
    # resourceVersion goes into the ConfigMap applied, so the apply fails if anyone
    # changes it after this check.
    check_settings
    url=
    [[ -z $base_url && -z $tls_host ]] || url=$(effective_url)
    # KEY<TAB>JSON-string, one per setting to write, built in jq so a value is never
    # altered (a kept value keeps even a trailing newline).
    if ! pairs=$(jq -rn --argjson cm "${config_json:-null}" --arg logins "$logins" --arg kind "$kind" \
        --arg tokens "$tokens" --arg origin "$origin" --arg url "$url" --arg tls "$tls_host" '
        (($cm // {}).data // {}) as $d
        | ([["ALLOWED_GITHUB_LOGINS", $logins], ["GITHUB_CLIENT_KIND", $kind],
            ["GITHUB_WRITE_TOKENS", $tokens], ["AGENT_REQUIRE_ORIGIN", $origin]]
           | map(.[0] as $k | (if .[1] != "" then .[1] else ($d[$k] // "") end) as $v
                 | select($v != "") | [$k, $v]))
          + (if $url != "" then [["BASE_URL", $url]] else [] end)
          + (if $tls != "" then [["COOKIE_SECURE", "true"]] else [] end)
        | .[] | "\(.[0])\t\(.[1] | tojson)"'); then
        echo "ERROR: could not render gofer-config's settings (jq failed). Nothing was applied." >&2
        exit 1
    fi
    if ! rv=$(jq -rn --argjson cm "${config_json:-null}" '($cm // {}).metadata.resourceVersion // empty'); then
        echo "ERROR: could not read gofer-config's resourceVersion (jq failed). Nothing was applied." >&2
        exit 1
    fi
    RV=$rv PAIRS="$pairs"$'\n' awk '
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
                        if (l[i] == "metadata:" && ENVIRON["RV"] != "") out = out "  resourceVersion: \"" ENVIRON["RV"] "\"\n"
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

unpublish)
    # With TLS_HOST, gofer-public (plain HTTP) is removed, and confirmed gone, before a
    # pod configured for HTTPS (and perhaps token entry) can start; the HTTPS route
    # follows in deploy-tls. If it cannot be removed, nothing else is applied.
    need_kubectl "$@"
    [[ -n $tls_host ]] || exit 0
    if ! "${kubectl[@]}" -n "$ns" delete service gofer-public --ignore-not-found --wait=true >/dev/null; then
        echo "ERROR: could not remove the plain-HTTP gofer-public Service, which TLS_HOST replaces; nothing" >&2
        echo "       else was applied." >&2
        exit 1
    fi
    err=$(mktemp)
    if "${kubectl[@]}" -n "$ns" get service gofer-public -o name >/dev/null 2>"$err"; then
        rm -f "$err"
        echo "ERROR: the gofer-public Service is still there after deleting it; nothing else was applied." >&2
        exit 1
    fi
    if ! grep -q NotFound "$err"; then
        echo "ERROR: could not confirm the gofer-public Service is gone; nothing else was applied:" >&2
        sed 's/^/         /' "$err" >&2
        rm -f "$err"
        exit 1
    fi
    rm -f "$err"
    ;;

url)
    secure_or_loopback "${1-}"
    ;;

*)
    echo "usage: config.sh values | prereqs <kubectl...> | render <kubectl...> | unpublish <kubectl...> | url URL" >&2
    exit 2
    ;;
esac
