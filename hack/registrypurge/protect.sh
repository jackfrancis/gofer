#!/usr/bin/env bash
# Keeps the images gofer runs out of the registry purge (README, "Old images").
#
# The purge task deletes every tag of PURGE_REPOS that is not locked, so a lock is
# what keeps an image: in those repositories it means "a cluster runs this", and
# this script is what sets and clears it.
#
#   protect.sh lock <kubectl...>  lock IMAGE and RUNTIME_IMAGE before a deploy applies
#                                 anything; any failure stops the deploy
#   protect.sh sync <kubectl...>  lock every image the cluster runs (the StatefulSet,
#                                 the snapshot CronJob and the AgentApp, in KUBE_NS),
#                                 then unlock every other locked tag and manifest of
#                                 PURGE_REPOS on that registry
#
# Only images on an Azure Container Registry (<name>.azurecr.io) are locked; any
# other reference is left alone, so a kind deploy (localhost/...) calls no az at all.
# A tag reference locks the tag (an unlocked tag would be deleted, and the image
# with it); a digest reference locks the manifest.
#
# Environment: KUBE_NS; PURGE_REPOS; ACR_NAME (sync: the registry to act on; empty
# means each registry the cluster's images are on); ACR_SUBSCRIPTION (optional);
# IMAGE and RUNTIME_IMAGE (lock).
set -euo pipefail

mode=${1:-}
shift || true

die() { echo "ERROR: $*" >&2; exit 1; }

[[ ${ACR_NAME:-} =~ ^([a-z0-9]{5,50})?$ ]] || die "ACR_NAME must be a registry name."
[[ ${ACR_SUBSCRIPTION:-} =~ ^([0-9a-fA-F-]+)?$ ]] || die "ACR_SUBSCRIPTION must be a subscription ID."
sub=()
[ -z "${ACR_SUBSCRIPTION:-}" ] || sub=(--subscription "$ACR_SUBSCRIPTION")

# parse <reference>: sets reg (empty when not on an Azure registry), repo, tag and
# digest, or fails on an Azure reference it cannot read.
parse() {
	local ref=$1 rest
	reg= repo= tag= digest=
	[[ $ref =~ ^([a-z0-9]{5,50})\.azurecr\.io/(.*)$ ]] || return 0
	reg=${BASH_REMATCH[1]} rest=${BASH_REMATCH[2]}
	[[ $rest =~ ^([a-z0-9]+([._/-][a-z0-9]+)*)(:([A-Za-z0-9_][A-Za-z0-9_.-]{0,127}))?(@(sha256:[0-9a-f]{64}))?$ ]] ||
		die "cannot read the image reference '$ref'."
	repo=${BASH_REMATCH[1]} tag=${BASH_REMATCH[4]} digest=${BASH_REMATCH[6]}
	[ -n "$tag" ] || [ -n "$digest" ] || tag=latest
}

# lock_ref <reference> [registry]: locks it (when on that registry, or any Azure
# registry with none named) and prints the keys it keeps, repo:tag and repo@digest.
lock_ref() {
	parse "$1"
	[ -n "$reg" ] || return 0
	[ -z "${2:-}" ] || [ "$reg" = "$2" ] || return 0
	local image
	for image in ${tag:+"$repo:$tag"} ${digest:+"$repo@$digest"}; do
		az acr repository update --name "$reg" --image "$image" --delete-enabled false -o none ${sub[@]+"${sub[@]}"} ||
			die "could not lock $reg.azurecr.io/$image; the registry purge could delete it."
		echo "locked $reg.azurecr.io/$image" >&2
		echo "$reg $image"
	done
}

case "$mode" in
lock)
	for ref in "${IMAGE:-}" "${RUNTIME_IMAGE:-}"; do
		[ -n "$ref" ] || continue
		lock_ref "$ref" >/dev/null
	done
	;;
sync)
	[ $# -gt 0 ] || die "usage: protect.sh sync <kubectl...>"
	[[ ${KUBE_NS:-} =~ ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ ]] || die "KUBE_NS must be a namespace name."
	repos=${PURGE_REPOS:-}
	for r in $repos; do
		[[ $r =~ ^[a-z0-9_]+([-/][a-z0-9_]+)*$ ]] || die "PURGE_REPOS must be repository names."
	done
	[ -n "$repos" ] || die "PURGE_REPOS is empty."

	# What the cluster runs. A failed read is never "nothing": unlocking everything
	# would let the purge delete the running images.
	web=$("$@" -n "$KUBE_NS" get statefulset gofer \
		-o jsonpath='{range .spec.template.spec.containers[*]}{.image}{"\n"}{end}{range .spec.template.spec.initContainers[*]}{.image}{"\n"}{end}') ||
		die "could not read the gofer StatefulSet in $KUBE_NS; nothing was unlocked."
	snapshot=$("$@" -n "$KUBE_NS" get cronjob gofer-snapshot --ignore-not-found \
		-o jsonpath='{range .spec.jobTemplate.spec.template.spec.containers[*]}{.image}{"\n"}{end}') ||
		die "could not read the gofer-snapshot CronJob in $KUBE_NS; nothing was unlocked."
	runtime=$("$@" -n "$KUBE_NS" get agentapp gofer -o jsonpath='{.spec.image}') ||
		die "could not read the gofer AgentApp in $KUBE_NS; nothing was unlocked."
	[ -n "$(printf '%s' "$web" | tr -d '[:space:]')" ] || die "the gofer StatefulSet in $KUBE_NS names no image; nothing was unlocked."
	[ -n "$(printf '%s' "$runtime" | tr -d '[:space:]')" ] || die "the gofer AgentApp in $KUBE_NS names no image; nothing was unlocked."

	refs=$(printf '%s\n%s\n%s\n' "$web" "$snapshot" "$runtime" | awk 'NF' | sort -u)
	if [ -n "${ACR_NAME:-}" ]; then
		registries=$ACR_NAME
	else
		registries=$(for ref in $refs; do parse "$ref"; [ -z "$reg" ] || echo "$reg"; done | sort -u)
	fi
	[ -n "$registries" ] || { echo "no image here is on an Azure registry; nothing to lock." >&2; exit 0; }

	for registry in $registries; do
		# Lock first: an image the cluster runs is never left unlocked, even briefly.
		keep=$(for ref in $refs; do lock_ref "$ref" "$registry"; done | awk '{print $2}')
		# A registry the cluster runs nothing from (a wrong ACR_NAME) keeps nothing, and
		# unlocking there could let its purge delete what another deployment runs.
		[ -n "$keep" ] || die "the cluster runs no image from $registry.azurecr.io; nothing was unlocked."
		for r in $repos; do
			tags=$(az acr repository show-tags --name "$registry" --repository "$r" --detail \
				--query "[?changeableAttributes.deleteEnabled==\`false\`].name" -o tsv ${sub[@]+"${sub[@]}"}) ||
				die "could not read the locked tags of $registry.azurecr.io/$r."
			for t in $tags; do
				printf '%s\n' "$keep" | grep -qxF "$r:$t" && continue
				az acr repository update --name "$registry" --image "$r:$t" --delete-enabled true -o none ${sub[@]+"${sub[@]}"} ||
					die "could not unlock $registry.azurecr.io/$r:$t."
				echo "unlocked $registry.azurecr.io/$r:$t" >&2
			done
			digests=$(az acr manifest list-metadata --registry "$registry" --name "$r" \
				--query "[?changeableAttributes.deleteEnabled==\`false\`].digest" -o tsv --only-show-errors ${sub[@]+"${sub[@]}"}) ||
				die "could not read the locked manifests of $registry.azurecr.io/$r."
			for d in $digests; do
				printf '%s\n' "$keep" | grep -qxF "$r@$d" && continue
				az acr repository update --name "$registry" --image "$r@$d" --delete-enabled true -o none ${sub[@]+"${sub[@]}"} ||
					die "could not unlock $registry.azurecr.io/$r@$d."
				echo "unlocked $registry.azurecr.io/$r@$d" >&2
			done
		done
		echo "$registry.azurecr.io: kept (locked) $(printf '%s ' $keep)" >&2
	done
	;;
*)
	die "usage: protect.sh <lock|sync> [kubectl...]"
	;;
esac
