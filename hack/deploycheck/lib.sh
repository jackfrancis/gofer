# Shared by hack/deploycheck/config.sh and hack/aeicheck/grant.sh (sourced, not run):
# reading values the way gofer itself reads them, so a deploy's checks and the pod
# that starts after it never disagree. macOS ships bash 3.2: no case-changing
# expansions, no associative arrays.

# trim VALUE prints VALUE without leading or trailing whitespace (strings.TrimSpace,
# for ASCII whitespace).
trim() {
    local v=$1
    v="${v#"${v%%[![:space:]]*}"}"
    v="${v%"${v##*[![:space:]]}"}"
    printf '%s' "$v"
}

lower() { printf '%s' "$1" | tr '[:upper:]' '[:lower:]'; }

# parse_bool VALUE reads VALUE as gofer reads its boolean settings
# (strconv.ParseBool after strings.TrimSpace): it prints "true" or "false", prints
# nothing for a value gofer treats as unset (empty after trimming), and returns 1 for
# a value gofer refuses to start with.
parse_bool() {
    local v
    v=$(trim "$1")
    case $v in
    "") ;;
    1 | t | T | TRUE | true | True) echo true ;;
    0 | f | F | FALSE | false | False) echo false ;;
    *) return 1 ;;
    esac
}

# parse_client_kind VALUE reads GITHUB_CLIENT_KIND as gofer does (parseGitHubKind),
# returning 1 for a value gofer refuses.
parse_client_kind() {
    case $(trim "$1") in
    "" | oauth-app | github-app) return 0 ;;
    *) return 1 ;;
    esac
}

# valid_escapes S: every '%' in S starts a two-digit hex escape (url.unescape).
valid_escapes() {
    [[ $1 =~ ^([^%]|%[0-9A-Fa-f][0-9A-Fa-f])*$ ]]
}

# valid_port P: empty, or ':' followed by digits only (url.validOptionalPort).
valid_port() {
    [[ -z $1 || $1 =~ ^:[0-9]*$ ]]
}

# ipv4_octets ADDR prints the four octets of a dotted IPv4 address net.ParseIP
# accepts (decimal, at most 255, no leading zeros), or returns 1.
ipv4_octets() {
    local a=$1 o
    [[ $a =~ ^(0|[1-9][0-9]{0,2})\.(0|[1-9][0-9]{0,2})\.(0|[1-9][0-9]{0,2})\.(0|[1-9][0-9]{0,2})$ ]] || return 1
    for o in "${BASH_REMATCH[1]}" "${BASH_REMATCH[2]}" "${BASH_REMATCH[3]}" "${BASH_REMATCH[4]}"; do
        ((o <= 255)) || return 1
    done
    echo "${BASH_REMATCH[1]} ${BASH_REMATCH[2]} ${BASH_REMATCH[3]} ${BASH_REMATCH[4]}"
}

# ipv6_groups ADDR prints the eight 16-bit groups (decimal) of an IPv6 address
# net.ParseIP accepts: hex groups of one to four digits, at most one "::" standing for
# at least one zero group, an optional dotted IPv4 tail; no zone. Returns 1 otherwise.
ipv6_groups() {
    local a=$1 v4 o left right g n i out=() groups=()
    [[ $a == *:* && $a != *%* ]] || return 1
    if [[ $a == *.* ]]; then
        v4=${a##*:}
        o=$(ipv4_octets "$v4") || return 1
        set -- $o
        a="${a%"$v4"}$(printf '%x:%x' $(($1 * 256 + $2)) $(($3 * 256 + $4)))"
    fi
    [[ $a != *:::* ]] || return 1
    case $a in
    *::*::*) return 1 ;;
    *::*)
        left=${a%%::*}
        right=${a#*::}
        ;;
    *)
        left=$a
        right=
        ;;
    esac
    local IFS=:
    if [[ $a == *::* ]]; then
        local l=() r=()
        [[ -z $left ]] || read -r -a l <<<"$left"
        [[ -z $right ]] || read -r -a r <<<"$right"
        [[ $left != *: && $right != :* ]] || return 1
        n=$((${#l[@]} + ${#r[@]}))
        ((n <= 7)) || return 1
        for g in ${l[@]+"${l[@]}"}; do groups+=("$g"); done
        for ((i = n; i < 8; i++)); do groups+=(0); done
        for g in ${r[@]+"${r[@]}"}; do groups+=("$g"); done
    else
        [[ $a != :* && $a != *: ]] || return 1
        read -r -a groups <<<"$a"
        ((${#groups[@]} == 8)) || return 1
    fi
    unset IFS
    for g in "${groups[@]}"; do
        [[ $g =~ ^[0-9A-Fa-f]{1,4}$ ]] || return 1
        out+=($((16#$g)))
    done
    echo "${out[*]}"
}

# ip_loopback HOST: HOST is an IP address net.ParseIP accepts and IP.IsLoopback
# reports: 127.0.0.0/8, ::1, or an IPv4-mapped 127.0.0.0/8 address.
ip_loopback() {
    local o g
    if o=$(ipv4_octets "$1"); then
        set -- $o
        [[ $1 == 127 ]]
        return
    fi
    g=$(ipv6_groups "$1") || return 1
    set -- $g
    [[ $1$2$3$4$5$6$7 == 0000000 && $8 == 1 ]] && return 0
    [[ $1$2$3$4$5 == 00000 && $6 == 65535 && $(($7 >> 8)) == 127 ]]
}

# valid_host_chars HOST: url.Parse accepts HOST (a non-bracketed host, port included):
# only the characters it allows in a host name, and percent-escapes only of non-ASCII
# bytes or of '%' itself (url.unescape in encodeHost mode).
valid_host_chars() {
    local h=$1 hex
    valid_escapes "$h" || return 1
    while [[ $h =~ %([0-9A-Fa-f][0-9A-Fa-f]) ]]; do
        hex=${BASH_REMATCH[1]}
        [[ $hex == 25 || ${hex:0:1} == [89A-Fa-f] ]] || return 1
        h=${h/"%$hex"/}
    done
    # Bytes at or above 0x80 (an internationalized name) pass, as url.Parse lets them.
    h=$(printf '%s' "$h" | LC_ALL=C tr -d '\200-\377')
    [[ ! $h =~ [^A-Za-z0-9._~!\$\&\'\(\)*+,\;=:\<\>\"-] ]]
}

# secure_or_loopback URL mirrors config.SecureOrLoopback over url.Parse: URL parses,
# names a host, and is https, or http to localhost, a *.localhost name or a loopback
# IP. internal/config's TestDeployCheckMatchesSecureOrLoopback holds the two
# together over a shared list of URLs: extend it when either changes.
secure_or_loopback() {
    local u=$1 frag= rest scheme path= auth userinfo hostpart inside after zone= hostname
    local LC_ALL=C
    # url.Parse refuses ASCII control characters anywhere.
    [[ $u != *[[:cntrl:]]* ]] || return 1
    if [[ $u == *#* ]]; then
        frag=${u#*#}
        rest=${u%%#*}
    else
        rest=$u
    fi
    valid_escapes "$frag" || return 1
    [[ $rest =~ ^([A-Za-z][A-Za-z0-9+.-]*):(.*)$ ]] || return 1
    scheme=$(lower "${BASH_REMATCH[1]}")
    rest=${BASH_REMATCH[2]}
    [[ $scheme == http || $scheme == https ]] || return 1
    rest=${rest%%\?*}
    [[ $rest == //* ]] || return 1 # opaque or path-only: no host
    rest=${rest#//}
    auth=${rest%%/*}
    [[ $rest != */* ]] || path="/${rest#*/}"
    valid_escapes "$path" || return 1
    if [[ $auth == *@* ]]; then
        userinfo=${auth%@*}
        hostpart=${auth##*@}
        [[ $userinfo =~ ^[A-Za-z0-9._:~!\$\&\'\(\)*+,\;=%@-]*$ ]] || return 1
        valid_escapes "$userinfo" || return 1
    else
        hostpart=$auth
    fi
    if [[ $hostpart == \[* ]]; then
        [[ $hostpart == *]* ]] || return 1
        inside=${hostpart%]*}
        inside=${inside#[}
        after=${hostpart##*]}
        valid_port "$after" || return 1
        if [[ $inside == *%25* ]]; then
            zone=${inside#*%25}
            inside=${inside%%%25*}
            valid_escapes "$zone" || return 1
        fi
        # A bracketed host must be an IPv6 address.
        ipv6_groups "$inside" >/dev/null || return 1
        [[ $scheme == https ]] && return 0
        [[ -z $zone ]] || return 1 # a zone is never a loopback IP to net.ParseIP
        ip_loopback "$inside"
        return
    fi
    if [[ $hostpart == *:* ]]; then
        [[ $hostpart != *:*:* ]] || return 1 # more than one colon outside brackets
        valid_port ":${hostpart##*:}" || return 1
        hostname=${hostpart%:*}
    else
        hostname=$hostpart
    fi
    valid_host_chars "$hostpart" || return 1
    [[ -n $hostpart ]] || return 1 # no host
    [[ $scheme == https ]] && return 0
    [[ $hostname != *%* ]] || return 1
    hostname=$(lower "$hostname")
    case $hostname in
    localhost | *.localhost) return 0 ;;
    esac
    ip_loopback "$hostname"
}

# live_config KEY prints the value gofer-config holds for KEY in namespace $ns via
# kubectl ($kubectl array), or nothing when the ConfigMap or the key is absent. Any
# other failure stops the script: an unreadable value is not an absent one.
live_config() {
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
