# Backup and restore

gofer's web tier keeps all of its durable state in one SQLite database,
`/var/lib/gofer/gofer.db`, on the PersistentVolumeClaim **`data-gofer-0`** in the
`gofer` namespace (see [ADR 0004](adr/0004-sqlite-persistent-storage.md)). It holds
sessions, the worklist with its conversation threads, and users' delegated provider
tokens, which are encrypted.

Recovering gofer needs three things, kept in different places:

| What | Where it lives | How it is protected |
| --- | --- | --- |
| The data volume | PVC `data-gofer-0` | reclaim policy `Retain` (set by `make deploy`), scheduled CSI snapshots (`make backup-apply`) |
| The token-encryption key | `VAULT_ENCRYPTION_KEY` in the `gofer-secrets` Secret | a copy in your secret manager, outside the cluster |
| The deployment's settings | `gofer-config` (`BASE_URL`, `ALLOWED_GITHUB_LOGINS`, …) and the other `gofer-secrets` keys | wherever you keep per-environment configuration; not in this repository |

Everything here is cluster-agnostic: which cloud, account, region or resource group
holds a disk or a snapshot is decided by the cluster's storage and snapshot classes,
which the cluster's administrator owns. The make targets take those names as
parameters.

kind has no snapshot support, so the snapshot and restore targets do not work on the
development cluster.

**Status.** Rehearsed on AKS with the Azure Disk CSI driver, against a live gofer:
`backup-apply`, an on-demand `snapshot` (ready in about 15 seconds), pruning
(including the stored snapshot itself), a full `restore` (about 40 seconds, gofer down
for about 25) and [going back](#going-back-to-the-previous-volume) to the previous
volume. [Restoring into a new cluster](#restoring-into-a-new-cluster-or-namespace) was
rehearsed too: a stored snapshot bound into a freshly created cluster through a
pre-provisioned VolumeSnapshotContent, `data-gofer-0` created from it, then
`make deploy`; gofer reopened the database with the same key ID and every item,
thread and stored token intact. The new cluster's identity needed the same snapshot
role as the old one. Rehearse a restore on your own cluster before relying on it.

The additional restore preflight, backup-pause, and failure-recovery safeguards are
covered by fake-kubectl tests; they have not yet been re-rehearsed against a live
cluster.

The scheduled job's cleanup of failed snapshots is covered by unit tests against a
fake API server and by an opt-in check against a real snapshot controller and CSI
driver (kind with csi-driver-host-path; see
`internal/snapshot/kind_integration_test.go`): conditional writes, pruning with the
stored snapshot, a failed snapshot cleaned up by its run, and a snapshot that never
finishes left in place and then pruned. It has not yet been rehearsed on AKS.

## Protection that needs no setup

`make deploy` sets the data volume's reclaim policy to **`Retain`**
(`DATA_RECLAIM_POLICY`). Storage classes usually default to `Delete`, which destroys
the disk when its claim goes; with `Retain`, deleting the claim or the whole `gofer`
namespace leaves the disk, as a `Released` PersistentVolume you can bind again (see
[Going back](#going-back-to-the-previous-volume)). `make dev-up` uses `Delete`, so
`make dev-down` leaves nothing behind on kind.

Scaling the StatefulSet to zero, deleting it, deleting the pod, and
`kubectl rollout restart` never touch the claim.

## The encryption key

`VAULT_ENCRYPTION_KEY` is not on the volume, so a volume snapshot does not contain
it. Store a copy wherever you keep other long-lived secrets (a cloud key vault, a
password manager), outside the cluster:

```sh
kubectl -n gofer get secret gofer-secrets -o jsonpath='{.data.VAULT_ENCRYPTION_KEY}' | base64 -d
```

Keeping the key apart from the volume backups is deliberate: a leaked snapshot then
exposes no provider tokens.

**If the key is lost** and the volume is restored, sessions and the worklist come
back intact, but every stored provider token is unreadable. gofer cannot fetch from
GitHub on a user's behalf until that user signs out and in again, which replaces
their stored token under the new key. Nothing else is lost. Set a new key with
`openssl rand -base64 32`.

`SESSION_SECRET` matters less: if it changes, existing cookies stop verifying and
everyone signs in again. Back up the whole `gofer-secrets` Secret if you want a
restore to be invisible to users.

## Scheduled snapshots

### 1. A VolumeSnapshotClass (cluster administrator, once)

The cluster needs CSI snapshot support (the `volumesnapshots` CRD and the snapshot
controller; managed Kubernetes services usually install both) and a
`VolumeSnapshotClass` for the driver behind the data volume. The class decides where
snapshots are stored, so it is per-cluster configuration and is not in this
repository. Two settings matter:

- **`deletionPolicy: Retain`**, so that deleting the gofer namespace, or a
  VolumeSnapshot object by mistake, keeps the stored snapshot. `make backup-apply`
  warns if the class says `Delete`. Pruning still frees storage: it switches each
  snapshot it removes to `Delete` first.
- **Where snapshots are stored.** Put them somewhere that outlives the cluster. On
  managed clusters, the default is often a resource group or project the cluster owns
  and that is deleted along with it.

For example, on AKS with the Azure Disk CSI driver (fill in the placeholder):

```yaml
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshotClass
metadata:
  name: gofer-snapshots
driver: disk.csi.azure.com
deletionPolicy: Retain
parameters:
  incremental: "true"
  # A resource group that is NOT the cluster's node resource group (MC_...), which is
  # deleted with the cluster.
  resourceGroup: <resource-group>
```

The managed Azure Disk CSI driver acts as the cluster's own managed identity
(`az aks show -g <cluster-group> -n <cluster> --query "identity.principalId || values(identity.userAssignedIdentities)[0].principalId"`,
which covers a system-assigned and a user-assigned identity). Give it
the built-in **Disk Snapshot Contributor** role on that resource group, which allows
creating, reading and deleting snapshots there and nothing else:

```sh
az role assignment create --assignee-object-id <principal-id> --assignee-principal-type ServicePrincipal \
  --role "Disk Snapshot Contributor" --scope "$(az group show -n <resource-group> --query id -o tsv)"
```

### 2. Schedule snapshots

```sh
make backup-apply KUBECONFIG=<file> SNAPSHOT_CLASS=<class> \
    [SNAPSHOT_SCHEDULE="0 */6 * * *"] [SNAPSHOT_KEEP=28]
```

This installs the `gofer-snapshot` CronJob (`deploy/k8s/backup`). It runs
`/snapshot`, a second binary in the web image, on the schedule (cron syntax, UTC).
Each run takes a VolumeSnapshot of `data-gofer-0` named `data-gofer-0-<UTC time>`,
waits until it is ready to use, and then deletes the oldest beyond the newest
`SNAPSHOT_KEEP` usable ones. The defaults keep a week of six-hourly snapshots.

- A run whose snapshot is not ready within ten minutes (`SNAPSHOT_WAIT`) fails the
  job and prunes no usable snapshot, so a broken backup never deletes good ones.
  Watch for failed jobs with `kubectl -n gofer get jobs`.
- Failed snapshots are deleted, with their stored content. An error alone is not a
  failure: the snapshot controller records its latest attempt in `status.error`,
  keeps retrying, and clears the error once an attempt succeeds. So a run keeps
  waiting through errors, and a snapshot counts as failed only once its current
  error has lasted `SNAPSHOT_WAIT`, timed from `status.error.time` (which the
  controller keeps while the message stays the same), or once it is still erroring
  24 hours after it was created (in case a driver's message changes on every
  attempt, which restarts that clock). A snapshot the storage system has already
  taken (`status.creationTime` is set) does not count as failed while it still has
  its own VolumeSnapshotContent: a driver that copies the data in the background
  reports success before the snapshot is ready, and the controller keeps the earlier
  error until it is, so such a snapshot is treated as slow (below). If its content
  has gone or belongs to another snapshot (the controller then marks a once ready
  snapshot unready but keeps its creation time), it has no storage of its own left
  and counts as failed like any other. Every run, successful or not, deletes the
  labeled snapshots that have failed, even when its own snapshot could not be
  created (a full VolumeSnapshot quota, say). A run's own snapshot rarely qualifies
  by the time the run ends, since its error appeared during the run, so a backup
  that fails is usually deleted by the next run.

  This matters because the snapshot controller treats any not-ready snapshot as
  still reading `data-gofer-0` and keeps the claim's `pvc-as-source-protection`
  finalizer, so a failed snapshot left in place would block
  [restore](#restore-from-a-snapshot). Deleting failed snapshots never lowers the
  count of usable ones, and a snapshot someone is already deleting is left to that
  deletion (its storage keeps whatever policy it had). Each step is conditional on
  what the job checked: it deletes a snapshot only if it is still the labeled object
  it listed, switches a content to `Delete` only if the content belongs to that
  snapshot and has not changed since it was read, and deletes only the version of
  the snapshot it checked. If anything changed in between (the snapshot became
  ready, say), the snapshot is kept and its content gets its policy back, unless the
  snapshot is meanwhile being deleted by someone else (another backup job, say): a
  content's policy is never changed while its snapshot is being deleted, in either
  direction. When a request fails without a definite answer, the job reads the
  objects again to see what happened before undoing anything; if it cannot tell, the
  job fails and says which content to check. Once a deletion has made its first
  change, it runs to the end even if the job is being stopped: up to ten seconds to
  finish its writes, then, if they did not go through, a fresh ten seconds to read
  back what happened and undo. Each attempt decides on one reading of the snapshot
  and its content and acts on that same content; when the snapshot changes under it
  (the snapshot controller itself updates it once its content's policy is `Delete`),
  the attempt starts again from a fresh read. A change the API server rejects (by
  a validation rule or an admission policy, say) fails the job rather than passing
  silently. One window cannot be closed: the snapshot controller creates a
  VolumeSnapshotContent and records it on the snapshot in two separate writes, so a
  content can turn up for a snapshot that had none just before the job deletes it.
  The job then leaves that content as it is (it may hold a backup someone repaired)
  and logs a warning naming it (`left behind`), so an operator can keep or discard
  it: see [A content left behind](#a-content-left-behind).
- A snapshot that is merely slow (not ready after ten minutes, with no error or
  already taken and still copying) is left in
  place: it may still finish and be a good backup. If it later fails, a run deletes it
  once it counts as failed; if it finishes, it counts like any other. One that stays unready and
  error-free indefinitely is only removed once it is older than the newest
  `SNAPSHOT_KEEP` usable ones, so if restore reports it as unfinished, inspect it
  (`kubectl -n gofer describe volumesnapshot <name>`) rather than waiting.
- Pruning only touches snapshots of `data-gofer-0` that the job labeled. Snapshots
  you make by hand are never pruned or deleted, even if they fail.
- The job uses its own ServiceAccount, `gofer-snapshotter`: it can create, read,
  list and delete VolumeSnapshots in the `gofer` namespace, and read and patch
  VolumeSnapshotContents (cluster-scoped), which pruning needs. The web tier gains no
  rights.
- `make deploy` keeps the job on the image it deploys. Re-run `backup-apply` to
  change the class, schedule or retention.

Take one now, for instance before an upgrade, and list them:

```sh
make snapshot  KUBECONFIG=<file>
make snapshots KUBECONFIG=<file>
```

`make snapshot` refuses to start while a backup job is unfinished (no `Complete` or
`Failed` condition yet, including one waiting for its pod or a retry), or if it cannot
list the jobs to check: a job created from the CronJob bypasses its
`concurrencyPolicy: Forbid`.

`make backup-down` stops the schedule and keeps every snapshot.

## Why a snapshot of the live database is safe

A CSI snapshot of one volume is a point-in-time image of the whole disk, which is
what the disk would contain if the node lost power at that instant. SQLite is built
to recover from exactly that:

- The database, its write-ahead log (`gofer.db-wal`) and its index (`gofer.db-shm`)
  are on the same volume, so the snapshot captures them together.
- gofer runs SQLite in WAL mode with `synchronous=FULL`: every committed
  transaction has been fsynced to the WAL before the write returns to the caller.
- On the next open, SQLite replays the WAL. Committed transactions are present; a
  transaction in flight at the snapshot instant is absent, as a whole.

So a snapshot restores to the last transaction committed before it was taken. No
quiescing, freeze hook or `sqlite3 .backup` step is required, which is as well: the
image is distroless and has no shell to run one in.

This reasoning needs the snapshot to be atomic across the volume. That holds for a
single CSI disk snapshot. It does **not** hold for a file-by-file copy of a live
volume (see Velero's file-system backup, below).

If you want a snapshot with an empty WAL, scale gofer to zero first: shutdown
checkpoints the WAL into `gofer.db`. It is never required.

## Restore from a snapshot

```sh
make snapshots KUBECONFIG=<file>                                   # pick one
make restore   KUBECONFIG=<file> SNAPSHOT=<name>                   # prints the plan
make restore   KUBECONFIG=<file> SNAPSHOT=<name> CONFIRM=<name>    # does it
```

Without `CONFIRM` repeating the snapshot name, `restore` prints what it would do and
changes nothing. The confirmed restore uses Bash and `jq` (`hack/restore/restore.sh`).
Before stopping the app it fetches and validates the replacement claim, temporarily
suspends the backup CronJob if it was enabled, and checks for unfinished backup Jobs,
unready snapshots of the source claim, and the snapshot-source protection finalizer.
A failed API read or invalid claim aborts rather than continuing with an empty file.

Existing Jobs are not cancelled by suspending a CronJob. If one is still pending or
running, let it finish and retry. A failed backup Job usually leaves its unready
snapshot behind: one still retrying an error is deleted by a later run once it
counts as failed, and one that is only slow is left to finish. A snapshot taken by
hand is never cleaned up for you. Wait for such a snapshot to become ready, or, if
it has failed, let a later backup run delete it (or delete it yourself) before
retrying. **Do not remove PVC protection
finalizers manually.** The snapshot controller must release the source claim.
These checks include manual backup Jobs and unlabelled source snapshots, and are
repeated after shutdown. Do not start another restore, deployment, or manual
snapshot concurrently with this procedure.

Once the preflight succeeds, restore:

1. sets the current volume's reclaim policy to `Retain`, so it survives the swap;
2. scales gofer to zero and waits for the pod to go (the volume is ReadWriteOnce);
3. deletes the claim `data-gofer-0` and creates it again, with the same name,
   labels, storage class and access mode, from the snapshot. The deletion is
   conditioned on the claim's UID and resourceVersion from the final check, so a
   claim changed after that check (for example, resized) is not deleted. The new
   claim requests the snapshot's `restoreSize`, the size every CSI driver can
   restore (some, such as Dell Unity, reject any other). Without a usable
   `restoreSize` (absent or `0`) it requests the current claim's size;
4. scales gofer back to one; the StatefulSet adopts the restored claim;
5. sets the restored volume to `DATA_RECLAIM_POLICY` and prints the old volume's
   name, with how to delete it or go back to it;
6. if the claim was expanded after the snapshot was taken, expands the bound,
   restored claim back to its previous request (unless someone already raised it
   further; the patch is conditioned on the claim's resourceVersion), then waits up
   to `EXPAND_TIMEOUT` (whole seconds, 300s by default; each read is bounded by the
   time left) for its `status.capacity` to reach that size. Some drivers grow a
   disk only while it is detached, and the claim's capacity changes only after the
   node grows the filesystem, which for such a volume happens when gofer mounts it
   again. If the capacity falls short, restore exits nonzero, reports the claim's
   and the volume's capacity, and prints how to finish: if the volume (PV) has
   grown, or the claim shows `FileSystemResizePending`, restart gofer; otherwise
   stop gofer, wait for the *volume's* capacity (not the claim's) or that
   condition, start gofer, and check the claim's capacity.

Sizes are Kubernetes quantities in any valid spelling (`4Gi`, `+4Gi`, `4.Gi`,
`4e9`, `1E`, `1Ei`, ...); an unreadable size stops the restore before anything
changes. So does a snapshot smaller than the claim when the claim's storage class
does not set `allowVolumeExpansion: true`, or the operator may not patch the claim,
since restoring it would shrink the claim.
The claim's storage request is also rechecked before and after shutdown: a resize
during the restore stops it before the claim is deleted, and gofer is restarted on
the unchanged claim.

Pod and PVC deletion each have a bounded wait (`RESTORE_TIMEOUT=120s` by default);
a pod-deletion timeout is an error, not permission to delete its claim anyway.
The original backup-schedule state is restored after success or a failure before
claim deletion. An already-suspended schedule stays suspended; a missing CronJob is
allowed for manually created snapshots. If shutdown or the second preflight fails
before deletion is attempted, gofer's previous replica count is restored too.

Failure handling distinguishes replacement/startup from post-restore finalization:

- **Before a restored rollout is confirmed:** failed PVC deletion, replacement
  creation, startup, or rollout leaves backups suspended and prints the retained old
  PV and recovery guidance. The message distinguishes an unconfirmed replacement
  from a successfully created claim whose rollout is not yet confirmed. A failed
  DELETE response can still mean the claim is terminating, or that the DELETE
  commits later, so cleanup restarts the original app only if the claim is still
  live at a resourceVersion other than the one the DELETE required (which it can
  then never match). Otherwise it never starts the StatefulSet against a possibly
  missing claim. Inspect the PVC, pod and rollout; follow [Going
  back](#going-back-to-the-previous-volume) where necessary. Resume backups using
  the printed, cluster-qualified command only after recovery.
- **After the restored rollout succeeds:** a later PVC read, reclaim-policy,
  expansion error, or expansion that has not reached its capacity in time is
  reported as incomplete finalization, not failed application recovery. The command
  still exits nonzero, but does not stop or roll back the restored app and restores
  the prior backup-schedule state. Verify and repair the restored PV's requested
  reclaim policy (and, if it was to be expanded, the claim's storage request); do
  not repeat the restore solely to repair volume protection. If resuming backups
  also fails, that is reported separately with a manual resume command. An
  already-paused or absent CronJob remains untouched.

The script never force-removes storage finalizers or deletes an unfinished snapshot
on your behalf, and this restore preflight stays strict. Cleaning up failed backup
snapshots is the scheduled backup's job (see [Scheduled snapshots](#scheduled-snapshots)),
so a failed backup no longer blocks restore indefinitely, but how long it does is not
bounded. Restore can go ahead only once all of these have happened:

- the snapshot counts as failed (a snapshot still retrying an error does not yet);
- a backup run has requested its deletion;
- its finalizers have cleared, so it is gone from `kubectl -n gofer get volumesnapshots`
  (until then it still shows as unready);
- the snapshot controller has removed the claim's `pvc-as-source-protection`
  finalizer.

If one of these stalls, look at the snapshot and the controller's events rather than
working around the preflight.

The restore operator needs read access to Jobs and VolumeSnapshots and get/patch
access to the backup CronJob, in addition to the existing PVC/PV/StatefulSet rights,
and, when the claim must be expanded after restore, read access to StorageClasses
and patch access to the claim (checked with `kubectl auth can-i` before anything
changes).
Failure-injection tests run with `go test ./hack/restore` (also part of `go test ./...`)
using a fake kubectl; they require `make`, Bash, and `jq`, and never access a cluster.
The child process uses a minimal environment and pinned Make configuration so exported
deployment settings, Make includes/overrides, and shell startup hooks cannot alter it.

**Before restoring, check the encryption key.** `VAULT_ENCRYPTION_KEY` in
`gofer-secrets` must be the key in use when the snapshot was taken. If the Secret was
recreated since, put the backed-up key back first:

```sh
kubectl -n gofer patch secret gofer-secrets --type=merge \
  -p '{"stringData":{"VAULT_ENCRYPTION_KEY":"<the backed-up key>"}}'
```

**Verify** after the restore:

```sh
kubectl -n gofer logs gofer-0 | grep -E 'persistent storage enabled|storage error'
```

Expect `persistent storage enabled`, with the same `vault_key_id` as before, and no
`storage error`. Then load the landing page: you are still signed in if your session
predates the snapshot, and the worklist and threads are as of the snapshot. Trigger a
refresh to confirm the stored GitHub token still opens; a failure there with
everything else intact means the encryption key does not match.

**What a restore rolls back:** everything written after the snapshot. Users who
signed in after it are signed out. Worklist items come back on the next refresh;
conversation turns after the snapshot are gone.

**GitHub App tokens after a restore** (`GITHUB_CLIENT_KIND=github-app`, ADR 0007).
A GitHub App's refresh tokens work once, and gofer refreshes each user's token every
few hours. So a restored database usually holds, for an active user, a refresh token
that was already spent after the snapshot was taken, while the newer pair, and the
user's grant to the app, are still valid at GitHub. What follows:

- That user's next refresh fails with `bad_refresh_token`. gofer deletes the stored
  credential and asks them to sign in again: the landing page shows the prompt, and a
  Discuss turn posts a "sign in again to reconnect" notice instead of an answer.
  Nothing else is lost; their worklist and threads stay.
- A user who signs out before signing in again is told that gofer could not confirm
  GitHub revoked its access, because logout cannot revoke the grant with a spent
  token. The response links to GitHub's Authorized GitHub Apps settings
  (`https://github.com/settings/apps/authorizations`), where they can revoke gofer
  themselves.

Tokens from a classic OAuth app (`GITHUB_CLIENT_KIND=oauth-app`) never expire and are
never refreshed, so a restore does not affect them.

**Sign-outs after the snapshot are undone locally.** A user who signed out after the
snapshot was taken has their stored credential back. If GitHub confirmed the
revocation at the time, that token is dead: its first use is refused, confirmed with
GitHub, and the credential deleted. If their sign-out reported revocation as
unconfirmed, the restored credential may still work. Ask those users to revoke gofer
in GitHub's settings, or to sign in and out again.

### Going back to the previous volume

The old volume is kept as a `Released` PersistentVolume (`restore` prints its name).
To return to it, bind a new `data-gofer-0` to it explicitly:

```sh
OLD=<the old volume's name>
kubectl -n gofer scale statefulset/gofer --replicas=0
kubectl -n gofer wait --for=delete pod/gofer-0 --timeout=120s
NEW=$(kubectl -n gofer get pvc data-gofer-0 -o jsonpath='{.spec.volumeName}')
kubectl patch pv "$NEW" -p '{"spec":{"persistentVolumeReclaimPolicy":"Retain"}}'   # or Delete to discard it
kubectl -n gofer delete pvc data-gofer-0
kubectl patch pv "$OLD" --type=json -p '[{"op":"remove","path":"/spec/claimRef"}]'
kubectl apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: data-gofer-0
  namespace: gofer
  labels:
    app.kubernetes.io/name: gofer
spec:
  accessModes: ["ReadWriteOnce"]
  storageClassName: $(kubectl get pv "$OLD" -o jsonpath='{.spec.storageClassName}')
  volumeName: $OLD
  resources:
    requests:
      storage: $(kubectl get pv "$OLD" -o jsonpath='{.spec.capacity.storage}')
EOF
kubectl -n gofer scale statefulset/gofer --replicas=1
```

Once you are happy with whichever volume is in use, delete the other one, and its
disk, by setting its reclaim policy to `Delete`:

```sh
kubectl patch pv <volume> -p '{"spec":{"persistentVolumeReclaimPolicy":"Delete"}}'
```

### Restoring into a new cluster or namespace

`make restore` replaces an existing claim. For a new cluster, or after the `gofer`
namespace was deleted, the claim has to exist before gofer is deployed, or the
StatefulSet creates an empty one:

1. Create the namespace and `gofer-secrets`, with the backed-up
   `VAULT_ENCRYPTION_KEY`.
2. Make the snapshot visible there: create a pre-provisioned VolumeSnapshotContent
   from the stored snapshot's handle (on AKS, the Azure snapshot's resource ID; in
   the same cluster, the retained content's `status.snapshotHandle`). A content the
   snapshot controller created for another VolumeSnapshot cannot be bound to a new
   one, even after that VolumeSnapshot is gone: the controller refuses it as
   `SnapshotContentMismatch` ("dynamically provisioned while expecting a
   pre-provisioned one"), also if its `volumeSnapshotRef` is edited.

   ```yaml
   apiVersion: snapshot.storage.k8s.io/v1
   kind: VolumeSnapshotContent
   metadata:
     name: gofer-restore
   spec:
     driver: <csi-driver>
     deletionPolicy: Retain
     source:
       snapshotHandle: <stored-snapshot-handle>
     volumeSnapshotRef:
       name: gofer-restore
       namespace: gofer
   ---
   apiVersion: snapshot.storage.k8s.io/v1
   kind: VolumeSnapshot
   metadata:
     name: gofer-restore
     namespace: gofer
   spec:
     source:
       volumeSnapshotContentName: gofer-restore
   ```

3. Create `data-gofer-0` from it: a claim like the one `restore` creates, with
   `dataSource` naming the VolumeSnapshot and a storage request equal to its
   `restoreSize` (some CSI drivers reject any other size). If the snapshot reports
   no `restoreSize`, or `0`, request the size of the volume it was taken from
   instead (its claim's recorded request). Expand the claim once it is bound if you
   need more.
4. Deploy gofer (`make deploy`). The StatefulSet adopts the claim.

To move a running gofer onto a new cluster this way, with a rehearsal and a cutover,
see [rebuild.md](rebuild.md).

### A content left behind

The scheduled job can log that a VolumeSnapshotContent for a snapshot it deleted was
`left behind` (see [Scheduled snapshots](#scheduled-snapshots)). Its stored snapshot
is still there, but two things make it different from other contents:

- the snapshot controller will not bind it to a new VolumeSnapshot (see step 2
  above), so keeping it means importing its handle into a new content;
- it turned up after its VolumeSnapshot was deleted, so the controller never marked
  it with `snapshot.storage.kubernetes.io/volumesnapshot-being-deleted`. That is the
  marker the controller sets on a content whose VolumeSnapshot is deleted, and the
  CSI driver's sidecar acts on a content being deleted only when it is there.
  Without it, deleting the content leaves it stuck terminating, and its stored
  snapshot is not deleted even at `Delete`. The steps below add it by hand.

1. Check it, and note its driver and its stored snapshot's handle:

   ```sh
   kubectl get volumesnapshotcontent <content> -o jsonpath=\
   '{.spec.driver} {.status.snapshotHandle} {.spec.deletionPolicy} deleting={.metadata.deletionTimestamp}{"\n"}'
   ```

   Go on only if the handle is set and `deleting=` is empty (a deletion someone
   already started is theirs to finish). If the policy says `Delete`, set it to
   `Retain` first, so nothing below can remove the stored snapshot by accident:

   ```sh
   kubectl patch volumesnapshotcontent <content> --type merge -p '{"spec":{"deletionPolicy":"Retain"}}'
   ```

2. To keep it, import the handle: create a pre-provisioned VolumeSnapshotContent and
   a VolumeSnapshot from that driver and handle, as in step 2 of
   [Restoring into a new cluster or namespace](#restoring-into-a-new-cluster-or-namespace),
   under a new name such as `gofer-recovered` (`deletionPolicy: Retain`), and wait
   until it is ready:

   ```sh
   kubectl -n gofer wait volumesnapshot/gofer-recovered --for=jsonpath='{.status.readyToUse}'=true --timeout=2m
   ```

   Then check the old content still says `Retain` (step 1), and remove only its
   object: the stored snapshot now belongs to `gofer-recovered`.

   ```sh
   kubectl annotate --overwrite volumesnapshotcontent <content> snapshot.storage.kubernetes.io/volumesnapshot-being-deleted=yes
   kubectl delete volumesnapshotcontent <content> --timeout=60s
   ```

   The new VolumeSnapshot carries none of the job's labels, so the job never prunes
   it; delete it yourself, with its content set to `Delete`, when it is no longer
   needed.

3. To discard it instead, set it to `Delete`, mark it, and delete it. Deleting a
   content at `Retain`, or one without the marker, leaves the stored snapshot behind.

   ```sh
   kubectl patch volumesnapshotcontent <content> --type merge -p '{"spec":{"deletionPolicy":"Delete"}}'
   kubectl annotate --overwrite volumesnapshotcontent <content> snapshot.storage.kubernetes.io/volumesnapshot-being-deleted=yes
   kubectl delete volumesnapshotcontent <content> --timeout=60s
   ```

   Never do this to a content whose handle a recovered content (step 2) also uses:
   both point to the same stored snapshot, and `Delete` removes it.

If a `kubectl delete` above times out, the content is still terminating: look at its
events and at the CSI driver's snapshotter sidecar logs rather than removing its
finalizer, which would forget the stored snapshot instead of deleting it. After a
discard, confirm in the storage system that the stored snapshot is gone.

If a discard (step 3) times out and the stored snapshot is still there, discard it
through a VolumeSnapshot instead. That path does not depend on the marker, because
the controller sets it itself when the VolumeSnapshot is deleted:

1. Set the stuck content back to `Retain`, so only the import below can delete the
   stored snapshot:

   ```sh
   kubectl patch volumesnapshotcontent <content> --type merge -p '{"spec":{"deletionPolicy":"Retain"}}'
   ```

2. Import the handle as in the keep route above, under a new name such as
   `gofer-discard`, but with `deletionPolicy: Delete`, and wait until it is ready.
3. Delete the VolumeSnapshot. The controller deletes its content and the driver
   deletes the stored snapshot:

   ```sh
   kubectl -n gofer delete volumesnapshot gofer-discard --timeout=60s
   ```

The old content object can stay terminating after this. At `Retain`, with its stored
snapshot gone, it holds nothing; leave its finalizer alone and find out from the
sidecar logs why it is stuck.

These steps were rehearsed on kind with csi-driver-host-path (external-snapshotter
v8.7.0 manifests), on a content stripped of the marker the way one left behind lacks
it. Binding it directly failed with `SnapshotContentMismatch`. Setting it to `Delete`
and deleting it without the marker left it stuck terminating with the stored
snapshot intact. With the marker, the keep route restored a claim with its data
intact after the old object was removed, and the discard route removed the content
and made the driver delete the stored snapshot. The fallback was rehearsed on the
stuck content: once it was set back to `Retain`, importing its handle at `Delete` and
deleting that VolumeSnapshot made the driver delete the stored snapshot.

## Velero: the whole-namespace alternative

[Velero](https://velero.io) backs up the namespace's objects (the StatefulSet,
ConfigMap, Service, the `gofer-secrets` Secret, the claim) together with the volume
data, on a schedule, to object storage. It suits disaster recovery and moving
between clusters.

```sh
velero backup create gofer-20261113 --include-namespaces gofer --snapshot-move-data
velero restore create --from-backup gofer-20261113
```

Three things to get right:

- **Use CSI snapshots for the volume**, which is what Velero does for CSI volumes
  when its CSI support is enabled; `--snapshot-move-data` additionally copies the
  snapshot's contents to object storage, so the backup survives the loss of the
  cluster's region or subscription. The safety argument is the one above.
- **Do not use file-system backup (Kopia/Restic pod volume backup) on the running
  pod.** It copies `gofer.db` and `gofer.db-wal` one after the other while they
  change, which can pair a database file with a WAL from a different moment. If
  file-system backup is all you have, scale gofer to zero for the backup. A
  pre-backup hook cannot fix it, because the image has no shell.
- **The backup contains `gofer-secrets`**, including `VAULT_ENCRYPTION_KEY` next to
  the data it protects. That is convenient for restore and removes the separation
  described under "The encryption key". Encrypt the backup storage location, or
  exclude Secrets (`--exclude-resources secrets`) and restore the key from your
  secret manager.

The AEI side (`aei-system`, the `AgentApp`'s provider class, the signing key) is not
in the `gofer` namespace and is not covered by a gofer backup.

## Things that delete the data

- Deleting the claim `data-gofer-0` or the `gofer` namespace while the volume's
  reclaim policy is `Delete`. `make deploy` sets `Retain`; `make dev-up` sets
  `Delete`, and `make dev-down` deletes the namespace.
- Setting a retained volume to `Delete`, which is how you delete one on purpose.
- Pruning, for snapshots beyond `SNAPSHOT_KEEP`.
