package aeicheck_test

import (
	"context"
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
	# The check reads both fields' types at once: "<identityGrants>/<tenants>", each
	# "array" where the CRD has the field. MOCK_GRANTS empty: an AEI from before
	# identity grants; MOCK_TENANTS empty: one from before class tenants.
	case "$MOCK_GRANTS" in
	crd-forbidden)
		echo 'Error from server (Forbidden): customresourcedefinitions.apiextensions.k8s.io "agentproviderclasses.agents.x-k8s.io" is forbidden: User "deployer" cannot get resource "customresourcedefinitions"' >&2
		exit 1 ;;
	esac
	printf '%s/%s' "${MOCK_GRANTS:+array}" "${MOCK_TENANTS:+array}" ;;
*"get agentproviderclasses.agents.x-k8s.io -o json"*)
	if [ -f "$MOCK_DIR/list.forbidden" ]; then
		echo 'Error from server (Forbidden): agentproviderclasses.agents.x-k8s.io is forbidden: User "deployer" cannot list resource "agentproviderclasses"' >&2
		exit 1
	fi
	cat "$MOCK_DIR/list.json" 2>/dev/null || printf '{"items":[]}' ;;
*"get agentproviderclasses.agents.x-k8s.io "*)
	# A deployer with only 'list' (the default-class path) may not get a class.
	if [ -f "$MOCK_DIR/get.forbidden" ]; then
		echo 'Error from server (Forbidden): agentproviderclasses.agents.x-k8s.io is forbidden: User "deployer" cannot get resource "agentproviderclasses"' >&2
		exit 1
	fi
	name=$(printf '%s\n' "$*" | sed 's/.*get agentproviderclasses\.agents\.x-k8s\.io \([^ ]*\).*/\1/')
	if [ -f "$MOCK_DIR/class-$name.json" ]; then
		cat "$MOCK_DIR/class-$name.json"
	else
		echo "Error from server (NotFound): agentproviderclasses.agents.x-k8s.io \"$name\" not found" >&2
		exit 1
	fi ;;
*"get secret gofer-secrets"*) printf 'eA==' ;;
*"get secret aei-signing"*) printf 'eA==' ;;
*"config current-context"*)
	# A scripted series of current contexts, one per read (a context switch while the
	# check runs; FAIL makes that read fail); review-fake once it runs out.
	if [ -s "$MOCK_DIR/contexts" ]; then
		next=$(head -n 1 "$MOCK_DIR/contexts")
		tail -n +2 "$MOCK_DIR/contexts" > "$MOCK_DIR/contexts.next" && mv "$MOCK_DIR/contexts.next" "$MOCK_DIR/contexts"
		if [ "$next" = FAIL ]; then
			echo 'error: current-context is not set' >&2
			exit 1
		fi
		printf '%s\n' "$next"
	else
		echo review-fake
	fi ;;
*"get cronjob gofer-snapshot"*) exit 1 ;;
*"get deployment gofer-model-gateway"*) ;; # not installed (--ignore-not-found: no output)
# The base's render (make runs in the repository root): apply-base needs its
# gofer-config ConfigMap, which it applies before the rest.
*" kustomize deploy/k8s/base"*) cat deploy/k8s/base/configmap.yaml; echo ---; cat deploy/k8s/base/statefulset.yaml ;;
# apply-base reads the rendered gofer-config back after applying it.
*"create --dry-run=client"*|*"get configmap gofer-config"*) echo '{"data":{"BASE_URL":"http://localhost:8080"}}' ;;
esac
exit 0
`

type result struct {
	output string
	err    error
	calls  []string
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

// runWith is run with files the fake reads from its directory (and fake kind, podman
// and go tools, when named so): class-<name>.json for
// `get agentproviderclasses.agents.x-k8s.io <name>`, list.json for the list, and list.forbidden or
// get.forbidden to refuse those reads.
func runWith(t *testing.T, scenario string, files map[string]string, env []string, args ...string) result {
	t.Helper()
	for _, tool := range []string{"make", "bash", "awk", "sed", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("aei-check tests need %s: %v", tool, err)
		}
	}
	dir := t.TempDir()
	kubectl := filepath.Join(dir, "kubectl")
	if err := os.WriteFile(kubectl, []byte(fakeKubectl), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		// Fake kind, container engine and go tools are found through PATH, like kubectl.
		mode := os.FileMode(0o600)
		if name == "kind" || name == "podman" || name == "go" {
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
	// make's own kubectl (kubectl --context review-fake), so the checks see the target
	// make selected.
	cmd := exec.CommandContext(ctx, "make", append([]string{"--no-print-directory", "SHELL=/bin/sh",
		"KUBE_NS=gofer", "KUBE_CONTEXT=review-fake", "ROLLOUT_TIMEOUT=1s"}, args...)...)
	cmd.Dir = filepath.Clean(filepath.Join(wd, "../.."))
	// Keep only the tool search path: no Make overrides, shell hooks or deployment
	// configuration from the caller. A fixed kubeconfig path (the fake never opens it)
	// keeps the commands the checks print independent of the temporary directory.
	cmd.Env = append([]string{
		"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + dir, "LC_ALL=C",
		"KUBECONFIG=/fake/kubeconfig", "MOCK_DIR=" + dir, "MOCK_SCENARIO=" + scenario,
	}, env...)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("make timed out: %s", out)
	}
	r := result{output: string(out), err: err}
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
		if strings.Contains(c, "--dry-run") {
			continue // reads a manifest, writes nothing
		}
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
	meta := map[string]any{"name": name}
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
		{name: "another tenant's grant only", grants: []grant{otherGrant}, want: append([]string{"no identity grant for gofer/gofer"}, entry...)},
		{name: "a declarative grant for the namespace", grants: []grant{goferGrant(drop("app"))}, want: append([]string{"no identity grant for gofer/gofer"}, entry...)},
		{name: "no grants", want: append([]string{"no identity grant for gofer/gofer"}, entry...)},
		{name: "no audience", grants: []grant{goferGrant(set("audiences", []string{"pyfer-agent"}))},
			want: append([]string{"does not list audience gofer-agent"}, entry...)},
		{name: "audience with a trailing newline", grants: []grant{goferGrant(set("audiences", []string{"gofer-agent\n"}))},
			want: append([]string{"does not list audience gofer-agent"}, entry...)},
		{name: "missing scope", grants: []grant{goferGrant(set("maxScopes", []string{"signals:read"}))},
			want: append([]string{"does not list scope metadata:write"}, entry...), not: []string{"does not list scope signals:read"}},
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
				// A read by name is any class read but the list (`... -o json` right after it).
				if strings.Contains(c, "get agentproviderclasses.agents.x-k8s.io ") && !strings.Contains(c, "get agentproviderclasses.agents.x-k8s.io -o json") {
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

// tenant is one entry of an AgentProviderClass's spec.tenants.
type tenant map[string]string

// withTenants sets a class's spec.tenants (nil: the class lists none).
func withTenants(class map[string]any, tenants ...tenant) map[string]any {
	if tenants != nil {
		class["spec"].(map[string]any)["tenants"] = tenants
	}
	return class
}

// From agent-execution-interface PR #41 on, a class refuses every namespace and app
// its spec.tenants does not list. The check admits gofer as AEI does: an entry whose
// namespace is gofer's or "*" and whose app is gofer's or "*", compared whole; an
// entry with no app admits only the namespace's declarative AgentRuns. It names the
// entry to add and AEI's allow-tenant command, apart from anything the identity grant
// lacks.
func TestAEICheckRequiresTheClassTenant(t *testing.T) {
	gofer := tenant{"namespace": "gofer", "app": "gofer"}
	// The harness selects context review-fake in the exported kubeconfig
	// /fake/kubeconfig, so the command names both.
	fix := []string{"- namespace: gofer", "app: gofer", "make allow-tenant KUBECONFIG=/fake/kubeconfig KUBE_CONTEXT=review-fake CLASS=isolated TENANT_NS=gofer TENANT_APP=gofer",
		`README, "AEI class tenant"`, "Nothing was applied"}
	notListed := append([]string{"does not list gofer/gofer as a tenant"}, fix...)
	for _, tc := range []struct {
		name    string
		tenants []tenant // nil: the class lists none
		grants  []grant
		env     []string
		ok      bool
		want    []string
		not     []string
	}{
		{name: "listed", tenants: []tenant{{"namespace": "team-a", "app": "pyfer"}, gofer}, grants: []grant{goferGrant()}, ok: true,
			not: []string{"ERROR", "tenant"}},
		{name: "any namespace", tenants: []tenant{{"namespace": "*", "app": "gofer"}}, grants: []grant{goferGrant()}, ok: true, not: []string{"ERROR"}},
		{name: "any app", tenants: []tenant{{"namespace": "gofer", "app": "*"}}, grants: []grant{goferGrant()}, ok: true, not: []string{"ERROR"}},
		{name: "anyone", tenants: []tenant{{"namespace": "*", "app": "*"}}, grants: []grant{goferGrant()}, ok: true, not: []string{"ERROR"}},
		{name: "no tenants", grants: []grant{goferGrant()}, want: append([]string{"lists no tenants"}, fix...),
			not: []string{"identity grant"}},
		{name: "another tenant only", tenants: []tenant{{"namespace": "team-a", "app": "pyfer"}}, grants: []grant{goferGrant()},
			want: notListed, not: []string{"identity grant"}},
		{name: "the namespace's declarative runs", tenants: []tenant{{"namespace": "gofer"}}, grants: []grant{goferGrant()},
			want: append([]string{"with no app admits only"}, notListed...)},
		{name: "another app in the namespace", tenants: []tenant{{"namespace": "gofer", "app": "pyfer"}}, grants: []grant{goferGrant()}, want: notListed},
		{name: "namespace with a trailing newline", tenants: []tenant{{"namespace": "gofer\n", "app": "gofer"}}, grants: []grant{goferGrant()}, want: notListed},
		{name: "listed, but no identity grant", tenants: []tenant{gofer}, grants: []grant{otherGrant},
			want: []string{"no identity grant for gofer/gofer", "spec.identityGrants needs exactly one entry"},
			not:  []string{"tenant", "allow-tenant"}},
		{name: "neither", grants: []grant{otherGrant},
			want: append([]string{"no identity grant for gofer/gofer", "spec.identityGrants needs exactly one entry"}, fix[:3]...)},
		{name: "an AEI with tenants but no grants, listed", tenants: []tenant{gofer}, env: []string{"MOCK_GRANTS="}, ok: true, not: []string{"ERROR"}},
		{name: "an AEI with tenants but no grants, not listed", env: []string{"MOCK_GRANTS="}, want: append([]string{"lists no tenants"}, fix...),
			not: []string{"identity grant"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"class-isolated.json": mustJSON(t, withTenants(classJSON(t, "isolated", false, tc.grants...), tc.tenants...))}
			r := runWith(t, "ok", files, append([]string{"MOCK_GRANTS=on", "MOCK_TENANTS=on"}, tc.env...), "aei-check")
			checkOutput(t, r, tc.ok, tc.want, tc.not)
		})
	}
}

// An AEI from before class tenants has none to check, and the cluster default is
// judged from the list, tenants included.
func TestAEICheckTenantReads(t *testing.T) {
	t.Run("an AEI from before tenants", func(t *testing.T) {
		files := map[string]string{"class-isolated.json": mustJSON(t, classJSON(t, "isolated", false, goferGrant()))}
		r := runWith(t, "ok", files, []string{"MOCK_GRANTS=on"}, "aei-check")
		checkOutput(t, r, true, nil, []string{"tenant", "ERROR"})
	})
	t.Run("default class, not a tenant", func(t *testing.T) {
		list := mustJSON(t, map[string]any{"items": []any{
			withTenants(classJSON(t, "isolated", true, goferGrant()), tenant{"namespace": "team-a", "app": "pyfer"}),
			withTenants(classJSON(t, "k8s-job", false, goferGrant()), tenant{"namespace": "gofer", "app": "gofer"}),
		}})
		r := runWith(t, "ok", map[string]string{"list.json": list}, []string{"MOCK_GRANTS=on", "MOCK_TENANTS=on"}, "AGENT_PROVIDER_CLASS=", "aei-check")
		checkOutput(t, r, false, []string{"AgentProviderClass isolated does not list gofer/gofer", "CLASS=isolated TENANT_NS=gofer TENANT_APP=gofer"},
			[]string{"k8s-job does not list"})
	})
	t.Run("default class, a tenant", func(t *testing.T) {
		list := mustJSON(t, map[string]any{"items": []any{
			withTenants(classJSON(t, "isolated", true, goferGrant()), tenant{"namespace": "gofer", "app": "gofer"}),
		}})
		r := runWith(t, "ok", map[string]string{"list.json": list}, []string{"MOCK_GRANTS=on", "MOCK_TENANTS=on"}, "AGENT_PROVIDER_CLASS=", "aei-check")
		checkOutput(t, r, true, nil, []string{"ERROR"})
	})
}

// A deploy onto a class that would refuse gofer applies nothing, even with the
// identity grant in place.
func TestDeployAppliesNothingWithoutTheClassTenant(t *testing.T) {
	files := map[string]string{"class-isolated.json": mustJSON(t, withTenants(classJSON(t, "isolated", false, goferGrant()),
		tenant{"namespace": "team-a", "app": "pyfer"}))}
	r := runWith(t, "ok", files, []string{"MOCK_GRANTS=on", "MOCK_TENANTS=on"}, "-j4", "deploy")
	if r.err == nil {
		t.Fatalf("deploy passed although the class does not list gofer:\n%s", r.output)
	}
	if w := r.writes(); len(w) > 0 {
		t.Errorf("deploy wrote to the cluster although the tenant check failed:\n%s", strings.Join(w, "\n"))
	}
}

// The allow-tenant command the check prints names the cluster it read, for AEI's
// Makefile: the absolute kubeconfig and the context, both on the command line, where
// they beat anything exported (AEI takes KUBECONFIG only from its command line, and an
// exported KUBE_CONTEXT would otherwise choose the context). When the cluster cannot be
// named that way, it prints no command to copy.
func TestAEICheckPinsTheTenantCommand(t *testing.T) {
	files := map[string]string{"class-isolated.json": mustJSON(t, classJSON(t, "isolated", false, goferGrant()))}
	env := []string{"MOCK_GRANTS=on", "MOCK_TENANTS=on"}
	// Fixed paths (the fake never opens them), so the commands do not depend on where
	// the test runs.
	kc := "/fake/prod.kubeconfig"
	for _, tc := range []struct {
		name string
		args []string
		env  []string
		want string
	}{
		{name: "kind", args: []string{"KUBE_CONTEXT=kind-gofer"},
			want: "make allow-tenant KUBECONFIG=/fake/kubeconfig KUBE_CONTEXT=kind-gofer CLASS=isolated"},
		{name: "kind, with another context exported", args: []string{"KUBE_CONTEXT=kind-gofer"}, env: []string{"KUBE_CONTEXT=staging"},
			want: "make allow-tenant KUBECONFIG=/fake/kubeconfig KUBE_CONTEXT=kind-gofer CLASS=isolated"},
		{name: "the default kubeconfig", args: []string{"KUBE_CONTEXT=staging"}, env: []string{"KUBECONFIG=", "HOME=/fake/home"},
			want: "make allow-tenant KUBECONFIG=/fake/home/.kube/config KUBE_CONTEXT=staging CLASS=isolated"},
		{name: "a kubeconfig and context", args: []string{"KUBECONFIG=" + kc, "KUBE_CONTEXT=prod"},
			want: "make allow-tenant KUBECONFIG=" + kc + " KUBE_CONTEXT=prod CLASS=isolated"},
		{name: "a kubeconfig, its current context", args: []string{"KUBECONFIG=" + kc, "KUBE_CONTEXT="},
			want: "make allow-tenant KUBECONFIG=" + kc + " KUBE_CONTEXT=review-fake CLASS=isolated"},
		{name: "a list of kubeconfigs", args: []string{"KUBE_CONTEXT=staging"}, env: []string{"KUBECONFIG=" + kc + ":" + kc}},
		{name: "a kubeconfig make cannot carry", args: []string{"KUBECONFIG=" + kc + ";x", "KUBE_CONTEXT=prod"}},
		{name: "a KUBECTL given to make", args: []string{"KUBECTL=kubectl --context other"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runWith(t, "ok", files, append(append([]string{}, env...), tc.env...), append(tc.args, "aei-check")...)
			if tc.want != "" {
				checkOutput(t, r, false, []string{tc.want}, []string{"not name it that way"})
				return
			}
			checkOutput(t, r, false, []string{"naming this cluster as AEI's Makefile does", "not name it that way"}, []string{"make allow-tenant K"})
		})
	}
}

// With no context given, the check reads the kubeconfig's current context once,
// before anything else, and uses it for every read and for the command it prints: a
// context switch while it runs (the fake answers east, then west) cannot read the
// class from one cluster and name another.
func TestAEICheckPinsOneTarget(t *testing.T) {
	files := map[string]string{
		"class-isolated.json": mustJSON(t, classJSON(t, "isolated", false, goferGrant())),
		"contexts":            "east\nwest\nwest\nwest\n",
	}
	kc := "/fake/kubeconfig" // fixed (the fake never opens it), wherever the test runs
	r := runWith(t, "ok", files, []string{"MOCK_GRANTS=on", "MOCK_TENANTS=on"}, "KUBECONFIG="+kc, "KUBE_CONTEXT=", "aei-check")
	checkOutput(t, r, false, []string{"make allow-tenant KUBECONFIG=" + kc + " KUBE_CONTEXT=east CLASS=isolated"}, []string{"west"})
	read := false
	for _, c := range r.calls {
		if strings.Contains(c, "get agentproviderclasses.agents.x-k8s.io isolated") || strings.Contains(c, "get crd agentproviderclasses") {
			read = true
			if !strings.Contains(c, "--context east") {
				t.Errorf("a class read did not use the pinned context: %q", c)
			}
		}
	}
	if !read {
		t.Errorf("the class was never read:\n%s", strings.Join(r.calls, "\n"))
	}
}

// AEI treats a class being deleted as unavailable: a named one refuses every run, and
// a terminating default is skipped. The check does the same.
func TestAEICheckSkipsTerminatingClasses(t *testing.T) {
	gone := func(class map[string]any) map[string]any {
		class["metadata"].(map[string]any)["deletionTimestamp"] = "2026-12-11T00:00:00Z"
		return class
	}
	gofer := tenant{"namespace": "gofer", "app": "gofer"}
	env := []string{"MOCK_GRANTS=on", "MOCK_TENANTS=on"}
	t.Run("named and terminating", func(t *testing.T) {
		files := map[string]string{"class-isolated.json": mustJSON(t, gone(withTenants(classJSON(t, "isolated", false, goferGrant()), gofer)))}
		r := runWith(t, "ok", files, env, "aei-check")
		checkOutput(t, r, false, []string{"AgentProviderClass isolated is being deleted", "Nothing was applied"}, []string{"allow-tenant"})
	})
	t.Run("a terminating default beside a live one", func(t *testing.T) {
		list := mustJSON(t, map[string]any{"items": []any{
			gone(withTenants(classJSON(t, "old", true, otherGrant), tenant{"namespace": "team-a", "app": "pyfer"})),
			withTenants(classJSON(t, "isolated", true, goferGrant()), gofer),
		}})
		r := runWith(t, "ok", map[string]string{"list.json": list}, env, "AGENT_PROVIDER_CLASS=", "aei-check")
		checkOutput(t, r, true, nil, []string{"ERROR", "WARNING", "old"})
	})
	t.Run("only a terminating default", func(t *testing.T) {
		list := mustJSON(t, map[string]any{"items": []any{gone(withTenants(classJSON(t, "isolated", true, goferGrant()), gofer))}})
		r := runWith(t, "ok", map[string]string{"list.json": list}, env, "AGENT_PROVIDER_CLASS=", "aei-check")
		checkOutput(t, r, false, []string{"no AgentProviderClass is annotated", "being deleted"}, nil)
	})
}

// dev-up loads no image until aei-check has passed, also under make -j: a load
// replaces the live :dev tags, so an existing AgentApp on a class that still admits
// it would start the new runtime even though dev-up then fails. Fake kind, podman and
// go (the image build's) record every call.
func TestDevUpLoadsNoImageUntilTheChecksPass(t *testing.T) {
	record := "#!/bin/sh\nprintf '%s\\n' \"$(basename \"$0\") $*\" >> \"$MOCK_DIR/calls\"\n"
	files := map[string]string{
		"class-isolated.json": mustJSON(t, classJSON(t, "isolated", false, goferGrant())), // no tenants
		"kind":                record,
		"podman":              record,
		"go":                  record,
	}
	r := runWith(t, "ok", files, []string{"MOCK_GRANTS=on", "MOCK_TENANTS=on", "MOCK_SLOW=1"}, "-o", "cluster-up", "-j4", "dev-up")
	if r.err == nil {
		t.Fatalf("dev-up passed although the class does not list gofer:\n%s", r.output)
	}
	for _, c := range r.calls {
		if strings.HasPrefix(c, "kind ") || strings.HasPrefix(c, "podman ") || strings.HasPrefix(c, "go ") {
			t.Errorf("dev-up ran %q although aei-check failed:\n%s", c, strings.Join(r.calls, "\n"))
		}
	}
	if w := r.writes(); len(w) > 0 {
		t.Errorf("dev-up wrote to the cluster although aei-check failed:\n%s", strings.Join(w, "\n"))
	}
}

// make resolves the context once, when it starts, and every kubectl call of the run
// uses it, the checks' and the deploy-apply sub-make's writes alike: a context switch
// while the deploy runs (the fake's current context answers east, then west) cannot
// check one cluster and write to another. KUBE_CONTEXT given empty also stays in make's
// recursive flags, so the sub-makes must be handed the pinned context explicitly.
func TestDeployPinsOneContext(t *testing.T) {
	files := map[string]string{"contexts": "east\n" + strings.Repeat("west\n", 20)}
	r := runWith(t, "ok", files, []string{"MOCK_SLOW=1"}, "KUBE_CONTEXT=", "-j4", "deploy")
	if r.err != nil {
		t.Fatalf("deploy: %v\n%s", r.err, r.output)
	}
	if !strings.Contains(r.output, "cluster: context 'east'") {
		t.Errorf("deploy did not report the pinned context:\n%s", r.output)
	}
	if len(r.writes()) == 0 {
		t.Fatalf("deploy wrote nothing:\n%s", strings.Join(r.calls, "\n"))
	}
	for _, c := range r.calls {
		if strings.HasSuffix(c, "config current-context") {
			continue // the one read that resolves it
		}
		if !strings.Contains(c, "--context east") {
			t.Errorf("a kubectl call did not use the pinned context: %q", c)
		}
	}
}

// A current context read from the kubeconfig reaches every recipe's shell, so make
// refuses one that is not a plain name before any recipe runs: the run stops after
// the one read that resolves it.
func TestDeployRefusesAnUnsafeCurrentContext(t *testing.T) {
	files := map[string]string{"contexts": "east;touch pwned\n"}
	r := runWith(t, "ok", files, nil, "KUBE_CONTEXT=", "deploy")
	checkOutput(t, r, false, []string{"current context is not a plain name", "KUBE_CONTEXT=<context>"}, nil)
	for _, c := range r.calls {
		if !strings.HasSuffix(c, "config current-context") {
			t.Errorf("make ran kubectl after refusing the context: %q", c)
		}
	}
}

// make stops a cluster goal, before any prerequisite runs, when it cannot fix the
// run's context: the kubeconfig's current context cannot be read (here only the first
// read fails; later ones would answer east, then west), or the context, from any
// source, is not a plain name kubectl would get as one argument. Local goals are not
// affected.
func TestMakeRefusesAnUnfixedContext(t *testing.T) {
	for _, tc := range []struct {
		name     string
		contexts string
		args     []string
		want     string
	}{
		{name: "the lookup fails", contexts: "FAIL\neast\n" + strings.Repeat("west\n", 20), args: []string{"KUBE_CONTEXT=", "deploy"},
			want: "could not read the kubeconfig's current context"},
		{name: "a named context with a space", args: []string{"KUBE_CONTEXT=Nightly QA", "deploy"}, want: "not a plain name"},
		{name: "a kind cluster name with a space", args: []string{"KUBE_CONTEXT=kind-dev x", "aei-check"}, want: "not a plain name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{}
			if tc.contexts != "" {
				files["contexts"] = tc.contexts
			}
			r := runWith(t, "ok", files, nil, tc.args...)
			checkOutput(t, r, false, []string{tc.want, "Nothing was run"}, nil)
			for _, c := range r.calls {
				if !strings.HasSuffix(c, "config current-context") {
					t.Errorf("make ran kubectl although it had no fixed context: %q", c)
				}
			}
		})
	}
	// A run of only local goals never reads a kubeconfig or checks a context: not a
	// named one, not a current context that would be refused, not a failed lookup.
	for _, tc := range []struct {
		name     string
		contexts string
		args     []string
	}{
		{name: "a named context with a space", args: []string{"KUBE_CONTEXT=Nightly QA", "-n", "vet"}},
		{name: "a current context with a space", contexts: "Nightly QA\n", args: []string{"KUBECONFIG=/fake/kubeconfig", "KUBE_CONTEXT=", "-n", "vet"}},
		{name: "a failed lookup", contexts: "FAIL\n", args: []string{"KUBE_CONTEXT=", "-n", "test"}},
		{name: "model-gateway-test", contexts: "Nightly QA\n", args: []string{"KUBE_CONTEXT=", "-n", "model-gateway-test"}},
		{name: "push-runtime (registry only)", args: []string{"KUBE_CONTEXT=Nightly QA", "-n", "push-runtime"}},
	} {
		t.Run("a local goal, "+tc.name, func(t *testing.T) {
			files := map[string]string{}
			if tc.contexts != "" {
				files["contexts"] = tc.contexts
			}
			r := runWith(t, "ok", files, nil, tc.args...)
			if r.err != nil {
				t.Fatalf("make %q refused a context it never uses: %v\n%s", tc.args, r.err, r.output)
			}
			if len(r.calls) > 0 {
				t.Errorf("a local goal ran kubectl:\n%s", strings.Join(r.calls, "\n"))
			}
		})
	}
}
