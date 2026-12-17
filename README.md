# gofer

A lean, secure GitHub **worklist management** backend in Go: it authenticates a
user via a trusted OAuth2 identity provider, retrieves and persists their GitHub
work (issues, PRs, reviews), decorates each item with agent-derived metadata
(relevance, impact, engagement, urgency → rank), and renders the user's work
ordered by that metadata.

> **Agent runs execute on AEI.** gofer is a complete, opinionated application stack
> for its mission (manage GitHub work) with the agent-runtime layer factored out behind
> a single seam (`ingest.Dispatcher`). The selected backend is the
> [Agent Execution Interface](https://github.com/jackfrancis/agent-execution-interface)
> (`internal/runtime/aei`): the web tier dispatches each run to a pre-installed AEI
> control plane, which launches gofer's runtime image on whatever substrate the app's
> provider class names. gofer therefore needs AEI on the cluster; it does not run
> standalone. The backend contract is documented in `internal/runtime`.

> **Project context & design:** [AGENTS.md](AGENTS.md).

## The socket: where the agent runtime slots in

gofer builds the full *intent* of every agent action (a `RunSpec`) and hands it to a
`Dispatcher`. Swapping backends changes one wiring line in `cmd/server` and nothing in
gofer's interfaces:

| Concern | gofer (unchanged by the backend) | AEI backend |
| --- | --- | --- |
| Dispatch a run (`ingest.Dispatcher`) | constructs the `RunSpec` | `internal/runtime/aei` POSTs it to the aei-controller, authenticating with a ServiceAccount token projected into the web pod for AEI's `aei-dispatch` audience |
| The agent WORKLOAD (`internal/agent`) | fetch GitHub, enrich, rank, converse | `cmd/runtime` runs it per run, out-of-process, in the runtime image |
| Credential vend + write-back (`/agent/*`) | served by the web tier | the runtime calls them with its run credential |
| Run-credential mint/verify (`internal/identity`) | verify-only (public key) | AEI's control plane is the sole minter |
| Domain (worklist model, scoring, sort, GitHub client, LLM, UI, auth, sessions) | **fully implemented** | — |

`ingest.NoopDispatcher` (accept and drop every run) remains in `internal/ingest` as the
reference no-op implementation; the `gofer-clean` branch keeps the prototype in which
it was the wired default.

## Project layout

```
cmd/server/            web tier entrypoint (HTTP, UI); selects the backend
cmd/runtime/           agent runtime entrypoint (the image AEI launches per run)
cmd/snapshot/          scheduled data-volume snapshots (runs from the web image)
internal/runtime/      the backend contract (doc.go)
internal/runtime/aei/  the AEI backend: dispatcher + workload entrypoint
internal/config/       env configuration
internal/principal/    Principal{Kind, Subject, ActingUserID, Scopes}
internal/identity/     run-credential authority (Ed25519); web verifies, AEI mints
internal/vault/        delegated provider tokens; vended via internal/api credential broker
internal/ingest/       Dispatcher seam: turns actions into run requests
internal/agent/        agent-runtime WORKLOAD (the runtime runs it per run)
internal/worklist/     WorkItem + Metadata, Store + Ingestor seams, sort, scoring
internal/storage/      SQLite persistence for the web tier: worklist, encrypted vault, sessions
internal/{auth,authn,session,api,server,webui,github,llm,markdown,metrics}/
```

## Build & test

```sh
make build     # go build ./...
make test      # go test ./...
```

gofer consumes AEI's two stdlib-only SDK modules through `replace` directives in
`go.mod`, so it builds only with the AEI repository checked out **next to** this one:

```
<parent>/gofer
<parent>/agent-execution-interface
```

## Run on kind

Prerequisites: `kind`, `kubectl`, `jq`, `openssl`, and podman or docker (podman is
preferred when both are installed; kind supports no other node provider, so the kind
loop uses `KIND_ENGINE` and is unaffected by Apple's `container` CLI); a GitHub OAuth
app whose callback is `http://localhost:8080/auth/github/callback`.

1. Install AEI and a provider class on a kind cluster named `gofer`, from the AEI
   checkout. For the default class (`isolated`: agent-sandbox pods under gVisor):

   ```sh
   make dev-up KIND_CLUSTER=gofer PROVIDERS=agent-sandbox
   make install-agent-sandbox KIND_CLUSTER=gofer
   make install-gvisor KIND_CLUSTER=gofer
   ```

   For a lighter setup with no extra substrate, use `PROVIDERS=k8s-job` and skip the
   two installs, then pass `AGENT_PROVIDER_CLASS=k8s-job` below.

   On a current AEI, the class must also list gofer as a tenant and grant gofer's
   identity (see [AEI class tenant](#aei-class-tenant) and
   [AEI identity grant](#aei-identity-grant)); `dev-up` stops and prints what is
   missing. On kind you are the AEI administrator, so from the AEI checkout:

   ```sh
   make allow-tenant KIND_CLUSTER=gofer CLASS=isolated TENANT_NS=gofer TENANT_APP=gofer
   ```

   `CLASS` is the class gofer deploys with (`AGENT_PROVIDER_CLASS`): on the lighter
   path, `CLASS=k8s-job`.

2. Deploy gofer, from this checkout:

   ```sh
   export GITHUB_CLIENT_ID=... GITHUB_CLIENT_SECRET=...   # an OAuth app's; for a GitHub App see ADR 0007 (GITHUB_CLIENT_KIND)
   export AI_TOKEN=...          # optional: the chat-model token; unset = stub ranker, no Discuss
   make dev-up                  # AGENT_PROVIDER_CLASS defaults to "isolated"
   make dev-forward             # http://localhost:8080
   ```

   `dev-up` reads AEI's run-credential public key from the cluster, creates the
   `gofer-secrets` Secret, and applies the web app and its `AgentApp`. Override the
   chat models with `AI_CONNECTIONS` (see `deploy/k8s/base/configmap.yaml`).

   Optional: `make model-gateway-apply KUBE_CONTEXT=kind-gofer` puts agentgateway in
   front of the model. The gateway then holds the key and applies one request budget
   to every run (for example, a Review-all burst), and gofer holds no model key. Check
   it with `make model-gateway-check`, and undo it with `make model-gateway-down`.
   See [ADR 0008](docs/adr/0008-model-gateway.md).

After a code change to the workload only (`internal/agent`, `internal/llm`,
`internal/github`), `make kind-load-runtime` reloads the runtime image without
restarting the web pod.

Web-tier state (sessions, delegated tokens, the worklist and its threads) is durable:
the web tier is a single-replica StatefulSet with one SQLite database on a
PersistentVolume (`DATA_DIR`), and delegated tokens are encrypted at rest with
`VAULT_ENCRYPTION_KEY`, which `dev-up` generates into `gofer-secrets`. A pod restart
keeps logins and the worklist. See
[ADR 0004](docs/adr/0004-sqlite-persistent-storage.md) for the design.

Off kind, `make deploy` keeps the data disk even if its claim is deleted, and on a
cluster with CSI snapshot support `make backup-apply SNAPSHOT_CLASS=<class>` schedules
snapshots, with `make snapshot`, `make snapshots` and a guarded `make restore`. See
[docs/backup-restore.md](docs/backup-restore.md).

### Deploy to another cluster

`make dev-up` is the kind loop. To deploy to any other cluster, the way a CI job
would, push both images for the nodes' platform (log in to the registry first), then
pass a kubeconfig file. Neither step needs podman: `make deploy` uses only `kubectl`,
`jq`, `sed` and `openssl`, and `make push` builds with `CONTAINER_ENGINE`, which on
macOS defaults to Apple's [`container`](https://github.com/apple/container) CLI when it
is installed (`brew install container`, then `container system start
--enable-kernel-install` once, which also downloads its Linux kernel; Apple silicon and
macOS 26 or later). It keeps registry credentials in the macOS Keychain, so the first
push may show a Keychain access prompt: allow it, or the push fails with Keychain
error -128. Override the engine with `CONTAINER_ENGINE=podman` or `docker`.

```sh
make push IMAGE=ghcr.io/you/gofer:v1 RUNTIME_IMAGE=ghcr.io/you/gofer-runtime:v1 \
    PLATFORM=linux/amd64
make deploy KUBECONFIG=/path/to/kubeconfig \
    IMAGE=ghcr.io/you/gofer:v1 RUNTIME_IMAGE=ghcr.io/you/gofer-runtime:v1
```

Install AEI on that cluster first, with the same pattern from the AEI checkout
(`make push IMG=...`, then `make deploy KUBECONFIG=... IMG=... PROVIDERS=k8s-job`);
its `make public-key KUBECONFIG=...` prints the value for `MINT_PUBLIC_KEY`. Off
kind, pass `AGENT_PROVIDER_CLASS=k8s-job` here unless AEI's `isolated` class is
installed with a RuntimeClass the cluster has (`ISOLATION_CLASS` on the AEI side,
e.g. `kata-vm-isolation` on AKS; see the AKS example below).

`deploy` only applies: it does not create or manage the cluster, build or push
images (that is `make push`), or create secrets. It expects AEI installed, the `gofer-secrets` Secret in
place (template: `deploy/k8s/base/secret.example.yaml`), and both images pullable
by the cluster. It uses the kubeconfig's current context unless `KUBE_CONTEXT`
names another, and refuses to run without an explicit target. `dev-up` runs the
same apply step after its kind-specific setup. The other kubectl targets
(`dev-forward`, `dev-logs`, `dev-down`) accept `KUBECONFIG=` the same way.

#### AEI class tenant

From agent-execution-interface PR #41 on, an `AgentProviderClass` refuses every
namespace and app its `spec.tenants` does not list, whatever identity the run asks
for, and a class lists none until an administrator adds them. Without an entry for
gofer, AEI refuses every gofer run: the web pod turns Ready, but refreshes say they
were refused. An AEI administrator adds, on the class gofer dispatches to
(`AGENT_PROVIDER_CLASS`):

```yaml
spec:
  tenants:
    - namespace: gofer
      app: gofer
```

or, from an agent-execution-interface checkout, against the same cluster:

```sh
make allow-tenant KUBECONFIG=<file> CLASS=isolated TENANT_NS=gofer TENANT_APP=gofer
```

`allow-tenant` only adds, and AEI's own class installs never change an existing
class's tenants, so the entry survives later AEI deploys. An entry whose namespace or
app is `"*"` admits any; one with no app admits only the namespace's declarative
`AgentRun`s, never gofer. AEI also refuses a class that places runs in a protected
namespace or under a named ServiceAccount without the administrator's
`spec.placement` opt-in; AEI's `make preflight` reports that, and the default
`isolated` class needs none.

`deploy` and `dev-up` check the entry before they apply anything, with the identity
grant (`make aei-check`, `hack/aeicheck/grant.sh`), comparing whole strings as AEI
does, and print the entry and the `allow-tenant` command when it is missing. Against
an AEI from before tenants there is nothing to check.

#### AEI identity grant

From agent-execution-interface PR #32 on, AEI mints a run credential with an
audience, scopes or a subject only under an administrator's grant on the
`AgentProviderClass`, for the exact namespace and app that dispatches. gofer's runs
ask for all three (audience `gofer-agent`, scopes `signals:read` and
`metadata:write`, subject `github:<user id>`), so without a grant AEI refuses every
run: the web pod turns Ready, but refreshes say they were refused and nothing is
ever ingested. An AEI administrator adds, on the class gofer dispatches to
(`AGENT_PROVIDER_CLASS`):

```yaml
spec:
  identityGrants:
    - namespace: gofer
      app: gofer
      audiences: [gofer-agent]
      maxScopes: [signals:read, metadata:write]
      subjectPrefixes: ["github:"]
```

The prefix delegates to gofer the check that a run acts for a signed-in user, which
gofer makes at sign-in (`ALLOWED_GITHUB_LOGINS` narrows who that is). gofer dispatches
runs only for GitHub accounts (`ingest.GitHubSubject`: `github:` and the numeric
account ID): a Google or Microsoft session has no GitHub work to fetch, so it starts no
run and its radar offers GitHub sign-in (or, with GitHub sign-in disabled, says an
operator must enable it). An
administrator who wants AEI itself to bound the users can list exact `subjects`
(`github:<numeric id>`) instead; then only those users can start runs. When upgrading
AEI, install its CRDs, add the tenant entry and the grant, and only then upgrade the
controller: an upgraded controller refuses gofer's runs until both exist, and an entry
applied before the CRD knows the field is silently dropped. AEI's `make preflight`
lists the tenants and placements an upgraded controller would refuse for existing
apps and unfinished runs, but not identity grants: it can pass while AEI would refuse
every credential gofer's runs ask for. gofer's `make aei-check` checks both the
tenant and the grant; run it against the cluster before upgrading the controller.

`deploy` and `dev-up` check the grant before they apply anything (`make aei-check`,
`hack/aeicheck/grant.sh`). Against an AEI from before grants there is nothing to
check. Otherwise a missing grant, audience or scope, or subjects that cover no
subject gofer dispatches (none at all, only the workload-only `""`, a login such as
`github:octocat`, or other providers' principals), stops the deploy and prints the
entry to add; subjects that cover only some users (exact `github:<numeric id>`
entries, or a longer prefix of digits, never zero-padded) are a warning. Values are compared whole, as
AEI compares them, so an audience with a trailing newline (a YAML block scalar) does
not pass. With `AGENT_PROVIDER_CLASS` empty, the check finds the cluster default as
AEI does (the class annotated `agents.x-k8s.io/is-default-class: "true"`), judges
every class so marked from that one list, and needs only `list`. The
grant is keyed on the namespace the manifests deploy gofer to (`gofer`), so a
`KUBE_NS` naming any other is refused before anything else.

Such an AEI also stamps each run credential with the namespace and app it was
minted for, and gofer's agent plane refuses a token naming another origin, since
apps sharing AEI's signing key could be granted the same audience. The namespace is
the pod's own (`AGENT_ORIGIN_NAMESPACE`, set by the StatefulSet) and the app is
`AEI_APP`. A token naming no origin, from an AEI before grants, is still accepted;
once the cluster's AEI stamps origins, set `AGENT_REQUIRE_ORIGIN: "true"` on the live
`gofer-config` and restart `gofer-0` to refuse those too. Without
`AGENT_ORIGIN_NAMESPACE` (an image-only upgrade, `kubectl set image`, does not add it)
gofer cannot name its own origin, so it refuses every token that names one and logs a
warning at startup: against an AEI that stamps origins, apply the StatefulSet
(`make deploy`) before or with the new image.

#### Deploy permissions

Before it applies anything, `deploy` (and `dev-up`) checks that AEI serves its
dispatch listener: the `aei-controller` Service in `aei-system` must expose a port
named `dispatch` on TCP 8081, the port in `AEI_DISPATCH_ENDPOINT`. gofer dispatches
there with a ServiceAccount token projected for the `aei-dispatch` audience (which an
AEI from before agent-execution-interface 34d0951 does not accept), from a web pod
labelled `agents.x-k8s.io/dispatch-client: "true"`: AEI's NetworkPolicy admits only
pods with that label to the dispatch port. So besides its rights in the
`gofer` namespace and reading the `agentapps.agents.x-k8s.io` CRD, the identity that
runs `deploy` needs `get` on that one Service:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: gofer-deployer-aei-check
  namespace: aei-system
rules:
  - apiGroups: [""]
    resources: [services]
    resourceNames: [aei-controller]
    verbs: [get]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: gofer-deployer-aei-check
  namespace: aei-system
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: gofer-deployer-aei-check
subjects:
  - kind: ServiceAccount # or the User/Group your CI deploys as
    name: <deployer>
    namespace: <its namespace>
```

The provider-class check (tenant and identity grant) reads cluster-scoped objects,
which the same identity needs too, bound with a ClusterRoleBinding. It only reads:
the tenant entry and the grant are an AEI administrator's to write.

- **On every AEI, before you deploy this version of gofer:** `get` on the
  `agentproviderclasses.agents.x-k8s.io` CRD. The check reads it on every deploy to
  learn whether AEI enforces class tenants and identity grants at all, so an AEI from
  before them needs it too.
- **Once AEI enforces either:** `get` on the provider class gofer deploys with
  (`AGENT_PROVIDER_CLASS`), or, if you deploy with it empty (the cluster default),
  `list` on `agentproviderclasses` to find the default.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: gofer-deployer-aei-grant-check
rules:
  # Needed on every AEI, grants or not.
  - apiGroups: [apiextensions.k8s.io]
    resources: [customresourcedefinitions]
    resourceNames: [agentproviderclasses.agents.x-k8s.io]
    verbs: [get]
  # Needed once AEI enforces grants. With AGENT_PROVIDER_CLASS empty, grant `list`
  # on agentproviderclasses (no resourceNames) instead.
  - apiGroups: [agents.x-k8s.io]
    resources: [agentproviderclasses]
    resourceNames: [isolated] # the AGENT_PROVIDER_CLASS you deploy with
    verbs: [get]
```

Without them the check fails with the API server's `Forbidden` and names the
permission; nothing is applied.

#### Pod Security

The `gofer` namespace (and `gofer-monitoring`, for `make dev-monitoring`) enforces
the Pod Security `restricted` profile: the API server refuses a pod there unless it
runs non-root, with seccomp `RuntimeDefault`, no privilege escalation and every
capability dropped. Every gofer workload meets it. `deploy` and `dev-secrets` apply
the namespace from `deploy/k8s/base/namespace.yaml`, labels included, and refuse a
`KUBE_NS` naming any other namespace before changing anything. Before either chart
installs, `make install-ingress` creates `cert-manager` and `traefik` with the same
three labels when they are missing, or sets just those labels on existing ones,
touching no other label or annotation. Labelling
a namespace never evicts a running pod; it applies to every pod created there
afterwards. When upgrading an install made before this:

- **Model gateway.** A gateway installed by an earlier gofer has a pod template
  without `runAsNonRoot`. Its pod would keep serving, but the next one (a node drain,
  an eviction) would be refused, leaving the gateway with no endpoints. So `deploy`
  and `dev-secrets` check it first and stop, changing nothing, until you update it:

  ```sh
  make model-gateway-apply KUBECONFIG=<file> AI_TOKEN=
  ```

  The empty `AI_TOKEN=` keeps the gateway's own key: without it, a key your shell
  exports (as the `dev-secrets` setup has you do) would replace it. Also pass the
  `MODEL_GATEWAY_BURST`, `MODEL_GATEWAY_REFILL` and `MODEL_GATEWAY_INTERVAL` you
  installed it with, if not the defaults.
- **Ingress.** `make ingress-pod-security KUBECONFIG=<file>` labels the existing
  `cert-manager` and `traefik` namespaces and changes nothing else. Don't re-run
  `install-ingress` for this: it is a Helm upgrade, and without the original
  `INGRESS_SERVICE_ANNOTATIONS` it would render Traefik's Service without the static
  IP annotations, moving the public address.
- **The runtime namespace.** AEI creates the namespace gofer's runs execute in.
  From agent-execution-interface#37 on it is named after gofer's own namespace and
  app, plus a hash: with AEI's `{app}-runtime` class template,
  `gofer-gofer-runtime-24wlkaumebqsz`. The hash covers only the template, the
  namespace and the app, so the name is the same on every cluster. List it with:

  ```sh
  kubectl --kubeconfig <file> get ns -l agents.x-k8s.io/runtime-origin-namespace=gofer,agents.x-k8s.io/runtime-origin-app=gofer
  ```

  AEI creates it on gofer's first run, owned by gofer's app and labelled Pod
  Security `restricted`, and leaves its egress to AEI (label
  `agents.x-k8s.io/runtime-egress=aei`) unless the class's `runtimeEgress` is
  `admin`. There AEI keeps a NetworkPolicy, `aei-runtime-egress`, that keeps run pods
  off the cloud instance metadata endpoints (169.254.169.254 and, on IPv6, AWS's
  `fd00:ec2::254` and GCP's `fd20:ce::254`, where a pod could take the node's cloud
  credentials). The cluster needs a NetworkPolicy engine, or no policy is enforced.

  - **Upgrading from an AEI that named it `gofer-runtime`.** AEI does not reuse
    `gofer-runtime`, and a namespace it creates takes its egress owner from the
    class, not from the old namespace. So, before upgrading AEI:

    1. Read who owns egress in the old namespace. Only
       `agents.x-k8s.io/runtime-egress=aei` means AEI; anything else (no label) means
       the administrator, whose cluster-wide policies may govern it, and which AEI's
       additive allow-all-but-metadata policy would widen.

       ```sh
       kubectl --kubeconfig <file> get ns gofer-runtime -o jsonpath='{.metadata.labels.agents\.x-k8s\.io/runtime-egress}{"\n"}'
       ```

    2. List everything the old namespace holds beyond AEI's own (the policies
       `aei-default-deny-ingress` and `aei-runtime-egress`, the `default`
       ServiceAccount, the `kube-root-ca.crt` ConfigMap), every namespaced kind
       included, so a policy engine's own (a `CiliumNetworkPolicy`, a Calico
       `NetworkPolicy`) is not missed: pull secrets, a ServiceAccount the class
       names, its RBAC, egress restrictions. Then find what selects it from
       elsewhere, by name or by its labels, in every policy kind the cluster has:
       Kubernetes NetworkPolicies and the policy engine's own, namespaced ones in
       every namespace (a `CiliumNetworkPolicy` in gofer's namespace admitting its
       runs to gofer's API, say) and cluster-wide ones (Cilium's
       `CiliumClusterwideNetworkPolicy`, Calico's `GlobalNetworkPolicy`). A new
       namespace with another name and other labels may fall outside of any of them.

       The inventory counts only if every read succeeds: one refused or failed read
       (a Forbidden kind, say) leaves out exactly what step 3 needs to see. So run it
       as one block, in bash or zsh: it stops at the first failed read and says so,
       and a saved export is replaced only by a complete read.

       ```sh
       KC=<file>
       (
         set -eu -o pipefail
         # everything in the old namespace, every namespaced kind
         kubectl --kubeconfig "$KC" api-resources --verbs=list --namespaced -o name > namespaced-kinds.txt
         while read -r kind; do
           kubectl --kubeconfig "$KC" get "$kind" -n gofer-runtime --ignore-not-found --show-kind
         done < namespaced-kinds.txt
         kubectl --kubeconfig "$KC" get ns gofer-runtime --show-labels
         # every policy object of every policy kind, namespaced or cluster-wide: listed,
         # and saved whole for reading
         kubectl --kubeconfig "$KC" api-resources --verbs=list -o name > all-kinds.txt
         grep -i networkpolic all-kinds.txt > policy-kinds.txt
         while read -r kind; do
           kubectl --kubeconfig "$KC" get "$kind" -A -o yaml > "policies-$kind.yaml.partial"
           mv "policies-$kind.yaml.partial" "policies-$kind.yaml"
           kubectl --kubeconfig "$KC" get "$kind" -A --no-headers \
             -o custom-columns=NAMESPACE:.metadata.namespace,NAME:.metadata.name | sed "s|^|$kind |"
         done < policy-kinds.txt
       )
       inv_status=$?
       if [ "$inv_status" -eq 0 ]; then
         echo "inventory complete"
       else
         echo "INVENTORY INCOMPLETE: a read failed (above); fix it before step 3" >&2
         (exit "$inv_status")
       fi
       ```

       Go on only after "inventory complete". The block's own status is the
       inventory's, so a script can gate on it; `(exit ...)` sets it without closing
       an interactive shell. (The status is read on its own line: bash ignores
       `set -e` inside a subshell that is tested with `&&` or `||`.)

       Read each policy whole: a search for the old name finds only some of the
       policies that apply to it. A policy can select the old namespace by its name
       (`kubernetes.io/metadata.name`), by any of its labels, or by selecting every
       namespace, and in a policy engine's own form too: Cilium matches a
       namespace's labels as `io.cilium.k8s.namespace.labels.<label>` in an endpoint
       selector, and a `CiliumNetworkPolicy` in gofer's namespace may admit the old
       namespace's runs to gofer's API that way. Note each policy that selects it, by
       kind, namespace and name.

    3. Stage the new namespace, unless all three hold: it does not exist yet, the
       old owner and the class's `runtimeEgress` are both `aei` (the default), and
       step 2 found nothing to carry over. Then the next run creates it with the
       same owner, and there is nothing to stage. Otherwise, from an
       agent-execution-interface checkout, with the old owner (`aei` or `admin`, from
       step 1) and the class's own `namespace` template (here `{app}-runtime`):

       ```sh
       origin_uid="$(kubectl --kubeconfig <file> get ns gofer -o jsonpath='{.metadata.uid}')"
       ARGS=(-template '{app}-runtime' -namespace gofer -app gofer -origin-uid "$origin_uid" -runtime-egress <aei|admin>)
       ```

       If it exists already, whatever the owners, check its marks and egress owner
       instead of overwriting them:

       ```sh
       kubectl --kubeconfig <file> get ns gofer-gofer-runtime-24wlkaumebqsz -o yaml | go -C providers run ./cmd/aei-runtime-namespace "${ARGS[@]}" -verify
       ```

       Otherwise create it, never by applying over one:

       ```sh
       go -C providers run ./cmd/aei-runtime-namespace "${ARGS[@]}" -o yaml | kubectl --kubeconfig <file> create -f -
       ```

    4. Recreate in it what step 2 found, before the first run there needs it, and
       wherever something selects `gofer-runtime`, by name or by labels, make it
       select the new namespace too (by its exact name: every template of the same
       app gives a namespace with the same AEI labels). AEI's `make preflight` warns
       for the old namespace.
    5. Check that the new namespace has the restrictions the old one had, each
       when it can exist. From a pod there, what was blocked must still be: on IPv4,
       `http://169.254.169.254/` (the cloud instance metadata endpoint) and any
       destination your policies deny should time out; on a dual-stack AWS or GCP
       cluster, check the IPv6 metadata endpoints too.
       - **Administrator-owned egress** (and anything else you recreated in step 4)
         is in place before any run: check it before gofer dispatches again.
       - **AEI-owned egress** is not: AEI installs `aei-runtime-egress` (and
         `aei-default-deny-ingress`) when it launches the first run there, and the
         namespace itself may not exist until then. So let one harmless run go
         first, a single Refresh, with nothing else dispatching, then check:

         ```sh
         kubectl --kubeconfig <file> -n gofer-gofer-runtime-24wlkaumebqsz get networkpolicy aei-runtime-egress aei-default-deny-ingress
         ```

         and probe from a pod there as above, before resuming normal work.

    Once no run is left in `gofer-runtime`, check that it holds nothing else and
    delete it. AEI's README, "Upgrading from an AEI that named these
    `<app>-runtime`", has the details.
  - **A namespace an administrator named in the provider class** is never AEI's to
    label or police. Label it `restricted` yourself, after a server-side dry run that
    lists any running pod the profile would not admit:

    ```sh
    kubectl --kubeconfig <file> label namespace <ns> --overwrite --dry-run=server \
        pod-security.kubernetes.io/enforce=restricted \
        pod-security.kubernetes.io/warn=restricted \
        pod-security.kubernetes.io/audit=restricted
    # no warnings: run it again without --dry-run=server
    ```

    and keep egress with your own policy: confirm it blocks every metadata address
    your provider serves on each address family the cluster runs. On IPv4 a request
    from a pod in the namespace to `http://169.254.169.254/` should time out; on a
    dual-stack AWS or GCP cluster, check the IPv6 endpoint above too.

#### Old images

Every `make push` adds two images to the registry, and nothing deletes them. On an
Azure Container Registry, gofer keeps only the images a cluster runs:

- `make deploy` locks the images it deploys on their registry
  (`az acr repository update --delete-enabled false`) before it applies anything,
  and once it has applied everything releases the locks it had set on the images it
  replaced. A refused lock stops the deploy before applying the workloads; a failed
  release warns that the outcome is unconfirmed. It needs `az`, signed in
  with access to change the registry's image attributes, and the deployer's rights
  in the gofer namespace (it keeps a ConfigMap there, below). Images on any other
  registry (kind's `localhost/...` included) are left alone, and
  `REGISTRY_PROTECT=false` turns it off.
- A scheduled task of the registry's own deletes, weekly, every tag of `gofer` and
  `gofer-runtime` that is not locked and is older than a day, suffixed branch builds
  included, then every manifest in those two repositories that no tag names and that
  is older than a day.

So no rollback image is kept: rolling back means building the older commit again.
The day's grace covers the time between `make push` and `make deploy`.

**A deploy that is not `make deploy` locks nothing.** After `kubectl set image`, an
AgentApp patch, or anything else that changes what runs, run

```sh
make registry-protect KUBECONFIG=<file> [ACR_SUBSCRIPTION=<id>]
```

which reads what the cluster runs (the StatefulSet, the snapshot CronJob and the
AgentApp), locks it, and releases the locks it set on images the cluster no longer
runs. Without it, the next weekly run deletes the image just deployed (it is
unlocked), and the pod or the next agent run cannot pull it once a node drops its
copy. It releases nothing when it cannot read what the cluster runs or lock it.

How the locks are kept (`hack/registrypurge/protect.sh`):

- **Only its own.** Each lock it sets is recorded in the ConfigMap
  `gofer-image-locks` in the gofer namespace, and only those are ever released. A
  lock set by hand, or by another cluster, is left alone, even on an image this
  cluster runs. Each cluster's record covers only its own deploys, so two clusters
  running the same tag of a shared repository must not count on each other: one's
  release unlocks it for both. Give each deployment its own tags (or its own
  repositories, with `PURGE_REPOS`).
- **One run at a time.** A run holds the record (its `holder` field) while it reads
  the cluster and changes locks, so two deploys, or a deploy and
  `make registry-protect`, never act on a stale view of each other; the second waits
  up to two minutes, then stops with nothing changed. Before every change to the
  registry a run checks that it still holds the record and extends its hold, and
  records each lock as soon as it is set. A holder that died is replaced once its
  hold (ten minutes) has passed, and a run that finds it was replaced stops before
  changing anything more.
- **Releases in flight, and failing closed.** A registry call cannot be recalled
  once sent, so a release is recorded as in flight before it is made, with a deadline
  three minutes ahead. The call starts only if its two minutes are not used up by
  then, and is stopped when they end. No run takes the record over before the
  deadline, so a late release cannot land after another run locked the image again.
  The last minute is the time the registry is trusted to apply or drop a request after
  gofer stopped waiting; that is the one assumption left. Only a confirmed answer
  settles a call: success, or the registry saying the image does not exist (a
  release is then done). Any other failure, a lost reply included, may have been
  applied, so a release stays in flight until its deadline (the next deploy or
  `make registry-protect` waits for it, or stops if its wait runs out), and a lock
  stays recorded. After the deadline, any lock still present may be a new one
  someone set after the release succeeded. The next sync treats it as unconfirmed
  rather than repeating the release. If the image is needed and unlocked, gofer
  locks it again.
- **A lock is gofer's only once confirmed.** Before a lock call, the attempt is
  recorded as an acquisition; a successful answer makes the lock gofer's, and a
  definite refusal drops the attempt. An attempt whose answer was lost is never
  released, since the lock found there later may be anyone's (a refused deploy's
  image someone then locked by hand stays locked). Repeating the same write cannot
  tell who set the lock. Each sync warns until the image is gone or unlocked. If you
  know gofer set the lock and nothing needs the image, unlock it by hand. If gofer
  finds the image unlocked and still needs it, it acquires the lock normally.
- **Claims.** Before it applies anything, a deploy claims the images it deploys, under
  an ID of its own, for up to an hour. A lock is released only when the cluster no
  longer runs the image and no deploy's claim on it is still open, so a deploy that
  reuses the running tag, or two that share one, keep it until each is done. A
  deploy's sync ends its own claims only; `make registry-protect` ends none.
- **Azure addresses.** `<name>.azurecr.io` and the hashed form
  `<name>-<hash>.azurecr.io`, with `:443` or no port, are one registry each; any
  other Azure address stops the run rather than going unprotected. A tag reference
  locks the tag; a digest reference locks the manifest, and the task keeps the
  platform images of a locked index too (`--min-untagged-manifests 0`).

The task touches no other repository, so it is safe on a registry shared with other
projects. It never deletes a locked tag or manifest, an image inside a tagged index
(each tag is a multi-platform index), or a referrer: the attestations and signatures
the registry attaches to an image are kept with it, and the registry deletes those
of a deleted image itself. The untagged cleanup takes any manifest in the two
repositories that no tag names, such as an image pushed by digest alone;
`PURGE_UNTAGGED=false` turns it off, which leaves the task deleting tags only and
freeing no storage. To drop one tag by hand, use
`az acr repository untag --name <registry> --image gofer:<tag>`
(`az acr repository delete --image` deletes the image at once, with every tag that
names it).

The task runs inside the registry with its own access, so no credential is stored.
Someone with Contributor on the registry installs it once, after a
`make registry-protect` (or a `make deploy`) has locked what runs:

```sh
make registry-purge-dry-run ACR_NAME=<registry> [ACR_SUBSCRIPTION=<id>]   # lists what it would delete now
make registry-purge-apply   ACR_NAME=<registry> [ACR_SUBSCRIPTION=<id>]   # installs or updates the task
make registry-purge-runs    ACR_NAME=<registry> [ACR_SUBSCRIPTION=<id>]   # its recent runs
make registry-purge-down    ACR_NAME=<registry> [ACR_SUBSCRIPTION=<id>]   # removes it; deletes no image
```

`ACR_NAME` is the registry's name, without `.azurecr.io`. `PURGE_AGO` (days, `1d` by
default), `PURGE_SCHEDULE` (cron, UTC; Sundays 04:00 by default), `PURGE_UNTAGGED` and
`PURGE_REPOS` (with the registry namespace, if `IMAGE` has one) change what it keeps
and when. `PURGE_KEEP` (0 by default) keeps the newest that many tags of each
repository, locked ones included (acr purge counts them toward it): with the running
tag the newest, `PURGE_KEEP=2` keeps one image to roll back to. Running apply again
updates the task in place, its command and then its schedule when that changed (the
registry refuses to set a timer to the schedule it has), so a change the registry
refuses never removes the task. `hack/registrypurge` tests the targets and the
locking against a fake `az` and `kubectl`.

### Example: AKS, end to end

From nothing to gofer at a stable public address with its database on an Azure
Disk. The cluster comes from AEI's `make create-aks` (in the AEI checkout; see its
README); everything after that is the ordinary any-cluster flow above. Each step is
a make command, so a CI job can run the same sequence. The cluster bills while it
exists (about $0.50/hour with the defaults, Standard tier included). `create-aks`
builds it hardened (local accounts off, so its kubeconfig signs in through
kubelogin; Cilium, which enforces AEI's runtime NetworkPolicies; KMS with
`AKS_KMS=true`): see AEI's `hack/aks/README.md`.

This needs an AEI checkout that includes
[agent-execution-interface#34](https://github.com/jackfrancis/agent-execution-interface/pull/34)
(the hardened `create-aks`) and
[agent-execution-interface#35](https://github.com/jackfrancis/agent-execution-interface/pull/35)
(the `RUNTIME_*` run-pod settings below, and `restricted` run pods). An older AEI's
`make deploy` accepts `RUNTIME_*=...` and ignores it, so the deploy succeeds with a
writable root and no scratch volume or limits. After AEI's `make deploy`, check that
the class holds them:

```sh
kubectl --kubeconfig <file> get agentproviderclass isolated -o jsonpath='{.spec.parameters}{"\n"}'
```

It should show `"readOnlyRootFilesystem":"true"`, `"scratchSize":"3Gi"` and the
requests and limits; if they are missing, the AEI checkout predates #35.

```sh
# --- in the AEI checkout -----------------------------------------------------------
# A cluster with a Kata pool for runs, a registry, and a static public IP for gofer.
# The DNS label (unique in the region) names the address before it exists, so the
# GitHub OAuth app's callback can be registered up front:
#   http://<label>.westus2.cloudapp.azure.com/auth/github/callback
make create-aks AKS_PUBLIC_IP=gofer AKS_PUBLIC_IP_DNS_LABEL=<label>
# then the install commands create-aks prints (az acr login, make push,
# make install-agent-sandbox, make deploy ... ISOLATION_CLASS=kata-vm-isolation ...),
# adding the shape gofer's runs need to that make deploy: a read-only image with a
# writable /tmp big enough for repository checkouts and CI logs (gofer caps those at
# 2.5 GiB a run), and a memory limit, which under Kata also sizes each run's VM:
#   RUNTIME_READ_ONLY_ROOT=true RUNTIME_SCRATCH=3Gi \
#   RUNTIME_REQUESTS=cpu=250m,memory=512Mi RUNTIME_LIMITS=memory=1Gi,ephemeral-storage=4Gi

# --- in this checkout ----------------------------------------------------------------
KC=~/.kube/aei-aks-aei.kubeconfig  REG=<registry>.azurecr.io  TAG=$(git rev-parse --short HEAD)
# Log the image engine in to the registry. With Apple's container CLI (az acr login
# assumes docker):
#   az acr login -n <registry> --expose-token --query accessToken -o tsv | \
#     container registry login -u 00000000-0000-0000-0000-000000000000 --password-stdin $REG
make push IMAGE=$REG/gofer:$TAG RUNTIME_IMAGE=$REG/gofer-runtime:$TAG PLATFORM=linux/amd64
# First time only: gofer-secrets, from GITHUB_CLIENT_ID / GITHUB_CLIENT_SECRET /
# AI_TOKEN in the environment, AEI's verify key read from the cluster, and generated
# SESSION_SECRET / VAULT_ENCRYPTION_KEY (back the latter up; docs/backup-restore.md).
make dev-secrets KUBECONFIG=$KC
A=service.beta.kubernetes.io
make deploy KUBECONFIG=$KC IMAGE=$REG/gofer:$TAG RUNTIME_IMAGE=$REG/gofer-runtime:$TAG \
    PUBLIC_SERVICE=true \
    PUBLIC_SERVICE_ANNOTATIONS=$A/azure-load-balancer-resource-group=aei,$A/azure-pip-name=gofer,$A/azure-allowed-ip-ranges=<your-ip>/32 \
    BASE_URL=http://<label>.westus2.cloudapp.azure.com
make public-address KUBECONFIG=$KC      # waits for the load balancer; prints http://<ip>
curl http://<label>.westus2.cloudapp.azure.com/healthz

# --- when done, in the AEI checkout ----------------------------------------------------
make delete-aks AKS_PUBLIC_IP=gofer AKS_CONFIRM_DELETE=aei
```

What each piece is, and why:

- **Address.** `PUBLIC_SERVICE=true` adds `gofer-public`
  ([deploy/k8s/public/service.yaml](deploy/k8s/public/service.yaml)), a Service of
  type `LoadBalancer` on port 80, next to the in-cluster `gofer` Service that
  runtimes call. The two annotations bind it to the static IP `create-aks` made in
  its resource group, so the address (and its DNS name) stays the same across
  redeploys and even if `gofer-public` is deleted and re-created; without them, AKS
  picks an address that goes away with the Service. The DNS name lets you register
  the OAuth callback before the address exists.
- **Who can connect.** On AKS, limit access with the annotations
  `azure-allowed-ip-ranges` (CIDRs) and `azure-allowed-service-tags` (Azure service
  tags, e.g. a corporate VPN's tag, comma-separated), which the cloud provider writes
  into the cluster's network security group. Do not combine a service tag with
  `PUBLIC_SOURCE_RANGES` (`spec.loadBalancerSourceRanges`): kube-proxy also enforces
  that list on every node, so traffic the NSG admits through the tag is dropped
  there. `PUBLIC_SOURCE_RANGES` is for clouds without such annotations.
- **No TLS.** The address serves plain HTTP and `COOKIE_SECURE` stays `false`, so
  the session cookie crosses the network in the clear, and browsers that upgrade
  links to `https://` cannot reach it. Use it only for a first test; serve gofer over
  HTTPS (next section) before anything else, and before registering a GitHub
  webhook to it.
- **Disk.** The StatefulSet's `data` claim uses the cluster's default StorageClass
  (on AKS, `default`: Azure Disk CSI, Standard SSD LRS, `WaitForFirstConsumer`), so
  a 1Gi Azure Disk is provisioned on first deploy in the cluster's node resource
  group and attached to whichever node runs `gofer-0`. A disk attaches to one node
  at a time; the single replica and the StatefulSet's stop-before-start update
  respect that, and a move to another node waits for the detach (about 30 seconds).
  `create-aks` taints the Kata pool for agent runs, so `gofer-0` and its disk are on
  the system pool; its nodes are not zonal, so the disk is not either and can attach
  to any of them. The claim outlives the pod and the StatefulSet
  (`persistentVolumeClaimRetentionPolicy: Retain`); the disk is deleted with the
  cluster, so back it up first (docs/backup-restore.md) if the data matters.
- **Isolation.** `AGENT_PROVIDER_CLASS` defaults to `isolated`, which on this cluster
  is AEI's agent-sandbox class with `kata-vm-isolation`: each run in its own Kata VM
  on the Kata pool.

To replace a running deployment's cluster (a new generation built beside the old one,
its data restored from a snapshot, then a cutover), or to recover after losing one,
see [docs/rebuild.md](docs/rebuild.md).

### HTTPS

HTTPS replaces `gofer-public` with an ingress: [Traefik](https://traefik.io) holds the
public address and terminates TLS, [cert-manager](https://cert-manager.io) obtains and
renews a Let's Encrypt certificate for the DNS name, and gofer runs with
`BASE_URL=https://<name>` and `COOKIE_SECURE=true`. (Traefik rather than ingress-nginx,
which was retired in March 2026.) The manifests are in
[deploy/k8s/tls](deploy/k8s/tls).

```sh
# Once per cluster: cert-manager and Traefik at pinned chart versions, with Traefik's
# Service on the static IP (it replaces gofer-public, which must be gone first).
A=service.beta.kubernetes.io
make public-down KUBECONFIG=$KC
make install-ingress KUBECONFIG=$KC \
    INGRESS_SERVICE_ANNOTATIONS=$A/azure-load-balancer-resource-group=<group>,$A/azure-pip-name=<ip-name>

# Every deploy: TLS_HOST switches HTTPS on (and is the certificate's name).
make deploy KUBECONFIG=$KC IMAGE=$REG/gofer:$TAG RUNTIME_IMAGE=$REG/gofer-runtime:$TAG \
    TLS_HOST=<label>.westus2.cloudapp.azure.com ALLOWED_GITHUB_LOGINS=<you>,...
make tls-status KUBECONFIG=$KC          # the certificate is Ready in about 30 seconds
```

Before switching, add `https://<name>/auth/github/callback` to the GitHub OAuth app's
redirect URIs (an app may have several, so keep the `http://` one until HTTPS works).

- **Certificate.** HTTP-01 validation: Let's Encrypt fetches a token from
  `http://<name>/.well-known/acme-challenge/` over the internet, so Traefik's Service
  accepts ports 80 and 443 from everywhere. Plain HTTP is otherwise redirected to
  HTTPS; the redirect runs at the lowest priority so the challenge route still answers.
  To prove the setup without spending production rate limits, deploy once with
  `ACME_ENV=staging` (an untrusted test certificate), then deploy with the default
  `ACME_ENV=production` and delete the `gofer-tls` Secret so cert-manager re-issues
  from production. cert-manager renews before expiry on its own; no contact email is
  registered.
- **Who can sign in.** `ALLOWED_GITHUB_LOGINS=you,colleague` on `make deploy`
  restricts sign-in to those GitHub accounts (case-insensitive). Anyone else who
  completes GitHub's consent screen gets a `403`, no session, and nothing stored, and
  the token GitHub issued for them is revoked. Removing a login also ends that
  account's existing session on its next request. Other sign-in providers are refused
  while the list is set. The value is kept in `gofer-config` across deploys that omit
  it. This is the access control to rely on: it works from any network.
- **Who can connect.** Optionally, `ALLOWED_SOURCE_RANGES` (comma-separated CIDRs;
  empty allows everyone) adds an address allow-list as Traefik `ipAllowList` on gofer's
  route only; other addresses get `403`. Traefik sees real client addresses because its
  Service uses `externalTrafficPolicy: Local`, but the address it sees is the one your
  HTTPS traffic leaves from, which a corporate network client may change: Microsoft's
  Global Secure Access, for example, tunnels port 443 through Microsoft's edge, so HTTPS
  arrives from a shared edge address, not your own.
- **Cookies.** With `COOKIE_SECURE=true` the session cookie is only sent over HTTPS.
  Existing sessions keep working, as the cookie value does not change.

`make run` starts the web tier alone for UI/OAuth work; without a reachable
aei-controller, sign-in works but dispatch fails and the worklist stays empty. It
leaves `DATA_DIR` unset, so state is in memory; to persist locally, run it with
`DATA_DIR=./data VAULT_ENCRYPTION_KEY="$(openssl rand -base64 32)"` (reuse the same
key on later runs).
