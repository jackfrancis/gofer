package aeicheck_test

import (
	"context"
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
*"get agentproviderclasses "*)
	case "$MOCK_DEFAULTS" in
	one) printf 'durable\t\nisolated\ttrue\nk8s-job\tfalse\n' ;;
	two) printf 'isolated\ttrue\nk8s-job\ttrue\n' ;;
	none) printf 'isolated\t\nk8s-job\t\n' ;;
	forbidden)
		echo 'Error from server (Forbidden): agentproviderclasses.agents.x-k8s.io is forbidden: User "deployer" cannot list resource "agentproviderclasses"' >&2
		exit 1 ;;
	esac ;;
*"get agentproviderclass k8s-job"*) printf 'grant\tteam-a\tpyfer\naud\tpyfer-agent\n' ;;
*"get agentproviderclass isolated"*)
	grant='grant\tgofer\tgofer\naud\tgofer-agent\n'
	scopes='scope\tsignals:read\nscope\tmetadata:write\n'
	other='grant\tteam-a\tpyfer\naud\tgofer-agent\nscope\tsignals:read\nscope\tmetadata:write\nprefix\tgithub:\n'
	case "$MOCK_GRANTS" in
	ok) printf "$other$grant$scopes"'prefix\tgithub:\n' ;;
	short-prefix) printf "$grant$scopes"'prefix\tgit\n' ;;
	missing) printf "$other" ;;
	none) ;;
	noaud) printf 'grant\tgofer\tgofer\naud\tpyfer-agent\n'"$scopes"'prefix\tgithub:\n' ;;
	noscope) printf "$grant"'scope\tsignals:read\nprefix\tgithub:\n' ;;
	exact) printf "$grant$scopes"'sub\tgithub:1\n' ;;
	narrow-prefix) printf "$grant$scopes"'prefix\tgithub:1\n' ;;
	workload-only) printf "$grant$scopes"'sub\t\n' ;;
	nosubjects) printf "$grant$scopes" ;;
	otherprovider) printf "$grant$scopes"'sub\tgoogle:1\nsub\tgithub:\nprefix\tuser:\n' ;;
	dup) printf "$grant$scopes"'prefix\tgithub:\n'"$grant$scopes" ;;
	class-notfound)
		echo 'Error from server (NotFound): agentproviderclasses.agents.x-k8s.io "isolated" not found' >&2
		exit 1 ;;
	esac ;;
*"get secret gofer-secrets"*) printf 'eA==' ;;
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
	for _, tool := range []string{"make", "bash", "awk", "sed"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("aei-check tests need %s: %v", tool, err)
		}
	}
	dir := t.TempDir()
	kubectl := filepath.Join(dir, "kubectl")
	if err := os.WriteFile(kubectl, []byte(fakeKubectl), 0o700); err != nil {
		t.Fatal(err)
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
		"MOCK_DIR=" + dir, "MOCK_SCENARIO=" + scenario,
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

// From agent-execution-interface PR #32 on, AEI mints gofer's run credentials only
// under an administrator's grant on the provider class, for gofer's exact namespace
// and app; without one every run is refused. The check passes against an AEI from
// before grants, and otherwise names what the grant lacks and the entry to add.
func TestAEICheckRequiresTheIdentityGrant(t *testing.T) {
	entry := []string{"- namespace: gofer", "app: gofer", "audiences: [gofer-agent]",
		"maxScopes: [signals:read, metadata:write]", `subjectPrefixes: ["github:"]`, "Nothing was applied"}
	for _, tc := range []struct {
		grants string
		ok     bool
		want   []string
		not    []string
	}{
		{grants: "", ok: true, not: []string{"grant"}},
		{grants: "ok", ok: true, not: []string{"WARNING", "ERROR"}},
		{grants: "short-prefix", ok: true, not: []string{"WARNING", "ERROR"}},
		{grants: "exact", ok: true, want: []string{"WARNING", "only the users it names"}, not: []string{"ERROR"}},
		{grants: "narrow-prefix", ok: true, want: []string{"WARNING", "only the users it names"}, not: []string{"ERROR"}},
		{grants: "workload-only", want: append([]string{"authorizes no gofer user", "workload-only"}, entry...), not: []string{"WARNING"}},
		{grants: "nosubjects", want: append([]string{"authorizes no gofer user"}, entry...), not: []string{"WARNING"}},
		{grants: "otherprovider", want: append([]string{"authorizes no gofer user"}, entry...), not: []string{"WARNING"}},
		{grants: "missing", want: append([]string{"no identity grant for gofer/gofer"}, entry...)},
		{grants: "none", want: append([]string{"no identity grant for gofer/gofer"}, entry...)},
		{grants: "noaud", want: append([]string{"does not list audience gofer-agent"}, entry...)},
		{grants: "noscope", want: append([]string{"does not list scope metadata:write"}, entry...),
			not: []string{"does not list scope signals:read"}},
		{grants: "dup", want: []string{"more than one identity grant", "malformed"}},
		{grants: "crd-forbidden", want: []string{"is forbidden", "customresourcedefinitions/agentproviderclasses.agents.x-k8s.io", "whatever AEI version", "Deploy permissions"}},
		{grants: "class-notfound", want: []string{`"isolated" not found`, "AGENT_PROVIDER_CLASS"}},
	} {
		t.Run("grants="+tc.grants, func(t *testing.T) {
			r := run(t, "ok", []string{"MOCK_GRANTS=" + tc.grants}, "aei-check")
			if tc.ok != (r.err == nil) {
				t.Fatalf("aei-check ok = %v, want %v:\n%s", r.err == nil, tc.ok, r.output)
			}
			for _, w := range tc.want {
				if !strings.Contains(r.output, w) {
					t.Errorf("output does not mention %q:\n%s", w, r.output)
				}
			}
			for _, w := range tc.not {
				if strings.Contains(r.output, w) {
					t.Errorf("output mentions %q:\n%s", w, r.output)
				}
			}
		})
	}
}

// A deploy onto an AEI that would refuse every gofer run applies nothing.
func TestDeployAppliesNothingWithoutTheIdentityGrant(t *testing.T) {
	r := run(t, "ok", []string{"MOCK_GRANTS=missing"}, "-j4", "deploy")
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
// to deploy when there is none or it cannot list them.
func TestAEICheckResolvesTheDefaultClass(t *testing.T) {
	for _, tc := range []struct {
		name     string
		defaults string
		grants   string
		ok       bool
		want     []string
		not      []string
	}{
		{name: "one default, granted", defaults: "one", grants: "ok", ok: true, not: []string{"WARNING", "ERROR"}},
		{name: "one default, not granted", defaults: "one", grants: "missing", want: []string{"AgentProviderClass isolated has no identity grant"}},
		{name: "two defaults, one not granted", defaults: "two", grants: "ok",
			want: []string{"several AgentProviderClasses", "isolated k8s-job", "AgentProviderClass k8s-job has no identity grant", "On\n       AgentProviderClass k8s-job,"},
			not:  []string{"AgentProviderClass isolated has no"}},
		{name: "no default", defaults: "none", grants: "ok", want: []string{"no AgentProviderClass is annotated", "AGENT_PROVIDER_CLASS=<class>"}},
		{name: "cannot list", defaults: "forbidden", grants: "ok", want: []string{"cannot list", "AGENT_PROVIDER_CLASS=<class>", "'list' on"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := run(t, "ok", []string{"MOCK_GRANTS=" + tc.grants, "MOCK_DEFAULTS=" + tc.defaults}, "AGENT_PROVIDER_CLASS=", "aei-check")
			if tc.ok != (r.err == nil) {
				t.Fatalf("aei-check ok = %v, want %v:\n%s", r.err == nil, tc.ok, r.output)
			}
			for _, w := range tc.want {
				w = strings.ReplaceAll(w, "\\n", "\n")
				if !strings.Contains(r.output, w) {
					t.Errorf("output does not mention %q:\n%s", w, r.output)
				}
			}
			for _, w := range tc.not {
				if strings.Contains(r.output, w) {
					t.Errorf("output mentions %q:\n%s", w, r.output)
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
	for _, grants := range []string{"", "missing"} {
		r := run(t, "ok", []string{"MOCK_GRANTS=" + grants}, "KUBE_NS=staging", "aei-check")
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
