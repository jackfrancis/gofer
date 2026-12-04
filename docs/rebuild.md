# Rebuilding gofer's infrastructure

How to build a new generation of gofer's infrastructure (cluster, AEI, gofer) from
the repositories and what you keep outside any cluster, move gofer's data and address
to it, and delete the old generation. To recover after a cluster is lost, follow
[If the old cluster is lost](#if-the-old-cluster-is-lost) instead: it uses the same
steps in a different order.

This page names no real environment. `<old-group>`, `<host>` and the other
placeholders are yours to fill in; keep the real values with the environment (your
notes, a secret manager), never in this repository.

The example is AKS, built with AEI's `make create-aks`. Elsewhere, replace the
cluster, address and snapshot steps with your platform's equivalents; the order stays
the same.

## The shape of it

1. Check that everything gofer needs survives outside the cluster, and record it.
2. Build the new generation beside the old one, under a temporary hostname.
3. Rehearse: restore a recent snapshot into it, on test GitHub apps, and check it
   works.
4. Cut over: stop the old gofer, take a final snapshot, restore it into the new
   cluster, move the hostname, deploy for the real hostname.
5. Check, then delete the old generation.

Build first, delete last. The old generation keeps serving until the cutover, which
takes about 10 minutes of downtime, and stays as the way back until you delete it. A
fresh cluster takes about 30 minutes to create; AEI and gofer, about 20 more.

Two gofers must never serve the same data at once. They would hold the same GitHub
tokens: a GitHub App's refresh token works once, so whichever gofer refreshes it
first leaves the other with a token GitHub refuses, and a sign-out on either revokes
the grant for both. This is why the rehearsal runs on test GitHub apps, and why the
cutover and the way back each stop one gofer, and wait for its pod to exit, before
the other starts with production's.

Below, `OLD` is the old cluster's kubeconfig and `KC` the new one's. Pass the
kubeconfig to every `make` target as `KUBECONFIG=<file>`: the targets ignore an
exported `KUBECONFIG`, by design, and act on no cluster without one.

## 1. What must survive outside any cluster

| What | Where it should be | Why |
| --- | --- | --- |
| gofer's data | scheduled snapshots stored outside the cluster's resource groups ([backup-restore.md](backup-restore.md)) | the data disk is deleted with the cluster |
| `VAULT_ENCRYPTION_KEY` | your secret manager | without it, every stored GitHub token is unreadable and every user signs in again |
| `SESSION_SECRET` | your secret manager | without it, everyone signs in again (nothing else is lost) |
| `GITHUB_CLIENT_ID` / `_SECRET`; `GITHUB_WRITE_CLIENT_ID` / `_SECRET` if commenting is on; `AI_TOKEN` | your secret manager (and GitHub, for the apps) | gofer cannot sign anyone in, comment, or call the model without them |
| The deployment's settings | your notes | `make deploy` on a new cluster starts from the repository's defaults |
| The GitHub apps' callback URLs | GitHub | they name the hostname |

`MINT_PUBLIC_KEY` is not on the list: each AEI install has its own signing key, read
from the new cluster in step 2.

Check the snapshots go somewhere that outlives the cluster: the snapshot class's
resource group must be neither the cluster's group nor its node group (`MC_…`).

```sh
OLD=<old kubeconfig>
kubectl --kubeconfig $OLD get volumesnapshotclass gofer-snapshots -o jsonpath='{.parameters.resourceGroup}{"\n"}'
make snapshots KUBECONFIG=$OLD
```

Check your secret manager's copies match the live ones without printing either, by
comparing digests. With the model gateway installed, the model key is in its own
Secret, `gofer-model-gateway`, not in `gofer-secrets`:

```sh
for k in VAULT_ENCRYPTION_KEY SESSION_SECRET GITHUB_CLIENT_SECRET GITHUB_WRITE_CLIENT_SECRET AI_TOKEN; do
  printf '%s ' $k; kubectl --kubeconfig $OLD -n gofer get secret gofer-secrets -o jsonpath="{.data.$k}" | base64 -d | shasum -a 256 | cut -c1-12
done
printf 'gateway AI_TOKEN '; kubectl --kubeconfig $OLD -n gofer get secret gofer-model-gateway --ignore-not-found \
  -o jsonpath='{.data.AI_TOKEN}' | base64 -d | shasum -a 256 | cut -c1-12
```

Record every `gofer-config` key that differs from `deploy/k8s/base/configmap.yaml`,
in a file kept with your notes (`<settings.json>` below). Some come from `make deploy`
parameters, others were set by hand, such as `GITHUB_CLIENT_KIND`,
`GITHUB_WRITE_TOKENS` or `AGENT_REQUIRE_ORIGIN`. The new generation's settings are
checked against this file in step 4:

```sh
kubectl --kubeconfig $OLD -n gofer get configmap gofer-config -o json | jq --argjson base \
  "$(kubectl create --dry-run=client -o json -f deploy/k8s/base/configmap.yaml | jq .data)" \
  '.data | with_entries(select($base[.key] != .value))' > <settings.json>
```

Then the deploy parameters and settings that live elsewhere:

```sh
kubectl --kubeconfig $OLD -n gofer get middleware.traefik.io gofer-allowlist -o jsonpath='{.spec.ipAllowList.sourceRange}{"\n"}'   # ALLOWED_SOURCE_RANGES
kubectl --kubeconfig $OLD -n gofer get agentapp gofer -o jsonpath='{.spec.providerClassName}{"\n"}'                             # AGENT_PROVIDER_CLASS
kubectl --kubeconfig $OLD get agentproviderclass <class> -o json | jq '.spec | {identityGrants, parameters}'                     # AEI's grant and run shape
kubectl --kubeconfig $OLD -n gofer get cronjob gofer-snapshot -o json | \
  jq -r '"SNAPSHOT_SCHEDULE=\(.spec.schedule)", (.spec.jobTemplate.spec.template.spec.containers[0].env[] | select(.name == "SNAPSHOT_KEEP") | "SNAPSHOT_KEEP=\(.value)")'
kubectl --kubeconfig $OLD -n gofer get pvc data-gofer-0 -o jsonpath='{.spec.volumeName}{"\n"}'                                  # the data volume, which finds its snapshots if the cluster is lost
az network public-ip show --subscription <subscription> -g <old-group> -n <ip-name> \
  --query '{region: location, label: dnsSettings.domainNameLabel}'                                                           # AKS_LOCATION and the DNS label
```

If it runs the model gateway (`make model-gateway-check KUBECONFIG=$OLD`), record its
provider and budget too, which `make model-gateway-apply` takes as parameters:

```sh
kubectl --kubeconfig $OLD -n gofer get deployment gofer-model-gateway -o json | \
  jq -r '"MODEL_GATEWAY_UPSTREAM=" + .metadata.annotations["gofer/model-gateway-upstream"]'
kubectl --kubeconfig $OLD -n gofer get configmap gofer-model-gateway -o json | \
  jq -r '.data["config.yaml"]' | grep -E 'maxTokens|tokensPerFill|fillInterval'               # MODEL_GATEWAY_BURST, _REFILL, _INTERVAL
```

Also note the other `make create-aks` parameters the old generation was built with
(pool sizes, `AKS_KMS`, the public IP's name), and whether it runs the monitoring
stack.

## 2. Build the new generation

Use a new resource group and cluster name, so the old generation's `make delete-aks`
can never touch the new one, and a temporary DNS label: the old address still holds
the real one. Build in the old generation's region: a DNS label's hostname names its
region (`<label>.<region>.cloudapp.azure.com`), so only an address in the same region
can take over the real hostname. Build from the merged `main` of both repositories.

In the AEI checkout:

```sh
make create-aks AKS_SUBSCRIPTION=<subscription> AKS_LOCATION=<region> AKS_RESOURCE_GROUP=<new-group> \
    AKS_CLUSTER=<new-cluster> AKS_KMS=true AKS_PUBLIC_IP=<ip-name> AKS_PUBLIC_IP_DNS_LABEL=<temporary-label>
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

Create test GitHub apps for the rehearsal: a sign-in app of the same kind as
production's (an OAuth app, or a GitHub App with the same permissions), with the
callback `https://<temporary-host>/auth/github/callback`. Leave commenting off in the
rehearsal; it is checked after the cutover. gofer never vends, refreshes or revokes a
stored credential issued to another app, so with the test app configured, the
production tokens in the restored database are never used. Production's apps never
name the temporary hostname.

Create `gofer-secrets` with production's `VAULT_ENCRYPTION_KEY` and `SESSION_SECRET`
from your secret manager, the test app's client, no `GITHUB_WRITE_CLIENT_*`, and
`AI_TOKEN` unless the old generation ran the model gateway (it goes to the gateway
instead). Then add AEI's new verify key, read from the new cluster:

```sh
kubectl --kubeconfig $KC create namespace gofer
kubectl --kubeconfig $KC -n gofer create secret generic gofer-secrets \
    --from-literal=VAULT_ENCRYPTION_KEY=... --from-literal=SESSION_SECRET=... \
    --from-literal=GITHUB_CLIENT_ID=<test app> --from-literal=GITHUB_CLIENT_SECRET=... # and AI_TOKEN
mpk=$(kubectl --kubeconfig $KC -n aei-system get secret aei-signing -o jsonpath='{.data.AEI_ED25519_PUBLIC_KEY}' | base64 -d)
[ -n "$mpk" ] && kubectl --kubeconfig $KC -n gofer patch secret gofer-secrets --type=merge \
    -p "{\"stringData\":{\"MINT_PUBLIC_KEY\":\"$mpk\"}}"
```

Not `make dev-secrets`: it prefers a `MINT_PUBLIC_KEY`, `GITHUB_CLIENT_ID` or
`GITHUB_CLIENT_SECRET` exported in your shell, which may be the old generation's or
production's, to the new cluster's key and the test app.

Type the secret values in a way that keeps them out of your shell history, or create
the Secret from files your secret manager writes.

## 3. Rehearse with a recent snapshot

Bring a recent snapshot into the new cluster, following
[Restoring into a new cluster](backup-restore.md#restoring-into-a-new-cluster-or-namespace).
The snapshot's handle is the Azure snapshot's resource ID. Read it from the old
cluster (`make snapshots` names the VolumeSnapshots, newest last), or, if the cluster
is gone, find the newest snapshot of gofer's data disk in the snapshot group; each is
tagged with the disk it was taken from, named after the old volume (`pvc-…`, in your
notes). Check you got one before going on:

```sh
kubectl --kubeconfig $OLD get volumesnapshotcontent \
  "$(kubectl --kubeconfig $OLD -n gofer get volumesnapshot <snapshot> -o jsonpath='{.status.boundVolumeSnapshotContentName}')" \
  -o jsonpath='{.status.snapshotHandle}{"\n"}'
az snapshot list --subscription <subscription> -g <snapshot-group> \
  --query "sort_by([?tags.source_volume_id && ends_with(tags.source_volume_id, '/<pvc-volume>')], &timeCreated)[-1].id" -o tsv
```

Deploy with the same command each time, so the rehearsal and the cutover get the same
settings and only the hostname changes. `make deploy` writes the repository's
defaults for every key of the base ConfigMap, so the keys set by hand are patched in
after it, every time. Keep in `PROVIDER` the provider connections gofer used, if they
are not the repository's: behind the model gateway the saved ones, else
`AI_CONNECTIONS`, else nothing. `make deploy` sets the other keys it owns:

```sh
PROVIDER=$(jq -r '.AI_CONNECTIONS_BEFORE_GATEWAY // .AI_CONNECTIONS // empty' <settings.json>)
jq 'del(.BASE_URL, .COOKIE_SECURE, .ALLOWED_GITHUB_LOGINS, .AI_CONNECTIONS, .AI_GATEWAY_URL, .AI_CONNECTIONS_BEFORE_GATEWAY)' \
  <settings.json> > <hand-set.json>
jq 'del(.GITHUB_WRITE_TOKENS)' <hand-set.json> > <rehearsal.json>   # no commenting in the rehearsal

deploy_gofer() {   # deploy_gofer <hostname> <keys file>
  AI_CONNECTIONS="$PROVIDER" make deploy KUBECONFIG=$KC IMAGE=$REG/gofer:$TAG RUNTIME_IMAGE=$REG/gofer-runtime:$TAG \
      TLS_HOST="$1" ALLOWED_GITHUB_LOGINS=<logins> ALLOWED_SOURCE_RANGES=<ranges> AGENT_PROVIDER_CLASS=<class> &&
  kubectl --kubeconfig $KC -n gofer patch configmap gofer-config --type=merge -p "$(jq -c '{data: .}' "$2")" &&
  kubectl --kubeconfig $KC -n gofer rollout restart statefulset/gofer &&
  kubectl --kubeconfig $KC -n gofer rollout status statefulset/gofer --timeout=180s
}
deploy_gofer <temporary-host> <rehearsal.json>
make tls-status KUBECONFIG=$KC
```

If the old generation ran the model gateway, install it with the settings you
recorded and the key from your secret manager (`AI_TOKEN` in the environment, never
on the command line), and check it. Later deploys keep it:

```sh
read -rs AI_TOKEN && export AI_TOKEN
make model-gateway-apply KUBECONFIG=$KC MODEL_GATEWAY_UPSTREAM=<upstream> \
    MODEL_GATEWAY_BURST=<n> MODEL_GATEWAY_REFILL=<n> MODEL_GATEWAY_INTERVAL=<duration>
unset AI_TOKEN
make model-gateway-check KUBECONFIG=$KC
```

Check it as in [step 5](#5-check-then-delete-the-old-generation), signed in through
the test app (each user signs in once here), apart from commenting. Sign-out is safe
here: it revokes only the test app's grant.

## 4. Cut over

Delete the test apps first, or at least their callbacks: the temporary label goes
when the real one moves, and a callback must never name a hostname you no longer
control.

Stop the old gofer, wait for its pod to exit, and only then take the final snapshot.
Scaling down does not wait: the pod finishes the requests in flight first, and a
write it accepts after the snapshot would be lost. Stop if the wait times out:

```sh
kubectl --kubeconfig $OLD -n gofer scale statefulset gofer --replicas=0
kubectl --kubeconfig $OLD -n gofer wait --for=delete pod/gofer-0 --timeout=5m &&
  make snapshot KUBECONFIG=$OLD
```

Bring that snapshot into the new cluster as another pre-provisioned VolumeSnapshot
(a new name, such as `gofer-cutover`, with its handle as in step 3). Give the new
gofer production's GitHub apps (`GITHUB_CLIENT_ID` / `_SECRET`, and
`GITHUB_WRITE_CLIENT_ID` / `_SECRET` if commenting is on), then replace the
rehearsal's data, which restarts gofer on them:

```sh
kubectl --kubeconfig $KC -n gofer patch secret gofer-secrets --type=merge \
    -p '{"stringData":{"GITHUB_CLIENT_ID":"...","GITHUB_CLIENT_SECRET":"...","GITHUB_WRITE_CLIENT_ID":"...","GITHUB_WRITE_CLIENT_SECRET":"..."}}'
make restore KUBECONFIG=$KC SNAPSHOT=gofer-cutover CONFIRM=gofer-cutover
```

`restore` keeps the rehearsal's volume and prints how to go back to it; delete it
once the cutover is checked.

Move the hostname: take the label off the old address, then give it to the new one,
which releases the temporary label. A label belongs to one address at a time in a
region, and `--dns-name ""` is refused, so remove the setting instead:

```sh
az network public-ip update --subscription <subscription> -g <old-group> -n <ip-name> --remove dnsSettings
az network public-ip update --subscription <subscription> -g <new-group> -n <ip-name> --dns-name <label>
```

Deploy for the real hostname, with every key set by hand, which re-issues the
certificate. Then the settings must be the old generation's exactly: the check prints
nothing.

```sh
deploy_gofer <host> <hand-set.json>
make tls-status KUBECONFIG=$KC
diff <(kubectl --kubeconfig $KC -n gofer get configmap gofer-config -o json | jq -S --argjson base \
        "$(kubectl create --dry-run=client -o json -f deploy/k8s/base/configmap.yaml | jq .data)" \
        '.data | with_entries(select($base[.key] != .value))') \
     <(jq -S . <settings.json>)
```

If the certificate is not Ready for the new name within a few minutes, delete the
`gofer-tls` Secret so cert-manager issues it again. Resolvers may hold the old
address for a few minutes.

Schedule backups at once, with the old generation's schedule and retention:

```sh
make backup-apply KUBECONFIG=$KC SNAPSHOT_CLASS=gofer-snapshots SNAPSHOT_SCHEDULE="<schedule>" SNAPSHOT_KEEP=<n>
```

**Going back**, before the old generation is deleted: stop the new gofer and wait
for its pod to exit before the old one starts, since clients holding the new address
in their DNS cache could still write to it, and its scheduled refresh could still
use the tokens. Then move the label back:

```sh
kubectl --kubeconfig $KC -n gofer scale statefulset gofer --replicas=0
kubectl --kubeconfig $KC -n gofer wait --for=delete pod/gofer-0 --timeout=5m
az network public-ip update --subscription <subscription> -g <new-group> -n <ip-name> --remove dnsSettings
az network public-ip update --subscription <subscription> -g <old-group> -n <ip-name> --dns-name <label>
```

Then choose what happens to what the new gofer wrote since the cutover:

- **Give it up:** scale the old gofer to one replica. Its data is as of the final
  snapshot. With a GitHub App for sign-in, a user whose token the new gofer refreshed
  holds a spent refresh token in the old database, and signs in again.
- **Bring it back:** take a snapshot in the new cluster (`make snapshot
  KUBECONFIG=$KC`), bring it into the old cluster as a pre-provisioned VolumeSnapshot
  the same way, and `make restore KUBECONFIG=$OLD` with it, which starts the old gofer
  on that data.

## 5. Check, then delete the old generation

```sh
curl -fsS https://<host>/healthz
kubectl --kubeconfig $KC get ns gofer gofer-runtime --show-labels   # Pod Security: restricted
```

- Sign in. The radar shows the same items and conversations as before.
- Refresh. A run starts in `gofer-runtime` and the radar reloads when it ends.
- Ask something in Discuss that makes the model check out a repository, so a run
  uses its scratch space.
- Comment on something of your own, if commenting is on (not in the rehearsal).
- Take a backup (`make snapshot KUBECONFIG=$KC`); it lands in the snapshot group.

Run on the new generation for as long as you want a way back (it bills meanwhile),
then, in the AEI checkout:

```sh
make delete-aks AKS_SUBSCRIPTION=<subscription> AKS_RESOURCE_GROUP=<old-group> AKS_CLUSTER=<old-cluster> \
    AKS_PUBLIC_IP=<ip-name> AKS_CONFIRM_DELETE=<old-group>
```

Afterwards:

- Remove the old identity's role assignment on the snapshot group, which now names a
  deleted principal.
- The old generation's snapshots stay in the snapshot group, and the new cluster's
  pruning does not know them. Delete them (`az snapshot delete`) once you no longer
  want them.
- `delete-aks` prints how to purge the old Key Vault, which otherwise stays
  soft-deleted for its retention period.
- Update your notes with the new generation's names.

## If the old cluster is lost

There is no final snapshot and no old gofer to stop: the restore point is the newest
snapshot in the snapshot group, and everything written after it is lost.

1. Take every value from your notes and your secret manager, not from step 1's
   commands.
2. Build the new generation as in step 2, with production's GitHub apps in
   `gofer-secrets` from the start, and no test apps: no other gofer holds the tokens.
3. Find the newest snapshot with the `az snapshot list` lookup in step 3, bring it
   into the new cluster as described there, and deploy for the temporary hostname
   with `deploy_gofer <temporary-host> <hand-set.json>` and the model gateway if it
   ran one. Check it, apart from signing in, which needs the real hostname.
4. Resume step 4 at moving the hostname. If the old address still exists (only the
   cluster was lost), take the label off it as shown; if its resource group is gone,
   the label is free, so only give it to the new address. Then deploy for the real
   hostname, check the settings, and schedule backups as in step 4.
5. Check as in step 5. If the old cluster could come back (a region outage), keep its
   gofer from starting: scale it to zero as soon as it is reachable, then delete it.

## Rehearsing without a cutover

Steps 2 and 3, then deleting the test apps and running `make delete-aks` on the new
generation, prove the recipe and the backups without touching what serves users. Do
it now and then, and after any change to `create-aks`, AEI's install, or gofer's
deploy.
