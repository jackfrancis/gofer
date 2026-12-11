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
3. Rehearse: restore a recent snapshot into it, on a test GitHub App, and check it
   works.
4. Cut over: stop the rehearsal and drain its runs, stop the old gofer, take a final
   snapshot, restore it into the new cluster, move the hostname, deploy for the real
   hostname.
5. Check, then delete the old generation.

Build first, delete last. The old generation keeps serving until the cutover, which
takes about 10 minutes of downtime, and stays as the way back until you delete it. A
fresh cluster takes about 30 minutes to create; AEI and gofer, about 20 more.

Two gofers must never serve the same data at once. They would hold the same GitHub
tokens: a GitHub App's refresh token works once, so whichever gofer refreshes it
first leaves the other with a token GitHub refuses, and a sign-out on either revokes
the grant for both. This is why the rehearsal runs on a test GitHub App, and why the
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
checked against this file in step 4. The base is read from the checked-in file
alone (`patch --local` contacts no cluster). Each read must succeed before the saved
copy is replaced, so a failed read never leaves you with an empty file:

```sh
live=$(kubectl --kubeconfig $OLD -n gofer get configmap gofer-config -o json) &&
  base=$(kubectl patch --local -f deploy/k8s/base/configmap.yaml --type=merge -p '{}' -o json | jq -e .data) &&
  jq -e --argjson base "$base" '.data | objects | with_entries(select($base[.key] != .value))' \
    <<<"$live" > <settings.json>.new &&
  mv <settings.json>.new <settings.json>
```

Then the deploy parameters and settings that live elsewhere:

```sh
kubectl --kubeconfig $OLD -n gofer get middleware.traefik.io gofer-allowlist -o jsonpath='{.spec.ipAllowList.sourceRange}{"\n"}'   # ALLOWED_SOURCE_RANGES
kubectl --kubeconfig $OLD -n gofer get agentapp gofer -o jsonpath='{.spec.providerClassName}{"\n"}'                             # AGENT_PROVIDER_CLASS
kubectl --kubeconfig $OLD get agentproviderclasses.agents.x-k8s.io <class> -o json | jq '.spec | {tenants, identityGrants, placement, parameters}'   # AEI's tenants, grant and run shape
kubectl --kubeconfig $OLD -n gofer get cronjob gofer-snapshot -o json | \
  jq -r '"SNAPSHOT_SCHEDULE=\(.spec.schedule)", (.spec.jobTemplate.spec.template.spec.containers[0].env[] | select(.name == "SNAPSHOT_KEEP") | "SNAPSHOT_KEEP=\(.value)")'
kubectl --kubeconfig $OLD -n gofer get pvc data-gofer-0 -o jsonpath='{.spec.volumeName}{"\n"}'                                  # the data volume, which finds its snapshots if the cluster is lost
kubectl --kubeconfig $OLD -n gofer get statefulset gofer -o jsonpath='{.spec.template.spec.containers[0].image}{"\n"}'          # the old image; its tag is the commit it was built from
az network public-ip show --subscription <subscription> -g <old-group> -n <ip-name> \
  --query '{region: location, label: dnsSettings.domainNameLabel}'                                                           # AKS_LOCATION and the DNS label
```

If it runs the model gateway (`make model-gateway-check KUBECONFIG=$OLD`), record its
provider and budget too, which `make model-gateway-apply` takes as parameters. The
budget is in the ConfigMap the Deployment mounts, whose name kustomize suffixes with a
hash:

```sh
gw=$(kubectl --kubeconfig $OLD -n gofer get deployment gofer-model-gateway -o json)
jq -r '"MODEL_GATEWAY_UPSTREAM=" + .metadata.annotations["gofer/model-gateway-upstream"]' <<<"$gw"
kubectl --kubeconfig $OLD -n gofer get configmap \
  "$(jq -r '.spec.template.spec.volumes[] | select(.name == "config") | .configMap.name' <<<"$gw")" -o json | \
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
tenant entry and identity grant to the provider class, as recorded, or as in the
README's [AEI class tenant](../README.md#aei-class-tenant) and
[AEI identity grant](../README.md#aei-identity-grant); `make deploy` checks both
before it applies anything.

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

Create a test GitHub App for the rehearsal's sign-in, whatever production signs in
with: a read-only GitHub App as in [ADR 0007](adr/0007-github-app-user-token-sign-in.md), with the callback
`https://<temporary-host>/auth/github/callback`. Leave commenting off in the
rehearsal; it is checked after the cutover. Under a GitHub App, gofer never vends,
refreshes or revokes a stored credential issued to another app, nor one stored before
gofer recorded the app (a test OAuth app would vend those, which may be production's
OAuth tokens), so the production tokens in the restored database are never used.
Production's apps never name the temporary hostname.

Create `gofer-secrets` with production's `VAULT_ENCRYPTION_KEY` and `SESSION_SECRET`
from your secret manager, the test app's client, no `GITHUB_WRITE_CLIENT_*`, and
`AI_TOKEN` unless the old generation ran the model gateway (it goes to the gateway
instead). Then add AEI's new verify key, read from the new cluster. The namespace
comes from the base manifest, as `make deploy` applies it, so it enforces Pod Security
`restricted` from the start:

```sh
kubectl --kubeconfig $KC apply -f deploy/k8s/base/namespace.yaml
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

Set the sign-in kind before anything starts gofer. The first `make deploy` creates the
StatefulSet, and its pod opens the restored database before any later command can
patch the config; without `GITHUB_CLIENT_KIND` it starts as an OAuth app, which would
vend the legacy production credentials and finish any logout still pending. The base
ConfigMap never names that key, and `make deploy` applies it with `kubectl apply`,
which keeps keys the manifest does not name, so a ConfigMap created now is what the
first pod reads:

```sh
kubectl --kubeconfig $KC -n gofer create configmap gofer-config --from-literal=GITHUB_CLIENT_KIND=github-app
```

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
jq 'del(.GITHUB_WRITE_TOKENS) | .GITHUB_CLIENT_KIND = "github-app"' <hand-set.json> > <rehearsal.json>   # the test app; no commenting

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

Check it, signed in through the test app (each user signs in once here). Sign-out is
safe here: it revokes only the test app's grant.

- `curl -fsS https://<temporary-host>/healthz`.
- Sign in. The radar shows the same items and conversations as before.
- Refresh. A run starts and the radar reloads when it ends. Record the namespace
  gofer's runs go to, for the cutover's drain check: it is the provider class's
  `namespace` parameter, and when that is a template (`{app}-runtime`, say), the
  namespace AEI created for gofer from it (README, "The runtime namespace"), e.g.
  `gofer-gofer-runtime-24wlkaumebqsz`. A literal one (the `k8s-job` class's
  `aei-jobs`, say) is just that name.

  ```sh
  kubectl --kubeconfig $KC get agentproviderclasses.agents.x-k8s.io <class> -o jsonpath='{.spec.parameters.namespace}{"\n"}'
  kubectl --kubeconfig $KC get ns -l agents.x-k8s.io/runtime-origin-namespace=gofer,agents.x-k8s.io/runtime-origin-app=gofer
  RUNTIME_NS=<that namespace>
  kubectl --kubeconfig $KC get ns gofer $RUNTIME_NS --show-labels
  ```

  The last shows Pod Security `restricted` on both (on one an administrator named,
  if its administrator labelled it).
- Ask something in Discuss that makes the model check out a repository, so a run
  uses its scratch space.

Commenting and backups are checked after the cutover, in step 5.

## 4. Cut over

Stop the rehearsal first, and let its runs drain. Stopping the new gofer stops every
dispatch from it, the scheduled refresh included, but runs AEI already accepted keep
going, and the new cluster's AEI and AgentApp are the same after the restore: a late
rehearsal run would write its result into production's data. gofer's longest run
deadline is 15 minutes, and time in AEI's queue counts against it, so wait at least
that long after the pod exits, and until no run pod is left:

```sh
kubectl --kubeconfig $KC -n gofer scale statefulset gofer --replicas=0 &&
  kubectl --kubeconfig $KC -n gofer wait --for=delete pod/gofer-0 --timeout=5m && date
# gofer's run pods (AEI labels each with its app, so this holds in a shared namespace too),
# skipping finished ones; after 15 minutes: none
kubectl --kubeconfig $KC -n $RUNTIME_NS get pods -l app.kubernetes.io/managed-by=aei,app.kubernetes.io/part-of=gofer \
  --field-selector=status.phase!=Succeeded,status.phase!=Failed
```

Delete the test app, or at least its callback: the temporary label goes when the
real one moves, and a callback must never name a hostname you no longer control.

Stop the old gofer, wait for its pod to exit, and only then take the final snapshot.
Scaling down does not wait: the pod finishes the requests in flight first, and a
write it accepts after the snapshot would be lost. Stop if the wait times out:

```sh
kubectl --kubeconfig $OLD -n gofer scale statefulset gofer --replicas=0 &&
  kubectl --kubeconfig $OLD -n gofer wait --for=delete pod/gofer-0 --timeout=5m &&
  make snapshot KUBECONFIG=$OLD
```

Bring that snapshot into the new cluster as another pre-provisioned VolumeSnapshot
(a new name, such as `gofer-cutover`, with its handle as in step 3). While the new
gofer is still at zero replicas, give it production's GitHub apps
(`GITHUB_CLIENT_ID` / `_SECRET`, and `GITHUB_WRITE_CLIENT_ID` / `_SECRET` if
commenting is on) and production's settings, including its sign-in kind exactly:
the recorded `GITHUB_CLIENT_KIND`, or none if production has none (`make deploy` never
writes that key, so the rehearsal's stays unless replaced). Then replace the
rehearsal's data, which starts gofer on all of them. Each step must succeed before
the next:

```sh
[ "$(kubectl --kubeconfig $KC -n gofer get statefulset gofer -o jsonpath='{.spec.replicas}')" = 0 ] &&
  kubectl --kubeconfig $KC -n gofer wait --for=delete pod/gofer-0 --timeout=1m &&
  kubectl --kubeconfig $KC -n gofer patch secret gofer-secrets --type=merge \
    -p '{"stringData":{"GITHUB_CLIENT_ID":"...","GITHUB_CLIENT_SECRET":"...","GITHUB_WRITE_CLIENT_ID":"...","GITHUB_WRITE_CLIENT_SECRET":"..."}}' &&
  kubectl --kubeconfig $KC -n gofer patch configmap gofer-config --type=merge \
    -p "$(jq -c '{data: (. + {GITHUB_CLIENT_KIND: (.GITHUB_CLIENT_KIND // null)})}' <hand-set.json>)" &&
  make restore KUBECONFIG=$KC SNAPSHOT=gofer-cutover CONFIRM=gofer-cutover
```

A `null` in a merge patch removes the key, and removing one already gone succeeds.
If a step before `restore` fails, or `restore` stops saying nothing changed (or to
retry), run the block again. If `restore` fails later, do not: it may already have
replaced the claim and started gofer, and running it again would replace the claim
once more, losing what gofer wrote since. Follow the recovery steps it prints
instead, for the phase it reached.

`restore` keeps the rehearsal's volume and prints how to go back to it; delete it
once the cutover is checked.

Move the hostname: take the label off the old address, then give it to the new one,
which releases the temporary label. A label belongs to one address at a time in a
region, and `--dns-name ""` is refused, so remove the setting instead:

```sh
az network public-ip update --subscription <subscription> -g <old-group> -n <ip-name> --remove dnsSettings &&
  az network public-ip update --subscription <subscription> -g <new-group> -n <ip-name> --dns-name <label>
```

Deploy for the real hostname, with every key set by hand, which re-issues the
certificate. Then the settings must be the old generation's exactly: the check prints
nothing.

```sh
deploy_gofer <host> <hand-set.json>
make tls-status KUBECONFIG=$KC
diff <(kubectl --kubeconfig $KC -n gofer get configmap gofer-config -o json | jq -S --argjson base \
        "$(kubectl patch --local -f deploy/k8s/base/configmap.yaml --type=merge -p '{}' -o json | jq .data)" \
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

**Going back**, before the old generation is deleted: first stop the new gofer and
wait for its pod to exit, since clients holding the new address in their DNS cache
could still write to it, and its scheduled refresh could still use the tokens. Stop
at the first failure:

```sh
kubectl --kubeconfig $KC -n gofer scale statefulset gofer --replicas=0 &&
  kubectl --kubeconfig $KC -n gofer wait --for=delete pod/gofer-0 --timeout=5m
```

Then choose what happens to what the new gofer wrote since the cutover, and move the
label back (`--remove dnsSettings` on the new address, then `--dns-name <label>` on
the old one, as above) only when the old gofer serves the data you chose:

- **Give it up:** move the label back and scale the old gofer to one replica. It runs
  its own image on its own volume, as of the final snapshot, which the new gofer
  never touched. With a GitHub App for sign-in, a user whose token the new gofer
  refreshed holds a spent refresh token in the old database, and signs in again.
- **Bring it back:** the old cluster must run the new images, since only they are
  sure to keep what they wrote: an older gofer refuses a newer schema, and drops the
  fields it does not know when it rewrites an item, even with no migration between
  them. The images alone are not enough: they run on the old cluster's pod template
  and AgentApp, and a newer web image on an older template can pass its readiness
  check while refusing every run (a template without `AGENT_ORIGIN_NAMESPACE`, say).
  So this way back is open only when both generations run the same images, or the
  manifests have not changed between their commits (`<old-commit>`, the old image's
  tag); otherwise give the writes up. Run each block below only if the one before it
  succeeded.

  Check the manifests, then set the new images (pushed to the old registry) while the
  old gofer stays at zero replicas, so nothing writes to its pre-cutover volume. Skip
  this block if both generations run the same images:

  ```sh
  git diff --quiet <old-commit> HEAD -- deploy/k8s/base deploy/k8s/overlays/dev &&
    [ "$(kubectl --kubeconfig $OLD -n gofer get statefulset gofer -o jsonpath='{.spec.replicas}')" = 0 ] &&
    kubectl --kubeconfig $OLD -n gofer wait --for=delete pod/gofer-0 --timeout=1m &&
    kubectl --kubeconfig $OLD -n gofer set image statefulset/gofer server=<old-registry>/gofer:$TAG &&
    kubectl --kubeconfig $OLD -n gofer patch agentapp gofer --type=merge -p "{\"spec\":{\"image\":\"<old-registry>/gofer-runtime:$TAG\"}}"
  ```

  Take a snapshot in the new cluster. Its name comes from the backup job that took it
  (`make snapshot` names the job, and the job logs `snapshot ready` with the
  snapshot's name), never from the newest snapshot in the namespace, which another
  could be. The job retries once in a new pod, so read the pod of that job that
  succeeded. Check it is gofer's data volume's and ready, then read its handle:

  ```sh
  out=$(make snapshot KUBECONFIG=$KC) && printf '%s\n' "$out" &&
    job=$(sed -n 's/^job \(gofer-snapshot-manual-[0-9]*\) started.*/\1/p' <<<"$out") && [ -n "$job" ] &&
    uid=$(kubectl --kubeconfig $KC -n gofer get job "$job" -o jsonpath='{.metadata.uid}') && [ -n "$uid" ] &&
    pod=$(kubectl --kubeconfig $KC -n gofer get pods -l batch.kubernetes.io/controller-uid="$uid" \
      --field-selector=status.phase=Succeeded -o jsonpath='{.items[0].metadata.name}') && [ -n "$pod" ] &&
    snap=$(kubectl --kubeconfig $KC -n gofer logs "$pod" -c snapshot |
      jq -rR 'fromjson? | select(.msg == "snapshot ready") | .snapshot') && [ -n "$snap" ] &&
    [ "$(kubectl --kubeconfig $KC -n gofer get volumesnapshot "$snap" \
      -o jsonpath='{.spec.source.persistentVolumeClaimName} {.status.readyToUse}')" = "data-gofer-0 true" ] &&
    handle=$(kubectl --kubeconfig $KC get volumesnapshotcontent \
      "$(kubectl --kubeconfig $KC -n gofer get volumesnapshot "$snap" -o jsonpath='{.status.boundVolumeSnapshotContentName}')" \
      -o jsonpath='{.status.snapshotHandle}') && echo "$snap $handle"
  ```

  Bring it into the old cluster as a pre-provisioned VolumeSnapshot under a name used
  for nothing else (`back=gofer-back-$(date -u +%Y%m%d%H%M)`), as in step 3. Restore
  it only if the imported snapshot names that handle, which starts the old gofer on
  that data and waits until it is ready:

  ```sh
  [ -n "$handle" ] && [ "$(kubectl --kubeconfig $OLD get volumesnapshotcontent \
      "$(kubectl --kubeconfig $OLD -n gofer get volumesnapshot "$back" -o jsonpath='{.status.boundVolumeSnapshotContentName}')" \
      -o jsonpath='{.spec.source.snapshotHandle}')" = "$handle" ] &&
    make restore KUBECONFIG=$OLD SNAPSHOT="$back" CONFIRM="$back"
  ```

  As at the cutover, run `restore` again only if it stopped saying nothing changed;
  after a later failure, follow the steps it prints.

  Then move the label back, and check a run at once (sign in, Refresh), which needs
  the hostname. If no run starts, stop the old gofer again and look at its log.

## 5. Check, then delete the old generation

- `curl -fsS https://<host>/healthz`.
- Sign in. The radar shows the same items and conversations as before.
- Refresh. A run starts in the runtime namespace recorded in step 3 and the radar
  reloads when it ends; `kubectl --kubeconfig $KC get ns gofer $RUNTIME_NS
  --show-labels` shows Pod Security `restricted` on both (on one an administrator
  named, if its administrator labelled it).
- Ask something in Discuss that makes the model check out a repository, so a run
  uses its scratch space.
- Comment on something of your own, if commenting is on.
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

There is no final snapshot: the restore point is the newest snapshot in the snapshot
group, and everything written after it is lost. And a cluster you cannot reach may
still be running: during an outage of the region or of Azure's control plane, the old
gofer may still serve, or restart with its scheduled refresh, when it comes back.
Production's GitHub apps go to the new gofer only once the old one cannot run.

1. Take every value from your notes and your secret manager, not from step 1's
   commands.
2. Confirm the old gofer cannot run: stop its cluster if it still exists, rather
   than deleting it, so its disk and address stay until the replacement is checked.
   `az aks stop --subscription <subscription> -g <old-group> -n <old-cluster>` stops
   it, and `az aks show --subscription <subscription> -g <old-group> -n
   <old-cluster> --query powerState.code -o tsv` then says `Stopped`; or the cluster
   or its resource group is gone.
3. Build the new generation as in step 2. Once step 2 here is confirmed, give
   `gofer-secrets` production's GitHub apps from the start, with no test app, and
   create `gofer-config` before the first deploy with production's
   `GITHUB_CLIENT_KIND` (or no ConfigMap, if `<settings.json>` has none). Until then,
   build on the test GitHub App exactly as for a rehearsal.
4. Find the newest snapshot with the `az snapshot list` lookup in step 3, bring it
   into the new cluster as described there, and deploy for the temporary hostname
   with `deploy_gofer`: `<hand-set.json>` with production's apps, `<rehearsal.json>`
   with the test app. Install the model gateway if it ran one. Check it as in step 3;
   with production's apps, signing in waits for the real hostname.
5. If it ran on the test app, once step 2 here is confirmed: stop it and let its runs
   drain as at the start of step 4, and delete the test app. Then run the lookup
   again: the old gofer may have taken backups while you rehearsed, and the newest
   one is the restore point. Bring it in as a new VolumeSnapshot, switch the secrets
   and settings, and `make restore` it, as in step 4's cutover. Nothing written on
   the test app is kept.
6. Resume step 4 at moving the hostname. If the old address still exists (only the
   cluster was lost), take the label off it as shown; if its resource group is gone,
   the label is free, so only give it to the new address. Then deploy for the real
   hostname, check the settings, and schedule backups as in step 4.
7. Check as in step 5, then delete the old cluster if it is only stopped.

## Rehearsing without a cutover

Steps 2 and 3, then deleting the test app and running `make delete-aks` on the new
generation, prove the recipe and the backups without touching what serves users. Do
it now and then, and after any change to `create-aks`, AEI's install, or gofer's
deploy.
