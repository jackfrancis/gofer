package aeicheck_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeKubectl records every call and answers the aei-controller Service lookup the
// way the scenario says. Every other call succeeds with no output, except the few the
// deploy path reads.
const fakeKubectl = `#!/bin/sh
printf '%s\n' "$*" >> "$MOCK_DIR/calls"
case "$*" in
*"-n aei-system get service aei-controller"*)
	[ -z "$MOCK_SLOW" ] || sleep 1
	case "$MOCK_SCENARIO" in
	ok) printf 'http 8080 TCP\ndispatch 8081 TCP\n' ;;
	old) printf 'http 8080 TCP\n' ;;
	wrongport) printf 'http 8080 TCP\ndispatch 8443 TCP\n' ;;
	udp) printf 'http 8080 TCP\ndispatch 8081 UDP\n' ;;
	forbidden)
		echo 'Error from server (Forbidden): services "aei-controller" is forbidden: User "deployer" cannot get resource "services" in API group "" in the namespace "aei-system"' >&2
		exit 1 ;;
	notfound)
		echo 'Error from server (NotFound): services "aei-controller" not found' >&2
		exit 1 ;;
	esac ;;
*"get crd agentproviderclasses.agents.x-k8s.io"*)
	case "$MOCK_GRANTS" in
	"") ;; # an AEI from before identity grants: the CRD has no identityGrants field
	crd-forbidden)
		echo 'Error from server (Forbidden): customresourcedefinitions.apiextensions.k8s.io "agentproviderclasses.agents.x-k8s.io" is forbidden: User "deployer" cannot get resource "customresourcedefinitions"' >&2
		exit 1 ;;
	*) printf 'array' ;;
	esac ;;
*"get agentproviderclasses -o json"*)
	if [ -f "$MOCK_DIR/list.forbidden" ]; then
		echo 'Error from server (Forbidden): agentproviderclasses.agents.x-k8s.io is forbidden: User "deployer" cannot list resource "agentproviderclasses"' >&2
		exit 1
	fi
	cat "$MOCK_DIR/list.json" 2>/dev/null || printf '{"items":[]}' ;;
*"patch agentproviderclass "*)
	# aei-grant's write: refused on request, else the class becomes its .after.json.
	name=$(printf '%s\n' "$*" | sed 's/.*patch agentproviderclass \([^ ]*\).*/\1/')
	if [ -f "$MOCK_DIR/patch.conflict" ]; then
		echo 'The request is invalid: the server rejected our request due to an error in our request (test operation failed)' >&2
		exit 1
	fi
	[ ! -f "$MOCK_DIR/class-$name.after.json" ] || cp "$MOCK_DIR/class-$name.after.json" "$MOCK_DIR/class-$name.json" ;;
*"get agentproviderclass "*)
	# A deployer with only 'list' (the default-class path) may not get a class.
	if [ -f "$MOCK_DIR/get.forbidden" ]; then
		echo 'Error from server (Forbidden): agentproviderclasses.agents.x-k8s.io is forbidden: User "deployer" cannot get resource "agentproviderclasses"' >&2
		exit 1
	fi
	name=$(printf '%s\n' "$*" | sed 's/.*get agentproviderclass \([^ ]*\).*/\1/')
	if [ -f "$MOCK_DIR/class-$name.json" ]; then
		cat "$MOCK_DIR/class-$name.json"
	else
		echo "Error from server (NotFound): agentproviderclasses.agents.x-k8s.io \"$name\" not found" >&2
		exit 1
	fi ;;
*"get configmap gofer-config -o name"*)
	if [ -n "$MOCK_NO_CONFIGMAP" ]; then
		echo 'Error from server (NotFound): configmaps "gofer-config" not found' >&2
		exit 1
	fi
	echo configmap/gofer-config ;;
*"get configmap gofer-config -o jsonpath={.data."*)
	if [ -n "$MOCK_NO_CONFIGMAP" ]; then
		echo 'Error from server (NotFound): configmaps "gofer-config" not found' >&2
		exit 1
	fi
	key=$(printf '%s\n' "$*" | sed 's/.*jsonpath={\.data\.\([A-Z_]*\)}.*/\1/')
	eval "printf '%s' \"\${MOCK_LIVE_$key:-}\"" ;;
*" kustomize "*)
	# The base renders as on a real deploy: kustomize needs no cluster.
	for a; do last=$a; done
	exec "$REAL_KUBECTL" kustomize "$last" ;;
*"apply -f "*gofer-config.yaml*)
	# gofer-config, committed first and alone: keep what was sent, to test the ConfigMap
	# rather than the calls; MOCK_APPLY_CONFLICT answers as the API server does when it
	# changed since the resourceVersion the manifest names.
	if [ -n "$MOCK_APPLY_CONFLICT" ]; then
		echo 'Error from server (Conflict): error when applying patch: Operation cannot be fulfilled on configmaps "gofer-config": the object has been modified; please apply your changes to the latest version and try again' >&2
		exit 1
	fi
	for a; do last=$a; done
	cp "$last" "$MOCK_DIR/applied.yaml" ;;
*"create --save-config -f "*gofer-config.yaml*)
	# A first deploy creates gofer-config; MOCK_CREATE_EXISTS: someone created it since.
	if [ -n "$MOCK_CREATE_EXISTS" ]; then
		echo 'Error from server (AlreadyExists): error when creating "gofer-config.yaml": configmaps "gofer-config" already exists' >&2
		exit 1
	fi
	for a; do last=$a; done
	cp "$last" "$MOCK_DIR/applied.yaml" ;;
*"apply -f "*base.rest.yaml*)
	for a; do last=$a; done
	cp "$last" "$MOCK_DIR/applied-rest.yaml" ;;
*"get configmap gofer-config -o json")
	# One revision of gofer-config: MOCK_LIVE_<KEY> values at resourceVersion 42; from the
	# second read on, MOCK_LATER_<KEY> values at resourceVersion 43 (a change between
	# prereqs and render).
	if [ -n "$MOCK_NO_CONFIGMAP" ]; then
		echo 'Error from server (NotFound): configmaps "gofer-config" not found' >&2
		exit 1
	fi
	echo read >>"$MOCK_DIR/cmreads"
	reads=$(wc -l <"$MOCK_DIR/cmreads")
	rv=42 later=
	if [ "$reads" -ge 2 ] && env | grep -q '^MOCK_LATER_'; then rv=43 later=1; fi
	{ env | sed -n 's/^MOCK_LIVE_//p'; [ -z "$later" ] || env | sed -n 's/^MOCK_LATER_//p'; } | "$REAL_JQ" -Rn --arg rv "$rv" \
		'[inputs | capture("^(?<k>[A-Z_]+)=(?<v>.*)$") | {(.k): .v}] | add // {} | {metadata: {name: "gofer-config", resourceVersion: $rv}, data: .}' ;;
*"delete service gofer-public"*)
	if [ -n "$MOCK_PUBLIC_DELETE_FAIL" ]; then
		echo 'Error from server (Forbidden): services "gofer-public" is forbidden' >&2
		exit 1
	fi
	: >"$MOCK_DIR/public-deleted" ;;
*"get service gofer-public"*)
	if [ -n "$MOCK_PUBLIC_SERVICE_EXISTS" ] && [ ! -f "$MOCK_DIR/public-deleted" ]; then
		echo service/gofer-public
	else
		echo 'Error from server (NotFound): services "gofer-public" not found' >&2
		exit 1
	fi ;;
*"get crd certificates.cert-manager.io middlewares.traefik.io"*)
	[ -z "$MOCK_NO_INGRESS_CRDS" ] || exit 1 ;;
*"get secret gofer-secrets -o json")
	# The whole Secret, built as the per-key reads below answer; MOCK_SECRET_READ_FAIL
	# fails the read.
	if [ -n "$MOCK_SECRET_READ_FAIL" ]; then
		echo 'Unable to connect to the server: net/http: TLS handshake timeout' >&2
		exit 1
	fi
	d='{}'
	for key in SESSION_SECRET VAULT_ENCRYPTION_KEY MINT_PUBLIC_KEY GITHUB_CLIENT_ID GITHUB_CLIENT_SECRET GITHUB_WRITE_CLIENT_ID GITHUB_WRITE_CLIENT_SECRET; do
		case $key in GITHUB_WRITE_CLIENT_*) [ -z "$MOCK_NO_WRITE_CLIENT" ] || continue ;; esac
		eval "v=\${MOCK_SECRET_$key:-}"
		[ "$v" != - ] || continue
		[ -n "$v" ] || v=$(printf '%s' "$key" | base64)
		d=$(printf '%s' "$d" | "$REAL_JQ" -c --arg k "$key" --arg v "$v" '.[$k] = $v')
	done
	printf '%s' "$d" | "$REAL_JQ" -c '{data: .}' ;;
*"get secret gofer-secrets"*)
	# Each key holds its own name (distinct client IDs), unless MOCK_SECRET_<KEY> says
	# otherwise ("-" for absent); MOCK_NO_WRITE_CLIENT empties the write pair.
	key=$(printf '%s\n' "$*" | sed -n 's/.*jsonpath={\.data\.\([A-Z_]*\)}.*/\1/p')
	case $key in GITHUB_WRITE_CLIENT_*) [ -z "$MOCK_NO_WRITE_CLIENT" ] || exit 0 ;; esac
	eval "v=\${MOCK_SECRET_$key:-}"
	if [ "$v" = - ]; then exit 0; fi
	if [ -n "$v" ]; then printf '%s' "$v"; else printf '%s' "$key" | base64; fi ;;
*"get secret aei-signing"*) printf 'eA==' ;;
*"config current-context"*) echo review-fake ;;
*"get cronjob gofer-snapshot"*) exit 1 ;;
*"get deployment gofer-model-gateway"*) ;; # not installed (--ignore-not-found: no output)
esac
exit 0
`

type result struct {
	output string
	err    error
	calls  []string
	dir    string // the fake's directory: applied.yaml is the base apply's manifest
}

// index returns the position of the first call containing part, or -1.
func (r result) index(part string) int {
	for i, c := range r.calls {
		if strings.Contains(c, part) {
			return i
		}
	}
	return -1
}

// run drives the real make target with kubectl replaced by fakeKubectl; no kubeconfig
// or live cluster is touched. The fake is found through PATH, so the recipe shell
// never word-splits its path (a TMPDIR with a space in it).
func run(t *testing.T, scenario string, env []string, args ...string) result {
	t.Helper()
	return runWith(t, scenario, nil, env, args...)
}

// runWith is run with files the fake reads from its directory: class-<name>.json for
// `get agentproviderclass <name>`, list.json for the list, and list.forbidden or
// get.forbidden to refuse those reads.
func runWith(t *testing.T, scenario string, files map[string]string, env []string, args ...string) result {
	t.Helper()
	for _, tool := range []string{"make", "bash", "awk", "sed", "jq", "base64"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("aei-check tests need %s: %v", tool, err)
		}
	}
	realKubectl, err := exec.LookPath("kubectl")
	if err != nil {
		t.Skipf("aei-check tests need kubectl (for kustomize, which needs no cluster): %v", err)
	}
	realJQ, err := exec.LookPath("jq") // the fake's own, whatever stand-in a test puts first
	if err != nil {
		t.Skipf("aei-check tests need jq: %v", err)
	}
	dir := t.TempDir()
	kubectl := filepath.Join(dir, "kubectl")
	if err := os.WriteFile(kubectl, []byte(fakeKubectl), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		mode := os.FileMode(0o600)
		if name == "jq" { // an executable stand-in for jq, found first on PATH
			mode = 0o700
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "make", append([]string{"--no-print-directory", "SHELL=/bin/sh",
		"KUBE_NS=gofer", "KUBE_CONTEXT=review-fake", "KUBECTL=kubectl --context review-fake",
		"ROLLOUT_TIMEOUT=1s"}, args...)...)
	cmd.Dir = filepath.Clean(filepath.Join(wd, "../.."))
	// Keep only the tool search path: no Make overrides, shell hooks or deployment
	// configuration from the caller.
	cmd.Env = append([]string{
		"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + dir, "LC_ALL=C",
		"MOCK_DIR=" + dir, "MOCK_SCENARIO=" + scenario, "REAL_KUBECTL=" + realKubectl, "REAL_JQ=" + realJQ,
	}, env...)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("make timed out: %s", out)
	}
	r := result{output: string(out), err: err, dir: dir}
	if b, readErr := os.ReadFile(filepath.Join(dir, "calls")); readErr == nil {
		r.calls = strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	return r
}

// The check passes only when the Service serves a port named dispatch on the TCP port
// gofer-config dials (8081), and says why otherwise.
func TestAEICheckRequiresTheDispatchListener(t *testing.T) {
	for _, tc := range []struct {
		scenario string
		ok       bool
		want     []string
	}{
		{scenario: "ok", ok: true},
		{scenario: "old", want: []string{"TCP 8081", "http 8080 TCP", "Upgrade AEI"}},
		{scenario: "wrongport", want: []string{"TCP 8081", "dispatch 8443 TCP", "Upgrade AEI"}},
		{scenario: "udp", want: []string{"TCP 8081", "dispatch 8081 UDP", "Upgrade AEI"}},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			r := run(t, tc.scenario, nil, "aei-check")
			if tc.ok != (r.err == nil) {
				t.Fatalf("aei-check ok = %v, want %v:\n%s", r.err == nil, tc.ok, r.output)
			}
			for _, w := range tc.want {
				if !strings.Contains(r.output, w) {
					t.Errorf("output does not mention %q:\n%s", w, r.output)
				}
			}
		})
	}
}

// A failed lookup is reported as itself, not as an old AEI: a deploy identity without
// the new cross-namespace grant sees the API server's Forbidden and the permission it
// needs.
func TestAEICheckReportsTheLookupError(t *testing.T) {
	for scenario, server := range map[string]string{
		"forbidden": `services "aei-controller" is forbidden`,
		"notfound":  `services "aei-controller" not found`,
	} {
		t.Run(scenario, func(t *testing.T) {
			r := run(t, scenario, nil, "aei-check")
			if r.err == nil {
				t.Fatalf("aei-check passed:\n%s", r.output)
			}
			for _, w := range []string{server, "'get' on services/aei-controller in aei-system"} {
				if !strings.Contains(r.output, w) {
					t.Errorf("output does not mention %q:\n%s", w, r.output)
				}
			}
			if strings.Contains(r.output, "Upgrade AEI") {
				t.Errorf("a failed lookup is reported as an old AEI:\n%s", r.output)
			}
		})
	}
}

// Under make -j the checks run side by side, but nothing is applied and the pod is not
// restarted until they have all passed: a deploy onto an AEI without the dispatch
// listener must leave the running pod alone. The lookup is slowed so an apply that
// did not wait for it would be seen.
func TestDeployAppliesNothingUntilTheChecksPass(t *testing.T) {
	slow := []string{"MOCK_SLOW=1"}
	r := run(t, "old", slow, "-j4", "deploy")
	if r.err == nil {
		t.Fatalf("deploy passed against an AEI without the dispatch listener:\n%s", r.output)
	}
	for _, c := range r.calls {
		if strings.Contains(c, " apply ") || strings.Contains(c, "rollout") {
			t.Errorf("deploy ran %q although aei-check failed", c)
		}
	}

	r = run(t, "ok", slow, "-j4", "deploy")
	if r.err != nil {
		t.Fatalf("deploy: %v\n%s", r.err, r.output)
	}
	lookup, apply := r.index("get service aei-controller"), r.index(" apply ")
	if lookup < 0 || apply < 0 || apply < lookup {
		t.Errorf("apply (call %d) did not follow the dispatch check (call %d):\n%s", apply, lookup, strings.Join(r.calls, "\n"))
	}
}

// writes reports the calls that change the cluster.
func (r result) writes() []string {
	var w []string
	for _, c := range r.calls {
		for _, verb := range []string{" apply ", " create ", " patch ", " delete ", "rollout"} {
			if strings.Contains(" "+c+" ", verb) {
				w = append(w, c)
				break
			}
		}
	}
	return w
}

// dev-up, too, writes nothing to the cluster (namespace, gofer-secrets with the verify
// key and any supplied GitHub credential, the manifests) until aei-check has passed,
// also under make -j. The kind and image steps are skipped with -o; they never touch
// gofer's objects.
func TestDevUpWritesNothingUntilTheChecksPass(t *testing.T) {
	env := []string{"MOCK_SLOW=1", "MINT_PUBLIC_KEY=test-key", "GITHUB_CLIENT_ID=test-client"}
	skip := []string{"-o", "cluster-up", "-o", "kind-load", "-o", "kind-load-runtime", "-j4", "dev-up"}

	r := run(t, "old", env, skip...)
	if r.err == nil {
		t.Fatalf("dev-up passed against an AEI without the dispatch listener:\n%s", r.output)
	}
	if w := r.writes(); len(w) > 0 {
		t.Errorf("dev-up wrote to the cluster although aei-check failed:\n%s", strings.Join(w, "\n"))
	}

	r = run(t, "ok", env, skip...)
	if r.err != nil {
		t.Fatalf("dev-up: %v\n%s", r.err, r.output)
	}
	lookup := r.index("get service aei-controller")
	w := r.writes()
	if lookup < 0 || len(w) == 0 || r.index(w[0]) < lookup {
		t.Errorf("dev-up wrote before the dispatch check (call %d):\n%s", lookup, strings.Join(r.calls, "\n"))
	}
	if r.index("patch secret gofer-secrets") < 0 {
		t.Errorf("dev-up did not write gofer-secrets:\n%s", strings.Join(r.calls, "\n"))
	}
}

// grant is one entry of an AgentProviderClass's spec.identityGrants.
type grant map[string]any

// goferGrant is the grant gofer needs, edited by each case.
func goferGrant(edit ...func(grant)) grant {
	g := grant{
		"namespace": "gofer", "app": "gofer",
		"audiences":       []string{"gofer-agent"},
		"maxScopes":       []string{"signals:read", "metadata:write"},
		"subjectPrefixes": []string{"github:"},
	}
	for _, e := range edit {
		e(g)
	}
	return g
}

// otherGrant belongs to another tenant, with everything gofer would need.
var otherGrant = grant{
	"namespace": "team-a", "app": "pyfer", "audiences": []string{"gofer-agent"},
	"maxScopes": []string{"signals:read", "metadata:write"}, "subjectPrefixes": []string{"github:"},
}

// classJSON renders an AgentProviderClass as kubectl -o json would.
func classJSON(t *testing.T, name string, isDefault bool, grants ...grant) map[string]any {
	t.Helper()
	meta := map[string]any{"name": name, "resourceVersion": "7"}
	if isDefault {
		meta["annotations"] = map[string]string{"agents.x-k8s.io/is-default-class": "true"}
	}
	spec := map[string]any{"provider": "agent-sandbox"}
	if grants != nil {
		spec["identityGrants"] = grants
	}
	return map[string]any{"apiVersion": "agents.x-k8s.io/v1alpha1", "kind": "AgentProviderClass", "metadata": meta, "spec": spec}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func set(k string, v any) func(grant) { return func(g grant) { g[k] = v } }
func drop(k string) func(grant)       { return func(g grant) { delete(g, k) } }

func checkOutput(t *testing.T, r result, ok bool, want, not []string) {
	t.Helper()
	if ok != (r.err == nil) {
		t.Fatalf("aei-check ok = %v, want %v:\n%s", r.err == nil, ok, r.output)
	}
	for _, w := range want {
		if !strings.Contains(r.output, w) {
			t.Errorf("output does not mention %q:\n%s", w, r.output)
		}
	}
	for _, w := range not {
		if strings.Contains(r.output, w) {
			t.Errorf("output mentions %q:\n%s", w, r.output)
		}
	}
}

// From agent-execution-interface PR #32 on, AEI mints gofer's run credentials only
// under an administrator's grant on the provider class, for gofer's exact namespace
// and app; without one every run is refused. The check passes against an AEI from
// before grants, and otherwise names what the grant lacks and the entry to add. It
// compares whole strings, as AEI does, and counts only the subjects gofer dispatches
// ("github:<numeric id>").
func TestAEICheckRequiresTheIdentityGrant(t *testing.T) {
	entry := []string{"- namespace: gofer", "app: gofer", "audiences: [gofer-agent]",
		"maxScopes: [signals:read, metadata:write]", `subjectPrefixes: ["github:"]`, "Nothing was applied"}
	noUser := append([]string{"authorizes no subject gofer dispatches"}, entry...)
	exactOnly := func(subjects ...string) func(grant) {
		return func(g grant) { delete(g, "subjectPrefixes"); g["subjects"] = subjects }
	}
	for _, tc := range []struct {
		name   string
		grants []grant // nil: the class has no identityGrants
		ok     bool
		want   []string
		not    []string
	}{
		{name: "granted", grants: []grant{otherGrant, goferGrant()}, ok: true, not: []string{"WARNING", "ERROR"}},
		{name: "shorter prefix", grants: []grant{goferGrant(set("subjectPrefixes", []string{"git"}))}, ok: true, not: []string{"WARNING", "ERROR"}},
		{name: "exact numeric subject", grants: []grant{goferGrant(exactOnly("github:1"))}, ok: true,
			want: []string{"WARNING", "only the users it names"}, not: []string{"ERROR"}},
		{name: "narrower numeric prefix", grants: []grant{goferGrant(set("subjectPrefixes", []string{"github:12"}))}, ok: true,
			want: []string{"WARNING", "only the users it names"}, not: []string{"ERROR"}},
		{name: "login subject", grants: []grant{goferGrant(exactOnly("github:octocat"))}, want: noUser, not: []string{"WARNING"}},
		{name: "zero-padded subject", grants: []grant{goferGrant(exactOnly("github:00042"))}, want: noUser, not: []string{"WARNING"}},
		{name: "zero-padded prefix", grants: []grant{goferGrant(set("subjectPrefixes", []string{"github:0"}))}, want: noUser, not: []string{"WARNING"}},
		{name: "numeric subject with a zero inside", grants: []grant{goferGrant(exactOnly("github:1002"))}, ok: true,
			want: []string{"WARNING"}, not: []string{"ERROR"}},
		{name: "login prefix", grants: []grant{goferGrant(set("subjectPrefixes", []string{"github:octo"}))}, want: noUser, not: []string{"WARNING"}},
		{name: "workload only", grants: []grant{goferGrant(exactOnly(""))}, want: append([]string{"workload-only"}, noUser...), not: []string{"WARNING"}},
		{name: "no subjects", grants: []grant{goferGrant(drop("subjectPrefixes"))}, want: noUser, not: []string{"WARNING"}},
		{name: "other providers", grants: []grant{goferGrant(exactOnly("google:1", "microsoft:1", "github:"), set("subjectPrefixes", []string{"user:"}))},
			want: noUser, not: []string{"WARNING"}},
		{name: "subject with a trailing newline", grants: []grant{goferGrant(exactOnly("github:1\n"))}, want: noUser, not: []string{"WARNING"}},
		{name: "prefix with a trailing newline", grants: []grant{goferGrant(set("subjectPrefixes", []string{"github:\n"}))}, want: noUser},
		{name: "another tenant's grant only", grants: []grant{otherGrant},
			want: append([]string{"no identity grant for gofer/gofer", "make aei-grant AGENT_PROVIDER_CLASS=isolated"}, entry...)},
		{name: "a declarative grant for the namespace", grants: []grant{goferGrant(drop("app"))}, want: append([]string{"no identity grant for gofer/gofer"}, entry...)},
		{name: "no grants", want: append([]string{"no identity grant for gofer/gofer"}, entry...)},
		{name: "no audience", grants: []grant{goferGrant(set("audiences", []string{"pyfer-agent"}))},
			want: append([]string{"does not list audience gofer-agent"}, entry...)},
		{name: "audience with a trailing newline", grants: []grant{goferGrant(set("audiences", []string{"gofer-agent\n"}))},
			want: append([]string{"does not list audience gofer-agent"}, entry...)},
		{name: "missing scope", grants: []grant{goferGrant(set("maxScopes", []string{"signals:read"}))},
			want: append([]string{"does not list scope metadata:write", "edits it there by hand"}, entry...),
			not:  []string{"does not list scope signals:read", "make aei-grant AGENT_PROVIDER_CLASS"}},
		{name: "scope with a tab", grants: []grant{goferGrant(set("maxScopes", []string{"signals:read", "metadata:write\t"}))},
			want: append([]string{"does not list scope metadata:write"}, entry...)},
		{name: "duplicate", grants: []grant{goferGrant(), goferGrant()}, want: []string{"more than one identity grant", "malformed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"class-isolated.json": mustJSON(t, classJSON(t, "isolated", false, tc.grants...))}
			r := runWith(t, "ok", files, []string{"MOCK_GRANTS=on"}, "aei-check")
			checkOutput(t, r, tc.ok, tc.want, tc.not)
		})
	}
}

// The reads the check makes, and what it says when it cannot make them.
func TestAEICheckGrantReads(t *testing.T) {
	t.Run("an AEI from before grants", func(t *testing.T) {
		r := runWith(t, "ok", nil, nil, "aei-check")
		checkOutput(t, r, true, nil, []string{"grant", "WARNING"})
		if r.index("get agentproviderclass") >= 0 {
			t.Errorf("read a provider class although AEI has no grants:\n%s", strings.Join(r.calls, "\n"))
		}
	})
	t.Run("CRD unreadable", func(t *testing.T) {
		r := runWith(t, "ok", nil, []string{"MOCK_GRANTS=crd-forbidden"}, "aei-check")
		checkOutput(t, r, false, []string{"is forbidden", "customresourcedefinitions/agentproviderclasses.agents.x-k8s.io",
			"whatever AEI version", "Deploy permissions"}, nil)
	})
	t.Run("class not found", func(t *testing.T) {
		r := runWith(t, "ok", nil, []string{"MOCK_GRANTS=on"}, "aei-check")
		checkOutput(t, r, false, []string{`"isolated" not found`, "AGENT_PROVIDER_CLASS"}, nil)
	})
	t.Run("class unreadable", func(t *testing.T) {
		r := runWith(t, "ok", map[string]string{"get.forbidden": ""}, []string{"MOCK_GRANTS=on"}, "aei-check")
		checkOutput(t, r, false, []string{"cannot get", "'get' on agentproviderclasses/isolated"}, nil)
	})
}

// A deploy onto an AEI that would refuse every gofer run applies nothing.
func TestDeployAppliesNothingWithoutTheIdentityGrant(t *testing.T) {
	files := map[string]string{"class-isolated.json": mustJSON(t, classJSON(t, "isolated", false, otherGrant))}
	r := runWith(t, "ok", files, []string{"MOCK_GRANTS=on"}, "-j4", "deploy")
	if r.err == nil {
		t.Fatalf("deploy passed without an identity grant:\n%s", r.output)
	}
	if w := r.writes(); len(w) > 0 {
		t.Errorf("deploy wrote to the cluster although the grant check failed:\n%s", strings.Join(w, "\n"))
	}
}

// With no AGENT_PROVIDER_CLASS, AEI dispatches to the class annotated as the cluster
// default, and enforces that class's grant: the check finds it the same way, checks
// every class so marked (AEI picks among several in no promised order), and refuses
// to deploy when there is none or it cannot list them. It judges the grants from the
// list itself, so 'list' is the only permission it needs there.
func TestAEICheckResolvesTheDefaultClass(t *testing.T) {
	list := func(items ...map[string]any) string { return mustJSON(t, map[string]any{"items": items}) }
	for _, tc := range []struct {
		name  string
		files map[string]string
		ok    bool
		want  []string
		not   []string
	}{
		{name: "one default, granted", ok: true, not: []string{"WARNING", "ERROR"}, files: map[string]string{
			"list.json": list(classJSON(t, "durable", false), classJSON(t, "isolated", true, goferGrant()), classJSON(t, "k8s-job", false))}},
		{name: "list only, no get", ok: true, not: []string{"WARNING", "ERROR"}, files: map[string]string{
			"get.forbidden": "", "list.json": list(classJSON(t, "isolated", true, goferGrant()))}},
		{name: "one default, not granted", want: []string{"AgentProviderClass isolated has no identity grant"}, files: map[string]string{
			"list.json": list(classJSON(t, "isolated", true, otherGrant), classJSON(t, "k8s-job", false, goferGrant()))}},
		{name: "two defaults, one not granted", files: map[string]string{
			"list.json": list(classJSON(t, "isolated", true, goferGrant()), classJSON(t, "k8s-job", true, otherGrant))},
			want: []string{"several AgentProviderClasses", "isolated k8s-job", "AgentProviderClass k8s-job has no identity grant", "On\n       AgentProviderClass k8s-job,"},
			not:  []string{"AgentProviderClass isolated has no"}},
		{name: "no default", files: map[string]string{"list.json": list(classJSON(t, "isolated", false, goferGrant()))},
			want: []string{"no AgentProviderClass is annotated", "AGENT_PROVIDER_CLASS=<class>"}},
		{name: "cannot list", files: map[string]string{"list.forbidden": ""},
			want: []string{"cannot list", "AGENT_PROVIDER_CLASS=<class>", "'list' on"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runWith(t, "ok", tc.files, []string{"MOCK_GRANTS=on"}, "AGENT_PROVIDER_CLASS=", "aei-check")
			checkOutput(t, r, tc.ok, tc.want, tc.not)
			for _, c := range r.calls {
				if strings.Contains(c, "get agentproviderclass ") {
					t.Errorf("read a class by name on the default-class path: %q", c)
				}
			}
		})
	}
}

// The manifests put gofer in their own namespace whatever KUBE_NS says, and AEI keys
// the grant on where gofer actually runs: a KUBE_NS that differs is refused before any
// grant instructions, which would name a namespace gofer never dispatches from, and
// whatever AEI is installed.
func TestAEICheckRefusesAnotherNamespace(t *testing.T) {
	files := map[string]string{"class-isolated.json": mustJSON(t, classJSON(t, "isolated", false, otherGrant))}
	for _, grants := range []string{"", "on"} {
		r := runWith(t, "ok", files, []string{"MOCK_GRANTS=" + grants}, "KUBE_NS=staging", "aei-check")
		if r.err == nil {
			t.Fatalf("grants=%q: aei-check passed with KUBE_NS=staging:\n%s", grants, r.output)
		}
		for _, w := range []string{"KUBE_NS=staging", "namespace gofer", "KUBE_NS=gofer"} {
			if !strings.Contains(r.output, w) {
				t.Errorf("grants=%q: output does not mention %q:\n%s", grants, w, r.output)
			}
		}
		if strings.Contains(r.output, "namespace: staging") || strings.Contains(r.output, "for staging/") {
			t.Errorf("grants=%q: asks for a grant to staging:\n%s", grants, r.output)
		}
	}
}

// patches reports the aei-grant writes the fake saw.
func (r result) patches() []string {
	var p []string
	for _, c := range r.calls {
		if strings.Contains(c, "patch agentproviderclass ") {
			p = append(p, c)
		}
	}
	return p
}

// make aei-grant writes exactly the entry aei-check asks for, and only when the class
// holds no grant for gofer: guarded by the resourceVersion it read, added after any
// other tenant's grants, then checked again. It never edits a grant that exists, acts
// only on a named class, and has nothing to do on an AEI from before grants.
func TestAEIGrantAddsOnlyTheMissingGrant(t *testing.T) {
	entry := `{"namespace":"gofer","app":"gofer","audiences":["gofer-agent"],"maxScopes":["signals:read","metadata:write"],"subjectPrefixes":["github:"]}`
	guard := `{"op":"test","path":"/metadata/resourceVersion","value":"7"}`
	for _, tc := range []struct {
		name   string
		before []grant // nil: no identityGrants
		after  []grant // the class once patched; nil: no .after.json
		env    []string
		args   []string
		ok     bool
		patch  []string // substrings of the one patch expected; nil: no patch
		want   []string
		not    []string
		// omitClass leaves AGENT_PROVIDER_CLASS off the command line.
		omitClass bool
	}{
		{name: "class omitted", omitClass: true, after: []grant{goferGrant()},
			want: []string{"name the AgentProviderClass to grant on", "default class is not used"}, not: []string{"Added"}},
		{name: "class from the environment", omitClass: true, env: []string{"AGENT_PROVIDER_CLASS=isolated"}, after: []grant{goferGrant()}, ok: true,
			patch: []string{guard}, want: []string{"Added the identity grant"}},
		{name: "no grants yet", after: []grant{goferGrant()}, ok: true,
			patch: []string{guard, `{"op":"add","path":"/spec/identityGrants","value":[` + entry + `]}`},
			want:  []string{"Added the identity grant for gofer/gofer to AgentProviderClass isolated"}, not: []string{"ERROR"}},
		{name: "another tenant's grant", before: []grant{otherGrant}, after: []grant{otherGrant, goferGrant()}, ok: true,
			patch: []string{guard, `{"op":"add","path":"/spec/identityGrants/-","value":` + entry + `}`},
			want:  []string{"Added the identity grant"}, not: []string{"ERROR"}},
		{name: "already granted", before: []grant{otherGrant, goferGrant()}, ok: true,
			want: []string{"already grants gofer/gofer"}, not: []string{"ERROR", "Added"}},
		{name: "a grant that falls short", before: []grant{goferGrant(set("maxScopes", []string{"signals:read"}))},
			want: []string{"does not list scope metadata:write", "never edits one that exists"}, not: []string{"Added", "make aei-grant AGENT_PROVIDER_CLASS="}},
		{name: "a duplicate", before: []grant{goferGrant(), goferGrant()},
			want: []string{"more than one identity grant", "never edits one that exists"}, not: []string{"Added"}},
		{name: "the class changed meanwhile", before: []grant{otherGrant}, env: []string{"MOCK_CONFLICT=1"},
			want: []string{"could not add the identity grant", "test operation failed", "run make aei-grant again"}, not: []string{"Added"}},
		{name: "no class named", args: []string{"AGENT_PROVIDER_CLASS="},
			want: []string{"name the AgentProviderClass to grant on"}},
		{name: "an AEI from before grants", env: []string{"MOCK_GRANTS="},
			want: []string{"predates identity grants", "nothing to grant"}},
		{name: "another namespace", args: []string{"KUBE_NS=staging"},
			want: []string{"KUBE_NS=staging"}, not: []string{"Added"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"class-isolated.json": mustJSON(t, classJSON(t, "isolated", false, tc.before...))}
			if tc.after != nil {
				files["class-isolated.after.json"] = mustJSON(t, classJSON(t, "isolated", false, tc.after...))
			}
			env := append([]string{"MOCK_GRANTS=on"}, tc.env...)
			for _, e := range tc.env {
				if e == "MOCK_CONFLICT=1" {
					files["patch.conflict"] = ""
				}
			}
			var args []string
			if !tc.omitClass {
				args = append(args, "AGENT_PROVIDER_CLASS=isolated")
			}
			r := runWith(t, "ok", files, env, append(append(args, tc.args...), "aei-grant")...)
			checkOutput(t, r, tc.ok, tc.want, tc.not)
			p := r.patches()
			switch {
			case tc.patch == nil && tc.name != "the class changed meanwhile" && len(p) > 0:
				t.Errorf("wrote the class although it should not have:\n%s", strings.Join(p, "\n"))
			case tc.patch != nil && len(p) != 1:
				t.Fatalf("want one patch, got %d:\n%s", len(p), strings.Join(p, "\n"))
			case tc.patch != nil:
				for _, w := range tc.patch {
					if !strings.Contains(p[0], w) {
						t.Errorf("patch lacks %s:\n%s", w, p[0])
					}
				}
			}
		})
	}
}

// applied returns the data of the gofer-config ConfigMap the deploy's base apply sent,
// each value as written in the manifest (a JSON string where the deploy set it).
func (r result) applied(t *testing.T) map[string]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.dir, "applied.yaml"))
	if err != nil {
		t.Fatalf("the base was not applied: %v\n%s", err, r.output)
	}
	data := map[string]string{}
	for _, doc := range strings.Split(string(b), "\n---\n") {
		if !strings.Contains(doc, "\nkind: ConfigMap\n") || !strings.Contains(doc, "\n  name: gofer-config\n") {
			continue
		}
		in := false
		for _, line := range strings.Split(doc, "\n") {
			switch {
			case line == "data:":
				in = true
			case in && strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   "):
				k, v, _ := strings.Cut(strings.TrimPrefix(line, "  "), ": ")
				data[k] = v
			case in && !strings.HasPrefix(line, " "):
				in = false
			}
		}
		return data
	}
	t.Fatalf("no gofer-config ConfigMap in the applied base:\n%s", b)
	return nil
}

// optionalKeys are the settings outside the base manifest.
var optionalKeys = []string{"ALLOWED_GITHUB_LOGINS", "GITHUB_CLIENT_KIND", "GITHUB_WRITE_TOKENS", "AGENT_REQUIRE_ORIGIN"}

// secretValues are what the fake's gofer-secrets holds by default: never printed.
func secretValues() []string {
	var v []string
	for _, k := range []string{"GITHUB_CLIENT_ID", "GITHUB_CLIENT_SECRET", "GITHUB_WRITE_CLIENT_ID", "GITHUB_WRITE_CLIENT_SECRET"} {
		v = append(v, base64.StdEncoding.EncodeToString([]byte(k)))
	}
	return v
}

// GITHUB_CLIENT_KIND, GITHUB_WRITE_TOKENS and AGENT_REQUIRE_ORIGIN are deploy
// parameters, written into the gofer-config the base apply sends, given or kept, and
// nothing else when none is given or stored; a bad value stops the deploy before it
// writes anything and is never echoed, and AGENT_REQUIRE_ORIGIN=true is refused against
// an AEI whose tokens carry no origin.
func TestDeployWritesTheConfigSettings(t *testing.T) {
	t.Run("given", func(t *testing.T) {
		r := run(t, "ok", nil, "GITHUB_CLIENT_KIND=github-app", "GITHUB_WRITE_TOKENS=true", "deploy")
		if r.err != nil {
			t.Fatalf("deploy: %v\n%s", r.err, r.output)
		}
		d := r.applied(t)
		if d["GITHUB_CLIENT_KIND"] != `"github-app"` || d["GITHUB_WRITE_TOKENS"] != `"true"` {
			t.Errorf("applied gofer-config: %v", d)
		}
		if _, ok := d["AGENT_REQUIRE_ORIGIN"]; ok {
			t.Errorf("wrote AGENT_REQUIRE_ORIGIN, which was neither given nor stored: %v", d)
		}
	})
	t.Run("require origin on an AEI that stamps it", func(t *testing.T) {
		files := map[string]string{"class-isolated.json": mustJSON(t, classJSON(t, "isolated", false, goferGrant()))}
		r := runWith(t, "ok", files, []string{"MOCK_GRANTS=on"}, "AGENT_REQUIRE_ORIGIN=true", "deploy")
		if r.err != nil {
			t.Fatalf("deploy: %v\n%s", r.err, r.output)
		}
		if d := r.applied(t); d["AGENT_REQUIRE_ORIGIN"] != `"true"` {
			t.Errorf("applied gofer-config lacks AGENT_REQUIRE_ORIGIN: %v", d)
		}
	})
	t.Run("none given or stored", func(t *testing.T) {
		r := run(t, "ok", nil, "deploy")
		if r.err != nil {
			t.Fatalf("deploy: %v\n%s", r.err, r.output)
		}
		d := r.applied(t)
		for _, k := range optionalKeys {
			if v, ok := d[k]; ok {
				t.Errorf("wrote %s=%s, which was neither given nor stored", k, v)
			}
		}
		if d["BASE_URL"] != "http://localhost:8080" || d["COOKIE_SECURE"] != `"false"` {
			t.Errorf("the base's transport settings changed: %v", d)
		}
	})
	for _, bad := range []string{"GITHUB_CLIENT_KIND=ghp_secretsecret", "GITHUB_WRITE_TOKENS=ghp_secretsecret", "AGENT_REQUIRE_ORIGIN=ghp_secretsecret"} {
		t.Run("bad "+strings.SplitN(bad, "=", 2)[0], func(t *testing.T) {
			r := run(t, "ok", nil, bad, "-j4", "deploy")
			if r.err == nil {
				t.Fatalf("deploy passed with %s:\n%s", bad, r.output)
			}
			if !strings.Contains(r.output, "Nothing was applied") || strings.Contains(r.output, "ghp_") {
				t.Errorf("output does not refuse it, or echoes the value:\n%s", r.output)
			}
			if w := r.writes(); len(w) > 0 {
				t.Errorf("deploy wrote to the cluster although params-check failed:\n%s", strings.Join(w, "\n"))
			}
		})
	}
	t.Run("require origin on an AEI from before grants", func(t *testing.T) {
		r := run(t, "ok", nil, "AGENT_REQUIRE_ORIGIN=true", "-j4", "deploy")
		if r.err == nil {
			t.Fatalf("deploy passed:\n%s", r.output)
		}
		if !strings.Contains(r.output, "gofer would refuse every run") {
			t.Errorf("output does not explain:\n%s", r.output)
		}
		if w := r.writes(); len(w) > 0 {
			t.Errorf("deploy wrote to the cluster:\n%s", strings.Join(w, "\n"))
		}
	})
}

// aei-check never writes, whatever its environment says: an inherited GRANT_APPLY=1
// must not turn the check into aei-grant.
func TestAEICheckNeverWrites(t *testing.T) {
	files := map[string]string{
		"class-isolated.json":       mustJSON(t, classJSON(t, "isolated", false, otherGrant)),
		"class-isolated.after.json": mustJSON(t, classJSON(t, "isolated", false, otherGrant, goferGrant())),
	}
	r := runWith(t, "ok", files, []string{"MOCK_GRANTS=on", "GRANT_APPLY=1"}, "aei-check")
	checkOutput(t, r, false, []string{"no identity grant for gofer/gofer"}, []string{"Added"})
	if p := r.patches(); len(p) > 0 {
		t.Errorf("aei-check wrote the class:\n%s", strings.Join(p, "\n"))
	}
}

// The deploy settings are in the gofer-config the base apply sends, so the apply can
// never delete them (a client-side apply deletes a key its previous manifest had and
// this one lacks), and the first pod starts with them: given ones, kept ones (stored
// in gofer-config, perhaps in its last-applied record too), and the transport
// (BASE_URL and COOKIE_SECURE) resolved once from BASE_URL and TLS_HOST.
func TestDeployRendersTheSettingsIntoTheBase(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  []string
		args []string
		want map[string]string
		not  []string
	}{
		{name: "given", args: []string{"ALLOWED_GITHUB_LOGINS=octocat", "GITHUB_CLIENT_KIND=github-app", "AGENT_REQUIRE_ORIGIN=false"},
			want: map[string]string{"ALLOWED_GITHUB_LOGINS": `"octocat"`, "GITHUB_CLIENT_KIND": `"github-app"`, "AGENT_REQUIRE_ORIGIN": `"false"`}},
		{name: "first deploy", env: []string{"MOCK_NO_CONFIGMAP=1"}, args: []string{"ALLOWED_GITHUB_LOGINS=octocat"},
			want: map[string]string{"ALLOWED_GITHUB_LOGINS": `"octocat"`}, not: []string{"GITHUB_CLIENT_KIND"}},
		{name: "kept", env: []string{"MOCK_LIVE_ALLOWED_GITHUB_LOGINS=octocat,hubot", "MOCK_LIVE_GITHUB_CLIENT_KIND=github-app"},
			want: map[string]string{"ALLOWED_GITHUB_LOGINS": `"octocat,hubot"`, "GITHUB_CLIENT_KIND": `"github-app"`}},
		{name: "given replaces kept", env: []string{"MOCK_LIVE_ALLOWED_GITHUB_LOGINS=octocat"}, args: []string{"ALLOWED_GITHUB_LOGINS=hubot"},
			want: map[string]string{"ALLOWED_GITHUB_LOGINS": `"hubot"`}},
		{name: "TLS host", args: []string{"TLS_HOST=gofer.example.test"},
			want: map[string]string{"BASE_URL": `"https://gofer.example.test"`, "COOKIE_SECURE": `"true"`}},
		{name: "BASE_URL over TLS host", args: []string{"TLS_HOST=gofer.example.test", "BASE_URL=https://alias.example.test"},
			want: map[string]string{"BASE_URL": `"https://alias.example.test"`, "COOKIE_SECURE": `"true"`}},
		{name: "neither: the base's", env: []string{"MOCK_LIVE_BASE_URL=https://stored.example.test"},
			want: map[string]string{"BASE_URL": "http://localhost:8080", "COOKIE_SECURE": `"false"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := run(t, "ok", tc.env, append(append([]string{}, tc.args...), "deploy")...)
			if r.err != nil {
				t.Fatalf("deploy: %v\n%s", r.err, r.output)
			}
			d := r.applied(t)
			for k, v := range tc.want {
				if d[k] != v {
					t.Errorf("applied %s = %q, want %q", k, d[k], v)
				}
			}
			for _, k := range tc.not {
				if _, ok := d[k]; ok {
					t.Errorf("applied %s, which was neither given nor kept", k)
				}
			}
			for _, c := range r.calls {
				if strings.Contains(c, "patch configmap gofer-config") {
					t.Errorf("gofer-config was patched outside the apply: %q", c)
				}
			}
		})
	}
}

// With AGENT_REQUIRE_ORIGIN omitted, the deploy keeps what gofer-config holds, so the
// check judges that, read as gofer reads it (strconv.ParseBool after trimming): a stored
// true, 1 or " TRUE " on an AEI whose tokens carry no origin stops the deploy, a value
// gofer cannot read stops it too, and an explicit false lets it recover.
func TestDeployChecksTheStoredOriginSetting(t *testing.T) {
	for _, stored := range []string{"true", "1", " TRUE ", "t"} {
		r := run(t, "ok", []string{"MOCK_LIVE_AGENT_REQUIRE_ORIGIN=" + stored}, "-j4", "deploy")
		if r.err == nil {
			t.Fatalf("stored %q: deploy passed on a pre-grants AEI:\n%s", stored, r.output)
		}
		if !strings.Contains(r.output, "gofer-config holds AGENT_REQUIRE_ORIGIN=true") || !strings.Contains(r.output, "AGENT_REQUIRE_ORIGIN=false") {
			t.Errorf("stored %q: output does not explain the stored value or the way out:\n%s", stored, r.output)
		}
		if w := r.writes(); len(w) > 0 {
			t.Errorf("stored %q: deploy wrote to the cluster:\n%s", stored, strings.Join(w, "\n"))
		}
	}
	r := run(t, "ok", []string{"MOCK_LIVE_AGENT_REQUIRE_ORIGIN=yes"}, "-j4", "deploy")
	if r.err == nil || !strings.Contains(r.output, "cannot read as true or false") {
		t.Errorf("a stored value gofer cannot read passed, or was not explained:\n%s", r.output)
	}

	r = run(t, "ok", []string{"MOCK_LIVE_AGENT_REQUIRE_ORIGIN=true"}, "AGENT_REQUIRE_ORIGIN=false", "deploy")
	if r.err != nil {
		t.Fatalf("deploy with AGENT_REQUIRE_ORIGIN=false: %v\n%s", r.err, r.output)
	}
	if d := r.applied(t); d["AGENT_REQUIRE_ORIGIN"] != `"false"` {
		t.Errorf("the recovery did not write false: %v", d)
	}
}

// Every value gofer will read on its next start is checked the way gofer reads it
// before anything is applied: kept ones too, since the deploy keeps them.
func TestDeployChecksStoredValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  []string
		want string
	}{
		{name: "client kind", env: []string{"MOCK_LIVE_GITHUB_CLIENT_KIND=github-application"}, want: "GITHUB_CLIENT_KIND gofer refuses"},
		{name: "write tokens unreadable", env: []string{"MOCK_LIVE_GITHUB_WRITE_TOKENS=yes please"}, want: "GITHUB_WRITE_TOKENS gofer cannot read"},
		{name: "write tokens 1, no write client", env: []string{"MOCK_LIVE_GITHUB_WRITE_TOKENS=1", "MOCK_NO_WRITE_CLIENT=1"}, want: "GITHUB_WRITE_TOKENS is on"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := run(t, "ok", tc.env, "-j4", "deploy")
			if r.err == nil || !strings.Contains(r.output, tc.want) {
				t.Errorf("deploy passed, or did not say %q:\n%s", tc.want, r.output)
			}
			if w := r.writes(); len(w) > 0 {
				t.Errorf("deploy wrote to the cluster:\n%s", strings.Join(w, "\n"))
			}
		})
	}
}

// What GITHUB_WRITE_TOKENS on (given or stored) and the write client need, as gofer's
// startup judges them (validateGitHubWrite, SecureOrLoopback on the BASE_URL the pod
// will get: BASE_URL, else https://TLS_HOST, else the base's), refused before anything
// is applied, without printing a secret.
func TestDeployChecksWriteTokenPrerequisites(t *testing.T) {
	signIn := base64.StdEncoding.EncodeToString([]byte("GITHUB_CLIENT_ID"))
	for _, tc := range []struct {
		name string
		env  []string
		args []string
		ok   bool
		want string
	}{
		{name: "https base URL", args: []string{"GITHUB_WRITE_TOKENS=true", "BASE_URL=https://gofer.example.test"}, ok: true},
		{name: "TLS host", args: []string{"GITHUB_WRITE_TOKENS=true", "TLS_HOST=gofer.example.test"}, ok: true},
		{name: "neither: the base's loopback URL", args: []string{"GITHUB_WRITE_TOKENS=true"}, ok: true},
		{name: "a stored URL is not what the pod gets", env: []string{"MOCK_LIVE_BASE_URL=http://10.0.0.1"}, args: []string{"GITHUB_WRITE_TOKENS=true"}, ok: true},
		{name: "127.0.0.1", args: []string{"GITHUB_WRITE_TOKENS=true", "BASE_URL=http://127.0.0.1:8080"}, ok: true},
		{name: "[0:0:0:0:0:0:0:1]", args: []string{"GITHUB_WRITE_TOKENS=true", "BASE_URL=http://[0:0:0:0:0:0:0:1]:8080/"}, ok: true},
		{name: "*.localhost", args: []string{"GITHUB_WRITE_TOKENS=true", "BASE_URL=http://gofer.localhost"}, ok: true},
		{name: "plain http", args: []string{"GITHUB_WRITE_TOKENS=true", "BASE_URL=http://gofer.example.test"}, want: "neither https nor"},
		{name: "a port that is not one", args: []string{"GITHUB_WRITE_TOKENS=true", "BASE_URL=http://localhost:not-a-port"}, want: "neither https nor"},
		{name: "a lookalike of loopback", args: []string{"GITHUB_WRITE_TOKENS=true", "BASE_URL=http://127.0.0.1.example.test"}, want: "neither https nor"},
		{name: "no write client", env: []string{"MOCK_NO_WRITE_CLIENT=1"}, args: []string{"GITHUB_WRITE_TOKENS=true", "BASE_URL=https://gofer.example.test"},
			want: "no GITHUB_WRITE_CLIENT_ID"},
		{name: "stored tokens, no write client", env: []string{"MOCK_LIVE_GITHUB_WRITE_TOKENS=true", "MOCK_NO_WRITE_CLIENT=1"}, want: "GITHUB_WRITE_TOKENS is on"},
		{name: "half a write client", env: []string{"MOCK_SECRET_GITHUB_WRITE_CLIENT_SECRET=-"}, want: "only one of GITHUB_WRITE_CLIENT_ID"},
		{name: "write client without sign-in", env: []string{"MOCK_SECRET_GITHUB_CLIENT_SECRET=-"}, want: "not GitHub sign-in"},
		{name: "write client is the sign-in app", env: []string{"MOCK_SECRET_GITHUB_WRITE_CLIENT_ID=" + signIn}, want: "same app as GITHUB_CLIENT_ID"},
		{name: "tokens off, no write client", env: []string{"MOCK_NO_WRITE_CLIENT=1"}, args: []string{"GITHUB_WRITE_TOKENS=false", "BASE_URL=http://gofer.example.test"}, ok: true},
		{name: "a public HTTP Service", args: []string{"GITHUB_WRITE_TOKENS=true", "PUBLIC_SERVICE=true"}, want: "PUBLIC_SERVICE=true publishes it"},
		{name: "a gofer-public Service left behind", env: []string{"MOCK_PUBLIC_SERVICE_EXISTS=1"}, args: []string{"GITHUB_WRITE_TOKENS=true"},
			want: "the gofer-public Service publishes it"},
		{name: "a gofer-public Service TLS replaces", env: []string{"MOCK_PUBLIC_SERVICE_EXISTS=1"}, args: []string{"GITHUB_WRITE_TOKENS=true", "TLS_HOST=gofer.example.test"}, ok: true},
		{name: "a public HTTP Service, tokens off", args: []string{"GITHUB_WRITE_TOKENS=false", "PUBLIC_SERVICE=true"}, ok: true},
		{name: "unreadable gofer-secrets, tokens off", env: []string{"MOCK_SECRET_READ_FAIL=1"}, args: []string{"GITHUB_WRITE_TOKENS=false"},
			want: "could not read gofer-secrets"},
		{name: "a write client ID that is not base64", env: []string{"MOCK_SECRET_GITHUB_WRITE_CLIENT_ID=!!not-base64!!"}, want: "GITHUB_WRITE_CLIENT_ID is not valid base64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := run(t, "ok", tc.env, append(append([]string{}, tc.args...), "secrets-check")...)
			if tc.ok != (r.err == nil) {
				t.Fatalf("secrets-check ok = %v, want %v:\n%s", r.err == nil, tc.ok, r.output)
			}
			if tc.want != "" && !strings.Contains(r.output, tc.want) {
				t.Errorf("output does not mention %q:\n%s", tc.want, r.output)
			}
			for _, v := range append(secretValues(), "not-base64") {
				if strings.Contains(r.output, v) {
					t.Errorf("output prints a secret value:\n%s", r.output)
				}
			}
		})
	}
	r := run(t, "ok", []string{"MOCK_NO_WRITE_CLIENT=1"}, "GITHUB_WRITE_TOKENS=true", "BASE_URL=https://gofer.example.test", "-j4", "deploy")
	if r.err == nil {
		t.Fatalf("deploy passed without the write client:\n%s", r.output)
	}
	if w := r.writes(); len(w) > 0 {
		t.Errorf("deploy wrote to the cluster although secrets-check failed:\n%s", strings.Join(w, "\n"))
	}
}

// dev-up skips secrets-check (it creates the Secret itself), but checks the same
// prerequisites once the Secret exists, before applying anything of gofer's.
func TestDevUpChecksPrerequisites(t *testing.T) {
	env := []string{"MINT_PUBLIC_KEY=test-key", "GITHUB_CLIENT_ID=test-client", "MOCK_NO_WRITE_CLIENT=1"}
	skip := []string{"-o", "cluster-up", "-o", "kind-load", "-o", "kind-load-runtime", "GITHUB_WRITE_TOKENS=true", "dev-up"}
	r := run(t, "ok", env, skip...)
	if r.err == nil || !strings.Contains(r.output, "GITHUB_WRITE_TOKENS is on") {
		t.Fatalf("dev-up passed without the write client, or did not say why:\n%s", r.output)
	}
	for _, c := range r.calls {
		if strings.Contains(c, "gofer-config.yaml") || strings.Contains(c, "base.rest.yaml") || strings.Contains(c, "rollout") {
			t.Errorf("dev-up went on to %q", c)
		}
	}
}

// A parameter value is data: make never expands it or pastes it into shell source, so
// quotes, metacharacters or an unexpanded make reference in a mistaken value change
// nothing, are refused, and are not printed.
func TestDeployParametersAreData(t *testing.T) {
	for _, arg := range []string{
		`GITHUB_CLIENT_KIND=x";echo PWNED;"`,
		`GITHUB_WRITE_TOKENS=x';echo PWNED;'`,
		`AGENT_REQUIRE_ORIGIN=true";echo PWNED;"`,
		`GITHUB_CLIENT_KIND=$(UNDEFINED)`,
		`GITHUB_WRITE_TOKENS=$(UNDEFINED)`,
		`AGENT_REQUIRE_ORIGIN=$(UNDEFINED)`,
		`ALLOWED_GITHUB_LOGINS=$(UNDEFINED)`,
		`TLS_HOST=$(DNS_NAME)`,
		`TLS_HOST=gofer.example.test;echo PWNED`,
		`TLS_HOST=-gofer.example.test`,
		`BASE_URL=https://$(DNS_NAME)`,
	} {
		t.Run(arg, func(t *testing.T) {
			r := run(t, "ok", nil, arg, "-j4", "deploy")
			if strings.Contains(r.output, "PWNED") || strings.Contains(r.output, "syntax error") {
				t.Errorf("the value ran as shell, or reached a shell diagnostic:\n%s", r.output)
			}
			if r.err == nil || !strings.Contains(r.output, "Nothing was applied") {
				t.Errorf("deploy did not refuse it:\n%s", r.output)
			}
			if w := r.writes(); len(w) > 0 {
				t.Errorf("deploy wrote to the cluster:\n%s", strings.Join(w, "\n"))
			}
		})
	}
	// A login list is free text: written as given, as data.
	r := run(t, "ok", nil, "ALLOWED_GITHUB_LOGINS=a`echo PWNED`", "deploy")
	if r.err != nil {
		t.Fatalf("deploy: %v\n%s", r.err, r.output)
	}
	if strings.Contains(r.output, "PWNED") && !strings.Contains(r.output, "a`echo PWNED`") {
		t.Errorf("the login list ran as shell:\n%s", r.output)
	}
	if d := r.applied(t); d["ALLOWED_GITHUB_LOGINS"] != "\"a`echo PWNED`\"" {
		t.Errorf("the login list was not written literally: %q", d["ALLOWED_GITHUB_LOGINS"])
	}
}

// If the settings cannot be rendered, the deploy stops before the base is applied or
// gofer restarted, rather than treat the failure as "nothing given".
func TestDeployStopsWhenTheSettingsCannotBeRendered(t *testing.T) {
	files := map[string]string{"jq": "#!/bin/sh\nexit 3\n"}
	r := runWith(t, "ok", files, nil, "GITHUB_CLIENT_KIND=github-app", "deploy")
	if r.err == nil {
		t.Fatalf("deploy passed with a failing jq:\n%s", r.output)
	}
	if !strings.Contains(r.output, "jq failed") {
		t.Errorf("output does not say the settings failed:\n%s", r.output)
	}
	for _, c := range r.calls {
		if strings.Contains(c, "gofer-config.yaml") || strings.Contains(c, "base.rest.yaml") || strings.Contains(c, "rollout") {
			t.Errorf("deploy went on to %q", c)
		}
	}
}

// Everything the HTTPS route needs is checked before anything is applied: the base
// apply already writes BASE_URL=https://TLS_HOST and COOKIE_SECURE=true, so a pod must
// never be configured for a route that cannot be installed.
func TestDeployChecksTLSBeforeApplying(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  []string
		args []string
		want string
	}{
		{name: "public HTTP and TLS", args: []string{"TLS_HOST=gofer.example.test", "PUBLIC_SERVICE=true"}, want: "alternatives"},
		{name: "unknown ACME environment", args: []string{"TLS_HOST=gofer.example.test", "ACME_ENV=testing"}, want: "ACME_ENV must be"},
		{name: "no ingress controller", env: []string{"MOCK_NO_INGRESS_CRDS=1"}, args: []string{"TLS_HOST=gofer.example.test"}, want: "make install-ingress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := run(t, "ok", tc.env, append(append([]string{}, tc.args...), "-j4", "deploy")...)
			if r.err == nil || !strings.Contains(r.output, tc.want) {
				t.Fatalf("deploy passed, or did not say %q:\n%s", tc.want, r.output)
			}
			if w := r.writes(); len(w) > 0 {
				t.Errorf("deploy wrote to the cluster before refusing:\n%s", strings.Join(w, "\n"))
			}
		})
	}
}

// The deploy reads gofer-config once and sends that revision's resourceVersion with
// the ConfigMap it applies, so a change made meanwhile (an administrator narrowing the
// allowlist) makes the apply fail instead of being overwritten, and the deploy says to
// run again, which reads and checks it afresh.
func TestDeployNeverOverwritesAConcurrentChange(t *testing.T) {
	r := run(t, "ok", []string{"MOCK_LIVE_ALLOWED_GITHUB_LOGINS=octocat"}, "deploy")
	if r.err != nil {
		t.Fatalf("deploy: %v\n%s", r.err, r.output)
	}
	b, err := os.ReadFile(filepath.Join(r.dir, "applied.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "metadata:\n  resourceVersion: \"42\"\n  name: gofer-config\n") {
		t.Errorf("the applied gofer-config does not name the revision read:\n%s", b)
	}

	r = run(t, "ok", []string{"MOCK_NO_CONFIGMAP=1"}, "deploy")
	if r.err != nil {
		t.Fatalf("first deploy: %v\n%s", r.err, r.output)
	}
	if b, _ := os.ReadFile(filepath.Join(r.dir, "applied.yaml")); strings.Contains(string(b), "resourceVersion") {
		t.Errorf("a first deploy names a revision:\n%s", b)
	}

	r = run(t, "ok", []string{"MOCK_LIVE_ALLOWED_GITHUB_LOGINS=octocat", "MOCK_APPLY_CONFLICT=1"}, "deploy")
	if r.err == nil || !strings.Contains(r.output, "run the deploy again") {
		t.Fatalf("a conflicting apply passed, or did not say to run again:\n%s", r.output)
	}
	for _, c := range r.calls {
		if strings.Contains(c, "rollout") {
			t.Errorf("deploy went on to %q after the conflict", c)
		}
	}
}

// gofer-config is committed alone, before the rest of the base: a multi-object apply
// goes on past a failed object, so a refused ConfigMap must stop the StatefulSet from
// ever being applied. A first deploy creates it, never applying over one someone
// created since.
func TestDeployCommitsTheConfigMapFirst(t *testing.T) {
	r := run(t, "ok", nil, "deploy")
	if r.err != nil {
		t.Fatalf("deploy: %v\n%s", r.err, r.output)
	}
	cfg, rest := r.index("gofer-config.yaml"), r.index("base.rest.yaml")
	if cfg < 0 || rest < 0 || cfg > rest {
		t.Errorf("gofer-config (call %d) was not applied before the rest (call %d):\n%s", cfg, rest, strings.Join(r.calls, "\n"))
	}
	b, err := os.ReadFile(filepath.Join(r.dir, "applied-rest.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "kind: ConfigMap") || !strings.Contains(string(b), "kind: StatefulSet") {
		t.Errorf("the rest of the base is not the base without gofer-config:\n%s", b)
	}
	for _, tc := range []struct {
		name string
		env  []string
	}{
		{name: "a conflicting change", env: []string{"MOCK_APPLY_CONFLICT=1"}},
		{name: "created meanwhile", env: []string{"MOCK_NO_CONFIGMAP=1", "MOCK_CREATE_EXISTS=1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := run(t, "ok", tc.env, "deploy")
			if r.err == nil || !strings.Contains(r.output, "run the deploy again") {
				t.Fatalf("deploy passed, or did not say to run again:\n%s", r.output)
			}
			for _, c := range r.calls {
				if strings.Contains(c, "base.rest.yaml") || strings.Contains(c, "rollout") {
					t.Errorf("deploy went on to %q", c)
				}
			}
		})
	}
	r = run(t, "ok", []string{"MOCK_NO_CONFIGMAP=1"}, "deploy")
	if r.err != nil {
		t.Fatalf("first deploy: %v\n%s", r.err, r.output)
	}
	if r.index("create --save-config -f") < 0 {
		t.Errorf("a first deploy did not create gofer-config:\n%s", strings.Join(r.calls, "\n"))
	}
}

// The revision applied is the revision checked: render checks the gofer-config it
// reads, so a value changed after prereqs ran is judged before anything is applied.
func TestDeployChecksTheRevisionItApplies(t *testing.T) {
	r := run(t, "ok", []string{"MOCK_LIVE_GITHUB_CLIENT_KIND=github-app", "MOCK_LATER_GITHUB_CLIENT_KIND=github-application"}, "deploy")
	if r.err == nil || !strings.Contains(r.output, "GITHUB_CLIENT_KIND gofer refuses") {
		t.Fatalf("deploy passed with a value changed after prereqs, or did not say why:\n%s", r.output)
	}
	for _, c := range r.calls {
		if strings.Contains(c, "gofer-config.yaml") || strings.Contains(c, "base.rest.yaml") || strings.Contains(c, "rollout") {
			t.Errorf("deploy went on to %q", c)
		}
	}
	r = run(t, "ok", []string{"MOCK_LIVE_GITHUB_CLIENT_KIND=github-app", "MOCK_LATER_ALLOWED_GITHUB_LOGINS=hubot"}, "deploy")
	if r.err != nil {
		t.Fatalf("deploy: %v\n%s", r.err, r.output)
	}
	if d := r.applied(t); d["ALLOWED_GITHUB_LOGINS"] != `"hubot"` {
		t.Errorf("the applied gofer-config is not the revision render read: %v", d)
	}
	if b, _ := os.ReadFile(filepath.Join(r.dir, "applied.yaml")); !strings.Contains(string(b), `resourceVersion: "43"`) {
		t.Errorf("the applied gofer-config does not name the revision render read:\n%s", b)
	}
}

// With TLS_HOST, the plain-HTTP gofer-public is removed, and confirmed gone, before
// anything else is applied, so a pod configured for HTTPS and token entry never starts
// while plain HTTP still routes to it; if it cannot be removed, nothing else is.
func TestDeployRemovesPublicHTTPBeforeTheBase(t *testing.T) {
	env := []string{"MOCK_PUBLIC_SERVICE_EXISTS=1"}
	args := []string{"TLS_HOST=gofer.example.test", "GITHUB_WRITE_TOKENS=true", "deploy"}
	r := run(t, "ok", env, args...)
	if r.err != nil {
		t.Fatalf("deploy: %v\n%s", r.err, r.output)
	}
	del, cfg := r.index("delete service gofer-public"), r.index("gofer-config.yaml")
	if del < 0 || cfg < 0 || del > cfg {
		t.Errorf("gofer-public (delete call %d) was not removed before gofer-config (call %d):\n%s", del, cfg, strings.Join(r.calls, "\n"))
	}
	r = run(t, "ok", append(env, "MOCK_PUBLIC_DELETE_FAIL=1"), args...)
	if r.err == nil || !strings.Contains(r.output, "nothing") {
		t.Fatalf("deploy passed although gofer-public could not be removed:\n%s", r.output)
	}
	for _, c := range r.calls {
		if strings.Contains(c, "gofer-config.yaml") || strings.Contains(c, "base.rest.yaml") {
			t.Errorf("deploy went on to %q", c)
		}
	}
}

// PUBLIC_SERVICE is one literal boolean, read raw by the checks and the deploy alike;
// TLS_HOST is a host Kubernetes accepts for an Ingress; both are refused before
// anything is written, as is deploy-tls without a host. dev-up checks TLS first too.
func TestDeployTransportValues(t *testing.T) {
	for _, arg := range []string{
		"PUBLIC_SERVICE=$(ON)", "PUBLIC_SERVICE=yes",
		"TLS_HOST=Gofer.Example.test", "TLS_HOST=203.0.113.7",
	} {
		t.Run(arg, func(t *testing.T) {
			r := run(t, "ok", nil, arg, "ON=true", "-j4", "deploy")
			if r.err == nil || !strings.Contains(r.output, "Nothing was applied") {
				t.Errorf("deploy did not refuse %s:\n%s", arg, r.output)
			}
			if w := r.writes(); len(w) > 0 {
				t.Errorf("deploy wrote to the cluster:\n%s", strings.Join(w, "\n"))
			}
		})
	}
	r := run(t, "ok", nil, "deploy-tls")
	if r.err == nil || !strings.Contains(r.output, "needs TLS_HOST") {
		t.Errorf("deploy-tls ran without a host:\n%s", r.output)
	}
	env := []string{"MINT_PUBLIC_KEY=test-key", "GITHUB_CLIENT_ID=test-client"}
	r = run(t, "ok", env, "-o", "cluster-up", "-o", "kind-load", "-o", "kind-load-runtime", "TLS_HOST=gofer.example.test", "ACME_ENV=testing", "dev-up")
	if r.err == nil || !strings.Contains(r.output, "ACME_ENV must be") {
		t.Fatalf("dev-up passed with a bad ACME_ENV:\n%s", r.output)
	}
	if w := r.writes(); len(w) > 0 {
		t.Errorf("dev-up wrote to the cluster before refusing:\n%s", strings.Join(w, "\n"))
	}
}
