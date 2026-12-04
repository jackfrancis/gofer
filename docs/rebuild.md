# Rebuilding gofer's infrastructure

How to build a new generation of gofer's infrastructure (cluster, AEI, gofer) from
the repositories and what you keep outside any cluster, move gofer's data and address
to it, and delete the old generation. The same steps recover gofer after a cluster is
lost: skip what reads the old generation, and take its values from your notes
instead.

This page names no real environment. `<old-group>`, `<new-group>`, `<host>` and the
other placeholders are yours to fill in; keep the real values with the environment
(your notes, a secret manager), never in this repository.

The example is AKS, built with AEI's `make create-aks`. Elsewhere, replace the
cluster, address and snapshot steps with your platform's equivalents; the order stays
the same.

## The shape of it

1. Check that everything gofer needs survives outside the cluster.
2. Build the new generation beside the old one, under a temporary hostname.
3. Rehearse: restore a recent snapshot into it and check it works.
4. Cut over: stop the old gofer, take a final snapshot, restore it into the new
   cluster, move the hostname, deploy for the real hostname.
5. Check, then delete the old generation.

Build first, delete last. The old generation keeps serving until the cutover, which
takes about 10 minutes of downtime, and stays as the way back until you delete it. A
fresh cluster takes about 30 minutes to create; AEI and gofer, about 20 more.

## 1. What must survive outside any cluster

| What | Where it should be | Why |
| --- | --- | --- |
| gofer's data | scheduled snapshots stored outside the cluster's resource groups ([backup-restore.md](backup-restore.md)) | the data disk is deleted with the cluster |
| `VAULT_ENCRYPTION_KEY` | your secret manager | without it, every stored GitHub token is unreadable and every user signs in again |
| `SESSION_SECRET` | your secret manager | without it, everyone signs in again (nothing else is lost) |
| `GITHUB_CLIENT_ID` / `_SECRET`; `GITHUB_WRITE_CLIENT_ID` / `_SECRET` if commenting is on; `AI_TOKEN` | your secret manager (and GitHub, for the apps) | gofer cannot sign anyone in, comment, or call the model without them |
| The deployment's settings | your notes | `make deploy` on a new cluster starts from the repository's defaults |
| The GitHub apps' callback URLs | GitHub | they name the hostname |

`MINT_PUBLIC_KEY` is not on the list: each AEI install has its own signing key, and
`make dev-secrets` reads the new one from the cluster.

Check the snapshots go somewhere that outlives the cluster: the snapshot class's
resource group must be neither the cluster's group nor its node group (`MC_…`).

```sh
export KUBECONFIG=<old kubeconfig>
kubectl get volumesnapshotclass gofer-snapshots -o jsonpath='{.parameters.resourceGroup}{"\n"}'
make snapshots
```

Check your secret manager's copies match the live ones without printing either, by
comparing digests:

```sh
for k in VAULT_ENCRYPTION_KEY SESSION_SECRET GITHUB_CLIENT_SECRET GITHUB_WRITE_CLIENT_SECRET AI_TOKEN; do
  printf '%s ' $k; kubectl -n gofer get secret gofer-secrets -o jsonpath="{.data.$k}" | base64 -d | shasum -a 256 | cut -c1-12
done
```

Record the settings that are not the repository's defaults. These are the
`gofer-config` keys that differ from `deploy/k8s/base/configmap.yaml` (set by `make
deploy` parameters or by hand, such as `GITHUB_CLIENT_KIND`, `GITHUB_WRITE_TOKENS` or
`AGENT_REQUIRE_ORIGIN`), then the deploy parameters that live elsewhere:

```sh
kubectl -n gofer get configmap gofer-config -o json | jq --argjson base \
  "$(kubectl create --dry-run=client -o json -f deploy/k8s/base/configmap.yaml | jq .data)" \
  '.data | with_entries(select($base[.key] != .value))'
kubectl -n gofer get middleware.traefik.io gofer-allowlist -o jsonpath='{.spec.ipAllowList.sourceRange}{"\n"}'   # ALLOWED_SOURCE_RANGES
kubectl -n gofer get agentapp gofer -o jsonpath='{.spec.providerClassName}{"\n"}'                             # AGENT_PROVIDER_CLASS
kubectl get agentproviderclass <class> -o json | jq '.spec | {identityGrants, parameters}'                     # AEI's grant and run shape
kubectl -n gofer get cronjob gofer-snapshot -o jsonpath='{.spec.schedule}{"\n"}'                              # backup schedule
```

Also note the `make create-aks` parameters the old generation was built with (region,
pool sizes, `AKS_KMS`, the public IP's name and DNS label), the name of gofer's data
volume (`kubectl -n gofer get pvc data-gofer-0 -o jsonpath='{.spec.volumeName}'`,
which finds its snapshots if the cluster is lost), and whether it runs the model
gateway (`make model-gateway-check`) or the monitoring stack.

## 2. Build the new generation

Use a new resource group and cluster name, so the old generation's `make delete-aks`
can never touch the new one, and a temporary DNS label: the old address still holds
the real one. Build from the merged `main` of both repositories.

In the AEI checkout:

```sh
make create-aks AKS_SUBSCRIPTION=<subscription> AKS_RESOURCE_GROUP=<new-group> AKS_CLUSTER=<new-cluster> \
    AKS_KMS=true AKS_PUBLIC_IP=<ip-name> AKS_PUBLIC_IP_DNS_LABEL=<temporary-label>
```

It prints the AEI install commands for the new cluster's registry. Run them, adding
to its `make deploy` the run shape you recorded (the `RUNTIME_*` settings in the
[README's AKS example](../README.md#example-aks-end-to-end)). Then add gofer's
identity grant to the provider class, as recorded, or as in the README's
[AEI identity grant](../README.md#aei-identity-grant); `make deploy` checks it before
it applies anything.

In this checkout, with `KC` the kubeconfig `create-aks` wrote and `REG` the new
registry (log in to it first, as in the README's AKS example):

```sh
TAG=$(git rev-parse --short HEAD)
make push IMAGE=$REG/gofer:$TAG RUNTIME_IMAGE=$REG/gofer-runtime:$TAG PLATFORM=linux/amd64
A=service.beta.kubernetes.io
make install-ingress KUBECONFIG=$KC \
    INGRESS_SERVICE_ANNOTATIONS=$A/azure-load-balancer-resource-group=<new-group>,$A/azure-pip-name=<ip-name>
```

Give the new cluster's identity the snapshot role on the snapshot group, and create
the same snapshot class there (see
[Scheduled snapshots](backup-restore.md#scheduled-snapshots)). `create-aks` gives the
cluster a user-assigned identity:

```sh
az role assignment create --assignee-object-id \
    "$(az identity show --subscription <subscription> -g <new-group> -n <new-cluster>-identity --query principalId -o tsv)" \
    --assignee-principal-type ServicePrincipal --role "Disk Snapshot Contributor" \
    --scope "$(az group show --subscription <subscription> -n <snapshot-group> --query id -o tsv)"
kubectl --kubeconfig $KC apply -f <your gofer-snapshots class>
```

Create `gofer-secrets` with the values from your secret manager (all of them, so
nobody has to sign in again), and AEI's new verify key:

```sh
kubectl --kubeconfig $KC create namespace gofer
kubectl --kubeconfig $KC -n gofer create secret generic gofer-secrets \
    --from-literal=VAULT_ENCRYPTION_KEY=... --from-literal=SESSION_SECRET=... # and the rest
make dev-secrets KUBECONFIG=$KC        # adds MINT_PUBLIC_KEY from the new AEI
```

Type the values in a way that keeps them out of your shell history, or create the
Secret from files your secret manager writes.

Add the temporary hostname's callbacks to the GitHub apps, keeping the current ones:
`https://<temporary-host>/auth/github/callback` on the sign-in app, and
`https://<temporary-host>/auth/github-write/callback` on the commenting app.

## 3. Rehearse with a recent snapshot

Bring a recent snapshot into the new cluster and deploy against it, following
[Restoring into a new cluster](backup-restore.md#restoring-into-a-new-cluster-or-namespace).
The snapshot's handle is the Azure snapshot's resource ID. Read it from the old
cluster (`make snapshots` names the VolumeSnapshots, newest last), or, if the cluster
is gone, find the newest snapshot of gofer's data disk in the snapshot group; each is
tagged with the disk it was taken from, named after the old volume (`pvc-…`, in your
notes, or `kubectl -n gofer get pvc data-gofer-0 -o jsonpath='{.spec.volumeName}'`):

```sh
kubectl get volumesnapshotcontent \
  "$(kubectl -n gofer get volumesnapshot <snapshot> -o jsonpath='{.status.boundVolumeSnapshotContentName}')" \
  -o jsonpath='{.status.snapshotHandle}{"\n"}'
az snapshot list --subscription <subscription> -g <snapshot-group> \
  --query "sort_by([?ends_with(tags.source_volume_id, '/<pvc-volume>')], &timeCreated)[-1].id" -o tsv
```

Then deploy for the temporary hostname, with every setting you recorded:

```sh
make deploy KUBECONFIG=$KC IMAGE=$REG/gofer:$TAG RUNTIME_IMAGE=$REG/gofer-runtime:$TAG \
    TLS_HOST=<temporary-host> ALLOWED_GITHUB_LOGINS=... ALLOWED_SOURCE_RANGES=... AGENT_PROVIDER_CLASS=...
kubectl --kubeconfig $KC -n gofer patch configmap gofer-config --type=merge -p '{"data":{...}}'   # the hand-set keys
kubectl --kubeconfig $KC rollout restart statefulset/gofer -n gofer
make tls-status KUBECONFIG=$KC
```

Check it as in [step 5](#5-check-then-delete-the-old-generation), with care: the
restored database holds the same GitHub tokens the old gofer uses. Do not sign out
or disconnect the write grant here, since either revokes the token on GitHub for both
copies, and do not post comments or reviews. Reading is safe.

## 4. Cut over

Stop the old gofer, so nothing is written after the final snapshot, and take it:

```sh
kubectl --kubeconfig <old kubeconfig> -n gofer scale statefulset gofer --replicas=0
make snapshot KUBECONFIG=<old kubeconfig>
```

Bring that snapshot into the new cluster as another pre-provisioned VolumeSnapshot
(a new name, such as `gofer-cutover`, with its handle as in step 3), and replace the
rehearsal's data with it:

```sh
make restore KUBECONFIG=$KC SNAPSHOT=gofer-cutover CONFIRM=gofer-cutover
```

`restore` keeps the rehearsal's volume and prints how to go back to it; delete it
once the cutover is checked.

Move the hostname: take the label off the old address, then give it to the new one.
A label belongs to one address at a time in a region, and `--dns-name ""` is refused,
so remove the setting instead:

```sh
az network public-ip update --subscription <subscription> -g <old-group> -n <ip-name> --remove dnsSettings
az network public-ip update --subscription <subscription> -g <new-group> -n <ip-name> --dns-name <label>
```

Deploy for the real hostname, which re-issues the certificate for it:

```sh
make deploy KUBECONFIG=$KC IMAGE=$REG/gofer:$TAG RUNTIME_IMAGE=$REG/gofer-runtime:$TAG \
    TLS_HOST=<host> ALLOWED_GITHUB_LOGINS=... ALLOWED_SOURCE_RANGES=... AGENT_PROVIDER_CLASS=...
make tls-status KUBECONFIG=$KC
```

If the certificate is not Ready for the new name within a few minutes, delete the
`gofer-tls` Secret so cert-manager issues it again. Resolvers may hold the old
address for a few minutes.

**Going back** before the old generation is deleted: move the label back, then scale
the old gofer to one replica. Anything written in the new cluster since the cutover
stays there.

## 5. Check, then delete the old generation

```sh
curl -fsS https://<host>/healthz
kubectl --kubeconfig $KC get ns gofer gofer-runtime --show-labels   # Pod Security: restricted
```

- Sign in. The radar shows the same items and conversations as before.
- Refresh. A run starts in `gofer-runtime` and the radar reloads when it ends.
- Ask something in Discuss that makes the model check out a repository, so a run
  uses its scratch space.
- Comment on something of your own, if commenting is on.
- Schedule backups and take one (`make backup-apply KUBECONFIG=$KC
  SNAPSHOT_CLASS=gofer-snapshots`, then `make snapshot`); it lands in the snapshot
  group.

Run on the new generation for as long as you want a way back (it bills meanwhile),
then, in the AEI checkout:

```sh
make delete-aks AKS_SUBSCRIPTION=<subscription> AKS_RESOURCE_GROUP=<old-group> AKS_CLUSTER=<old-cluster> \
    AKS_PUBLIC_IP=<ip-name> AKS_CONFIRM_DELETE=<old-group>
```

Afterwards:

- Remove the temporary hostname's callbacks from the GitHub apps.
- Remove the old identity's role assignment on the snapshot group, which now names a
  deleted principal.
- The old generation's snapshots stay in the snapshot group, and the new cluster's
  pruning does not know them. Delete them (`az snapshot delete`) once you no longer
  want them.
- `delete-aks` prints how to purge the old Key Vault, which otherwise stays
  soft-deleted for its retention period.
- Update your notes with the new generation's names.

## Rehearsing without a cutover

Steps 2 and 3, followed by `make delete-aks` on the new generation, prove the recipe
and the backups without touching what serves users. Do it now and then, and after any
change to `create-aks`, AEI's install, or gofer's deploy.
