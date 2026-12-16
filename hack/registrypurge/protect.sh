#!/usr/bin/env bash
# Keeps the images gofer runs out of the registry purge (README, "Old images").
#
# The purge task deletes every tag of PURGE_REPOS that is not locked, so a lock is
# what keeps an image. This script sets those locks, and releases only the ones it
# set: it records each in the ConfigMap gofer-image-locks in KUBE_NS the moment it is
# set, so a lock someone else set (by hand, or another cluster's) is never released
# here.
#
#   protect.sh lock <kubectl...>  make deploy, before it applies anything: lock IMAGE
#                                 and RUNTIME_IMAGE and claim them for this deploy
#                                 (PROTECT_DEPLOY_ID) for PENDING_TTL seconds, so no
#                                 other run releases them meanwhile. Any failure
#                                 stops the deploy.
#   protect.sh sync <kubectl...>  lock every image the cluster runs (the StatefulSet,
#                                 the snapshot CronJob and the AgentApp) and release
#                                 every recorded lock on an image it no longer runs
#                                 and no deploy still claims. After make deploy
#                                 (PROTECT_DEPLOY_ID set) it first drops that
#                                 deploy's own claims; otherwise it drops none.
#
# Every run holds the record (its holder field) while it reads the cluster and acts,
# so two deploys, or a deploy and make registry-protect, never act on a stale view of
# each other: a run that cannot take it within PROTECT_WAIT seconds stops. Before each
# change to the registry, a run checks it still holds the record and extends its hold
# by HOLD_TTL; a holder that died is replaced once its hold has passed, and a run that
# finds itself replaced stops before changing anything more.
#
# Renewing cannot recall a registry call already sent, so a release is recorded as
# in flight before it is made, with an absolute deadline RELEASE_TIMEOUT +
# RELEASE_MARGIN seconds ahead. The call starts only if its share of that time
# (everything but the margin) is not used up by the time the record is confirmed,
# and is stopped when that share ends. No run takes the record over while a release's
# deadline is ahead, however its holder's hold stands, so a late release can never
# land after another run locked the image again; the margin is the time the registry
# is trusted to apply or drop a request after its client stopped waiting.
#
# Only a confirmed outcome settles a call: success, or the image confirmed gone (a
# tag or manifest the registry says does not exist, which completes a release). Any
# other failure, a lost reply included, may have been applied, so it fails closed: a
# release stays in flight until its deadline, and a lock stays recorded as this
# script's. A release left in flight is the script's lock again for the next run
# after its deadline: locked again (with a warning to check it) if the image runs or
# is claimed, released again otherwise.
#
# A lock is this script's only once a call that set it succeeded. Before the call the
# attempt is recorded as an acquisition (data.acquiring); a confirmed lock moves it
# to data.locks, and a definite refusal from the registry drops it (nothing was set).
# An acquisition that was never confirmed (its reply was lost) is never released by
# this script, since the lock found there later may be anyone's. While the image
# runs or is claimed, the next run locks it again, and that confirmed answer makes it
# this script's. Otherwise each run warns about it, and drops it once the image is
# confirmed unlocked (unlock it by hand if gofer set it) or gone.
#
# Only images on an Azure Container Registry are locked (<name>.azurecr.io, or its
# hashed form <name>-<hash>.azurecr.io, with :443 or no port); any other registry,
# kind's localhost included, is left alone, and an Azure address in another form
# stops the run rather than going unprotected. A tag reference locks the tag (an
# unlocked tag would be deleted, and its image with it); a digest reference locks the
# manifest.
#
# Environment: KUBE_NS; PURGE_REPOS; ACR_SUBSCRIPTION (optional); for make deploy,
# PROTECT_DEPLOY (set: with no Azure image to deploy, do nothing), PROTECT_DEPLOY_ID
# (one deploy's lock and sync), IMAGE and RUNTIME_IMAGE (read only then);
# PROTECT_WAIT, HOLD_TTL, PENDING_TTL, RELEASE_TIMEOUT, RELEASE_MARGIN (seconds).
set -euo pipefail

mode=${1:-}
shift || true

die() { echo "ERROR: $*" >&2; exit 1; }
note() { echo "$*" >&2; }

case "$mode" in lock|sync) ;; *) die "usage: protect.sh <lock|sync> <kubectl...>" ;; esac
[ $# -gt 0 ] || die "usage: protect.sh <lock|sync> <kubectl...>"
[[ ${KUBE_NS:-} =~ ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ ]] || die "KUBE_NS must be a namespace name."
[[ ${ACR_SUBSCRIPTION:-} =~ ^([0-9a-fA-F-]+)?$ ]] || die "ACR_SUBSCRIPTION must be a subscription ID."
for r in ${PURGE_REPOS:-}; do
	[[ $r =~ ^[a-z0-9_]+([-/][a-z0-9_]+)*$ ]] || die "PURGE_REPOS must be repository names."
done
wait_secs=${PROTECT_WAIT:-120} hold_ttl=${HOLD_TTL:-600} pending_ttl=${PENDING_TTL:-3600}
release_timeout=${RELEASE_TIMEOUT:-120} release_margin=${RELEASE_MARGIN:-60}
for n in "$wait_secs" "$hold_ttl" "$pending_ttl" "$release_timeout" "$release_margin"; do
	[[ $n =~ ^[0-9]+$ ]] || die "PROTECT_WAIT, HOLD_TTL, PENDING_TTL, RELEASE_TIMEOUT and RELEASE_MARGIN are seconds."
done

kubectl=("$@")
cm=gofer-image-locks
me="$(hostname 2>/dev/null | tr -cd 'a-zA-Z0-9.-')-$$-$RANDOM"
held=
errf=$(mktemp)

# parse <reference>: sets host (empty when not on an Azure registry), image
# (repo:tag) and manifest (repo@digest, when pinned); fails on an Azure address or
# reference it cannot read, so nothing on Azure goes unprotected.
parse() {
	local ref addr rest repo tag digest
	ref=$(printf '%s' "$1" | tr -d '[:space:]')
	host= image= manifest=
	addr=${ref%%/*}
	[ "$addr" != "$ref" ] || return 0 # no registry part: Docker Hub
	case "$(printf '%s' "$addr" | tr 'A-Z' 'a-z')" in *azurecr*) ;; *) return 0 ;; esac
	[[ $addr =~ ^([a-zA-Z0-9]{5,50})(-([a-zA-Z0-9]+))?\.[aA][zZ][uU][rR][eE][cC][rR]\.[iI][oO](:443)?$ ]] ||
		die "unsupported Azure registry address in '$ref' (expected <name>.azurecr.io or <name>-<hash>.azurecr.io)."
	host=$(printf '%s' "${BASH_REMATCH[1]}${BASH_REMATCH[2]}.azurecr.io" | tr 'A-Z' 'a-z')
	rest=${ref#*/}
	[[ $rest =~ ^([a-z0-9]+([._/-][a-z0-9]+)*)(:([A-Za-z0-9_][A-Za-z0-9_.-]{0,127}))?(@(sha256:[0-9a-f]{64}))?$ ]] ||
		die "cannot read the image reference '$ref'."
	repo=${BASH_REMATCH[1]} tag=${BASH_REMATCH[4]} digest=${BASH_REMATCH[6]}
	[ -n "$tag" ] || [ -n "$digest" ] || tag=latest
	image=${tag:+$repo:$tag}
	manifest=${digest:+$repo@$digest}
}

# images_of <reference...>: "<host> <image>" for each Azure one, tag and digest apart.
images_of() {
	local ref i
	for ref in "$@"; do
		[ -n "$ref" ] || continue
		parse "$ref"
		[ -n "$host" ] || continue
		for i in $image $manifest; do echo "$host $i"; done
	done
}

# az_target <host> <image>: the arguments that name one image to az. A hashed
# address is <name>-<hash>, which az takes as the name and its suffix. Every part
# was checked by parse, so the words split safely.
az_target() {
	local h=$1 i=$2 n s=
	n=${h%%.*}
	case "$n" in *-*) s=${n#*-} n=${n%%-*} ;; esac
	echo "--name $n${s:+ --suffix $s} --image $i${ACR_SUBSCRIPTION:+ --subscription $ACR_SUBSCRIPTION}"
}

# az_image <host> <image> <args...>: az acr repository <args> for one image; its
# errors are also kept in $errf.out, for gone().
az_image() {
	local h=$1 i=$2 rc=0
	shift 2
	# shellcheck disable=SC2046 # az_target's words
	az acr repository "$@" $(az_target "$h" "$i") 2>"$errf.out" || rc=$?
	cat "$errf.out" >&2
	return "$rc"
}

# with_timeout <seconds> <command...>: runs it, its errors also kept in
# $errf.out, stopping it after that long; 124 when stopped, else its own status.
with_timeout() {
	local secs=$1 pid watch rc=0
	shift
	"$@" 2>"$errf.out" &
	pid=$!
	# The watchdog holds no output open and takes its sleep with it when stopped, so
	# nothing outlives this call.
	(
		sleep "$secs" &
		nap=$!
		trap 'kill "$nap" 2>/dev/null; exit 0' TERM
		wait "$nap"
		kill -TERM "$pid" 2>/dev/null && echo stopped >"$errf.timeout"
	) </dev/null >/dev/null 2>&1 &
	watch=$!
	wait "$pid" || rc=$?
	kill -TERM "$watch" 2>/dev/null || true
	wait "$watch" 2>/dev/null || true
	cat "$errf.out" >&2
	if [ -f "$errf.timeout" ]; then rm -f "$errf.timeout"; return 124; fi
	return "$rc"
}

# gone: the last registry call's errors are the registry's own answer that the
# image does not exist: az's "Error: the specified tag does not exist." or "Error:
# manifest unknown." (it exits 3), or the registry's code in parentheses. Matched as
# whole answers, never a fragment: an image name holds no space or parenthesis, so a
# tag or path quoted in some other error cannot pass for one.
# refused: the last registry call's errors are a definite refusal (the registry's
# code in parentheses), so it set nothing. Anything else may have been applied.
refused() { grep -qE '\((DENIED|UNAUTHORIZED)\)' "$errf.out" 2>/dev/null; }

gone() {
	grep -qE 'Error: the specified tag does not exist\.|Error: manifest unknown\.|\((TAG_UNKNOWN|MANIFEST_UNKNOWN)\)' "$errf.out" 2>/dev/null
}

managed() {
	local r
	for r in ${PURGE_REPOS:-}; do
		case "$1" in "$r:"*|"$r@"*) return 0 ;; esac
	done
	return 1
}

# This deploy, when make deploy runs the script; nothing of a deploy otherwise.
own_images= deploy_id=
if [ -n "${PROTECT_DEPLOY:-}" ]; then
	own_images=$(images_of "${IMAGE:-}" "${RUNTIME_IMAGE:-}")
	# A deploy from another registry (kind's included) has nothing here to lock.
	[ -n "$own_images" ] || exit 0
	deploy_id=${PROTECT_DEPLOY_ID:-}
	[[ $deploy_id =~ ^[A-Za-z0-9][A-Za-z0-9.-]{0,62}$ ]] || die "PROTECT_DEPLOY_ID must name this deploy."
elif [ "$mode" = lock ]; then
	die "lock is make deploy's: set PROTECT_DEPLOY, PROTECT_DEPLOY_ID, IMAGE and RUNTIME_IMAGE."
fi

# ---- the record: ConfigMap gofer-image-locks ----
# data.holder: "<id> <until>" while a run works, else empty.
# data.locks:  "<host> <image>", one per lock this script set and has not released.
# data.acquiring: "<host> <image>", a lock this script tried to set without a
#              confirmed answer: possibly set, never released here (above).
# data.claims: "<host> <image> <deploy> <until>", a deploy's claim on an image it is
#              deploying, kept until that deploy's sync or the end of its grace.
# data.releasing: "<host> <image> <deadline>", a release in flight: its call may
#              still land until the deadline, so no run takes the record over first.

now() { date +%s; }
holder_of() { jq -r '.data.holder // ""' <<<"$1"; }

# Takes the record, creating it if it is missing; waits while another run holds it.
take() {
	local deadline json holder= until inflight
	deadline=$(( $(now) + wait_secs ))
	while :; do
		if json=$("${kubectl[@]}" -n "$KUBE_NS" get configmap "$cm" -o json 2>"$errf"); then
			holder=$(holder_of "$json")
			until=${holder##* }
			# The latest deadline of a release in flight: until then, its call may land.
			inflight=$(jq -r '.data.releasing // ""' <<<"$json" | awk 'NF == 3 && $3 > m {m = $3} END {print m + 0}')
			if [ "$inflight" -ge "$(now)" ]; then
				holder="${holder:-none}; a release in flight until $inflight"
			elif [ -z "$holder" ] || { [[ $until =~ ^[0-9]+$ ]] && [ "$until" -lt "$(now)" ]; }; then
				if jq --arg h "$me $(( $(now) + hold_ttl ))" '.data.holder = $h' <<<"$json" |
					"${kubectl[@]}" -n "$KUBE_NS" replace -f - -o name >/dev/null 2>"$errf"; then
					held=1
					return 0
				fi
				grep -qi conflict "$errf" || die "could not take $cm in $KUBE_NS: $(cat "$errf")"
			fi
		else
			grep -qiE 'notfound|not found' "$errf" || die "could not read $cm in $KUBE_NS: $(cat "$errf")"
			if jq -n --arg ns "$KUBE_NS" --arg h "$me $(( $(now) + hold_ttl ))" \
				'{apiVersion: "v1", kind: "ConfigMap",
				  metadata: {name: "gofer-image-locks", namespace: $ns, labels: {app: "gofer"}},
				  data: {holder: $h, locks: "", claims: "", releasing: "", acquiring: ""}}' |
				"${kubectl[@]}" -n "$KUBE_NS" create -f - -o name >/dev/null 2>"$errf"; then
				held=1
				return 0
			fi
			grep -qiE 'alreadyexists|already exists' "$errf" || die "could not create $cm in $KUBE_NS: $(cat "$errf")"
		fi
		[ "$(now)" -lt "$deadline" ] ||
			die "another deploy or make registry-protect holds $cm in $KUBE_NS (${holder:-just created}); nothing was changed. Retry once it is done."
		sleep 2
	done
}

# The record as stored; fails unless this run still holds it.
held_json() {
	local json
	json=$("${kubectl[@]}" -n "$KUBE_NS" get configmap "$cm" -o json) || die "could not read $cm in $KUBE_NS; nothing more was changed."
	[ "$(holder_of "$json" | cut -d' ' -f1)" = "$me" ] ||
		die "another run took over $cm in $KUBE_NS; this one changed nothing more."
	printf '%s\n' "$json"
}

load() {
	local json left
	json=$(held_json)
	locks=$(jq -r '.data.locks // ""' <<<"$json" | awk 'NF == 2')
	claims=$(jq -r '.data.claims // ""' <<<"$json" | awk 'NF == 4')
	acquiring=$(jq -r '.data.acquiring // ""' <<<"$json" | awk 'NF == 2')
	releasing= unconfirmed=
	# Taken only once every release in flight passed its deadline: what is left was
	# never confirmed, so it is this script's lock again, decided afresh below.
	left=$(jq -r '.data.releasing // ""' <<<"$json" | awk 'NF == 3 {print $1, $2}')
	if [ -n "$left" ]; then
		note "WARNING: a release was never confirmed, so it is decided again: $(printf '%s ' $left)"
		locks=$(printf '%s\n%s\n' "$locks" "$left" | awk 'NF == 2 && !seen[$0]++')
		unconfirmed=$left
		store
	fi
}

# store: writes locks and claims and extends the hold, in one resourceVersion-checked
# replace; fails, changing nothing, unless this run still holds the record. Called
# before every change to the registry, so a run that was replaced never makes one,
# and right after each, so the record never misses a lock that was set.
store() {
	held_json | jq --arg l "$locks" --arg c "$claims" --arg r "$releasing" --arg a "$acquiring" \
		--arg h "$me $(( $(now) + hold_ttl ))" \
		'.data.locks = $l | .data.claims = $c | .data.releasing = $r | .data.acquiring = $a | .data.holder = $h' |
		"${kubectl[@]}" -n "$KUBE_NS" replace -f - -o name >/dev/null ||
		die "could not update $cm in $KUBE_NS (another run may have taken over); this one changed nothing more."
}

release_hold() {
	rm -f "$errf" "$errf.out"
	[ -n "$held" ] || return 0
	local json
	json=$("${kubectl[@]}" -n "$KUBE_NS" get configmap "$cm" -o json 2>/dev/null) || return 0
	[ "$(holder_of "$json" | cut -d' ' -f1)" = "$me" ] || return 0
	jq '.data.holder = ""' <<<"$json" | "${kubectl[@]}" -n "$KUBE_NS" replace -f - -o name >/dev/null 2>&1 || true
}
trap release_hold EXIT

owned() { printf '%s\n' "$locks" | grep -qxF "$1 $2"; }
acquired() { printf '%s\n' "$acquiring" | grep -qxF "$1 $2"; }
claimed() { # claimed <host> <image> <time>: a claim on it that has not ended
	printf '%s\n' "$claims" | awk -v h="$1" -v i="$2" -v t="$3" '$1 == h && $2 == i && $4 >= t {f = 1} END {exit !f}'
}

# protect <host> <image>: locks the image and records the lock as this script's,
# unless someone else had locked it: then it stays theirs, and is never released
# here. Returns 1 for theirs.
protect() {
	local h=$1 i=$2 state
	if ! owned "$h" "$i"; then
		store
		state=$(az_image "$h" "$i" show --query changeableAttributes.deleteEnabled -o tsv) ||
			die "could not read $h/$i; it is not protected."
		state=$(printf '%s' "$state" | tr -d '[:space:]' | tr 'A-Z' 'a-z')
		if [ "$state" = false ]; then
			if ! acquired "$h" "$i"; then
				note "kept $h/$i (locked by someone else; left as theirs)"
				return 1
			fi
			# An earlier attempt of gofer's was never confirmed. The image runs (or is
			# claimed) now, so lock it again: a confirmed answer makes it this script's.
			note "confirming the earlier, unconfirmed lock on $h/$i by locking it again"
		fi
	fi
	# Recorded as an acquisition first: a call that fails may still have set it (a
	# lost reply), so the attempt is never missing from the record, but only a
	# confirmed lock is this script's to release.
	local fresh=
	if ! owned "$h" "$i" && ! acquired "$h" "$i"; then
		fresh=1
		acquiring=$(printf '%s\n%s\n' "$acquiring" "$h $i" | awk 'NF == 2')
		store
	fi
	if ! az_image "$h" "$i" update --delete-enabled false -o none; then
		if [ -n "$fresh" ] && refused; then
			# The registry refused this attempt, so it set nothing: forget it.
			acquiring=$(printf '%s\n' "$acquiring" | awk -v h="$h" -v i="$i" 'NF == 2 && !($1 == h && $2 == i)')
			store
			die "the registry refused to lock $h/$i; the registry purge could delete it."
		fi
		die "could not confirm the lock on $h/$i; the registry purge could delete it. The attempt stays recorded, never released by gofer; rerun once the registry answers."
	fi
	if ! owned "$h" "$i"; then
		locks=$(printf '%s\n%s\n' "$locks" "$h $i" | awk 'NF == 2')
	fi
	acquiring=$(printf '%s\n' "$acquiring" | awk -v h="$h" -v i="$i" 'NF == 2 && !($1 == h && $2 == i)')
	store
	note "locked $h/$i"
	if printf '%s\n' "$unconfirmed" | grep -qxF "$h $i"; then
		note "WARNING: $h/$i had a release that was never confirmed. It is locked again now; check it stays so (az acr repository show --image $i ... --query changeableAttributes.deleteEnabled says false)."
	fi
}

take
load

if [ "$mode" = lock ]; then
	until=$(( $(now) + pending_ttl ))
	while read -r h i; do
		# Claim first: a claim alone never keeps a lock that is not this script's.
		claims=$(printf '%s\n%s\n' "$(printf '%s\n' "$claims" | awk -v h="$h" -v i="$i" -v d="$deploy_id" 'NF == 4 && !($1 == h && $2 == i && $3 == d)')" \
			"$h $i $deploy_id $until" | awk 'NF == 4')
		protect "$h" "$i" || true
	done <<<"$own_images"
	store
	exit 0
fi

# sync. The record is held, so the view of the cluster read now is never older than
# another run's. A failed read is never "nothing": releasing everything would let the
# purge delete the running images.
web=$("${kubectl[@]}" -n "$KUBE_NS" get statefulset gofer \
	-o jsonpath='{range .spec.template.spec.containers[*]}{.image}{"\n"}{end}{range .spec.template.spec.initContainers[*]}{.image}{"\n"}{end}') ||
	die "could not read the gofer StatefulSet in $KUBE_NS; nothing was released."
snapshot=$("${kubectl[@]}" -n "$KUBE_NS" get cronjob gofer-snapshot --ignore-not-found \
	-o jsonpath='{range .spec.jobTemplate.spec.template.spec.containers[*]}{.image}{"\n"}{end}') ||
	die "could not read the gofer-snapshot CronJob in $KUBE_NS; nothing was released."
runtime=$("${kubectl[@]}" -n "$KUBE_NS" get agentapp gofer -o jsonpath='{.spec.image}') ||
	die "could not read the gofer AgentApp in $KUBE_NS; nothing was released."
[ -n "$(printf '%s' "$web" | tr -d '[:space:]')" ] || die "the gofer StatefulSet in $KUBE_NS names no image; nothing was released."
[ -n "$(printf '%s' "$runtime" | tr -d '[:space:]')" ] || die "the gofer AgentApp in $KUBE_NS names no image; nothing was released."
# shellcheck disable=SC2086 # one reference per word
running=$(images_of $web $snapshot $runtime | sort -u)

# Lock what runs first, each recorded as it is set, before anything is released.
if [ -n "$running" ]; then
	while read -r h i; do
		managed "$i" || note "WARNING: the cluster runs $h/$i, outside PURGE_REPOS ($PURGE_REPOS): the purge does not manage it."
		protect "$h" "$i" || true
	done <<<"$running"
else
	note "no image the cluster runs is on an Azure registry; nothing to lock."
fi

# This deploy is done: its claims go. Every other deploy's stay until they end.
t=$(now)
claims=$(printf '%s\n' "$claims" | awk -v d="$deploy_id" -v t="$t" 'NF == 4 && $3 != d && $4 >= t')
store

# Release each lock this script set on an image nothing runs or claims.
for h_i in $(printf '%s\n' "$locks" | tr ' ' '|'); do
	h=${h_i%%|*} i=${h_i#*|}
	if printf '%s\n' "$running" | grep -qxF "$h $i"; then continue; fi
	if claimed "$h" "$i" "$t"; then
		note "kept $h/$i (claimed by a deploy in progress)"
		continue
	fi
	# Recorded in flight first, with an absolute deadline no run takes the record over
	# before.
	locks=$(printf '%s\n' "$locks" | awk -v h="$h" -v i="$i" 'NF == 2 && !($1 == h && $2 == i)')
	release_by=$(( $(now) + release_timeout + release_margin ))
	releasing="$h $i $release_by"
	store
	# The call gets only what is left of its share: a record write answered late may
	# have used it up, and then another run may already hold the record.
	left=$(( release_by - release_margin - $(now) ))
	[ "$left" -ge 1 ] ||
		die "recording the release of $h/$i used up its time; nothing was released. It is left in flight, and the next run after $release_by decides it again."
	rc=0
	# az itself runs in the background, so stopping it stops the call.
	# shellcheck disable=SC2046 # az_target's words
	with_timeout "$left" az acr repository update --delete-enabled true -o none $(az_target "$h" "$i") || rc=$?
	if [ "$rc" != 0 ] && ! { [ "$rc" != 124 ] && gone; }; then
		# Stopped, or failed in a way that does not prove it was not applied: the call
		# may still land, so it stays in flight until its deadline.
		die "the release of $h/$i was not confirmed (exit $rc); it is left in flight, and the next run after $release_by decides it again (locking it if it runs)."
	fi
	releasing=
	store
	if [ "$rc" = 0 ]; then note "released $h/$i"; else note "released $h/$i (it no longer exists)"; fi
done

# Acquisitions never confirmed: never released here, since the lock there may be
# anyone's. Each is dropped once the image is confirmed unlocked (nothing of gofer's
# is set) or gone; otherwise it is named, with what to do.
for h_i in $(printf '%s\n' "$acquiring" | tr ' ' '|'); do
	h=${h_i%%|*} i=${h_i#*|}
	store
	rc=0
	state=$(az_image "$h" "$i" show --query changeableAttributes.deleteEnabled -o tsv) || rc=$?
	state=$(printf '%s' "$state" | tr -d '[:space:]' | tr 'A-Z' 'a-z')
	if { [ "$rc" != 0 ] && gone; } || { [ "$rc" = 0 ] && [ "$state" = true ]; }; then
		acquiring=$(printf '%s\n' "$acquiring" | awk -v h="$h" -v i="$i" 'NF == 2 && !($1 == h && $2 == i)')
		store
		note "dropped the unconfirmed lock attempt on $h/$i (the image is $([ "$rc" = 0 ] && echo unlocked || echo gone))"
		continue
	fi
	note "WARNING: $h/$i is locked (or could not be read), and gofer's attempt to lock it was never confirmed, so gofer will never release it. If gofer set it and nothing needs the image, unlock it by hand (az acr repository update --image $i --delete-enabled true, with the registry); the next run then forgets the attempt."
done
