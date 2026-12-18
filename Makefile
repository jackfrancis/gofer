# gofer — dev loop
#
# The selected agent-runtime backend is AEI (internal/runtime/aei), so gofer is an AEI
# app: it consumes AEI's app SDK (sdks/go/aeiapp) and runtime SDK (aeiruntime) as a
# local sibling checkout via replace directives in go.mod — both stdlib-only. It
# imports NO provider and NO client-go: dispatch is an HTTP call to the pre-installed
# aei-controller, and the runtime is gofer's own image, launched per run.

.PHONY: build test browser-test vet tidy run runtime genkey clean \
        engine kind-engine build-linux image image-runtime push-check push kind-load kind-load-runtime push-runtime \
        cluster-up cluster-down dev-up dev-down dev-forward dev-logs \
        deploy deploy-target deploy-apply deploy-public public-address public-down \
        install-ingress deploy-tls tls-status \
        aei-check secrets-check dev-secrets \
        backup-apply backup-down snapshot snapshots restore \
        registry-check registry-purge-dry-run registry-purge-apply registry-purge-runs registry-purge-down registry-protect \
        model-gateway-apply model-gateway-check model-gateway-down model-gateway-test ingress-pod-security \
        monitoring-load dev-monitoring dev-monitoring-down dev-forward-grafana dev-forward-prometheus

build:
	go build ./...

test:
	go test ./...

# browser-test runs the radar's and the thread's swap scenarios in headless Chrome,
# failing (not skipping, as go test does) when no Chrome or Chromium is found.
# GOFER_CHROME names one; GOFER_CHROME_PARALLEL bounds how many run at once.
browser-test:
	GOFER_REQUIRE_BROWSER=1 go test ./internal/webui/ -run 'Test(Radar|Thread)SwapInBrowser' -count=1 -v

vet:
	go vet ./...

tidy:
	go mod tidy

# Run the web tier for local UI/OAuth work. It is verify-only, so it needs a public
# key (an ephemeral pair is generated here) and a dispatch endpoint; without a real
# aei-controller at AEI_DISPATCH_ENDPOINT, dispatch fails but the UI/OAuth work.
run:
	@keys="$$(go run ./hack/genkey)"; export $$keys; \
		SESSION_SECRET="$${SESSION_SECRET:-gofer-dev-session-secret-change-me-please-0123456789}" \
		AEI_DISPATCH_ENDPOINT="$${AEI_DISPATCH_ENDPOINT:-http://localhost:9999}" \
		AEI_APP="$${AEI_APP:-gofer}" \
		go run ./cmd/server

# Run the agent runtime (expects AEI_* injection in the environment).
runtime:
	go run ./cmd/runtime

# Generate an Ed25519 run-credential keypair: MINT_PUBLIC_KEY for gofer's verify-only
# web tier, plus a MINT_PRIVATE_KEY a runtime's minter holds (the web tier never does).
genkey:
	@go run ./hack/genkey

clean:
	rm -rf bin build gofer-image.tar gofer-runtime-image.tar

# ---- container images + kind dev cluster -------------------------------------
#
# gofer ships only its OWN application components (the web + runtime images and its
# app manifests) and ASSUMES AEI is already installed on the cluster — the
# aei-controller with its signing authority provisioned (AEI owns the keypair as sole
# minter; gofer verifies with AEI's public key), the agents.x-k8s.io CRDs, and an
# AgentProviderClass (gofer supplies its own runtime image, so the class is generic).
# Installing AEI is the AEI project's job.
#
# The image binaries are cross-compiled on the HOST (not inside Docker) because the
# backend's AEI dependencies are local `replace` directives to a sibling checkout that
# is outside any Docker build context (see Dockerfile).

# Two container engines, because two jobs need different things:
#
#   CONTAINER_ENGINE  builds and pushes the images a REAL cluster pulls (`make push`).
#                     On macOS the default is Apple's `container` CLI
#                     (https://github.com/apple/container; `brew install container`,
#                     then `container system start --enable-kernel-install` once),
#                     which needs no podman or Docker VM. Elsewhere, or without it:
#                     podman, then docker.
#   KIND_ENGINE       runs the kind dev cluster's nodes and loads images into them. kind
#                     supports only podman and docker as node providers, so the whole
#                     kind loop (dev-up, kind-load*, push-runtime, monitoring-load) uses
#                     this one and is unaffected by CONTAINER_ENGINE.
#
# Either can be overridden, e.g. CONTAINER_ENGINE=podman to push with podman.
UNAME_S := $(shell uname -s)
ifeq ($(UNAME_S),Darwin)
CONTAINER_ENGINE ?= $(shell command -v container 2>/dev/null || command -v podman 2>/dev/null || command -v docker 2>/dev/null)
else
CONTAINER_ENGINE ?= $(shell command -v podman 2>/dev/null || command -v docker 2>/dev/null)
endif
KIND_ENGINE ?= $(shell command -v podman 2>/dev/null || command -v docker 2>/dev/null)
IMAGE ?= localhost/gofer:dev
RUNTIME_IMAGE ?= localhost/gofer-runtime:dev
# The registry `make dev-up` pushes the runtime image to for the DURABLE substrate
# (ate), which pulls actor images by digest: the local registry
# `make install-agent-substrate` stands up on the AEI side, published on the host at
# localhost:5001 and wired into the kind nodes. Only dev-up and push-runtime with
# AGENT_PROVIDER_CLASS=durable use it.
#
# The aei-controller also reads the image's entrypoint before creating the actor, and
# reads an internal registry only through an AEI_REGISTRY_REWRITE entry
# `<this registry>=<where the controller reaches it>`. AEI's
# `make agent-substrate-enable` writes
# `<SUBSTRATE_REGISTRY>=http://<SUBSTRATE_REGISTRY_SERVICE>`, whose defaults (localhost:5001 and the kind registry's Service) match this one. For
# another internal registry, pass agent-substrate-enable both the same
# SUBSTRATE_REGISTRY and a SUBSTRATE_REGISTRY_SERVICE the controller can reach, or set
# that rewrite on the controller yourself: matching names alone send its reads to the
# kind registry, which has no such digest. dev-up prints the rewrite it finds.
#
# A real cluster does not use this: push the runtime with `make push` and pass the
# digest-pinned image to `make deploy` as
# RUNTIME_IMAGE=<registry>/gofer-runtime@sha256:<digest>. If the controller can read
# that registry directly over public HTTPS, no rewrite is needed.
SUBSTRATE_REGISTRY ?= localhost:5001
RUNTIME_REGISTRY_IMAGE := $(SUBSTRATE_REGISTRY)/gofer-runtime:dev
KIND_CLUSTER ?= gofer
KUBE_NS ?= gofer
# Which cluster the kubectl targets act on. By default, the kind dev cluster's context
# in your usual kubeconfig. To act on any other cluster, pass a kubeconfig file on the
# command line: `make deploy KUBECONFIG=/path/to/kubeconfig`; that file's current
# context is then used unless KUBE_CONTEXT names another. A KUBECONFIG that is merely
# exported in your shell does not change the default context, so the dev targets keep
# pointing at kind.
KUBECONFIG_GIVEN := $(filter command line,$(origin KUBECONFIG))
KUBE_CONTEXT ?= $(if $(KUBECONFIG_GIVEN),,kind-$(KIND_CLUSTER))
# One context for the whole run. With none named (a KUBECONFIG alone, or KUBE_CONTEXT
# given empty), the kubeconfig's current context is read once, here, and every kubectl
# call and sub-make uses it: otherwise each command would follow the file's current
# context as it is then, and a switch mid-deploy could check one cluster and write to
# another. If it cannot be read, the run stops here, before any prerequisite runs. The
# file's path (when read) and the context, whatever its source, are checked before they
# reach a shell: letters, digits and . _ - : @ / + = , only, so kubectl gets the context
# as one argument. A run of only local goals (they never reach a cluster; the default
# goal is build) skips all of this, and never reads a kubeconfig.
LOCAL_GOALS := build test browser-test vet tidy run runtime genkey clean engine kind-engine \
	build-linux image image-runtime push-check push push-runtime model-gateway-test \
	registry-check registry-purge-dry-run registry-purge-apply registry-purge-runs registry-purge-down
SELECTOR_CHARS := a b c d e f g h i j k l m n o p q r s t u v w x y z A B C D E F G H I J K L M N O P Q R S T U V W X Y Z 0 1 2 3 4 5 6 7 8 9 . _ - : @ / + = ,
SELECTOR_STRIP = $(if $(2),$(call SELECTOR_STRIP,$(subst $(firstword $(2)),,$(1)),$(wordlist 2,$(words $(2)),$(2))),$(1))
SELECTOR_BAD = $(or $(filter-out 0 1,$(words $(1))),$(call SELECTOR_STRIP,$(1),$(SELECTOR_CHARS)))
ifneq ($(filter-out $(LOCAL_GOALS),$(MAKECMDGOALS)),)
ifeq ($(strip $(KUBE_CONTEXT)),)
ifneq ($(KUBECONFIG_GIVEN),)
ifneq ($(call SELECTOR_BAD,$(abspath $(KUBECONFIG))),)
$(error KUBECONFIG must be a plain path (letters, digits and . _ - : @ / + = , only) to read its current context; move the file, or name the context with KUBE_CONTEXT=<context>. Nothing was run)
endif
endif
PINNED_CONTEXT := $(shell kubectl $(if $(KUBECONFIG_GIVEN),--kubeconfig '$(abspath $(KUBECONFIG))') config current-context 2>/dev/null)
ifeq ($(PINNED_CONTEXT),)
$(error could not read the kubeconfig's current context, so this run has no fixed cluster: name it with KUBE_CONTEXT=<context>$(if $(KUBECONFIG_GIVEN), (and check KUBECONFIG names a readable kubeconfig)). Nothing was run)
endif
ifneq ($(call SELECTOR_BAD,$(PINNED_CONTEXT)),)
$(error the kubeconfig's current context is not a plain name (letters, digits and . _ - : @ / + = , only), so kubectl would not get it as one argument; rename it (kubectl config rename-context) or name another with KUBE_CONTEXT=<context>. Nothing was run)
endif
override KUBE_CONTEXT := $(PINNED_CONTEXT)
endif
ifneq ($(call SELECTOR_BAD,$(KUBE_CONTEXT)),)
$(error the kube context this run would use is not a plain name (letters, digits and . _ - : @ / + = , only), so kubectl would not get it as one argument; rename it in the kubeconfig (kubectl config rename-context) and pass the new name. Nothing was run)
endif
endif
export KUBE_CONTEXT
# Every sub-make gets the context on its own command line: one given empty to the outer
# make (KUBE_CONTEXT=) stays in make's recursive flags and would beat the exported value.
SUBMAKE_ARGS = KUBE_CONTEXT="$(KUBE_CONTEXT)"
KUBECTL = kubectl $(if $(KUBECONFIG_GIVEN),--kubeconfig "$(abspath $(KUBECONFIG))") $(if $(KUBE_CONTEXT),--context $(KUBE_CONTEXT))
KIND_CONFIG ?= deploy/kind/cluster.yaml
# The AgentProviderClass gofer's runs dispatch to — a well-known, admin-published name
# (e.g. "isolated", "durable", "k8s-job"). gofer is substrate-agnostic: it names a
# capability, not a platform. Empty selects the cluster default. `make dev-up` patches
# the AgentApp to this value, so the class must already exist on the AEI side. The
# default, "isolated", is AEI's agent-sandbox class (pods under gVisor); use "k8s-job"
# for a cluster with no extra substrate installed.
AGENT_PROVIDER_CLASS ?= isolated
WEB_LOCAL_PORT ?= 8080
# An address outside the cluster (deploy/k8s/public/service.yaml): PUBLIC_SERVICE=true
# adds the gofer-public Service of type LoadBalancer, with any PUBLIC_SERVICE_ANNOTATIONS
# (comma-separated key=value, e.g. the cloud's static-IP annotations; a piece with no
# "=" continues the previous value, so a=x,y,b=z gives a: "x,y" and b: "z") and
# PUBLIC_SOURCE_RANGES (comma-separated CIDRs allowed to connect; empty = anyone).
# PUBLIC_SERVICE=false (the default) leaves an existing one alone; `make public-down`
# removes it.
PUBLIC_SERVICE ?= false
PUBLIC_SERVICE_ANNOTATIONS ?=
PUBLIC_SOURCE_RANGES ?=
# The browser-facing base URL, written into gofer-config on every deploy when set
# (the OAuth callback is BASE_URL/auth/github/callback). Empty keeps the configmap's
# value (http://localhost:8080, the port-forward). With a public Service it is the
# address `make public-address` prints, or the static IP's DNS name.
BASE_URL ?=
# What a deploy writes into gofer-config's BASE_URL and COOKIE_SECURE: BASE_URL if
# given, else https://TLS_HOST, and COOKIE_SECURE=true with TLS_HOST. They are set in
# the rendered base itself (model-gateway.sh apply-base), so the pod the apply starts
# never runs with the base's localhost URL and insecure cookie. Empty writes nothing
# (the base's own value is applied).
DEPLOY_BASE_URL = $(if $(BASE_URL),$(BASE_URL),$(if $(TLS_HOST),https://$(TLS_HOST)))
DEPLOY_COOKIE_SECURE = $(if $(TLS_HOST),true)
# Who may sign in: comma-separated GitHub logins, written into gofer-config when set,
# by a patch right after gofer-config is applied and before the StatefulSet is.
# It persists across later deploys that omit it (the key is not in the base manifest,
# so `kubectl apply` leaves it alone); clear it with
#   kubectl -n gofer patch configmap gofer-config --type=json -p '[{"op":"remove","path":"/data/ALLOWED_GITHUB_LOGINS"}]'
# Unset on the cluster, sign-in is open to any account (the server logs a warning).
ALLOWED_GITHUB_LOGINS ?=
# How long public-address waits for the cloud to assign the address, in seconds.
PUBLIC_ADDRESS_TIMEOUT ?= 300
# HTTPS (see README, "HTTPS"). `make install-ingress` installs Traefik and cert-manager
# once per cluster; `make deploy TLS_HOST=<dns name>` then serves gofer over HTTPS at
# that name with a Let's Encrypt certificate, instead of the plain-HTTP gofer-public.
#   TLS_HOST                     the public DNS name; setting it switches HTTPS on
#   ACME_ENV                     production (default) or staging (untrusted test certs)
#   ALLOWED_SOURCE_RANGES        comma-separated CIDRs allowed through to gofer; empty
#                                allows everyone. Enforced by Traefik per route, so the
#                                ACME challenge stays reachable for Let's Encrypt.
#   INGRESS_SERVICE_ANNOTATIONS  install-ingress only: annotations for Traefik's
#                                LoadBalancer Service, same format as
#                                PUBLIC_SERVICE_ANNOTATIONS (e.g. the AKS static IP)
TLS_HOST ?=
ACME_ENV ?= production
ALLOWED_SOURCE_RANGES ?=
INGRESS_SERVICE_ANNOTATIONS ?=
ACME_SERVER_production = https://acme-v02.api.letsencrypt.org/directory
ACME_SERVER_staging = https://acme-staging-v02.api.letsencrypt.org/directory
ACME_SERVER = $(ACME_SERVER_$(ACME_ENV))
# Pinned chart versions (bump deliberately). Traefik replaces ingress-nginx, which was
# retired in March 2026.
TRAEFIK_CHART_VERSION ?= 42.4.3
# The Traefik image, ahead of the chart's default (42.4.3 ships v3.7.20) so the proxy
# gets the latest v3.7 security fixes without the 43.x chart's Traefik 3.8 move. Empty
# uses the chart's appVersion; when a chart bump catches up, empty it or bump it with
# the chart.
TRAEFIK_IMAGE_TAG ?= v3.7.23
CERT_MANAGER_CHART_VERSION ?= v1.21.4
HELM = helm $(if $(KUBECONFIG_GIVEN),--kubeconfig "$(abspath $(KUBECONFIG))") $(if $(KUBE_CONTEXT),--kube-context $(KUBE_CONTEXT))
# How long deploy waits for the web tier. A first rollout on a cloud cluster also
# provisions and attaches the data disk.
ROLLOUT_TIMEOUT ?= 180s
# ---- data protection (docs/backup-restore.md) ----
# The claim that holds gofer's database.
DATA_CLAIM := data-gofer-0
# The reclaim policy deploy sets on the data volume once it is bound. Retain keeps the
# disk if the claim or the gofer namespace is ever deleted (a restore depends on
# this too); storage classes default to Delete. The kind loop uses Delete, so
# `make dev-down` leaves nothing behind.
DATA_RECLAIM_POLICY ?= Retain
# Scheduled snapshots (`make backup-apply`). SNAPSHOT_CLASS names a VolumeSnapshotClass
# the cluster's administrator created; it decides where snapshots are stored, so it is
# never written into this repository. The schedule is cron syntax, in UTC.
SNAPSHOT_CLASS ?=
SNAPSHOT_SCHEDULE ?= 0 */6 * * *
SNAPSHOT_KEEP ?= 28
# `make snapshot` waits this long for an on-demand snapshot, in seconds.
SNAPSHOT_TIMEOUT ?= 900
# Bound each pod/PVC deletion wait during a restore.
RESTORE_TIMEOUT ?= 120s
# Bound the wait for a restored claim to grow back to its previous size.
EXPAND_TIMEOUT ?= 300s
# `make restore SNAPSHOT=<name> CONFIRM=<name>`: the snapshot to restore, named twice.
SNAPSHOT ?=
CONFIRM ?=
# Optional monitoring stack (opt-in; see `make dev-monitoring`).
MONITORING_NS ?= gofer-monitoring
PROMETHEUS_IMAGE ?= docker.io/prom/prometheus:v3.1.0
GRAFANA_IMAGE ?= docker.io/grafana/grafana:11.4.0
GRAFANA_LOCAL_PORT ?= 3000
PROM_LOCAL_PORT ?= 9090
# The platform the images are built for, e.g. PLATFORM=linux/amd64 for a cloud cluster
# built from an arm64 laptop. Empty builds for the host's architecture, which is what
# the kind nodes run (arm64 on Apple Silicon).
PLATFORM ?=
PLATFORM_FLAG = $(if $(PLATFORM),--platform $(PLATFORM))
GOARCH ?= $(if $(PLATFORM),$(word 2,$(subst /, ,$(PLATFORM))),$(shell go env GOARCH))

# Image commands for CONTAINER_ENGINE. Apple's CLI groups them under `image`
# (`container image push`); podman and docker take them at the top level.
ifeq ($(notdir $(CONTAINER_ENGINE)),container)
ENGINE_PUSH = $(CONTAINER_ENGINE) image push
else
ENGINE_PUSH = $(CONTAINER_ENGINE) push
endif

# kind drives podman only when told to; derive it from KIND_ENGINE so a podman-only
# machine does not fail with "docker: executable file not found".
ifeq ($(notdir $(KIND_ENGINE)),podman)
export KIND_EXPERIMENTAL_PROVIDER = podman
# podman needs --tls-verify=false to push to the local HTTP registry; docker treats
# localhost registries as insecure by default and needs no flag.
RUNTIME_PUSH_FLAGS = --tls-verify=false
endif

# Check the image engine is installed and, for Apple's CLI, that its services run.
engine:
	@test -n "$(CONTAINER_ENGINE)" || { echo "no container engine found (on macOS: brew install container; otherwise install podman or docker)"; exit 1; }
	@if [ "$(notdir $(CONTAINER_ENGINE))" = container ]; then \
		$(CONTAINER_ENGINE) system status >/dev/null 2>&1 || { \
			echo "ERROR: Apple container services are not running. Start them with: container system start"; \
			echo "       (the first time: container system start --enable-kernel-install)"; exit 1; }; \
	fi
	@echo "using container engine: $(CONTAINER_ENGINE)"

# Check the kind loop's engine: kind needs podman or docker, never Apple's CLI.
kind-engine:
	@test -n "$(KIND_ENGINE)" || { echo "the kind dev loop needs podman or docker (kind supports no other node provider)"; exit 1; }
	@case "$(notdir $(KIND_ENGINE))" in podman|docker) ;; *) \
		echo "ERROR: KIND_ENGINE=$(KIND_ENGINE): kind supports only podman or docker."; exit 1;; esac
	@echo "using kind engine: $(KIND_ENGINE)"

# Cross-compile the web + runtime binaries for the kind nodes (static, stripped).
build-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH) go build -trimpath -ldflags="-s -w" -o bin/linux/server ./cmd/server
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH) go build -trimpath -ldflags="-s -w" -o bin/linux/runtime ./cmd/runtime
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH) go build -trimpath -ldflags="-s -w" -o bin/linux/snapshot ./cmd/snapshot

# Build the web-tier image (packages the prebuilt bin/linux/server and bin/linux/snapshot).
image: engine build-linux
	$(CONTAINER_ENGINE) build $(PLATFORM_FLAG) -f Dockerfile -t $(IMAGE) .

# Build the agent-runtime image (packages the prebuilt bin/linux/runtime).
image-runtime: engine build-linux
	$(CONTAINER_ENGINE) build $(PLATFORM_FLAG) -f Dockerfile.runtime -t $(RUNTIME_IMAGE) .

# A non-kind cluster pulls both images from a registry, so they need registry names and
# the nodes' platform. The dev defaults (localhost/...) are not pushable. Log in to the
# registry first; `make deploy` then takes the same IMAGE / RUNTIME_IMAGE.
#     make push IMAGE=<registry>/gofer:<tag> RUNTIME_IMAGE=<registry>/gofer-runtime:<tag> PLATFORM=linux/amd64
push-check:
	@for i in "$(IMAGE)" "$(RUNTIME_IMAGE)"; do case "$$i" in localhost/*) \
		echo "ERROR: $$i is a kind dev tag. Set IMAGE=<registry>/gofer:<tag> and RUNTIME_IMAGE=<registry>/gofer-runtime:<tag>."; exit 1;; esac; done

push: push-check image image-runtime  ## build + push the web and runtime images
	$(ENGINE_PUSH) $(IMAGE)
	$(ENGINE_PUSH) $(RUNTIME_IMAGE)

# Load the web image into kind via an engine-agnostic archive. Built with KIND_ENGINE,
# not CONTAINER_ENGINE: the image has to be in the store kind loads from, and an
# archive from Apple's CLI is not a format kind is known to import.
kind-load: kind-engine
	@$(MAKE) $(SUBMAKE_ARGS) --no-print-directory image CONTAINER_ENGINE=$(KIND_ENGINE)
	$(KIND_ENGINE) save $(IMAGE) -o gofer-image.tar
	kind load image-archive gofer-image.tar --name $(KIND_CLUSTER)
	rm -f gofer-image.tar

# Load the runtime image into kind so a per-run launcher resolves it without a
# registry pull.
kind-load-runtime: kind-engine
	@$(MAKE) $(SUBMAKE_ARGS) --no-print-directory image-runtime CONTAINER_ENGINE=$(KIND_ENGINE)
	$(KIND_ENGINE) save $(RUNTIME_IMAGE) -o gofer-runtime-image.tar
	kind load image-archive gofer-runtime-image.tar --name $(KIND_CLUSTER)
	rm -f gofer-runtime-image.tar

# Publish the runtime image to the substrate registry (durable path). The DURABLE
# substrate pulls actor images from a registry by digest — a tag invalidates ate's
# golden snapshot, and kind-loaded images are not registry-pullable — so `make dev-up`
# with AGENT_PROVIDER_CLASS=durable pushes here and pins the AgentApp image to the
# pushed digest automatically. This target is the manual build+push half.
# Part of the kind loop (the registry is the kind-side one), so it uses KIND_ENGINE.
push-runtime: kind-engine  ## build + push the runtime image to SUBSTRATE_REGISTRY (for durable)
	@# Registry only, like push: no kube context reaches the build.
	@$(MAKE) --no-print-directory image-runtime CONTAINER_ENGINE=$(KIND_ENGINE)
	$(KIND_ENGINE) tag $(RUNTIME_IMAGE) $(RUNTIME_REGISTRY_IMAGE)
	$(KIND_ENGINE) push $(RUNTIME_PUSH_FLAGS) $(RUNTIME_REGISTRY_IMAGE)

# Create the kind cluster if it does not already exist. Install AEI separately (its
# own targets) before `make dev-up`.
#
# The topology comes from KIND_CONFIG (three nodes by default), but only when GOFER
# creates the cluster. AEI's `kind-up` also creates it — from its own KIND_CONFIG
# (hack/kind/cluster.yaml, a single node) — and both targets reuse an existing cluster
# untouched, so whoever runs first owns the node count. kind cannot reshape a cluster
# in place, so a smaller existing cluster is called out rather than silently tolerated:
# the node count is what bounds a bulk review's per-run pod fan-out.
cluster-up:
	@command -v kind >/dev/null || { echo "kind not installed (https://kind.sigs.k8s.io)"; exit 1; }
	@kind get clusters 2>/dev/null | grep -qx $(KIND_CLUSTER) || kind create cluster --name $(KIND_CLUSTER) --config $(KIND_CONFIG)
	@nodes=$$($(KUBECTL) get nodes --no-headers 2>/dev/null | wc -l | tr -d ' '); \
		want=$$(grep -c '^  - role:' $(KIND_CONFIG)); \
		[ "$${nodes:-0}" -ge "$$want" ] || { \
			echo "NOTE: cluster '$(KIND_CLUSTER)' already exists with $$nodes node(s); $(KIND_CONFIG) asks for $$want."; \
			echo "      kind cannot resize in place, and re-running dev-up will NOT help: AEI's installer"; \
			echo "      creates the cluster from its own single-node config. Recreate it from this one:"; \
			echo "        make cluster-down && make -C ../agent-execution-interface kind-up \\"; \
			echo "            KIND_CLUSTER=$(KIND_CLUSTER) KIND_CONFIG=$$PWD/$(KIND_CONFIG)"; \
			echo "      then finish AEI's install and re-run 'make dev-up'."; }

# Delete the kind cluster.
cluster-down:
	-kind delete cluster --name $(KIND_CLUSTER)

# ---- deploy ---------------------------------------------------------------------
#
# Two entry points share one apply path (deploy-apply):
#
#   make dev-up                       the kind dev loop: create the cluster, build and
#                                     load the images, generate the Secret, then apply.
#   make deploy KUBECONFIG=<file>     what a CI job runs against a real cluster: apply
#                                     only. gofer does not create, size or manage the
#                                     cluster; it needs a kubeconfig that reaches one.
#
# `deploy` expects, already in place: AEI installed on the cluster, the gofer-secrets
# Secret (see deploy/k8s/base/secret.example.yaml), and IMAGE / RUNTIME_IMAGE pushed
# to a registry the cluster can pull from, for example:
#
#   make deploy KUBECONFIG=$$HOME/.kube/aks-prod \
#       IMAGE=ghcr.io/you/gofer:v1 RUNTIME_IMAGE=ghcr.io/you/gofer-runtime:v1 \
#       AGENT_PROVIDER_CLASS=isolated
#
# With AEI selected as the agent-runtime backend, gofer CANNOT run standalone: both
# entry points fail fast if the AEI CRDs are absent. AEI (its controller, CRDs, and an
# AgentProviderClass) is installed separately on the AEI side, including its
# run-credential signing authority (AEI owns the keypair as sole minter; gofer's web
# tier verifies with AEI's public key, MINT_PUBLIC_KEY — it holds no minting key).

# `deploy` must be told which cluster: a kubeconfig file or an explicit context. It
# never falls back to the kind default, so a bare `make deploy` cannot land somewhere
# unintended.
# The backup and restore targets use the same guard.
deploy-target:
	@[ -n "$(KUBECONFIG_GIVEN)" ] || [ "$(origin KUBE_CONTEXT)" != "file" ] || { \
		echo "ERROR: 'make $(firstword $(MAKECMDGOALS))' needs an explicit target cluster:"; \
		echo "         make $(firstword $(MAKECMDGOALS)) KUBECONFIG=/path/to/kubeconfig [KUBE_CONTEXT=name]"; \
		echo "       (for the kind dev cluster, use 'make dev-up')."; \
		exit 1; }
	@[ -z "$(KUBECONFIG_GIVEN)" ] || [ -f "$(abspath $(KUBECONFIG))" ] || { \
		echo "ERROR: kubeconfig not found: $(abspath $(KUBECONFIG))"; exit 1; }
	@# The pinned context: `kubectl config current-context` ignores --context and would
	@# name the file's current context instead.
	@echo "cluster: context '$(KUBE_CONTEXT)' at $$($(KUBECTL) config view --minify -o jsonpath='{.clusters[0].cluster.server}')"

# The TCP port gofer dials for dispatch: the one in the base gofer-config's
# AEI_DISPATCH_ENDPOINT, which no deploy step overrides.
AEI_DISPATCH_PORT := $(shell sed -n 's|^ *AEI_DISPATCH_ENDPOINT: *"[a-z]*://[^/:"]*:\([0-9][0-9]*\).*|\1|p' deploy/k8s/base/configmap.yaml)

# What gofer's runs ask AEI to mint, for the provider-class check (hack/aeicheck/grant.sh):
# the AgentApp gofer dispatches as and the audience its credentials carry (both from the
# base gofer-config), and the scopes in the AgentApp's maxScopes, which every run asks for.
AEI_APP_NAME := $(shell sed -n 's|^ *AEI_APP: *"\([^"]*\)".*|\1|p' deploy/k8s/base/configmap.yaml)
AGENT_AUDIENCE_NAME := $(shell sed -n 's|^ *AGENT_AUDIENCE: *"\([^"]*\)".*|\1|p' deploy/k8s/base/configmap.yaml)
AGENT_SCOPES := $(shell sed -n '/^ *maxScopes:/,/^ *[a-zA-Z]/s|^ *- *\([^ \#]*\).*|\1|p' deploy/k8s/overlays/dev/agentapp.yaml)
# The namespaces the manifests deploy gofer's AgentApp and StatefulSet to: AEI keys the
# grant on them, whatever KUBE_NS says.
AGENTAPP_NS := $(shell sed -n '/^metadata:/,/^[a-z]/s|^  namespace: *\([^ \#]*\).*|\1|p' deploy/k8s/overlays/dev/agentapp.yaml)
STATEFULSET_NS := $(shell sed -n '/^metadata:/,/^[a-z]/s|^  namespace: *\([^ \#]*\).*|\1|p' deploy/k8s/base/statefulset.yaml)

aei-check:
	@$(KUBECTL) get crd agentapps.agents.x-k8s.io >/dev/null 2>&1 || { \
		echo "ERROR: AEI is not installed (agents.x-k8s.io CRDs missing). This build dispatches to"; \
		echo "       the aei-controller and cannot run without it. Install AEI, then re-run."; \
		exit 1; }
	@# gofer dispatches to the controller's own dispatch listener with a token projected
	@# for the aei-dispatch audience. An AEI from before that listener has neither. This
	@# reads the aei-controller Service in aei-system (README, "Deploy permissions").
	@AEI_DISPATCH_PORT="$(AEI_DISPATCH_PORT)" bash hack/aeicheck/dispatch.sh $(KUBECTL)
	@# From agent-execution-interface PR #41 on, the provider class refuses every
	@# namespace/app its spec.tenants does not list; from PR #32 on, AEI mints gofer's
	@# run credentials only under an administrator's identity grant on the class.
	@# Without either every run is refused. This reads the class and its CRD (README,
	@# "AEI class tenant", "AEI identity grant", "Deploy permissions").
	@GRANT_CLASS="$(AGENT_PROVIDER_CLASS)" GRANT_NAMESPACE="$(AGENTAPP_NS)" GRANT_POD_NAMESPACE="$(STATEFULSET_NS)" \
		GRANT_DEPLOY_NAMESPACE="$(KUBE_NS)" GRANT_APP="$(AEI_APP_NAME)" \
		GRANT_AUDIENCE="$(AGENT_AUDIENCE_NAME)" GRANT_SCOPES="$(AGENT_SCOPES)" \
		GRANT_KUBECONFIG="$(if $(KUBECONFIG_GIVEN),$(abspath $(KUBECONFIG)))" GRANT_CONTEXT="$(KUBE_CONTEXT)" \
		GRANT_KUBECTL_OVERRIDE="$(if $(filter-out file default undefined,$(origin KUBECTL)),1)" \
		bash hack/aeicheck/grant.sh $(KUBECTL)

# `deploy` does not create secrets: a real cluster's keys come from your secret manager,
# not from a make target. It only checks that the ones the server refuses to start
# without are present.
secrets-check:
	@for k in SESSION_SECRET VAULT_ENCRYPTION_KEY MINT_PUBLIC_KEY; do \
		$(KUBECTL) -n $(KUBE_NS) get secret gofer-secrets -o jsonpath="{.data.$$k}" 2>/dev/null | grep -q . || { \
			echo "ERROR: Secret $(KUBE_NS)/gofer-secrets is missing or has no $$k."; \
			echo "       Create it before deploying (template: deploy/k8s/base/secret.example.yaml)."; \
			exit 1; }; \
	done

# The checks are prerequisites and the apply is a sub-make, so nothing is applied
# until every check has passed, also under `make -j`, where sibling prerequisites run
# at the same time.
deploy: deploy-target aei-check secrets-check
	@$(MAKE) $(SUBMAKE_ARGS) --no-print-directory deploy-apply

# The gofer namespace, applied from the base manifest so it keeps its Pod Security
# labels: a client-side apply of a bare `kubectl create namespace` would remove labels
# an earlier apply of the base set (the three-way merge drops them). Both bootstrap
# paths first refuse a KUBE_NS naming any other namespace (NAMESPACE_CHECK), so none
# but gofer's is ever labelled; make deploy's grant check refuses one too.
BASE_NS := $(shell sed -n '/^metadata:/,/^[a-z]/s|^  name: *\([^ \#]*\).*|\1|p' deploy/k8s/base/namespace.yaml)
NAMESPACE_CHECK = [ "$(KUBE_NS)" = "$(BASE_NS)" ] || { \
	echo "ERROR: KUBE_NS=$(KUBE_NS), but the manifests deploy gofer to namespace $(BASE_NS) (deploy/k8s/base/namespace.yaml)."; \
	echo "       Unset KUBE_NS, or change the manifests' namespace too. Nothing was changed."; exit 1; }
APPLY_NAMESPACE = $(KUBECTL) apply -f deploy/k8s/base/namespace.yaml

# The kind dev loop. SESSION_SECRET and VAULT_ENCRYPTION_KEY are generated;
# MINT_PUBLIC_KEY is AEI's published verify key (read from
# the cluster's aei-signing secret, or passed explicitly); GITHUB_CLIENT_ID /
# GITHUB_CLIENT_SECRET and AI_TOKEN (the chat-model token gofer brokers to runtimes;
# unset = stub ranker, no LLM) are seeded from your shell env when set. AI_CONNECTIONS
# defaults from the configmap but can likewise be overridden from the shell.
# The GitHub OAuth callback for the port-forward is http://localhost:$(WEB_LOCAL_PORT)/auth/github/callback.
dev-secrets:
	@$(NAMESPACE_CHECK)
	@# The namespace enforces Pod Security "restricted" from here on; refuse first if an
	@# installed model gateway's next pod would be refused there.
	@$(MODEL_GATEWAY_SH) pod-security $(KUBECTL)
	@$(APPLY_NAMESPACE)
	@# AEI owns the run-credential keypair and is the sole minter; gofer's web tier only
	@# VERIFIES, with AEI's PUBLIC key. Provide it via MINT_PUBLIC_KEY, or let dev-up read
	@# AEI's published key from the cluster (both share one kind cluster in dev). gofer
	@# feeds AEI nothing secret.
	@# With the model gateway installed the key is the gateway's alone, so AI_TOKEN from
	@# the shell goes into gofer-secrets only once the gateway is confirmed absent. One
	@# checked lookup, before any write: a failed read stops here, never reads as absent.
	@mpk="$${MINT_PUBLIC_KEY:-$$($(KUBECTL) -n aei-system get secret aei-signing -o jsonpath='{.data.AEI_ED25519_PUBLIC_KEY}' 2>/dev/null | base64 -d)}"; \
		test -n "$$mpk" || { \
			echo "ERROR: no AEI run-credential verify key found. On the AEI side run 'make authority'"; \
			echo "       (provisions the platform keypair), then 'make public-key', and re-run this with"; \
			echo "       MINT_PUBLIC_KEY=<that key>."; \
			exit 1; }; \
		gateway=$$($(MODEL_GATEWAY_SH) gateway-installed $(KUBECTL)) || exit 1; \
		token=; [ "$$gateway" != no ] || token="$${AI_TOKEN:-}"; \
		$(KUBECTL) -n $(KUBE_NS) get secret gofer-secrets >/dev/null 2>&1 || \
			$(KUBECTL) -n $(KUBE_NS) create secret generic gofer-secrets \
				--from-literal=SESSION_SECRET="$$(openssl rand -base64 48)" \
				--from-literal=VAULT_ENCRYPTION_KEY="$$(openssl rand -base64 32)" \
				--from-literal=MINT_PUBLIC_KEY="$$mpk" \
				--from-literal=GITHUB_CLIENT_ID="$${GITHUB_CLIENT_ID:-}" \
				--from-literal=GITHUB_CLIENT_SECRET="$${GITHUB_CLIENT_SECRET:-}" \
				--from-literal=AI_TOKEN="$$token" || { echo "ERROR: could not create gofer-secrets."; exit 1; }; \
		$(KUBECTL) -n $(KUBE_NS) patch secret gofer-secrets --type=merge \
			-p "{\"stringData\":{\"MINT_PUBLIC_KEY\":\"$$mpk\"}}" || { \
			echo "ERROR: could not update MINT_PUBLIC_KEY in gofer-secrets; gofer would reject run credentials signed with AEI's current key."; exit 1; }; \
		if [ -n "$$AI_TOKEN" ] && [ "$$gateway" != no ]; then \
			echo "AI_TOKEN not written to gofer-secrets: the model gateway holds the key (make model-gateway-apply AI_TOKEN=... rotates it)."; \
		elif [ -n "$$token" ]; then \
			$(KUBECTL) -n $(KUBE_NS) patch secret gofer-secrets --type=merge -p "{\"stringData\":{\"AI_TOKEN\":\"$$token\"}}"; \
		fi
	@[ -z "$$GITHUB_CLIENT_ID" ] || $(KUBECTL) -n $(KUBE_NS) patch secret gofer-secrets --type=merge -p "{\"stringData\":{\"GITHUB_CLIENT_ID\":\"$$GITHUB_CLIENT_ID\"}}"
	@[ -z "$$GITHUB_CLIENT_SECRET" ] || $(KUBECTL) -n $(KUBE_NS) patch secret gofer-secrets --type=merge -p "{\"stringData\":{\"GITHUB_CLIENT_SECRET\":\"$$GITHUB_CLIENT_SECRET\"}}"
	@# A gofer-secrets created before persistent storage has no token-encryption key.
	@# Add one if it is missing; never replace an existing key (it seals stored tokens).
	@$(KUBECTL) -n $(KUBE_NS) get secret gofer-secrets -o jsonpath='{.data.VAULT_ENCRYPTION_KEY}' | grep -q . || \
		$(KUBECTL) -n $(KUBE_NS) patch secret gofer-secrets --type=merge \
			-p "{\"stringData\":{\"VAULT_ENCRYPTION_KEY\":\"$$(openssl rand -base64 32)\"}}"

# The shared apply path: the web tier, its config, and the AgentApp, with the images
# set to IMAGE / RUNTIME_IMAGE, then a rollout. Cluster-agnostic.
deploy-apply:
	@$(NAMESPACE_CHECK)
	@# With TLS_HOST the base is applied with its https BASE_URL, so check the HTTPS
	@# route's prerequisites before anything is applied.
	@[ -z "$(TLS_HOST)" ] || { $(TLS_PREFLIGHT); }
	@# With the model gateway installed, refuse before applying anything if gofer would
	@# get AI_TOKEN beside it, or if the gateway's pod template would be refused once the
	@# namespace enforces Pod Security "restricted" (make model-gateway-apply updates it).
	@$(MODEL_GATEWAY_SH) preflight $(KUBECTL)
	@# Lock the images being deployed on their Azure registry before anything is
	@# applied, so the registry purge never deletes them (README, "Old images"). The
	@# script decides what is on Azure: any other registry, kind's included, calls
	@# nothing, and an Azure address it cannot read stops the deploy here.
	@# REGISTRY_PROTECT=false skips it.
	@$(if $(PROTECT_ON),$(PROTECT_DEPLOY_SH) lock $(KUBECTL),:)
	@$(APPLY_NAMESPACE)
	@# The web tier was a Deployment before it had a volume. Remove a leftover one so it
	@# does not keep serving, in memory, beside the StatefulSet behind the same Service.
	$(KUBECTL) -n $(KUBE_NS) delete deployment gofer --ignore-not-found
	@# The manifests name the kind-loaded dev images; substitute the ones being deployed
	@# (a no-op for the dev defaults).
	@# gofer-config's AI_CONNECTIONS is set in the rendered base, so one apply writes the
	@# final config: the AI_CONNECTIONS override if given, and with the model gateway
	@# installed, the gateway endpoints built from the saved provider connections. The
	@# script renders and applies from its own temporary directory, so concurrent
	@# deploys never share files, and a failed render applies nothing.
	@# BASE_URL and COOKIE_SECURE are set in the rendered base too (DEPLOY_BASE_URL).
	@# gofer-config is applied first, then ALLOWED_GITHUB_LOGINS patched into it, and only
	@# then the StatefulSet, so the rollout a new image starts never runs a pod with the
	@# base's values or a stale allow-list, and a failed config write starts nothing.
	IMAGE="$(IMAGE)" DEPLOY_BASE_URL="$(DEPLOY_BASE_URL)" DEPLOY_COOKIE_SECURE="$(DEPLOY_COOKIE_SECURE)" \
		DEPLOY_ALLOWED_GITHUB_LOGINS="$(ALLOWED_GITHUB_LOGINS)" $(MODEL_GATEWAY_SH) apply-base $(KUBECTL)
	@[ "$(PUBLIC_SERVICE)" != true ] || $(MAKE) $(SUBMAKE_ARGS) --no-print-directory deploy-public
	@# deploy-apply restarts gofer itself, below.
	@[ -z "$(TLS_HOST)" ] || $(MAKE) $(SUBMAKE_ARGS) TLS_RESTART=false --no-print-directory deploy-tls
	@# With the model gateway installed, confirm gofer-config routes every connection
	@# through it before gofer restarts (a deploy never writes a key).
	@$(MODEL_GATEWAY_SH) sync $(KUBECTL)
	sed 's|image: localhost/gofer-runtime:dev$$|image: $(RUNTIME_IMAGE)|' deploy/k8s/overlays/dev/agentapp.yaml | $(KUBECTL) apply -f -
	@# Point the AgentApp at the well-known class name the admin published on the AEI side
	@# (AGENT_PROVIDER_CLASS). gofer references a capability by name, not a substrate — an
	@# empty value would select the cluster-default class.
	$(KUBECTL) -n $(KUBE_NS) patch agentapp gofer --type=merge \
		-p '{"spec":{"providerClassName":"$(AGENT_PROVIDER_CLASS)"}}'
	$(KUBECTL) rollout restart statefulset/gofer -n $(KUBE_NS)
	$(KUBECTL) rollout status statefulset/gofer -n $(KUBE_NS) --timeout=$(ROLLOUT_TIMEOUT)
	@# Keep the data disk if its claim or the namespace is ever deleted. The volume is
	@# bound by now (the pod that mounts it is ready).
	@pv=$$($(KUBECTL) -n $(KUBE_NS) get pvc $(DATA_CLAIM) -o jsonpath='{.spec.volumeName}' 2>/dev/null); \
		if [ -n "$$pv" ]; then \
			$(KUBECTL) patch pv "$$pv" -p '{"spec":{"persistentVolumeReclaimPolicy":"$(DATA_RECLAIM_POLICY)"}}' >/dev/null && \
			echo "data volume $$pv: reclaim policy $(DATA_RECLAIM_POLICY)"; \
		else echo "WARNING: $(DATA_CLAIM) is not bound; its reclaim policy was not set."; fi
	@# Keep the backup job, if set up, on the image just deployed.
	@if $(KUBECTL) -n $(KUBE_NS) get cronjob gofer-snapshot >/dev/null 2>&1; then \
		$(KUBECTL) -n $(KUBE_NS) set image cronjob/gofer-snapshot snapshot=$(IMAGE) >/dev/null; fi
	@# Release the images this deploy replaced: the purge may delete them now. The
	@# deploy is done either way. A failure here leaves the replaced images recorded
	@# (locked, or a release in flight whose outcome is unconfirmed), never the new
	@# ones unlocked, so registry-protect finishes the job.
	@$(if $(PROTECT_ON),$(PROTECT_DEPLOY_SH) sync $(KUBECTL) || \
		echo "WARNING: releasing the replaced images did not finish (the error above says why); their release is unconfirmed. 'make registry-protect' finishes it once any release in flight has passed its deadline (README$(COMMA) \"Old images\").",:)

# The public Service, rendered with its annotations and source ranges, then applied.
# Re-applying with a different PUBLIC_SERVICE_ANNOTATIONS replaces the set.
deploy-public:
	kubectl patch --local -o yaml -f deploy/k8s/public/service.yaml --type=merge -p "$$(jq -nc \
		--arg a "$(PUBLIC_SERVICE_ANNOTATIONS)" --arg r "$(PUBLIC_SOURCE_RANGES)" \
		'{metadata: {annotations: (reduce ($$a | split(",")[] | select(. != "")) as $$t ([]; \
			if ($$t | test("=")) then . + [$$t] else .[:-1] + [.[-1] + "," + $$t] end) \
			| map({key: (split("=")[0]), value: (split("=")[1:] | join("="))}) | from_entries)}, \
		  spec: {loadBalancerSourceRanges: (if $$r == "" then null else ($$r | split(",")) end)}}')" | \
		$(KUBECTL) apply -f -

# Wait for the public Service's external address and print it as a URL (the value for
# BASE_URL when there is no DNS name), or fail after PUBLIC_ADDRESS_TIMEOUT seconds.
public-address:
	@i=0; while :; do \
		a="$$($(KUBECTL) -n $(KUBE_NS) get service gofer-public -o jsonpath='{.status.loadBalancer.ingress[0].ip}{.status.loadBalancer.ingress[0].hostname}' 2>/dev/null)"; \
		[ -z "$$a" ] || { echo "http://$$a"; exit 0; }; \
		[ $$i -lt $(PUBLIC_ADDRESS_TIMEOUT) ] || { echo "ERROR: service $(KUBE_NS)/gofer-public has no external address after $(PUBLIC_ADDRESS_TIMEOUT)s:" >&2; \
			$(KUBECTL) -n $(KUBE_NS) describe service gofer-public 2>&1 | tail -15 >&2; exit 1; }; \
		sleep 5; i=$$((i + 5)); done

public-down:
	$(KUBECTL) -n $(KUBE_NS) delete service gofer-public --ignore-not-found

# ---- HTTPS ------------------------------------------------------------------------
#
# Install the ingress layer gofer's HTTPS route needs, once per cluster: cert-manager
# (with its CRDs) and Traefik, at the pinned chart versions. Like AEI, this is cluster
# infrastructure, so it is a separate, explicit step and `deploy` never runs it.
#
# Traefik's Service is the cluster's public entry point: pass the static-IP annotations
# in INGRESS_SERVICE_ANNOTATIONS (on AKS, the same pair gofer-public used; delete
# gofer-public first with `make public-down`, since one address cannot serve both). It
# accepts ports 80 and 443 from everywhere (Let's Encrypt must reach port 80), with
# externalTrafficPolicy: Local so Traefik sees real client addresses and can apply
# ALLOWED_SOURCE_RANGES per route. HTTP is redirected to HTTPS at the lowest priority,
# which leaves cert-manager's challenge route answering on port 80.
install-ingress: deploy-target
	@[ "$(PUBLIC_SERVICE)" != true ] || { echo "ERROR: install-ingress replaces gofer-public; do not pass PUBLIC_SERVICE=true"; exit 1; }
	@# Both namespaces enforce Pod Security "restricted" before either chart installs, so
	@# admission covers the installation itself, even one that stops part-way.
	@$(INGRESS_POD_SECURITY)
	$(HELM) upgrade --install cert-manager cert-manager --repo https://charts.jetstack.io \
		--version $(CERT_MANAGER_CHART_VERSION) --namespace cert-manager \
		--set crds.enabled=true --wait --timeout 5m
	jq -n --arg a "$(INGRESS_SERVICE_ANNOTATIONS)" '{ \
		ingressClass: {enabled: true, isDefaultClass: false, name: "traefik"}, \
		ports: {web: {http: {redirections: {entryPoint: {to: "websecure", scheme: "https", permanent: true, priority: 1}}}}}, \
		service: {spec: {externalTrafficPolicy: "Local"}, annotations: (reduce ($$a | split(",")[] | select(. != "")) as $$t ([]; \
			if ($$t | test("=")) then . + [$$t] else .[:-1] + [.[-1] + "," + $$t] end) \
			| map({key: (split("=")[0]), value: (split("=")[1:] | join("="))}) | from_entries)}}' | \
		$(HELM) upgrade --install traefik traefik --repo https://traefik.github.io/charts \
			--version $(TRAEFIK_CHART_VERSION) --namespace traefik \
			$(if $(TRAEFIK_IMAGE_TAG),--set image.tag=$(TRAEFIK_IMAGE_TAG)) \
			--values - --wait --timeout 5m
	@echo "ingress installed. Its address (point the DNS name / TLS_HOST at it):"
	@$(KUBECTL) -n traefik get service traefik -o jsonpath='{.status.loadBalancer.ingress[0].ip}{.status.loadBalancer.ingress[0].hostname}{"\n"}'

# The Pod Security "restricted" labels, and the ingress namespaces' step: a missing
# namespace is created with the labels in its create request (a cluster may refuse a
# namespace created without them); an existing one gets only those three labels set.
# Never apply a Namespace manifest over an existing one: a client-side apply would
# drop labels and annotations an administrator's earlier apply set (namespace
# selectors use them). Both charts' pods meet "restricted" at the pinned chart
# versions. Helm runs without --create-namespace, so it never creates one unlabelled.
PSA_RESTRICTED_LABELS = pod-security.kubernetes.io/enforce=restricted \
	pod-security.kubernetes.io/warn=restricted pod-security.kubernetes.io/audit=restricted
INGRESS_POD_SECURITY = for ns in cert-manager traefik; do \
		found=$$($(KUBECTL) get namespace $$ns --ignore-not-found -o name) || { echo "ERROR: could not read namespace $$ns."; exit 1; }; \
		if [ -n "$$found" ]; then \
			$(KUBECTL) label namespace $$ns --overwrite $(PSA_RESTRICTED_LABELS) || exit 1; \
		else \
			$(KUBECTL) create namespace $$ns --dry-run=client -o yaml | \
				$(KUBECTL) label --local -f - $(PSA_RESTRICTED_LABELS) -o yaml | $(KUBECTL) create -f - || exit 1; \
		fi; \
	done

# The same step alone, for an ingress installed before gofer enforced Pod Security:
# unlike re-running install-ingress (a Helm upgrade, which renders Traefik's Service
# from this run's INGRESS_SERVICE_ANNOTATIONS), it changes nothing but the labels.
ingress-pod-security: deploy-target
	@$(INGRESS_POD_SECURITY)

# The HTTPS route's prerequisites. deploy-apply runs them before it applies anything,
# since the base it applies already carries the https BASE_URL. TLS_HOST must be a
# name the Ingress and Let's Encrypt accept: lowercase DNS labels (letters, digits,
# inner hyphens, at most 63 characters each), at least two of them, the last starting
# with a letter (so no IP address), at most 253 characters, and no port, scheme, path
# or wildcard.
TLS_HOST_PATTERN = ^([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\.)+[a-z]([-a-z0-9]{0,61}[a-z0-9])?$$
TLS_PREFLIGHT = [ -n "$(TLS_HOST)" ] || { echo "ERROR: TLS_HOST is empty"; exit 1; }; \
	h='$(subst ','\'',$(TLS_HOST))'; printf '%s\n' "$$h" | awk 'length <= 253' | grep -Eqx '$(TLS_HOST_PATTERN)' || { \
		echo "ERROR: TLS_HOST must be a DNS name such as gofer.example.com (lowercase, no port, scheme, path or wildcard); got '$$h'"; exit 1; }; \
	[ "$(PUBLIC_SERVICE)" != true ] || { echo "ERROR: TLS_HOST and PUBLIC_SERVICE=true are alternatives; drop PUBLIC_SERVICE"; exit 1; }; \
	[ -n "$(ACME_SERVER)" ] || { echo "ERROR: ACME_ENV must be production or staging (got '$(ACME_ENV)')"; exit 1; }; \
	$(KUBECTL) get crd certificates.cert-manager.io middlewares.traefik.io >/dev/null 2>&1 || { \
		echo "ERROR: cert-manager and Traefik are not installed on this cluster. Run 'make install-ingress' first."; exit 1; }

# gofer's HTTPS route: the ACME Issuer, the allow-list, and the Ingress for TLS_HOST,
# then BASE_URL=https://TLS_HOST (unless BASE_URL is given) and COOKIE_SECURE=true so
# the session cookie never travels over plain HTTP. Run by deploy-apply when TLS_HOST
# is set (TLS_RESTART=false), where the applied base already holds both, the patch
# changes nothing, and deploy-apply restarts gofer itself. Run on its own, it restarts
# gofer so the new configuration is read.
TLS_RESTART ?= true
deploy-tls:
	@$(TLS_PREFLIGHT)
	@# gofer-public held the address before HTTPS; Traefik's Service holds it now.
	$(KUBECTL) -n $(KUBE_NS) delete service gofer-public --ignore-not-found
	sed 's|__ACME_SERVER__|$(ACME_SERVER)|' deploy/k8s/tls/issuer.yaml | $(KUBECTL) apply -f -
	kubectl patch --local -o yaml -f deploy/k8s/tls/middleware.yaml --type=merge -p "$$(jq -nc --arg r "$(ALLOWED_SOURCE_RANGES)" \
		'{spec: {ipAllowList: {sourceRange: (if $$r == "" then ["0.0.0.0/0", "::/0"] else ($$r | split(",") | map(select(. != ""))) end)}}}')" | \
		$(KUBECTL) apply -f -
	sed 's|__TLS_HOST__|$(TLS_HOST)|g' deploy/k8s/tls/ingress.yaml | $(KUBECTL) apply -f -
	@DEPLOY_BASE_URL="$(DEPLOY_BASE_URL)" $(MODEL_GATEWAY_SH) tls-config $(KUBECTL)
	@if [ "$(TLS_RESTART)" != false ]; then \
		$(KUBECTL) rollout restart statefulset/gofer -n $(KUBE_NS) && \
		$(KUBECTL) rollout status statefulset/gofer -n $(KUBE_NS) --timeout=$(ROLLOUT_TIMEOUT); fi
	@echo "HTTPS route applied for $(TLS_HOST) ($(ACME_ENV) certificate). Watch it with: make tls-status"

# The certificate's progress: Ready once Let's Encrypt has issued it. Orders and
# challenges appear only while an issuance is in flight.
tls-status:
	@$(KUBECTL) -n $(KUBE_NS) get certificate,certificaterequest,order,challenge 2>&1

# Under dev-up, the image loads wait for aei-check (and aei-check for the cluster):
# loading replaces the live :dev tags, so an existing AgentApp on a class that still
# admits it would start the new runtime even though dev-up then fails. Order-only
# prerequisites hold under make -j too; `make kind-load` alone is unchanged.
ifneq ($(filter dev-up,$(MAKECMDGOALS)),)
kind-load kind-load-runtime: | aei-check
aei-check: | cluster-up
endif

dev-up: DATA_RECLAIM_POLICY = Delete
dev-up: cluster-up kind-load kind-load-runtime aei-check
	@# Sub-makes, one per line, as in deploy: nothing writes to the cluster (the Secret,
	@# then the apply) until aei-check has passed, also under make -j. A target-specific
	@# variable does not reach a sub-make, so pass the reclaim policy on.
	@$(MAKE) $(SUBMAKE_ARGS) --no-print-directory dev-secrets
	@$(MAKE) $(SUBMAKE_ARGS) --no-print-directory deploy-apply DATA_RECLAIM_POLICY=$(DATA_RECLAIM_POLICY)
	@# Durable pulls actor images from a registry BY DIGEST (a tag invalidates ate's golden
	@# snapshot; kind-loaded images are not registry-pullable). So for the durable class,
	@# push the runtime to the substrate registry and pin the AgentApp image to the pushed
	@# digest. Every other class keeps the kind-loaded :dev tag applied elsewhere.
	@if [ "$(AGENT_PROVIDER_CLASS)" = "durable" ]; then \
		command -v curl >/dev/null 2>&1 || { echo "ERROR: curl is required to read the pushed image digest"; exit 1; }; \
		curl -sSf -o /dev/null http://$(SUBSTRATE_REGISTRY)/v2/ 2>/dev/null || { \
			echo "ERROR: substrate registry $(SUBSTRATE_REGISTRY) is not reachable."; \
			echo "       Run 'make install-agent-substrate' on the AEI side first (it stands up the registry),"; \
			echo "       then 'make agent-substrate-enable' (it lets the aei-controller read that registry),"; \
			echo "       or set SUBSTRATE_REGISTRY=<a registry ate can pull>."; \
			exit 1; }; \
		rewrite=$$($(KUBECTL) -n aei-system get deployment aei-controller \
			-o jsonpath='{.spec.template.spec.containers[?(@.name=="manager")].env[?(@.name=="AEI_REGISTRY_REWRITE")].value}' 2>/dev/null | \
			tr ',' '\n' | sed 's/^[[:space:]]*//; s/[[:space:]]*$$//' | \
			awk -v reg="$(SUBSTRATE_REGISTRY)" 'index($$0, reg "=") == 1 { print substr($$0, length(reg) + 2) }' | tail -1); \
		if [ -n "$$rewrite" ]; then \
			echo "durable: the aei-controller reads $(SUBSTRATE_REGISTRY) images from $$rewrite (AEI_REGISTRY_REWRITE)."; \
			echo "         If that registry does not hold what dev-up pushes, durable actors fail to start."; \
		else \
			echo "WARNING: found no AEI_REGISTRY_REWRITE entry for $(SUBSTRATE_REGISTRY) on the aei-controller (or could not read it)."; \
			echo "         The controller then refuses to read the runtime image, and durable actors are never created."; \
			echo "         Run 'make agent-substrate-enable SUBSTRATE_REGISTRY=$(SUBSTRATE_REGISTRY)' on the AEI side,"; \
			echo "         with SUBSTRATE_REGISTRY_SERVICE set to where the controller reaches this registry."; \
		fi; \
		echo "durable: pushing $(RUNTIME_IMAGE) -> $(RUNTIME_REGISTRY_IMAGE)"; \
		$(KIND_ENGINE) tag $(RUNTIME_IMAGE) $(RUNTIME_REGISTRY_IMAGE); \
		$(KIND_ENGINE) push $(RUNTIME_PUSH_FLAGS) $(RUNTIME_REGISTRY_IMAGE); \
		digest=$$(curl -sSf -D - -o /dev/null \
			-H 'Accept: application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json, application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json' \
			http://$(SUBSTRATE_REGISTRY)/v2/gofer-runtime/manifests/dev | \
			awk 'tolower($$1) ~ /docker-content-digest/ {print $$2}' | tr -d '\r' | tail -1); \
		test -n "$$digest" || { echo "ERROR: could not read the pushed image digest from $(SUBSTRATE_REGISTRY)"; exit 1; }; \
		echo "durable: pinning AgentApp image to $(SUBSTRATE_REGISTRY)/gofer-runtime@$$digest"; \
		$(KUBECTL) -n $(KUBE_NS) patch agentapp gofer --type=merge \
			-p "{\"spec\":{\"image\":\"$(SUBSTRATE_REGISTRY)/gofer-runtime@$$digest\"}}"; \
	fi

# ---- backup and restore (docs/backup-restore.md) ------------------------------
#
# Scheduled CSI snapshots of the data volume, and a guarded restore. Cluster-agnostic,
# for any cluster with CSI snapshot support; not kind. Every target needs an explicit
# cluster (KUBECONFIG=<file> or KUBE_CONTEXT=<name>), like `make deploy`.
#
#   make backup-apply SNAPSHOT_CLASS=<class> [SNAPSHOT_SCHEDULE="0 */6 * * *"] [SNAPSHOT_KEEP=28]
#   make snapshot                                take one now and wait for it
#   make snapshots                               list snapshots
#   make restore SNAPSHOT=<name> CONFIRM=<name>  replace the data volume with a snapshot
#   make backup-down                             stop scheduling (keeps every snapshot)

# Install or update the snapshot CronJob, on the image the web tier runs.
backup-apply: deploy-target
	@[ -n "$(SNAPSHOT_CLASS)" ] || { echo "ERROR: set SNAPSHOT_CLASS=<a VolumeSnapshotClass> (see docs/backup-restore.md)."; exit 1; }
	@case "$(SNAPSHOT_CLASS)" in *[!a-z0-9.-]*) echo "ERROR: SNAPSHOT_CLASS must be a Kubernetes object name."; exit 1;; esac
	@case "$(SNAPSHOT_KEEP)" in ''|*[!0-9]*|0) echo "ERROR: SNAPSHOT_KEEP must be a positive integer."; exit 1;; esac
	@case "$(SNAPSHOT_SCHEDULE)" in *[!0-9\ \*/,-]*|'') echo "ERROR: SNAPSHOT_SCHEDULE must be a five-field cron expression, e.g. \"0 */6 * * *\"."; exit 1;; esac
	@$(KUBECTL) get crd volumesnapshots.snapshot.storage.k8s.io >/dev/null 2>&1 || { \
		echo "ERROR: this cluster has no CSI snapshot support (the volumesnapshots CRD is missing)."; exit 1; }
	@$(KUBECTL) get volumesnapshotclass "$(SNAPSHOT_CLASS)" >/dev/null 2>&1 || { \
		echo "ERROR: VolumeSnapshotClass $(SNAPSHOT_CLASS) not found. Create it first (docs/backup-restore.md)."; exit 1; }
	@policy=$$($(KUBECTL) get volumesnapshotclass "$(SNAPSHOT_CLASS)" -o jsonpath='{.deletionPolicy}'); \
		[ "$$policy" = Retain ] || echo "WARNING: $(SNAPSHOT_CLASS) has deletionPolicy $$policy: deleting the gofer namespace would delete every stored snapshot. Retain is recommended."
	@image=$$($(KUBECTL) -n $(KUBE_NS) get statefulset gofer -o jsonpath='{.spec.template.spec.containers[0].image}' 2>/dev/null); \
		[ -n "$$image" ] || { echo "ERROR: gofer is not deployed here; deploy it first."; exit 1; }; \
		$(KUBECTL) kustomize deploy/k8s/backup | sed \
			-e "s|image: localhost/gofer:dev$$|image: $$image|" \
			-e 's|@SNAPSHOT_CLASS@|$(SNAPSHOT_CLASS)|' \
			-e 's|@SNAPSHOT_KEEP@|$(SNAPSHOT_KEEP)|' \
			-e 's|@SNAPSHOT_SCHEDULE@|$(SNAPSHOT_SCHEDULE)|' | $(KUBECTL) apply -f -
	@echo "scheduled snapshots of $(DATA_CLAIM): '$(SNAPSHOT_SCHEDULE)' (UTC), keeping $(SNAPSHOT_KEEP). Take one now with 'make snapshot'."

# Stop taking snapshots. Existing snapshots, and the storage behind them, stay.
backup-down: deploy-target
	$(KUBECTL) kustomize deploy/k8s/backup | $(KUBECTL) delete --ignore-not-found -f -

# Take a snapshot now (through the CronJob, so it is labeled, waited for and pruned
# like a scheduled one) and wait for the result.
snapshot: deploy-target
	@$(KUBECTL) -n $(KUBE_NS) get cronjob gofer-snapshot >/dev/null 2>&1 || { \
		echo "ERROR: scheduled snapshots are not set up here; run 'make backup-apply' first."; exit 1; }
	@# A Job created from the CronJob bypasses its concurrencyPolicy (Forbid), so do
	@# not start one while another backup Job is unfinished: one without a true
	@# Complete or Failed condition, which includes one still waiting for its pod or
	@# for a retry (the same rule as the restore preflight). If the Jobs cannot be
	@# listed, do not start one either.
	@jobs=$$($(KUBECTL) -n $(KUBE_NS) get jobs -o jsonpath='{range .items[?(@.spec.template.spec.serviceAccountName=="gofer-snapshotter")]}{.metadata.name}{" "}{range .status.conditions[?(@.status=="True")]}{.type}{" "}{end}{"\n"}{end}') || { \
		echo "ERROR: could not list the backup jobs to check that none is running; not starting another."; exit 1; }; \
		unfinished=$$(printf '%s\n' "$$jobs" | awk 'NF && !/ (Complete|Failed) / {print $$1}'); \
		[ -z "$$unfinished" ] || { echo "ERROR: a backup job has not finished ($$unfinished); wait for it to finish, then retry."; exit 1; }
	@job=gofer-snapshot-manual-$$(date -u +%Y%m%d%H%M%S); \
		$(KUBECTL) -n $(KUBE_NS) create job "$$job" --from=cronjob/gofer-snapshot >/dev/null; \
		echo "job $$job started; waiting up to $(SNAPSHOT_TIMEOUT)s"; \
		end=$$(( $$(date +%s) + $(SNAPSHOT_TIMEOUT) )); state=; \
		while [ $$(date +%s) -lt $$end ]; do \
			state=$$($(KUBECTL) -n $(KUBE_NS) get job "$$job" -o jsonpath='{range .status.conditions[?(@.status=="True")]}{.type}{" "}{end}'); \
			case "$$state" in *Complete*|*Failed*) break;; esac; sleep 5; \
		done; \
		$(KUBECTL) -n $(KUBE_NS) logs "job/$$job" --all-containers 2>/dev/null | tail -20; \
		case "$$state" in *Complete*) echo "snapshot taken.";; \
			*Failed*) echo "ERROR: the snapshot job failed (logs above)."; exit 1;; \
			*) echo "ERROR: the snapshot job did not finish in $(SNAPSHOT_TIMEOUT)s; check 'kubectl -n $(KUBE_NS) get job $$job'."; exit 1;; esac

# List the data volume's snapshots, oldest first.
snapshots: deploy-target
	@$(KUBECTL) -n $(KUBE_NS) get volumesnapshot --sort-by=.metadata.creationTimestamp \
		-o custom-columns='NAME:.metadata.name,READY:.status.readyToUse,SIZE:.status.restoreSize,CREATED:.metadata.creationTimestamp,SOURCE:.spec.source.persistentVolumeClaimName'

# Replace the data volume with one restored from a snapshot. Everything written after
# the snapshot is rolled back. It stops gofer for the swap, and keeps the current
# volume (reclaim policy Retain) so you can go back. CONFIRM must repeat the snapshot
# name; without it, the target prints the plan and changes nothing.
restore: deploy-target
	@[ -n "$(SNAPSHOT)" ] || { echo "usage: make restore SNAPSHOT=<name> CONFIRM=<name>  (names: make snapshots)"; exit 1; }
	@ready=$$($(KUBECTL) -n $(KUBE_NS) get volumesnapshot "$(SNAPSHOT)" -o jsonpath='{.status.readyToUse}' 2>/dev/null); \
		[ "$$ready" = true ] || { echo "ERROR: snapshot $(SNAPSHOT) not found in namespace $(KUBE_NS), or not ready to use."; exit 1; }
	@$(KUBECTL) -n $(KUBE_NS) get pvc $(DATA_CLAIM) >/dev/null 2>&1 || { \
		echo "ERROR: there is no $(DATA_CLAIM) to replace. For a new cluster or namespace, see docs/backup-restore.md."; exit 1; }
	@pv=$$($(KUBECTL) -n $(KUBE_NS) get pvc $(DATA_CLAIM) -o jsonpath='{.spec.volumeName}'); \
		taken=$$($(KUBECTL) -n $(KUBE_NS) get volumesnapshot "$(SNAPSHOT)" -o jsonpath='{.status.creationTime}'); \
		echo "This replaces $(DATA_CLAIM) (volume $$pv) with a new volume restored from $(SNAPSHOT), taken $$taken."; \
		echo "gofer stops for the swap. Everything written after the snapshot is rolled back."; \
		echo "The current volume $$pv is kept, so you can go back (the steps are printed at the end)."
	@[ "$(CONFIRM)" = "$(SNAPSHOT)" ] || { echo; echo "Nothing changed. To proceed, repeat the snapshot name: CONFIRM=$(SNAPSHOT)"; exit 1; }
	@KUBE_NS="$(KUBE_NS)" DATA_CLAIM="$(DATA_CLAIM)" \
		SNAPSHOT="$(SNAPSHOT)" CONFIRM="$(CONFIRM)" \
		DATA_RECLAIM_POLICY="$(DATA_RECLAIM_POLICY)" RESTORE_TIMEOUT="$(RESTORE_TIMEOUT)" \
		ROLLOUT_TIMEOUT="$(ROLLOUT_TIMEOUT)" EXPAND_TIMEOUT="$(EXPAND_TIMEOUT)" bash hack/restore/restore.sh $(KUBECTL)

# ---- old images (README, "Old images") -----------------------------------------
#
# Only the images a cluster runs are kept. make deploy locks the images it deploys on
# their Azure registry and releases the locks it set on the images it replaced
# (hack/registrypurge/protect.sh, which records its locks in the ConfigMap
# gofer-image-locks); a scheduled task of the registry's own then deletes, weekly,
# every tag of PURGE_REPOS that is not locked and is older than PURGE_AGO, then every
# manifest there that no tag names and is older than PURGE_AGO. A deploy that is not
# make deploy (kubectl set image, an AgentApp patch) locks nothing: run
# make registry-protect after it.
#
#   make registry-purge-dry-run ACR_NAME=<registry> [ACR_SUBSCRIPTION=<id>]  what it would delete now
#   make registry-purge-apply   ACR_NAME=<registry> [ACR_SUBSCRIPTION=<id>]  install or update the task
#   make registry-purge-runs    ACR_NAME=<registry> [ACR_SUBSCRIPTION=<id>]  its recent runs
#   make registry-purge-down    ACR_NAME=<registry> [ACR_SUBSCRIPTION=<id>]  remove it (deletes no image)
#   make registry-protect KUBECONFIG=<file>  lock what the cluster runs, release what it no longer runs
#
# ACR_NAME is the registry's name (without .azurecr.io) and ACR_SUBSCRIPTION the
# subscription that holds it, when that is not az's default: parameters, never written
# into this repository. The registry may be shared: the task and the locks touch only
# PURGE_REPOS (with the registry namespace, if IMAGE has one). Locks are released
# only by the cluster that set them, and never one set by hand. PURGE_KEEP keeps the
# newest that many tags whether locked or not (acr purge counts locked tags toward
# it), so with the running tag newest, PURGE_KEEP=N keeps N-1 others.
# PURGE_UNTAGGED=false deletes tags only, which frees no storage.
ACR_NAME ?=
ACR_SUBSCRIPTION ?=
PURGE_REPOS ?= gofer gofer-runtime
PURGE_KEEP ?= 0
PURGE_AGO ?= 1d
PURGE_SCHEDULE ?= 0 4 * * 0
PURGE_UNTAGGED ?= true
PURGE_TASK := gofer-purge
# The timer `az acr task create --schedule` names, which apply updates in place.
PURGE_TIMER := t1
# Each run's step timeout, in seconds (az acr task create's default; an update that
# names none would fall back to the registry's 600).
PURGE_TIMEOUT := 3600
# make deploy locks the images it deploys and releases the ones it replaced; false skips both.
REGISTRY_PROTECT ?= true
PROTECT_ON = $(filter-out false,$(REGISTRY_PROTECT))
PROTECT_SH = KUBE_NS="$(KUBE_NS)" PURGE_REPOS="$(PURGE_REPOS)" ACR_SUBSCRIPTION="$(ACR_SUBSCRIPTION)" bash hack/registrypurge/protect.sh
# One deploy's lock and sync share an ID, made once per make run, which names its
# claims on the images it deploys. registry-protect names no deploy, whatever the
# environment holds.
PROTECT_ID = $(eval PROTECT_ID := $(shell date -u +%Y%m%d%H%M%S)-$(shell od -An -N4 -tx4 /dev/urandom | tr -d ' \n'))$(PROTECT_ID)
PROTECT_DEPLOY_SH = PROTECT_DEPLOY=1 PROTECT_DEPLOY_ID="$(PROTECT_ID)" IMAGE="$(IMAGE)" RUNTIME_IMAGE="$(RUNTIME_IMAGE)" $(PROTECT_SH)

# Every value is checked here, in make, before any of it reaches a shell: each is
# made only of the characters listed (SELECTOR_STRIP removes them; anything left is
# refused), so none can carry quotes or shell syntax. Repository names admit no "."
# either, since acr purge reads the name as a regular expression. A number has no
# leading zero: acr purge reads --min-tags as Go reads an integer literal, so 010 is
# eight and 00 keeps nothing.
PURGE_LOWER := a b c d e f g h i j k l m n o p q r s t u v w x y z
PURGE_DIGITS := 0 1 2 3 4 5 6 7 8 9
# $(call purge_only,<value>,<characters>): yes when the value is one word of only them.
purge_only = $(if $(filter 1,$(words $(1))),$(if $(call SELECTOR_STRIP,$(1),$(2)),,yes))
# $(call purge_number,<value>): yes when the value is a whole number without a leading zero.
purge_number = $(if $(call purge_only,$(1),$(PURGE_DIGITS)),$(if $(filter-out 0,$(1)),$(if $(filter 0%,$(1)),,yes),yes))
PURGE_REPOS_OK = $(if $(strip $(PURGE_REPOS)),$(if $(strip $(foreach r,$(PURGE_REPOS),$(if $(call purge_only,$(r),$(PURGE_LOWER) $(PURGE_DIGITS) _ - /),$(if $(filter -% /% %/,$(r)),x),x))),,yes))
PURGE_KEEP_OK = $(call purge_number,$(PURGE_KEEP))
PURGE_AGO_OK = $(if $(filter %d,$(PURGE_AGO)),$(call purge_number,$(PURGE_AGO:%d=%)))
# One word, true or false: $(filter) alone would admit "false true".
PURGE_UNTAGGED_OK = $(if $(filter 1,$(words $(PURGE_UNTAGGED))),$(filter true false,$(PURGE_UNTAGGED)))
PURGE_UNTAGGED_ON = $(filter true,$(PURGE_UNTAGGED_OK))
PURGE_SCHEDULE_OK = $(if $(filter 5,$(words $(PURGE_SCHEDULE))),$(if $(strip $(call SELECTOR_STRIP,$(PURGE_SCHEDULE),$(PURGE_DIGITS) * / - $(COMMA))),,yes))
COMMA := ,
# A recipe line: nothing when the condition holds, else the message and a failure.
purge_require = $(if $(1),:,echo "ERROR: $(2)"; exit 1)

AZ_ACR = --registry $(ACR_NAME) $(if $(ACR_SUBSCRIPTION),--subscription $(ACR_SUBSCRIPTION))
# Deletes every tag of each repository (beyond the newest PURGE_KEEP) that is older
# than PURGE_AGO and not locked. With --untagged it then deletes every manifest in
# those repositories that no tag names and that is older than PURGE_AGO: the images
# those tags named, and any other, such as an image pushed by digest alone. It never
# deletes a locked tag or manifest (no --include-locked), a referrer (an attestation
# or signature; the registry deletes those of a deleted image with it), or an image
# inside a tagged index. --min-untagged-manifests 0 keeps no extra untagged manifest
# but makes purge weigh locked ones: without it, purge skips a locked manifest before
# reading it, so a locked index pinned by digest alone would lose its platform images.
PURGE_CMD = acr purge $(foreach r,$(PURGE_REPOS),--filter '$(r):.*') --ago $(PURGE_AGO) --min-tags $(PURGE_KEEP)$(if $(PURGE_UNTAGGED_ON), --untagged --min-untagged-manifests 0)

registry-check:
	@$(call purge_require,$(ACR_NAME),set ACR_NAME=<the registry's name> (README$(COMMA) \"Old images\").)
	@$(call purge_require,$(call purge_only,$(ACR_NAME),$(PURGE_LOWER) $(PURGE_DIGITS)),ACR_NAME must be a registry name: lowercase letters and digits$(COMMA) without .azurecr.io.)
	@$(call purge_require,$(if $(ACR_SUBSCRIPTION),$(call purge_only,$(ACR_SUBSCRIPTION),$(PURGE_DIGITS) a b c d e f A B C D E F -),yes),ACR_SUBSCRIPTION must be a subscription ID.)
	@$(call purge_require,$(PURGE_REPOS_OK),PURGE_REPOS must be one or more repository names: lowercase letters$(COMMA) digits$(COMMA) _ - and /.)
	@$(call purge_require,$(PURGE_KEEP_OK),PURGE_KEEP must be a whole number without a leading zero.)
	@$(call purge_require,$(PURGE_AGO_OK),PURGE_AGO must be a number of days without a leading zero$(COMMA) such as 1d.)
	@$(call purge_require,$(PURGE_SCHEDULE_OK),PURGE_SCHEDULE must be a five-field cron expression$(COMMA) e.g. \"0 4 * * 0\".)
	@$(call purge_require,$(PURGE_UNTAGGED_OK),PURGE_UNTAGGED must be true or false.)
	@# Only digits, * / - and commas are left, so the schedule is safe in quotes.
	@printf '%s\n' '$(strip $(PURGE_SCHEDULE))' | awk -f hack/registrypurge/schedule.awk || { \
		echo "ERROR: PURGE_SCHEDULE must be a five-field cron expression in range (minute 0-59$(COMMA) hour 0-23$(COMMA) day 1-31$(COMMA) month 1-12$(COMMA) weekday 0-6)$(COMMA) e.g. \"0 4 * * 0\"."; exit 1; }
	@command -v az >/dev/null 2>&1 || { echo "ERROR: the Azure CLI (az) is required."; exit 1; }
	@az acr show --name $(ACR_NAME) $(if $(ACR_SUBSCRIPTION),--subscription $(ACR_SUBSCRIPTION)) -o none 2>/dev/null || { \
		echo "ERROR: registry $(ACR_NAME) not found. Sign in with 'az login', or set ACR_SUBSCRIPTION to the subscription that holds it."; exit 1; }

# The purge, run once in the registry with --dry-run: it lists what it would delete
# now, and deletes nothing.
registry-purge-dry-run: registry-check
	az acr run $(AZ_ACR) --cmd "$(PURGE_CMD) --dry-run" /dev/null

# Install the scheduled task, or update it in place with the current settings: its
# command, then its timer's schedule when that differs (the registry refuses to set a
# timer to the schedule it already has). Whether it exists is read from the registry's
# task list: only a list that succeeds without the task means create (a create
# replaces a task of that name), and a failed read changes nothing. An existing task
# is never deleted first, so a refused update leaves it as it was (or, if the
# schedule is refused, with the new command on the old schedule). It runs in the
# registry with the registry's own access, so no credential is stored.
registry-purge-apply: registry-check
	@tasks=$$(az acr task list $(AZ_ACR) --query "[].name" -o tsv) || { \
		echo "ERROR: could not list the tasks on $(ACR_NAME), so whether $(PURGE_TASK) exists is unknown; nothing was changed. Retry."; exit 1; }; \
	if printf '%s\n' "$$tasks" | grep -qx '$(PURGE_TASK)'; then \
		echo "updating task $(PURGE_TASK) on $(ACR_NAME)"; \
		az acr task update --name $(PURGE_TASK) $(AZ_ACR) --context /dev/null --cmd "$(PURGE_CMD)" --timeout $(PURGE_TIMEOUT) -o none || { \
			echo "ERROR: the task's command was not updated; the task is unchanged."; exit 1; }; \
		current=$$(az acr task timer list --name $(PURGE_TASK) $(AZ_ACR) --query "[?name=='$(PURGE_TIMER)'].schedule | [0]" -o tsv 2>/dev/null) || current=; \
		if [ "$$current" = "$(strip $(PURGE_SCHEDULE))" ]; then \
			echo "schedule unchanged ('$(strip $(PURGE_SCHEDULE))')"; \
		else \
			az acr task timer update --name $(PURGE_TASK) $(AZ_ACR) --timer-name $(PURGE_TIMER) --schedule "$(strip $(PURGE_SCHEDULE))" -o none || { \
				echo "ERROR: the task's command was updated, but not its schedule (timer $(PURGE_TIMER)); it runs the new command on the old schedule. Check it with 'az acr task timer list --name $(PURGE_TASK) --registry $(ACR_NAME)'."; exit 1; }; \
		fi; \
	else \
		echo "creating task $(PURGE_TASK) on $(ACR_NAME)"; \
		az acr task create --name $(PURGE_TASK) $(AZ_ACR) --context /dev/null \
			--cmd "$(PURGE_CMD)" --schedule "$(strip $(PURGE_SCHEDULE))" --timeout $(PURGE_TIMEOUT) -o none || exit 1; \
	fi
	@echo "task $(PURGE_TASK) on $(ACR_NAME): '$(strip $(PURGE_SCHEDULE))' (UTC), deleting every tag of $(PURGE_REPOS) that is not locked and is older than $(PURGE_AGO)$(if $(filter-out 0,$(PURGE_KEEP)), beyond the newest $(PURGE_KEEP))$(if $(PURGE_UNTAGGED_ON),; untagged manifests older than $(PURGE_AGO) go too,; deleting tags only (PURGE_UNTAGGED=false))."

registry-purge-runs: registry-check
	az acr task list-runs --name $(PURGE_TASK) $(AZ_ACR) --top 10 -o table

# Remove the task. Every image stays.
registry-purge-down: registry-check
	az acr task delete --name $(PURGE_TASK) $(AZ_ACR) --yes

# Lock every image the cluster runs (the StatefulSet, the snapshot CronJob and the
# AgentApp), then release each lock it set earlier on an image the cluster no longer
# runs, so the purge keeps exactly what runs. make deploy does the same; run this
# after any other deploy (kubectl set image, an AgentApp patch). It releases nothing
# when it cannot read what the cluster runs or lock it.
registry-protect: deploy-target
	@command -v az >/dev/null 2>&1 || { echo "ERROR: the Azure CLI (az) is required."; exit 1; }
	@PROTECT_DEPLOY= PROTECT_DEPLOY_ID= IMAGE= RUNTIME_IMAGE= $(PROTECT_SH) sync $(KUBECTL)

# ---- optional model gateway (docs/adr/0008-model-gateway.md) -------------------
# By default gofer brokers the chat-model token to each run (AI_TOKEN in
# gofer-secrets, vended per run). This profile replaces that: agentgateway holds the
# upstream key (Secret gofer-model-gateway, key AI_TOKEN) and one shared request
# budget, runs present their run credential to it, and gofer holds no model key.
#
#   make model-gateway-apply KUBECONFIG=<file>   install it and point gofer at it
#   make model-gateway-check KUBECONFIG=<file>   check the deployed profile
#   make model-gateway-down  KUBECONFIG=<file>   back to per-run vending
#   make model-gateway-test                      the end-to-end check, locally
#
# The key: model-gateway-apply takes it from AI_TOKEN in your shell (also how to
# rotate it), or else moves it out of gofer-secrets; either way gofer-secrets ends
# with none. Only model-gateway-apply writes the key: make deploy never does.
# The upstream (MODEL_GATEWAY_UPSTREAM) is the origin every AI_CONNECTIONS endpoint
# names today, and is recorded on the gateway: later applies and deploys reuse it, and
# changing it takes model-gateway-down first. The gateway serves each endpoint's API
# (.../chat/completions or .../responses) at its own /v1 path and passes the model
# through. model-gateway-down restores the AI_CONNECTIONS saved at installation.
# The budget: MODEL_GATEWAY_BURST requests at once, then MODEL_GATEWAY_REFILL per
# MODEL_GATEWAY_INTERVAL.
#
# MODEL_GATEWAY_UPSTREAM empty means the provider an installed gateway already
# fronts, else GitHub Copilot.
MODEL_GATEWAY_UPSTREAM ?=
MODEL_GATEWAY_BURST ?= 20
MODEL_GATEWAY_REFILL ?= 2
MODEL_GATEWAY_INTERVAL ?= 1s
MODEL_GATEWAY_VERSION ?= v1.7.0
MODEL_GATEWAY_URL = http://gofer-model-gateway.$(KUBE_NS).svc.cluster.local
MODEL_GATEWAY_LOCAL_PORT ?= 18480

MODEL_GATEWAY_ENV = KUBE_NS="$(KUBE_NS)" MODEL_GATEWAY_URL="$(MODEL_GATEWAY_URL)" MODEL_GATEWAY_UPSTREAM="$(MODEL_GATEWAY_UPSTREAM)" \
	MODEL_GATEWAY_BURST="$(MODEL_GATEWAY_BURST)" MODEL_GATEWAY_REFILL="$(MODEL_GATEWAY_REFILL)" MODEL_GATEWAY_INTERVAL="$(MODEL_GATEWAY_INTERVAL)" \
	MODEL_GATEWAY_LOCAL_PORT="$(MODEL_GATEWAY_LOCAL_PORT)" ROLLOUT_TIMEOUT="$(ROLLOUT_TIMEOUT)"
MODEL_GATEWAY_SH = $(MODEL_GATEWAY_ENV) bash hack/model-gateway/model-gateway.sh

# Install (or update, or rotate the key with AI_TOKEN=...) and point gofer at it.
# hack/model-gateway/model-gateway.sh checks every write and removes gofer's copy of
# the key only once the gateway holds it and gofer's config points at the gateway.
model-gateway-apply: deploy-target
	@case "$(MODEL_GATEWAY_BURST)$(MODEL_GATEWAY_REFILL)" in *[!0-9]*) echo "ERROR: MODEL_GATEWAY_BURST and MODEL_GATEWAY_REFILL must be positive integers."; exit 1;; esac
	@[ "$(MODEL_GATEWAY_BURST)" -gt 0 ] && [ "$(MODEL_GATEWAY_REFILL)" -gt 0 ] || { echo "ERROR: MODEL_GATEWAY_BURST and MODEL_GATEWAY_REFILL must be positive integers."; exit 1; }
	@echo "$(MODEL_GATEWAY_INTERVAL)" | grep -Eq '^[0-9]+(ms|s|m|h)$$' || { echo "ERROR: MODEL_GATEWAY_INTERVAL must be a duration such as 1s, 500ms or 1m."; exit 1; }
	@[ -z "$(MODEL_GATEWAY_UPSTREAM)" ] || echo "$(MODEL_GATEWAY_UPSTREAM)" | grep -Eq '^https?://[^/@|[:space:]]+(/[^|[:space:]]*)?$$' || { echo "ERROR: MODEL_GATEWAY_UPSTREAM must be an http(s) URL."; exit 1; }
	@$(MODEL_GATEWAY_SH) apply $(KUBECTL)
	@echo "model gateway: budget $(MODEL_GATEWAY_BURST) at once then $(MODEL_GATEWAY_REFILL) per $(MODEL_GATEWAY_INTERVAL). Check it with 'make model-gateway-check'."

# A check of the deployed profile: the gateway is up, gofer holds no model key, routes
# every connection through the gateway and has its original endpoints saved, and the
# gateway refuses a caller without a run credential. That a run's call succeeds
# without the key, on a shared budget, and per model is model-gateway-test's job.
model-gateway-check: deploy-target
	@$(MODEL_GATEWAY_SH) check $(KUBECTL)

# Back to per-run vending: the key returns to gofer-secrets and AI_CONNECTIONS to the
# endpoints saved at installation (verbatim; no upstream is assumed), then the gateway
# is removed. The gofer-model-gateway Secret is kept.
model-gateway-down: deploy-target
	@$(MODEL_GATEWAY_SH) down $(KUBECTL)

# The end-to-end check on this machine: the pinned agentgateway release, on the
# shipped config, in front of a fake provider (internal/modelgateway). Fetches the
# release binary for this OS into bin/ once, checked against its published sha256.
MODEL_GATEWAY_BIN = bin/agentgateway-$(MODEL_GATEWAY_VERSION)
model-gateway-test: $(MODEL_GATEWAY_BIN)
	AGENTGATEWAY_BIN="$(abspath $(MODEL_GATEWAY_BIN))" go test -count=1 -v -run TestModelGateway ./internal/modelgateway/

$(MODEL_GATEWAY_BIN):
	@os=$$(uname -s | tr A-Z a-z); arch=$$(uname -m); case "$$arch" in x86_64) arch=amd64;; aarch64) arch=arm64;; esac; \
		asset="agentgateway-$$os-$$arch"; url="https://github.com/agentgateway/agentgateway/releases/download/$(MODEL_GATEWAY_VERSION)/$$asset"; \
		mkdir -p bin && tmp="$$(mktemp -d)" && \
		curl -fsSL -o "$$tmp/$$asset" "$$url" && curl -fsSL -o "$$tmp/$$asset.sha256" "$$url.sha256" && \
		want="$$(awk '{print $$1}' "$$tmp/$$asset.sha256")" && got="$$(shasum -a 256 "$$tmp/$$asset" | awk '{print $$1}')" && \
		[ -n "$$want" ] && [ "$$want" = "$$got" ] || { echo "ERROR: $$asset failed its sha256 check"; rm -rf "$$tmp"; exit 1; }; \
		chmod +x "$$tmp/$$asset" && mv "$$tmp/$$asset" "$@" && rm -rf "$$tmp"

# Tear down gofer's app components (leaves the cluster + AEI in place).
dev-down:
	-$(KUBECTL) delete -f deploy/k8s/overlays/dev/agentapp.yaml --ignore-not-found
	-$(KUBECTL) delete -k deploy/k8s/base
	-$(KUBECTL) delete namespace $(KUBE_NS)

# Port-forward the web tier to the host.
dev-forward:
	$(KUBECTL) -n $(KUBE_NS) port-forward svc/gofer $(WEB_LOCAL_PORT):8080

# Tail the web tier logs.
dev-logs:
	$(KUBECTL) -n $(KUBE_NS) logs -l app.kubernetes.io/name=gofer -f

# ---- optional monitoring stack (Prometheus + Grafana) ------------------------
# Scrapes gofer's own /metrics (app-level aggregates) and the aei-controller's
# /metrics (the aei_run_* per-run timing). Opt-in; not part of dev-up.
monitoring-load: kind-engine
	$(KIND_ENGINE) pull $(PROMETHEUS_IMAGE) && $(KIND_ENGINE) save $(PROMETHEUS_IMAGE) -o prom.tar && kind load image-archive prom.tar --name $(KIND_CLUSTER) && rm -f prom.tar
	$(KIND_ENGINE) pull $(GRAFANA_IMAGE) && $(KIND_ENGINE) save $(GRAFANA_IMAGE) -o graf.tar && kind load image-archive graf.tar --name $(KIND_CLUSTER) && rm -f graf.tar

dev-monitoring: cluster-up monitoring-load
	$(KUBECTL) apply -k deploy/k8s/monitoring
	$(KUBECTL) -n $(MONITORING_NS) rollout status deploy/prometheus --timeout=120s
	$(KUBECTL) -n $(MONITORING_NS) rollout status deploy/grafana --timeout=120s

dev-monitoring-down:
	-$(KUBECTL) delete -k deploy/k8s/monitoring

dev-forward-grafana:
	$(KUBECTL) -n $(MONITORING_NS) port-forward svc/grafana $(GRAFANA_LOCAL_PORT):3000

dev-forward-prometheus:
	$(KUBECTL) -n $(MONITORING_NS) port-forward svc/prometheus $(PROM_LOCAL_PORT):9090
