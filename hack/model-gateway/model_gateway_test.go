// Package modelgateway tests hack/model-gateway/model-gateway.sh, the cluster half of
// the optional model gateway, against a stateful fake kubectl: the order of its
// writes, and that a failed or ignored write never loses the model key or the
// provider endpoints.
package modelgateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/jackfrancis/gofer/internal/config"
)

// fakeKubectl keeps Secrets, gofer-config and the gateway Deployment as files in
// $MOCK_STATE and logs every call (and each ConfigMap patch's content, as PATCH). A
// call containing a MOCK_FAIL substring fails; one containing a MOCK_DROP substring
// reports success and changes nothing. Applying rendered manifests that hold
// gofer-config sets the AI_CONNECTIONS keys they carry, as a client-side apply does.
const fakeKubectl = `#!/usr/bin/env bash
set -u
S=$MOCK_STATE
printf '%s\n' "$*" >>"$S/calls"
call="$*"
# matches LIST: does this call contain one of LIST's |-separated substrings?
matches() {
	local p
	[ -n "$1" ] || return 1
	local IFS='|'
	for p in $1; do case "$call" in *"$p"*) return 0;; esac; done
	return 1
}
matches "${MOCK_FAIL:-}" && { echo "FAIL $call" >>"$S/calls"; echo "fake: refused" >&2; exit 1; }
matches "${MOCK_DROP:-}" && { echo "DROP $call" >>"$S/calls"; exit 0; }
# MOCK_ROTATE=PATTERN=B64: when a call matches PATTERN, someone rotates gofer-secrets'
# AI_TOKEN to B64 first (a concurrent operator).
if [ -n "${MOCK_ROTATE:-}" ] && matches "${MOCK_ROTATE%%=*}"; then
	jq --arg v "${MOCK_ROTATE#*=}" '.AI_TOKEN = $v' "$S/secret.gofer-secrets.json" >"$S/rot.new" && mv "$S/rot.new" "$S/secret.gofer-secrets.json"
fi
# MOCK_REAPPLY=PATTERN: when a call matches PATTERN, someone re-applies gofer-secrets'
# manifest first, changing its last-applied-configuration annotation.
if [ -n "${MOCK_REAPPLY:-}" ] && matches "$MOCK_REAPPLY" && [ -f "$S/secret.gofer-secrets.ann.json" ]; then
	jq '.["kubectl.kubernetes.io/last-applied-configuration"] |= (fromjson | .metadata.labels = {reapplied: "yes"} | tojson)' \
		"$S/secret.gofer-secrets.ann.json" >"$S/ann.new" && mv "$S/ann.new" "$S/secret.gofer-secrets.ann.json"
fi
[ "$1" = --context ] && shift 2
[ "$1" = -n ] && shift 2
arg_after() { local want=$1; shift; while [ $# -gt 0 ]; do [ "$1" = "$want" ] && { echo "$2"; return; }; shift; done; }
# patch_file writes the patch from --patch-file or inline -p to $S/patch.json (by file,
# so the fake's own jq calls never carry a key in their arguments either).
patch_file() { local f; f=$(arg_after --patch-file "$@"); if [ -n "$f" ]; then cat "$f"; else arg_after -p "$@"; fi >"$S/patch.json"; }
# cm_data FILE prints, as a JSON object, the gofer-config keys the fake keeps that the
# manifest FILE sets (for apply, and for the dry-run conversion apply-base reads back).
cm_data() {
	local d='{}' line k v
	while IFS= read -r line; do
		k=${line%%: *}; k=${k#  }; v=${line#*: }
		case $v in
		\"*) v=$(jq -r . <<<"$v") ;;
		\'*) v=${v#\'}; v=${v%\'}; v=${v//\'\'/\'} ;;
		esac
		d=$(jq --arg k "$k" --arg v "$v" '.[$k] = $v' <<<"$d")
	done < <(grep -E '^  (AI_CONNECTIONS|AI_GATEWAY_URL|AI_CONNECTIONS_BEFORE_GATEWAY|BASE_URL|COOKIE_SECURE): ' "$1")
	printf '%s' "$d"
}
if [ "$1 $2 ${3:-}" = "apply -f -" ]; then cat >/dev/null; exit 0; fi
case "$1 $2" in
"create namespace") ;;
"create --dry-run=client") cat >"$S/dry.yaml"; jq -n --argjson d "$(cm_data "$S/dry.yaml")" '{data: $d}' ;;
"create secret")
	name=$4; d='{}'; shift 4
	for a in "$@"; do case $a in --from-literal=*) kv=${a#--from-literal=}; d=$(jq --arg k "${kv%%=*}" --arg v "${kv#*=}" '.[$k] = ($v | @base64)' <<<"$d");; esac; done
	printf '%s' "$d" >"$S/secret.$name.json" ;;
"get secret")
	f="$S/secret.$3.json"; a="$S/secret.$3.ann.json"
	[ -f "$a" ] || a=/dev/null
	if [ -f "$f" ]; then jq --slurpfile a "$a" '{metadata: {annotations: ($a[0] // {})}, data: .}' "$f"; else case "$*" in *--ignore-not-found*) ;; *) exit 1;; esac; fi ;;
"get configmap") jq '{data: .}' "$S/configmap.json" ;;
"get deployment")
	if [ -f "$S/deployment" ]; then
		# Its pod template is $S/deployment.json when a test supplies one (a real
		# manifest); otherwise it sets runAsNonRoot unless $S/deployment.root says it is
		# one installed before gofer enforced Pod Security "restricted".
		nonroot=true; [ -f "$S/deployment.root" ] && nonroot=null
		tmpl='{spec: {template: {spec: {securityContext: {runAsNonRoot: $nr}, containers: [{name: "agentgateway", securityContext: {allowPrivilegeEscalation: false}}]}}}}'
		[ -f "$S/deployment.json" ] && tmpl='$d[0]'
		d="$S/deployment.json"; [ -f "$d" ] || d=/dev/null
		case "$*" in *"-o json"*) jq -n --arg u "$(cat "$S/deployment")" --argjson nr "$nonroot" --slurpfile d "$d" \
			"$tmpl"' * {metadata: {annotations: {"gofer/model-gateway-upstream": $u}}}';; esac
	else case "$*" in *--ignore-not-found*) ;; *) exit 1;; esac; fi ;;
"get statefulset") echo statefulset.apps/gofer ;;
"apply -f")
	# A Namespace manifest alone (dev-secrets and deploy-apply apply
	# deploy/k8s/base/namespace.yaml) changes nothing the fake keeps.
	if [ "$(grep -c '^kind: ' "$3")" = 1 ] && grep -q '^kind: Namespace$' "$3"; then
		:
	elif jq -e '.kind == "Secret"' "$3" >/dev/null 2>&1; then
		jq '.data' "$3" >"$S/secret.$(jq -r .metadata.name "$3").json"
	elif grep -q '^  name: gofer-config$' "$3"; then
		jq --argjson d "$(cm_data "$3")" '. + $d' "$S/configmap.json" >"$S/cm.new" && mv "$S/cm.new" "$S/configmap.json"
	elif grep -q '^kind: StatefulSet$' "$3"; then
		grep -o 'image: .*' "$3" | head -1 >"$S/image" || true
	else
		sed -n 's|.*gofer/model-gateway-upstream: "\(.*\)"|\1|p' "$3" >"$S/deployment"
		rm -f "$S/deployment.root" "$S/deployment.json"
	fi ;;
"patch secret")
	f="$S/secret.$3.json"; [ -f "$f" ] || exit 1
	patch_file "$@"
	case "$*" in
	*--type=json*)
		# A JSON Patch (test, remove, replace) on the whole Secret: any failed op and
		# nothing changes.
		a="$S/secret.$3.ann.json"; [ -f "$a" ] || echo '{}' >"$a"
		jq -n --slurpfile d "$f" --slurpfile a "$a" --slurpfile p "$S/patch.json" '
			def ptr: ltrimstr("/") | split("/") | map(gsub("~1"; "/") | gsub("~0"; "~"));
			reduce $p[0][] as $op ({metadata: {annotations: $a[0]}, data: $d[0]};
				($op.path | ptr) as $k |
				if $op.op == "test" then (if getpath($k) == $op.value then . else error("test failed: \($op.path)") end)
				elif getpath($k) == null then error("\($op.op) of a missing \($op.path)")
				elif $op.op == "remove" then delpaths([$k])
				elif $op.op == "replace" then setpath($k; $op.value)
				else error("unsupported op \($op.op)") end)' >"$S/obj.new" || { echo "fake: patch refused" >&2; exit 1; }
		jq '.metadata.annotations' "$S/obj.new" >"$a"
		jq '.data' "$S/obj.new" >"$f.new" ;;
	*) jq --slurpfile p "$S/patch.json" '$p[0] as $p | . * (($p.data // {}) + (($p.stringData // {}) | map_values(@base64))) | with_entries(select(.value != null))' "$f" >"$f.new" ;;
	esac
	mv "$f.new" "$f" ;;
"patch configmap")
	p=$(arg_after --patch-file "$@")
	echo "PATCH $(jq -c . "$p")" >>"$S/calls"
	jq --slurpfile p "$p" '. * $p[0].data | with_entries(select(.value != null))' "$S/configmap.json" >"$S/cm.new"
	mv "$S/cm.new" "$S/configmap.json" ;;
"delete --ignore-not-found") rm -f "$S/deployment" ;;
"kustomize deploy/k8s/base") cat "$MOCK_BASE" ;;
"port-forward svc/gofer-model-gateway")
	# MOCK_PF=fail: cannot bind (another process holds the port), as kubectl reports it.
	# MOCK_PF=exit-after-probes: exits once the check's last probe has been answered,
	# so the check's cleanup finds it gone.
	port=${3%%:*}
	if [ "${MOCK_PF:-}" = fail ]; then
		echo "error: unable to listen on any of the requested ports: [{$port 4000}]" >&2
		exit 1
	fi
	echo $$ >"$S/port-forward.pid.new" && mv "$S/port-forward.pid.new" "$S/port-forward.pid"
	echo "Forwarding from 127.0.0.1:$port -> 4000"
	echo "Forwarding from [::1]:$port -> 4000"
	if [ "${MOCK_PF:-}" = exit-after-probes ]; then
		while [ ! -f "$S/probes-done" ]; do sleep 0.02; done
		exit 0
	fi
	exec sleep 60 ;;
"kustomize deploy/k8s/model-gateway")
	printf 'kind: Deployment\nmetadata:\n  annotations:\n    gofer/model-gateway-upstream: "@UPSTREAM@"\n' ;;
esac
exit 0
`

// jqShim logs every jq invocation's arguments, so a test can show the model key
// never reaches a process's command line.
const jqShim = `#!/usr/bin/env bash
printf '%s\n' "$*" >>"$MOCK_STATE/jq-args"
exec @JQ@ "$@"
`

const (
	gw          = "http://gofer-model-gateway.gofer.svc.cluster.local"
	customUp    = "https://models.example/v1"
	customConns = `[{"endpoint":"https://models.example/v1/chat/completions","models":["a","b"]},{"endpoint":"https://models.example/v1/responses","models":["c"]}]`
	webKey      = "Y3VzdG9tLWtleQ==" // "custom-key"
)

type cluster struct {
	t     *testing.T
	state string
	fake  string
	shims string
}

func newCluster(t *testing.T, conns, key string) *cluster {
	t.Helper()
	c := &cluster{t: t, state: t.TempDir()}
	c.fake = filepath.Join(t.TempDir(), "kubectl")
	if err := os.WriteFile(c.fake, []byte(fakeKubectl), 0o755); err != nil {
		t.Fatal(err)
	}
	realJQ, err := exec.LookPath("jq")
	if err != nil {
		t.Skip("jq is not installed")
	}
	c.shims = t.TempDir()
	if err := os.WriteFile(filepath.Join(c.shims, "jq"), []byte(strings.Replace(jqShim, "@JQ@", realJQ, 1)), 0o755); err != nil {
		t.Fatal(err)
	}
	c.writeJSON("configmap.json", map[string]string{"AI_CONNECTIONS": conns, "BASE_URL": "http://x"})
	web := map[string]string{"SESSION_SECRET": "cw=="}
	if key != "" {
		web["AI_TOKEN"] = key
	}
	c.writeJSON("secret.gofer-secrets.json", web)
	return c
}

func (c *cluster) writeJSON(name string, v any) {
	b, _ := json.Marshal(v)
	if err := os.WriteFile(filepath.Join(c.state, name), b, 0o600); err != nil {
		c.t.Fatal(err)
	}
}

func (c *cluster) readJSON(name string) map[string]string {
	m := map[string]string{}
	b, err := os.ReadFile(filepath.Join(c.state, name))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		c.t.Fatal(err)
	}
	if err := json.Unmarshal(b, &m); err != nil {
		c.t.Fatal(err)
	}
	return m
}

// annotateWebSecret gives gofer-secrets the last-applied-configuration annotation a
// client-side kubectl apply of manifest leaves.
func (c *cluster) annotateWebSecret(manifest string) {
	c.writeJSON("secret.gofer-secrets.ann.json", map[string]string{"kubectl.kubernetes.io/last-applied-configuration": manifest + "\n"})
}

func (c *cluster) webAnnotation() string {
	return c.readJSON("secret.gofer-secrets.ann.json")["kubectl.kubernetes.io/last-applied-configuration"]
}

func (c *cluster) config() map[string]string { return c.readJSON("configmap.json") }
func (c *cluster) web() map[string]string    { return c.readJSON("secret.gofer-secrets.json") }
func (c *cluster) gatewayKey() string {
	return c.readJSON("secret.gofer-model-gateway.json")["AI_TOKEN"]
}
func (c *cluster) installedUpstream() string {
	b, err := os.ReadFile(filepath.Join(c.state, "deployment"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// calls returns the kubectl calls logged so far and clears the log.
func (c *cluster) calls() []string {
	p := filepath.Join(c.state, "calls")
	b, _ := os.ReadFile(p)
	_ = os.Remove(p)
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func (c *cluster) env(extra ...string) []string {
	return append([]string{
		"PATH=" + c.shims + ":" + os.Getenv("PATH"), "HOME=" + c.t.TempDir(), "MOCK_STATE=" + c.state,
		"KUBE_NS=gofer", "MODEL_GATEWAY_URL=" + gw,
		"MODEL_GATEWAY_BURST=20", "MODEL_GATEWAY_REFILL=2", "MODEL_GATEWAY_INTERVAL=1s",
	}, extra...)
}

// run runs one script command with env (KEY=VALUE) and returns its error and output.
func (c *cluster) run(cmd string, env ...string) (error, string) {
	c.t.Helper()
	err, out, _ := c.runIn(cmd, nil, env...)
	return err, out
}

// runIn is run with stdin; it returns stdout separately (for render).
func (c *cluster) runIn(cmd string, stdin []byte, env ...string) (error, string, []byte) {
	c.t.Helper()
	x := exec.Command("bash", "hack/model-gateway/model-gateway.sh", cmd, c.fake)
	x.Dir = filepath.Join("..", "..")
	x.Env = c.env(env...)
	x.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	x.Stdout, x.Stderr = &stdout, &stderr
	err := x.Run()
	return err, stderr.String() + stdout.String(), stdout.Bytes()
}

// deploy runs make deploy's gateway steps in the Makefile's order: preflight, the
// base apply (apply-base, with base as kustomize's output), sync.
func (c *cluster) deploy(base []byte, env ...string) (error, string) {
	c.t.Helper()
	f := filepath.Join(c.t.TempDir(), "base.yaml")
	if err := os.WriteFile(f, base, 0o600); err != nil {
		c.t.Fatal(err)
	}
	env = append([]string{"MOCK_BASE=" + f, "IMAGE=registry.example/gofer:test"}, env...)
	if err, out := c.run("preflight", env...); err != nil {
		return err, "preflight: " + out
	}
	if err, out := c.run("apply-base", env...); err != nil {
		return err, "apply-base: " + out
	}
	if err, out := c.run("sync", env...); err != nil {
		return err, "sync: " + out
	}
	return nil, ""
}

// goferStarts loads the web tier's model configuration from the cluster state the way
// gofer does at startup, and fails the test if gofer would refuse it.
func (c *cluster) goferStarts() []config.AIConnection {
	c.t.Helper()
	env := c.config()
	if k := c.web()["AI_TOKEN"]; k != "" {
		raw, _ := base64.StdEncoding.DecodeString(k)
		env["AI_TOKEN"] = string(raw)
	}
	conns, err := config.LoadConnections(func(k string) string { return env[k] })
	if err != nil {
		c.t.Fatalf("gofer would refuse to start: %v\nconfig: %v", err, env)
	}
	if len(conns) == 0 {
		c.t.Fatalf("gofer would start with the model off: %v", env)
	}
	return conns
}

// shippedBases returns the base manifests make deploy applies: the shipped
// gofer-config, and the full kustomize render when kubectl is installed.
func shippedBases(t *testing.T) map[string][]byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "k8s", "base", "configmap.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	bases := map[string][]byte{"configmap.yaml": raw}
	if kubectl, err := exec.LookPath("kubectl"); err == nil {
		x := exec.Command(kubectl, "kustomize", filepath.Join("..", "..", "deploy", "k8s", "base"))
		if out, err := x.Output(); err == nil {
			bases["kustomize"] = out
		}
	}
	return bases
}

func index(calls []string, sub string) int {
	for i, c := range calls {
		if strings.Contains(c, sub) && !strings.HasPrefix(c, "FAIL ") {
			return i
		}
	}
	return -1
}

func has(calls []string, sub string) bool { return index(calls, sub) >= 0 }

// injected reports whether the fake actually refused or dropped a call matching the
// scenario's pattern, so a failure test cannot pass on some earlier, unrelated error.
func injected(calls []string, env string) bool {
	_, pattern, _ := strings.Cut(env, "=")
	for _, c := range calls {
		if (strings.HasPrefix(c, "FAIL ") || strings.HasPrefix(c, "DROP ")) && strings.Contains(c, pattern) {
			return true
		}
	}
	return false
}

// install runs a successful apply for a custom provider and returns the calls.
func install(t *testing.T) (*cluster, []string) {
	t.Helper()
	c := newCluster(t, customConns, webKey)
	if err, out := c.run("apply", "MODEL_GATEWAY_UPSTREAM="+customUp); err != nil {
		t.Fatalf("apply: %v\n%s", err, out)
	}
	return c, c.calls()
}

func TestApplyMovesTheKeyOnlyOnceTheGatewayHoldsIt(t *testing.T) {
	c, calls := install(t)
	if c.gatewayKey() != webKey {
		t.Fatalf("gateway key = %q, want the key from gofer-secrets", c.gatewayKey())
	}
	if _, ok := c.web()["AI_TOKEN"]; ok {
		t.Fatal("gofer-secrets still holds AI_TOKEN")
	}
	cfg := c.config()
	if cfg["AI_GATEWAY_URL"] != gw || cfg["AI_CONNECTIONS_BEFORE_GATEWAY"] != customConns {
		t.Fatalf("config = %v, want AI_GATEWAY_URL and the original AI_CONNECTIONS saved verbatim", cfg)
	}
	var conns []struct{ Endpoint string }
	_ = json.Unmarshal([]byte(cfg["AI_CONNECTIONS"]), &conns)
	if len(conns) != 2 || conns[0].Endpoint != gw+"/v1/chat/completions" || conns[1].Endpoint != gw+"/v1/responses" {
		t.Fatalf("AI_CONNECTIONS = %s, want both endpoints on the gateway", cfg["AI_CONNECTIONS"])
	}
	if c.installedUpstream() != customUp {
		t.Fatalf("recorded upstream = %q, want %q", c.installedUpstream(), customUp)
	}
	if conns := c.goferStarts(); !conns[0].Gateway {
		t.Fatal("gofer would not route through the gateway")
	}
	// The order that never loses the key: gateway Secret, gateway ready, gofer's
	// config, and only then gofer's copy goes, then gofer restarts.
	steps := []string{"gateway-secret.json", "rollout status deployment/gofer-model-gateway", "patch configmap gofer-config", "patch secret gofer-secrets", "rollout restart statefulset/gofer"}
	for i := 1; i < len(steps); i++ {
		a, b := index(calls, steps[i-1]), index(calls, steps[i])
		if a < 0 || b < 0 || a > b {
			t.Fatalf("%q (at %d) must come before %q (at %d):\n%s", steps[i-1], a, steps[i], b, strings.Join(calls, "\n"))
		}
	}
}

// Every way installation can stop before the gateway holds the key and gofer's config
// points at it leaves gofer's copy of the key, and gofer itself, untouched.
func TestApplyKeepsTheWebKeyWhenAStepFails(t *testing.T) {
	for name, env := range map[string]string{
		"gateway Secret write refused": "MOCK_FAIL=gateway-secret.json",
		"gateway Secret write ignored": "MOCK_DROP=gateway-secret.json",
		"gateway never ready":          "MOCK_FAIL=rollout status deployment/gofer-model-gateway",
		"config patch refused":         "MOCK_FAIL=patch configmap",
		"config patch ignored":         "MOCK_DROP=patch configmap",
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, customConns, webKey)
			err, out := c.run("apply", "MODEL_GATEWAY_UPSTREAM="+customUp, env)
			if err == nil {
				t.Fatalf("apply succeeded:\n%s", out)
			}
			if c.web()["AI_TOKEN"] != webKey {
				t.Fatalf("gofer-secrets lost its AI_TOKEN:\n%s", out)
			}
			calls := c.calls()
			if !injected(calls, env) {
				t.Fatalf("the injected failure (%s) never fired; apply stopped earlier:\n%s", env, out)
			}
			if has(calls, "patch secret gofer-secrets") || has(calls, "statefulset/gofer") {
				t.Fatalf("gofer's key or pod was touched after a failed step:\n%s", strings.Join(calls, "\n"))
			}
		})
	}
	t.Run("config patch ignored while AI_GATEWAY_URL is already set", func(t *testing.T) {
		// Checking AI_GATEWAY_URL alone would pass here; the endpoints are what count.
		c, _ := install(t)
		cfg := c.config()
		cfg["AI_CONNECTIONS"] = customConns
		c.writeJSON("configmap.json", cfg)
		err, out := c.run("apply", "MOCK_DROP=patch configmap")
		if err == nil {
			t.Fatalf("apply succeeded with every endpoint still on the provider:\n%s", out)
		}
		if calls := c.calls(); !injected(calls, "MOCK_DROP=patch configmap") || has(calls, "statefulset/gofer") {
			t.Fatalf("want the dropped patch caught before gofer restarts:\n%s", strings.Join(calls, "\n"))
		}
	})
	t.Run("removing the web key refused", func(t *testing.T) {
		c := newCluster(t, customConns, webKey)
		err, out := c.run("apply", "MODEL_GATEWAY_UPSTREAM="+customUp, "MOCK_FAIL=patch secret gofer-secrets")
		if err == nil {
			t.Fatalf("apply succeeded:\n%s", out)
		}
		calls := c.calls()
		if !injected(calls, "MOCK_FAIL=patch secret gofer-secrets") {
			t.Fatalf("the injected failure never fired:\n%s", out)
		}
		if has(calls, "rollout restart statefulset/gofer") {
			t.Fatal("gofer restarted with AI_TOKEN beside AI_GATEWAY_URL")
		}
	})
}

// Rollback restores the endpoints saved at installation, verbatim: it never rebuilds
// them from this invocation's upstream, which would send a custom provider's key and
// prompts to the default host.
func TestDownRestoresTheOriginalEndpointsVerbatim(t *testing.T) {
	c, _ := install(t)
	if err, out := c.run("down"); err != nil { // no MODEL_GATEWAY_UPSTREAM
		t.Fatalf("down: %v\n%s", err, out)
	}
	cfg := c.config()
	if cfg["AI_CONNECTIONS"] != customConns {
		t.Fatalf("AI_CONNECTIONS = %s, want the original %s", cfg["AI_CONNECTIONS"], customConns)
	}
	for _, k := range []string{"AI_GATEWAY_URL", "AI_CONNECTIONS_BEFORE_GATEWAY"} {
		if _, ok := cfg[k]; ok {
			t.Errorf("%s is still set", k)
		}
	}
	if c.web()["AI_TOKEN"] != webKey {
		t.Fatal("the key did not return to gofer-secrets")
	}
	c.goferStarts()
	calls := c.calls()
	// One patch restores the endpoints and drops the gateway URL; the saved copy is
	// forgotten only after the gateway is gone.
	restore, forget := -1, -1
	for i, call := range calls {
		if strings.HasPrefix(call, "PATCH ") && strings.Contains(call, `"AI_GATEWAY_URL":null`) && strings.Contains(call, `"AI_CONNECTIONS":`) {
			restore = i
		}
		if strings.HasPrefix(call, "PATCH ") && strings.Contains(call, `"AI_CONNECTIONS_BEFORE_GATEWAY":null`) {
			forget = i
		}
	}
	r, d := index(calls, "rollout restart statefulset/gofer"), index(calls, "delete")
	if restore < 0 || r < restore || d < r || forget < d {
		t.Fatalf("want endpoints and gateway URL restored in one patch, then gofer restarted, then the gateway deleted, then the saved copy forgotten:\n%s", strings.Join(calls, "\n"))
	}
}

// A down that stops part-way keeps what it needs to finish, and simply re-running it
// completes the rollback.
func TestDownCanBeResumed(t *testing.T) {
	for name, env := range map[string]string{
		"gofer rollout times out": "MOCK_FAIL=rollout status statefulset/gofer",
		"gateway delete refused":  "MOCK_FAIL=delete",
		"forgetting refused":      "MOCK_FAIL=forget.json",
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := install(t)
			if err, out := c.run("down", env); err == nil {
				t.Fatalf("down succeeded:\n%s", out)
			}
			if !injected(c.calls(), env) {
				t.Fatalf("the injected failure (%s) never fired", env)
			}
			if c.installedUpstream() != "" {
				// A deploy now says what to do rather than failing obscurely.
				if err, out := c.run("preflight"); err == nil || !strings.Contains(out, "did not finish") {
					t.Fatalf("preflight after a partial down = %v, %s; want a pointer to re-run down", err, out)
				}
			}
			if err, out := c.run("down"); err != nil {
				t.Fatalf("re-run down: %v\n%s", err, out)
			}
			cfg := c.config()
			if cfg["AI_CONNECTIONS"] != customConns || cfg["AI_GATEWAY_URL"] != "" || cfg["AI_CONNECTIONS_BEFORE_GATEWAY"] != "" || c.installedUpstream() != "" {
				t.Fatalf("after the re-run: config %v, gateway %q", cfg, c.installedUpstream())
			}
			c.goferStarts()
			if err, out := c.run("down"); err != nil || !strings.Contains(out, "nothing to undo") {
				t.Fatalf("down when already down = %v, %s", err, out)
			}
		})
	}
}

func TestDownStopsWhenAWriteFails(t *testing.T) {
	for name, env := range map[string]string{
		"key write refused":    "MOCK_FAIL=patch secret gofer-secrets",
		"key write ignored":    "MOCK_DROP=patch secret gofer-secrets",
		"config patch refused": "MOCK_FAIL=patch configmap",
		"config patch ignored": "MOCK_DROP=patch configmap",
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := install(t)
			err, out := c.run("down", env)
			if err == nil {
				t.Fatalf("down succeeded:\n%s", out)
			}
			calls := c.calls()
			if !injected(calls, env) {
				t.Fatalf("the injected failure (%s) never fired; down stopped earlier:\n%s", env, out)
			}
			if has(calls, "delete") || has(calls, "statefulset/gofer") {
				t.Fatalf("down went on after a failed write:\n%s", strings.Join(calls, "\n"))
			}
			if c.installedUpstream() == "" {
				t.Fatal("the gateway was removed")
			}
		})
	}
	t.Run("restore connections gofer would refuse", func(t *testing.T) {
		c, _ := install(t)
		bad := `[{"endpoint":"https://models.example/v1/responses","models":[]}]`
		if err, out := c.run("down", "MODEL_GATEWAY_RESTORE_CONNECTIONS="+bad); err == nil {
			t.Fatalf("down restored connections gofer would refuse:\n%s", out)
		}
		if calls := c.calls(); has(calls, "patch") || has(calls, "statefulset/gofer") {
			t.Fatalf("down wrote before refusing:\n%s", strings.Join(calls, "\n"))
		}
		if _, ok := c.web()["AI_TOKEN"]; ok {
			t.Fatal("down gave gofer its key back")
		}
	})
	t.Run("nothing saved", func(t *testing.T) {
		c, _ := install(t)
		cfg := c.config()
		delete(cfg, "AI_CONNECTIONS_BEFORE_GATEWAY")
		c.writeJSON("configmap.json", cfg)
		if err, _ := c.run("down"); err == nil {
			t.Fatal("down guessed the provider endpoints")
		}
		if has(c.calls(), "patch") {
			t.Fatal("down wrote something without the saved endpoints")
		}
	})
}

// A routine make deploy re-applies the shipped base, whose AI_CONNECTIONS names GitHub
// Copilot. Behind a custom-provider gateway the rendered base must carry the gateway
// endpoints built from the saved provider connections, so gofer starts; and a deploy
// never writes a key, even with AI_TOKEN in the shell.
func TestDeployWithTheShippedBase(t *testing.T) {
	for name, base := range shippedBases(t) {
		t.Run(name, func(t *testing.T) {
			c, _ := install(t)
			if err, out := c.deploy(base, "AI_TOKEN=a-dev-key"); err != nil {
				t.Fatalf("deploy: %v\n%s", err, out)
			}
			for _, call := range c.calls() {
				if strings.Contains(call, "secret") && !strings.Contains(call, "get secret") {
					t.Fatalf("a deploy wrote a Secret: %s", call)
				}
			}
			if c.gatewayKey() != webKey {
				t.Fatal("a deploy changed the gateway's key")
			}
			cfg := c.config()
			if cfg["AI_CONNECTIONS_BEFORE_GATEWAY"] != customConns || cfg["AI_GATEWAY_URL"] != gw {
				t.Fatalf("config after deploy = %v, want the saved provider connections kept", cfg)
			}
			conns := c.goferStarts()
			if !conns[0].Gateway || conns[0].Endpoint != gw+"/v1/chat/completions" || conns[1].Endpoint != gw+"/v1/responses" {
				t.Fatalf("connections after deploy = %+v, want the custom provider's routed through the gateway", conns)
			}
		})
	}
}

func TestDeployWithoutTheGateway(t *testing.T) {
	for name, base := range shippedBases(t) {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, customConns, webKey)
			if err, out := c.deploy(base); err != nil {
				t.Fatalf("deploy: %v\n%s", err, out)
			}
			cfg := c.config()
			if strings.Contains(cfg["AI_CONNECTIONS"], gw) || cfg["AI_GATEWAY_URL"] != "" {
				t.Fatalf("config = %v, want the shipped provider endpoints and no gateway", cfg)
			}
			c.goferStarts()
			// The AI_CONNECTIONS override is part of the rendered base, verbatim.
			if err, out := c.deploy(base, "AI_CONNECTIONS="+customConns); err != nil {
				t.Fatalf("deploy with override: %v\n%s", err, out)
			}
			if got := c.config()["AI_CONNECTIONS"]; got != customConns {
				t.Fatalf("AI_CONNECTIONS = %s, want the override", got)
			}
		})
	}
}

// Behind the gateway an AI_CONNECTIONS override names the provider connections: they
// are saved, and their gateway form is what gofer gets.
func TestDeployWithAnOverrideBehindTheGateway(t *testing.T) {
	base := shippedBases(t)["configmap.yaml"]
	c, _ := install(t)
	override := `[{"endpoint":"https://models.example/v1/responses","models":["d","e"]}]`
	if err, out := c.deploy(base, "AI_CONNECTIONS="+override); err != nil {
		t.Fatalf("deploy: %v\n%s", err, out)
	}
	if got := c.config()["AI_CONNECTIONS_BEFORE_GATEWAY"]; got != override {
		t.Fatalf("saved = %s, want the override", got)
	}
	if conns := c.goferStarts(); len(conns) != 1 || conns[0].Endpoint != gw+"/v1/responses" || conns[0].Default() != "d" {
		t.Fatalf("connections = %+v", conns)
	}
}

// With the model off (no gateway, no AI_TOKEN) gofer ignores AI_CONNECTIONS, so a
// deploy accepts any override, [] included, as it always has.
func TestDeployWithTheModelOff(t *testing.T) {
	base := shippedBases(t)["configmap.yaml"]
	for _, override := range []string{`[]`, `[{"endpoint":"https://x/responses","models":[]}]`} {
		c := newCluster(t, customConns, "")
		if err, out := c.deploy(base, "AI_CONNECTIONS="+override); err != nil {
			t.Fatalf("deploy with the model off and AI_CONNECTIONS=%s: %v\n%s", override, err, out)
		}
		if got := c.config()["AI_CONNECTIONS"]; got != override {
			t.Fatalf("AI_CONNECTIONS = %s, want %s", got, override)
		}
		env := c.config()
		if _, err := config.LoadConnections(func(k string) string { return env[k] }); err != nil {
			t.Fatalf("gofer would refuse it: %v", err)
		}
	}
}

// make deploy sets BASE_URL and COOKIE_SECURE in the base it applies (DEPLOY_BASE_URL,
// DEPLOY_COOKIE_SECURE), never by a patch after it: a new image starts a rollout at
// the apply, so a pod would otherwise start with the base's localhost URL and
// insecure cookie. With neither given the base's own values are applied.
func TestDeploySetsTheBaseURLInTheAppliedBase(t *testing.T) {
	const url = "https://gofer.example.test"
	for name, base := range shippedBases(t) {
		t.Run(name, func(t *testing.T) {
			for _, gateway := range []bool{false, true} {
				var c *cluster
				if gateway {
					c, _ = install(t)
				} else {
					c = newCluster(t, customConns, webKey)
				}
				if err, out := c.deploy(base, "DEPLOY_BASE_URL="+url, "DEPLOY_COOKIE_SECURE=true"); err != nil {
					t.Fatalf("deploy (gateway %v): %v\n%s", gateway, err, out)
				}
				cfg := c.config()
				if cfg["BASE_URL"] != url || cfg["COOKIE_SECURE"] != "true" {
					t.Fatalf("config (gateway %v) = %v, want BASE_URL %s and COOKIE_SECURE true", gateway, cfg, url)
				}
				for _, call := range c.calls() {
					if strings.Contains(call, "patch") && strings.Contains(call, "configmap") {
						t.Fatalf("set by a patch, not the applied base: %s", call)
					}
				}
				c.goferStarts()
				// A later deploy without them applies the base's values.
				if err, out := c.deploy(base); err != nil {
					t.Fatalf("deploy without a base URL: %v\n%s", err, out)
				}
				if cfg := c.config(); cfg["BASE_URL"] != "http://localhost:8080" || cfg["COOKIE_SECURE"] != "false" {
					t.Fatalf("config = %v, want the base's own BASE_URL and COOKIE_SECURE", cfg)
				}
			}
		})
	}
	t.Run("only a base URL", func(t *testing.T) {
		c := newCluster(t, customConns, webKey)
		if err, out := c.deploy(shippedBases(t)["configmap.yaml"], "DEPLOY_BASE_URL=http://gofer.localhost:8080"); err != nil {
			t.Fatalf("deploy: %v\n%s", err, out)
		}
		if cfg := c.config(); cfg["BASE_URL"] != "http://gofer.localhost:8080" || cfg["COOKIE_SECURE"] != "false" {
			t.Fatalf("config = %v, want the given BASE_URL and the base's COOKIE_SECURE", cfg)
		}
	})
	t.Run("a value needing quotes", func(t *testing.T) {
		c := newCluster(t, customConns, webKey)
		weird := `https://gofer.example.test/a "b" #c`
		if err, out := c.deploy(shippedBases(t)["configmap.yaml"], "DEPLOY_BASE_URL="+weird); err != nil {
			t.Fatalf("deploy: %v\n%s", err, out)
		}
		if got := c.config()["BASE_URL"]; got != weird {
			t.Fatalf("BASE_URL = %q, want %q verbatim", got, weird)
		}
	})
	// A base with no BASE_URL line to set, or two, applies nothing.
	for name, base := range map[string]string{
		"no line":   strings.Replace(string(shippedBases(t)["configmap.yaml"]), "  BASE_URL:", "  OTHER_URL:", 1),
		"two lines": strings.Replace(string(shippedBases(t)["configmap.yaml"]), "  COOKIE_SECURE:", "  BASE_URL: \"x\"\n  COOKIE_SECURE:", 1),
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, customConns, webKey)
			err, out := c.deploy([]byte(base), "DEPLOY_BASE_URL="+url)
			if err == nil || !strings.HasPrefix(out, "apply-base:") || !strings.Contains(out, "BASE_URL") {
				t.Fatalf("deploy = %v, %s; want apply-base to refuse naming BASE_URL", err, out)
			}
			if has(c.calls(), "apply -f") {
				t.Fatal("applied a base it could not set BASE_URL in")
			}
		})
	}
}

// apply-base applies gofer-config alone, then patches ALLOWED_GITHUB_LOGINS into it,
// and only then the rest of the base (the StatefulSet), so the rollout a new image
// starts reads the final configuration; a failed write applies nothing after it.
func TestDeployAppliesConfigBeforeTheStatefulSet(t *testing.T) {
	statefulSet := "---\napiVersion: apps/v1\nkind: StatefulSet\nmetadata:\n  name: gofer\nspec:\n  template:\n    spec:\n      containers:\n        - image: localhost/gofer:dev\n"
	bases := map[string][]byte{"configmap.yaml + StatefulSet": append(append([]byte{}, shippedBases(t)["configmap.yaml"]...), statefulSet...)}
	if k, ok := shippedBases(t)["kustomize"]; ok {
		bases["kustomize"] = k
	}
	const image = "registry.example/gofer:test"
	order := func(t *testing.T, calls []string, steps ...string) {
		t.Helper()
		last := -1
		for _, s := range steps {
			i := index(calls, s)
			if i <= last {
				t.Fatalf("%q at %d, want it after the step before (at %d):\n%s", s, i, last, strings.Join(calls, "\n"))
			}
			last = i
		}
	}
	for name, base := range bases {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, customConns, webKey)
			if err, out := c.deploy(base, "DEPLOY_BASE_URL=https://gofer.example.test", "DEPLOY_COOKIE_SECURE=true", "DEPLOY_ALLOWED_GITHUB_LOGINS=alice,bob"); err != nil {
				t.Fatalf("deploy: %v\n%s", err, out)
			}
			order(t, c.calls(), "base.config.yaml", "patch configmap gofer-config", "base.rest.yaml")
			cfg := c.config()
			if cfg["ALLOWED_GITHUB_LOGINS"] != "alice,bob" || cfg["BASE_URL"] != "https://gofer.example.test" {
				t.Fatalf("config = %v, want the allow-list and base URL", cfg)
			}
			if got, _ := os.ReadFile(filepath.Join(c.state, "image")); strings.TrimSpace(string(got)) != "image: "+image {
				t.Fatalf("StatefulSet image = %q, want %s", got, image)
			}
			// A later deploy that omits the allow-list keeps it and patches nothing.
			if err, out := c.deploy(base); err != nil {
				t.Fatalf("deploy without an allow-list: %v\n%s", err, out)
			}
			if has(c.calls(), "patch configmap") {
				t.Fatal("patched gofer-config with no allow-list given")
			}
			if got := c.config()["ALLOWED_GITHUB_LOGINS"]; got != "alice,bob" {
				t.Fatalf("ALLOWED_GITHUB_LOGINS = %q after a deploy that omitted it, want it kept", got)
			}
		})
	}
	base := bases["configmap.yaml + StatefulSet"]
	for name, tc := range map[string]struct{ fail, want string }{
		"the ConfigMap apply is refused":     {"MOCK_FAIL=base.config.yaml", "could not apply ConfigMap gofer/gofer-config"},
		"the ConfigMap apply is dropped":     {"MOCK_DROP=base.config.yaml", "does not hold what was just applied (BASE_URL, COOKIE_SECURE"},
		"the rendered config cannot be read": {"MOCK_FAIL=create --dry-run", "could not read the rendered gofer-config"},
		"the read-back is empty":             {"MOCK_DROP=get configmap", "could not read ConfigMap gofer/gofer-config back"},
		"the allow-list patch is refused":    {"MOCK_FAIL=patch configmap", "could not update ConfigMap gofer/gofer-config (ALLOWED_GITHUB_LOGINS)"},
		"the allow-list patch is dropped":    {"MOCK_DROP=patch configmap", "does not hold what was just written (ALLOWED_GITHUB_LOGINS)"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, customConns, webKey)
			fail := tc.fail
			err, out := c.deploy(base, "DEPLOY_BASE_URL=https://gofer.example.test", "DEPLOY_COOKIE_SECURE=true", "DEPLOY_ALLOWED_GITHUB_LOGINS=alice", fail)
			calls := c.calls()
			if !injected(calls, fail) {
				t.Fatalf("the fake never saw %s:\n%s", fail, strings.Join(calls, "\n"))
			}
			if err == nil || !strings.HasPrefix(out, "apply-base:") || !strings.Contains(out, tc.want) {
				t.Fatalf("deploy = %v, %s; want apply-base to fail with %q", err, out, tc.want)
			}
			if has(calls, "base.rest.yaml") {
				t.Fatal("applied the StatefulSet after a failed config write")
			}
		})
	}
	// Behind the gateway the render sets the routed AI_CONNECTIONS: a dropped apply
	// leaves the provider's, and the StatefulSet is not applied either.
	t.Run("the ConfigMap apply is dropped behind the gateway", func(t *testing.T) {
		c, _ := install(t)
		cfg := c.config()
		cfg["AI_CONNECTIONS"] = customConns
		c.writeJSON("configmap.json", cfg)
		err, out := c.deploy(base, "MOCK_DROP=base.config.yaml")
		if err == nil || !strings.HasPrefix(out, "apply-base:") || !strings.Contains(out, "AI_CONNECTIONS") {
			t.Fatalf("deploy = %v, %s; want apply-base to name AI_CONNECTIONS unwritten", err, out)
		}
		if has(c.calls(), "base.rest.yaml") {
			t.Fatal("applied the StatefulSet after a dropped config write")
		}
	})
	// A deploy with no overrides puts the base's defaults back, and those are read back
	// too: a dropped apply after a deploy with a custom BASE_URL leaves that URL, so it
	// stops before the StatefulSet.
	t.Run("a dropped apply of the base's defaults", func(t *testing.T) {
		c := newCluster(t, customConns, webKey)
		if err, out := c.deploy(base, "DEPLOY_BASE_URL=https://gofer.example.test", "DEPLOY_COOKIE_SECURE=true"); err != nil {
			t.Fatalf("deploy: %v\n%s", err, out)
		}
		c.calls() // only the second deploy's calls below
		err, out := c.deploy(base, "MOCK_DROP=base.config.yaml")
		if err == nil || !strings.Contains(out, "does not hold what was just applied (BASE_URL, COOKIE_SECURE") {
			t.Fatalf("deploy = %v, %s; want apply-base to name the defaults it did not write", err, out)
		}
		if has(c.calls(), "base.rest.yaml") {
			t.Fatal("applied the StatefulSet after a dropped config write")
		}
	})
	// A rendered base without exactly one gofer-config ConfigMap applies nothing.
	cm := string(shippedBases(t)["configmap.yaml"])
	for name, b := range map[string]string{
		"no ConfigMap":   strings.TrimPrefix(statefulSet, "---\n"),
		"two ConfigMaps": cm + "\n---\n" + cm + statefulSet,
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, customConns, webKey)
			err, out := c.deploy([]byte(b))
			if err == nil || !strings.Contains(out, "exactly one gofer-config ConfigMap") {
				t.Fatalf("deploy = %v, %s; want apply-base to refuse the base", err, out)
			}
			if has(c.calls(), "apply -f") {
				t.Fatal("applied a base without exactly one gofer-config")
			}
		})
	}
}

// make deploy refuses a TLS_HOST the Ingress or Let's Encrypt would refuse before
// it touches the cluster, since the base it applies already carries https://TLS_HOST.
func TestDeployRefusesABadTLSHost(t *testing.T) {
	for _, host := range []string{"app.example.org:443", "https://gofer.example.com", "Gofer.example.com", "*.example.com", "192.0.2.1", "localhost", "a b.example.com", "x-.example.com"} {
		t.Run(host, func(t *testing.T) {
			c := newCluster(t, customConns, webKey)
			bin := t.TempDir()
			if err := os.Symlink(c.fake, filepath.Join(bin, "kubectl")); err != nil {
				t.Fatal(err)
			}
			x := exec.Command("make", "-s", "deploy-apply", "TLS_HOST="+host, "IMAGE=registry.example/gofer:test")
			x.Dir = filepath.Join("..", "..")
			x.Env = c.env("PATH=" + bin + ":" + c.shims + ":" + os.Getenv("PATH"))
			out, err := x.CombinedOutput()
			if err == nil || !strings.Contains(string(out), "TLS_HOST must be a DNS name") {
				t.Fatalf("make deploy-apply TLS_HOST=%s = %v, %s; want it refused", host, err, out)
			}
			if calls := c.calls(); len(calls) > 1 || calls[0] != "" {
				t.Fatalf("called kubectl before refusing TLS_HOST:\n%s", strings.Join(calls, "\n"))
			}
		})
	}
}

// make deploy-tls on its own sets BASE_URL and COOKIE_SECURE by a patch it reads
// back, and restarts gofer only once that write is confirmed.
func TestDeployTLSVerifiesItsPatchBeforeRestarting(t *testing.T) {
	deployTLS := func(c *cluster, env ...string) (error, string) {
		bin := t.TempDir()
		if err := os.Symlink(c.fake, filepath.Join(bin, "kubectl")); err != nil {
			t.Fatal(err)
		}
		x := exec.Command("make", "-s", "deploy-tls", "TLS_HOST=gofer.example.test")
		x.Dir = filepath.Join("..", "..")
		x.Env = c.env(append([]string{"PATH=" + bin + ":" + c.shims + ":" + os.Getenv("PATH")}, env...)...)
		out, err := x.CombinedOutput()
		return err, string(out)
	}
	restarts := func(calls []string) (n int) {
		for _, c := range calls {
			if strings.Contains(c, "rollout restart statefulset/gofer") {
				n++
			}
		}
		return n
	}
	t.Run("the patch lands", func(t *testing.T) {
		c := newCluster(t, customConns, webKey)
		if err, out := deployTLS(c); err != nil {
			t.Fatalf("make deploy-tls: %v\n%s", err, out)
		}
		if cfg := c.config(); cfg["BASE_URL"] != "https://gofer.example.test" || cfg["COOKIE_SECURE"] != "true" {
			t.Fatalf("config = %v, want the https URL and a secure cookie", cfg)
		}
		if n := restarts(c.calls()); n != 1 {
			t.Fatalf("restarted gofer %d times, want once", n)
		}
	})
	for name, fail := range map[string]string{
		"the patch is refused": "MOCK_FAIL=patch configmap gofer-config",
		"the patch is dropped": "MOCK_DROP=patch configmap gofer-config",
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, customConns, webKey)
			err, out := deployTLS(c, fail)
			calls := c.calls()
			if !injected(calls, fail) {
				t.Fatalf("the fake never saw %s:\n%s", fail, strings.Join(calls, "\n"))
			}
			if err == nil || !strings.Contains(out, "(BASE_URL, COOKIE_SECURE)") {
				t.Fatalf("make deploy-tls = %v, %s; want it to fail naming BASE_URL and COOKIE_SECURE", err, out)
			}
			if n := restarts(calls); n != 0 {
				t.Fatal("restarted gofer after an unconfirmed config write")
			}
		})
	}
}

// A deploy that cannot build a valid routed config applies nothing.
func TestDeployRefusesBeforeApplying(t *testing.T) {
	base := shippedBases(t)["configmap.yaml"]
	t.Run("an override on another provider", func(t *testing.T) {
		c, _ := install(t)
		err, out := c.deploy(base, "AI_CONNECTIONS="+`[{"endpoint":"https://api.githubcopilot.com/responses","models":["x"]}]`)
		if err == nil || !strings.HasPrefix(out, "apply-base:") {
			t.Fatalf("deploy = %v, %s; want the render to refuse", err, out)
		}
		if has(c.calls(), "apply -f") {
			t.Fatal("applied after a refused render")
		}
	})
	for name, override := range map[string]string{
		// gofer refuses a connection with no model at startup; so does the render.
		"an empty model list":          `[{"endpoint":"https://models.example/v1/responses","models":[]}]`,
		"a model that is not a string": `[{"endpoint":"https://models.example/v1/responses","models":["a",42]}]`,
		"only blank models":            `[{"endpoint":"https://models.example/v1/responses","models":[" "]}]`,
		"no endpoint":                  `[{"models":["a"]}]`,
		"another path on the host":     `[{"endpoint":"https://models.example/deployment-b/responses","models":["a"]}]`,
		"a deeper path on the base":    `[{"endpoint":"https://models.example/v1/b/responses","models":["a"]}]`,
		"an API the gateway lacks":     `[{"endpoint":"https://models.example/v1/embeddings","models":["a"]}]`,
		"a query string":               `[{"endpoint":"https://models.example/v1/responses?x=1","models":["a"]}]`,
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := install(t)
			err, out := c.deploy(base, "AI_CONNECTIONS="+override)
			if err == nil || !strings.HasPrefix(out, "apply-base:") {
				t.Fatalf("deploy = %v, %s; want the render to refuse", err, out)
			}
			if has(c.calls(), "apply -f") {
				t.Fatal("applied after a refused render")
			}
		})
	}
	t.Run("an empty model list without the gateway, model on", func(t *testing.T) {
		c := newCluster(t, customConns, webKey)
		if err, out := c.deploy(base, "AI_CONNECTIONS="+`[{"endpoint":"https://x/responses","models":[]}]`); err == nil {
			t.Fatalf("deploy accepted a connection gofer would refuse:\n%s", out)
		}
	})
	t.Run("nothing saved", func(t *testing.T) {
		c, _ := install(t)
		cfg := c.config()
		delete(cfg, "AI_CONNECTIONS_BEFORE_GATEWAY")
		c.writeJSON("configmap.json", cfg)
		if err, out := c.deploy(base); err == nil || !strings.HasPrefix(out, "apply-base:") {
			t.Fatalf("deploy = %v, %s; want the render to refuse", err, out)
		}
	})
}

// sync compares the endpoints themselves, not just the gateway URL, before gofer
// restarts. (apply-base already refuses a config its apply did not write; this is
// sync's own check, run alone.)
func TestSyncChecksTheEndpoints(t *testing.T) {
	c, _ := install(t)
	cfg := c.config()
	cfg["AI_CONNECTIONS"] = customConns // AI_GATEWAY_URL is still set
	c.writeJSON("configmap.json", cfg)
	if err, out := c.run("sync"); err == nil || !strings.Contains(out, "does not route every connection") {
		t.Fatalf("sync = %v, %s; want it to catch the endpoints still on the provider", err, out)
	}
}

// A read that fails is not an absent gateway or key.
func TestFailedReadsStopTheScript(t *testing.T) {
	c, _ := install(t)
	for _, cmd := range []string{"preflight", "render", "sync", "down"} {
		if err, out := c.run(cmd, "MOCK_FAIL=get deployment"); err == nil {
			t.Errorf("%s with an unreadable Deployment succeeded:\n%s", cmd, out)
		}
	}
	if err, out := c.run("preflight", "MOCK_FAIL=get secret gofer-secrets"); err == nil {
		t.Errorf("preflight with an unreadable gofer-secrets succeeded:\n%s", out)
	}
	plain := newCluster(t, customConns, webKey)
	if err, _ := plain.run("preflight", "MOCK_FAIL=get deployment"); err == nil {
		t.Error("preflight read an unreadable Deployment as absent")
	}
}

// The model key reaches jq on stdin and kubectl in files: it is never in a process's
// arguments.
func TestTheKeyIsNeverAnArgument(t *testing.T) {
	c := newCluster(t, customConns, webKey)
	steps := [][]string{
		{"apply", "MODEL_GATEWAY_UPSTREAM=" + customUp},
		{"apply", "AI_TOKEN=rotated-raw-key"},
		{"down"},
	}
	for _, s := range steps {
		if err, out := c.run(s[0], s[1:]...); err != nil {
			t.Fatalf("%v: %v\n%s", s, err, out)
		}
	}
	jqArgs, _ := os.ReadFile(filepath.Join(c.state, "jq-args"))
	kubeCalls := strings.Join(c.calls(), "\n")
	for _, secret := range []string{webKey, "custom-key", "rotated-raw-key", base64.StdEncoding.EncodeToString([]byte("rotated-raw-key"))} {
		if strings.Contains(string(jqArgs), secret) {
			t.Errorf("the key %q was a jq argument", secret)
		}
		if strings.Contains(kubeCalls, secret) {
			t.Errorf("the key %q was a kubectl argument", secret)
		}
	}
	if len(jqArgs) == 0 {
		t.Fatal("the jq shim saw no calls; the check proves nothing")
	}
}

func TestPreflightRefusesTheKeyBesideTheGateway(t *testing.T) {
	c, _ := install(t)
	web := c.web()
	web["AI_TOKEN"] = webKey
	c.writeJSON("secret.gofer-secrets.json", web)
	if err, out := c.run("preflight"); err == nil || !strings.Contains(out, "AI_TOKEN") {
		t.Fatalf("preflight = %v, %s; want a refusal naming AI_TOKEN", err, out)
	}
	// Without the gateway, preflight and sync do nothing.
	plain := newCluster(t, customConns, webKey)
	for _, cmd := range []string{"preflight", "sync"} {
		if err, out := plain.run(cmd); err != nil {
			t.Fatalf("%s without the gateway: %v\n%s", cmd, err, out)
		}
	}
	if has(plain.calls(), "patch") {
		t.Fatal("preflight or sync wrote something without the gateway")
	}
}

func TestApplyRefusesBeforeWritingAnything(t *testing.T) {
	t.Run("a different provider for an installed gateway", func(t *testing.T) {
		c, _ := install(t)
		if err, _ := c.run("apply", "MODEL_GATEWAY_UPSTREAM=https://api.githubcopilot.com"); err == nil {
			t.Fatal("apply switched the provider of an installed gateway")
		}
		if calls := c.calls(); has(calls, "apply -f") || has(calls, "patch") {
			t.Fatalf("wrote before refusing:\n%s", strings.Join(calls, "\n"))
		}
	})
	t.Run("mixed endpoints", func(t *testing.T) {
		c := newCluster(t, `[{"endpoint":"`+gw+`/v1/responses","models":["a"]},{"endpoint":"https://models.example/v1/responses","models":["b"]}]`, webKey)
		if err, _ := c.run("apply", "MODEL_GATEWAY_UPSTREAM="+customUp); err == nil {
			t.Fatal("apply accepted a mix of gateway and provider endpoints")
		}
		if calls := c.calls(); has(calls, "apply -f") || has(calls, "patch") {
			t.Fatalf("wrote before refusing:\n%s", strings.Join(calls, "\n"))
		}
	})
	for name, conns := range map[string]string{
		"another path on the upstream host": `[{"endpoint":"https://models.example/deployment-b/responses","models":["a"]}]`,
		"an empty model list":               `[{"endpoint":"https://models.example/v1/responses","models":[]}]`,
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, conns, webKey)
			if err, _ := c.run("apply", "MODEL_GATEWAY_UPSTREAM="+customUp); err == nil {
				t.Fatal("apply accepted connections the gateway cannot serve as given")
			}
			if calls := c.calls(); has(calls, "apply -f") || has(calls, "patch") {
				t.Fatalf("wrote before refusing:\n%s", strings.Join(calls, "\n"))
			}
		})
	}
	t.Run("an endpoint off the provider", func(t *testing.T) {
		c := newCluster(t, customConns, webKey)
		if err, _ := c.run("apply"); err == nil { // default upstream is Copilot
			t.Fatal("apply routed another provider's endpoints")
		}
		if calls := c.calls(); has(calls, "apply -f") || has(calls, "patch") {
			t.Fatalf("wrote before refusing:\n%s", strings.Join(calls, "\n"))
		}
	})
}

// Re-running apply with nothing new changes no key and keeps the saved endpoints.
func TestApplyIsRepeatable(t *testing.T) {
	c, _ := install(t)
	if err, out := c.run("apply"); err != nil {
		t.Fatalf("second apply: %v\n%s", err, out)
	}
	if has(c.calls(), "gateway-secret.json") {
		t.Fatal("second apply rewrote an unchanged key")
	}
	if c.config()["AI_CONNECTIONS_BEFORE_GATEWAY"] != customConns || c.installedUpstream() != customUp {
		t.Fatalf("second apply lost the saved endpoints or the provider: %v / %q", c.config(), c.installedUpstream())
	}
}

// An explicit AI_TOKEN rotates the gateway's key.
func TestApplyRotatesTheKey(t *testing.T) {
	c, _ := install(t)
	if err, out := c.run("apply", "AI_TOKEN=new-key"); err != nil {
		t.Fatalf("rotate: %v\n%s", err, out)
	}
	if c.gatewayKey() != "bmV3LWtleQ==" {
		t.Fatalf("gateway key = %q, want the new key", c.gatewayKey())
	}
}

// The web key is removed only if it is still the value read at the start: a key
// rotated into gofer-secrets while the gateway rolls out is kept, and gofer is not
// restarted.
func TestApplyNeverDeletesARotatedKey(t *testing.T) {
	const rotated = "cm90YXRlZC1rZXk=" // "rotated-key"
	c := newCluster(t, customConns, webKey)
	err, out := c.run("apply", "MODEL_GATEWAY_UPSTREAM="+customUp, "MOCK_ROTATE=rollout status deployment/gofer-model-gateway="+rotated)
	if err == nil {
		t.Fatalf("apply succeeded after the web key was rotated under it:\n%s", out)
	}
	if got := c.web()["AI_TOKEN"]; got != rotated {
		t.Fatalf("gofer-secrets AI_TOKEN = %q, want the rotated key kept", got)
	}
	if has(c.calls(), "rollout restart statefulset/gofer") {
		t.Fatal("gofer restarted")
	}
}

// Concurrent deploys from one checkout render and apply their own files: each
// cluster receives the image it was deployed with.
func TestConcurrentDeploysUseTheirOwnFiles(t *testing.T) {
	base := append(shippedBases(t)["configmap.yaml"], []byte("---\nkind: StatefulSet\nspec:\n  template:\n    spec:\n      containers:\n        - image: localhost/gofer:dev\n")...)
	f := filepath.Join(t.TempDir(), "base.yaml")
	if err := os.WriteFile(f, base, 0o600); err != nil {
		t.Fatal(err)
	}
	a, b := newCluster(t, customConns, webKey), newCluster(t, customConns, webKey)
	errs := make(chan error, 2)
	for _, x := range []struct {
		c     *cluster
		image string
	}{{a, "registry.example/gofer:a"}, {b, "registry.example/gofer:b"}} {
		go func() {
			for range 5 {
				if err, out := x.c.run("apply-base", "MOCK_BASE="+f, "IMAGE="+x.image); err != nil {
					errs <- fmt.Errorf("%s: %v\n%s", x.image, err, out)
					return
				}
				got, _ := os.ReadFile(filepath.Join(x.c.state, "image"))
				if strings.TrimSpace(string(got)) != "image: "+x.image {
					errs <- fmt.Errorf("cluster deployed with %s received %q", x.image, got)
					return
				}
			}
			errs <- nil
		}()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
}

// make dev-secrets looks the gateway up once, checked, before any write: a failed
// read writes nothing, and the shell's AI_TOKEN reaches gofer-secrets only when the
// gateway is confirmed absent, at creation as well as on an existing Secret.
func TestDevSecretsUsesCheckedGatewayDiscovery(t *testing.T) {
	devSecrets := func(c *cluster, env ...string) (error, string) {
		bin := t.TempDir()
		if err := os.Symlink(c.fake, filepath.Join(bin, "kubectl")); err != nil {
			t.Fatal(err)
		}
		x := exec.Command("make", "-s", "dev-secrets")
		x.Dir = filepath.Join("..", "..")
		x.Env = append(c.env("PATH="+bin+":"+c.shims+":"+os.Getenv("PATH"), "MINT_PUBLIC_KEY=pub", "AI_TOKEN=shell-key"), env...)
		out, err := x.CombinedOutput()
		return err, string(out)
	}
	shellKey := base64.StdEncoding.EncodeToString([]byte("shell-key"))
	t.Run("unreadable gateway", func(t *testing.T) {
		c := newCluster(t, customConns, "")
		_ = os.Remove(filepath.Join(c.state, "secret.gofer-secrets.json"))
		if err, out := devSecrets(c, "MOCK_FAIL=get deployment gofer-model-gateway"); err == nil {
			t.Fatalf("dev-secrets succeeded with the gateway unreadable:\n%s", out)
		}
		for _, call := range c.calls() {
			if strings.Contains(call, "create secret") || strings.Contains(call, "patch secret") {
				t.Fatalf("wrote before a checked lookup: %s", call)
			}
		}
	})
	t.Run("gateway installed, new Secret", func(t *testing.T) {
		c, _ := install(t)
		_ = os.Remove(filepath.Join(c.state, "secret.gofer-secrets.json"))
		if err, out := devSecrets(c); err != nil {
			t.Fatalf("dev-secrets: %v\n%s", err, out)
		}
		if k := c.web()["AI_TOKEN"]; k != "" {
			t.Fatalf("gofer-secrets was created with AI_TOKEN %q beside the gateway", k)
		}
	})
	t.Run("another KUBE_NS", func(t *testing.T) {
		c := newCluster(t, customConns, "")
		if err, out := devSecrets(c, "KUBE_NS=staging"); err == nil || !strings.Contains(out, "KUBE_NS=staging") {
			t.Fatalf("dev-secrets with KUBE_NS=staging = %v, %s; want a refusal naming it", err, out)
		}
		if calls := c.calls(); len(calls) != 1 || calls[0] != "" {
			t.Fatalf("called kubectl before refusing another namespace: %q", calls)
		}
	})
	t.Run("gateway installed before Pod Security", func(t *testing.T) {
		c, _ := install(t)
		if err := os.WriteFile(filepath.Join(c.state, "deployment.root"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err, out := devSecrets(c); err == nil || !strings.Contains(out, "make model-gateway-apply") {
			t.Fatalf("dev-secrets = %v, %s; want a refusal naming make model-gateway-apply", err, out)
		}
		for _, call := range c.calls() {
			if strings.Contains(call, "apply -f") || strings.Contains(call, "create secret") || strings.Contains(call, "patch secret") {
				t.Fatalf("wrote before refusing: %s", call)
			}
		}
	})
	t.Run("gateway installed, existing Secret", func(t *testing.T) {
		c, _ := install(t)
		if err, out := devSecrets(c); err != nil {
			t.Fatalf("dev-secrets: %v\n%s", err, out)
		}
		if k := c.web()["AI_TOKEN"]; k != "" {
			t.Fatalf("gofer-secrets got AI_TOKEN %q beside the gateway", k)
		}
	})
	for name, fail := range map[string]string{
		"verify-key patch refused": `MOCK_FAIL={"stringData":{"MINT_PUBLIC_KEY"`,
		"Secret creation refused":  "MOCK_FAIL=create secret",
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, customConns, "")
			if strings.Contains(fail, "create") {
				_ = os.Remove(filepath.Join(c.state, "secret.gofer-secrets.json"))
			}
			if err, out := devSecrets(c, fail); err == nil {
				t.Fatalf("dev-secrets succeeded after a refused write:\n%s", out)
			}
			if !injected(c.calls(), fail) {
				t.Fatalf("the injected failure (%s) never fired", fail)
			}
		})
	}
	t.Run("no gateway", func(t *testing.T) {
		c := newCluster(t, customConns, "")
		if err, out := devSecrets(c); err != nil {
			t.Fatalf("dev-secrets: %v\n%s", err, out)
		}
		if k := c.web()["AI_TOKEN"]; k != shellKey {
			t.Fatalf("gofer-secrets AI_TOKEN = %q, want the shell's", k)
		}
	})
}

// The script's validator agrees with gofer's own loader (config.LoadConnections, with
// the model enabled) on what AI_CONNECTIONS gofer starts with.
func TestValidatorMatchesLoadConnections(t *testing.T) {
	c := newCluster(t, customConns, webKey)
	for _, conns := range []string{
		`[{"endpoint":"https://x/responses","models":["a"]}]`,
		`[{"endpoint":"https://x/responses","models":["a","b"]},{"endpoint":"https://y/chat/completions","models":["c"]}]`,
		`[{"endpoint":"  https://x/responses  ","models":[" a "]}]`,
		`[{"endpoint":"https://x/responses","models":["a","a"]}]`,
		`[{"endpoint":"https://x/responses","models":["a",null]}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"extra":1,"token":"t"}]`,
		`[{"Endpoint":"https://x/responses","MODELS":["a"]}]`,
		`[{"endpoint":"https://x/responses","Endpoint":"","models":["a"]}]`,
		`[{"Endpoint":"","endpoint":"https://x/responses","models":["a"]}]`,
		`[{"endpoint":"https://x/responses","models":["a",42]}]`,
		`[{"endpoint":"https://x/responses","models":["a",true]}]`,
		`[{"endpoint":"https://x/responses","models":["a",["b"]]}]`,
		`[{"endpoint":"https://x/responses","models":[]}]`,
		`[{"endpoint":"https://x/responses","models":[" ",""]}]`,
		`[{"endpoint":"https://x/responses","models":[null]}]`,
		`[{"endpoint":"https://x/responses","models":null}]`,
		`[{"endpoint":"https://x/responses"}]`,
		`[{"endpoint":"https://x/responses","models":"a"}]`,
		`[{"endpoint":"https://x/responses","models":{"a":1}}]`,
		`[{"models":["a"]}]`,
		`[{"endpoint":null,"models":["a"]}]`,
		`[{"endpoint":" ","models":["a"]}]`,
		`[{"endpoint":5,"models":["a"]}]`,
		`[{"endpoint":true,"models":["a"]}]`,
		`[null]`,
		`[null,{"endpoint":"https://x/responses","models":["a"]}]`,
		`["https://x/responses"]`,
		`[[]]`,
		`[1]`,
		`[]`,
		`{}`,
		`{"endpoint":"https://x/responses","models":["a"]}`,
		`"x"`,
		`null`,
		`42`,
		`[] []`,
		`[{"endpoint":"https://x/responses","models":["a"]}] x`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"medium":"medium","max":"high"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a","b"],"effort":{"b":{"max":"xhigh"}}}]`,
		`[{"endpoint":"https://x/responses","models":[" a "],"effort":{"a":{"max":"max"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"EFFORT":{"a":{"max":"high"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":null}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":null}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":"high_1-x"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":"abcdefghijklmnopqrstuvwxyz012345"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":"abcdefghijklmnopqrstuvwxyz0123456"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"b":{"max":"high"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{" a ":{"max":"high"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"," "],"effort":{"":{"max":"high"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"low":"low"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"Max":"high"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":"High"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":""}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":null}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":3}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":"hi gh"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":"high\n"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":"high"}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":["high"]}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":["a"]}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":"high"}]`,
		`[{"endpoint":"https://x/responses","models":["a","b"],"effort":{"a":{"max":"high"}},"Effort":{"b":{"max":"xhigh"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":"high"}},"Effort":{"b":{"max":"xhigh"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":5,"Effort":{"a":{"max":"high"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":"high"}},"Effort":5}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":"high"}},"effort":{"b":{"max":"high"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"b":{"max":"high"}},"effort":{"a":{"max":"high"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":"high"}},"Effort":{"b":{"max":"high"}},"effort":{"a":{"max":"low"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"Effort":{"b":{"max":"high"}},"effort":{"a":{"max":"high"}},"Effort":{"a":{"max":"low"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":5,"max":"high"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":"high","max":5}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":"high","a":{"max":"high"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":"high"},"a":"high"}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"b":{"max":"high"},"b":null}}]`,
		`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"low":"x","max":"high"},"a":{"max":"high"}}}]`,
		`[{"endpoint":"https://x/responses","models":["a"]`,
		`  `,
	} {
		_, goErr := config.LoadConnections(func(k string) string {
			return map[string]string{"AI_TOKEN": "t", "AI_CONNECTIONS": conns}[k]
		})
		err, out := c.run("validate", "AI_CONNECTIONS="+conns)
		if (goErr == nil) != (err == nil) {
			t.Errorf("AI_CONNECTIONS=%s: gofer error %v, script accepted=%v\n%s", conns, goErr, err == nil, out)
		}
	}
}

// A connection's effort mapping rides through the rewrite (keyed by model, which the
// rewrite does not change), so the gateway profile keeps the effort levels: every
// model's mapping behind the gateway is exactly what gofer reads in direct mode, also
// when the effort field is repeated in other cases (both read the last one).
func TestRoutingKeepsEffort(t *testing.T) {
	for name, conns := range map[string]string{
		"one field":               `[{"endpoint":"https://models.example/v1/responses","models":["a","b"],"Effort":{"a":{"medium":"medium","max":"high"}}}]`,
		"repeated field":          `[{"endpoint":"https://models.example/v1/responses","models":["a","b"],"effort":{"a":{"max":"high"}},"Effort":{"b":{"max":"xhigh"}}}]`,
		"repeat around a variant": `[{"endpoint":"https://models.example/v1/responses","models":["a","b"],"effort":{"a":{"max":"high"}},"Effort":{"b":{"max":"xhigh"}},"effort":{"a":{"max":"low"}}}]`,
	} {
		t.Run(name, func(t *testing.T) {
			direct, err := config.LoadConnections(func(k string) string {
				return map[string]string{"AI_TOKEN": "t", "AI_CONNECTIONS": conns}[k]
			})
			if err != nil {
				t.Fatal(err)
			}
			c := newCluster(t, conns, webKey)
			if err, out := c.run("apply", "MODEL_GATEWAY_UPSTREAM="+customUp); err != nil {
				t.Fatalf("apply: %v\n%s", err, out)
			}
			got := c.goferStarts()
			if len(got) != 1 || !got[0].Gateway {
				t.Fatalf("gofer reads %+v, want one gateway connection", got)
			}
			mapped := 0
			for _, m := range direct[0].Models {
				want, have := direct[0].Efforts(m), got[0].Efforts(m)
				if fmt.Sprint(want) != fmt.Sprint(have) {
					t.Errorf("model %s: effort %v behind the gateway, %v direct", m, have, want)
				}
				mapped += len(want)
			}
			if mapped == 0 {
				t.Fatal("the config maps no effort: nothing was compared")
			}
		})
	}
}

// Routing reads each connection's endpoint the way gofer does (case-insensitive field
// names, the last match winning, trimmed) and writes connections with exactly one
// endpoint field, so gofer reads the gateway URL the script wrote. The original JSON is
// what rollback restores.
func TestRoutingUsesTheEndpointGoferReads(t *testing.T) {
	base := shippedBases(t)["configmap.yaml"]
	for name, tc := range map[string]struct{ conns, want string }{
		"capitalized field names": {
			`[{"Endpoint":"https://models.example/v1/chat/completions","MODELS":["a"]}]`, gw + "/v1/chat/completions"},
		"endpoint then Endpoint, same URL": {
			`[{"endpoint":"https://models.example/v1/responses","Endpoint":"https://models.example/v1/responses","models":["a"]}]`, gw + "/v1/responses"},
		"endpoint then Endpoint, the later wins": {
			`[{"endpoint":"https://models.example/v1/responses","Endpoint":"https://models.example/v1/chat/completions","models":["a"]}]`, gw + "/v1/chat/completions"},
		"padded endpoint": {
			`[{"endpoint":"  https://models.example/v1/responses  ","models":["a"]}]`, gw + "/v1/responses"},
	} {
		t.Run(name, func(t *testing.T) {
			check := func(c *cluster, what string) {
				t.Helper()
				conns := c.goferStarts()
				if len(conns) != 1 || !conns[0].Gateway || conns[0].Endpoint != tc.want {
					t.Fatalf("after %s gofer reads %+v, want endpoint %s", what, conns, tc.want)
				}
				if got := c.config()["AI_CONNECTIONS_BEFORE_GATEWAY"]; got != tc.conns {
					t.Fatalf("after %s the saved connections are %s, want the original verbatim", what, got)
				}
			}
			c := newCluster(t, tc.conns, webKey)
			if err, out := c.run("apply", "MODEL_GATEWAY_UPSTREAM="+customUp); err != nil {
				t.Fatalf("apply: %v\n%s", err, out)
			}
			check(c, "apply")
			if err, out := c.deploy(base); err != nil {
				t.Fatalf("deploy: %v\n%s", err, out)
			}
			check(c, "deploy")
			if err, out := c.run("down"); err != nil {
				t.Fatalf("down: %v\n%s", err, out)
			}
			if got := c.config()["AI_CONNECTIONS"]; got != tc.conns {
				t.Fatalf("down restored %s, want the original %s", got, tc.conns)
			}

			// The same connections given as a deploy override behind the gateway.
			d, _ := install(t)
			if err, out := d.deploy(base, "AI_CONNECTIONS="+tc.conns); err != nil {
				t.Fatalf("deploy with override: %v\n%s", err, out)
			}
			check(d, "a deploy with them as the override")
		})
	}
}

// A gofer-secrets managed with client-side kubectl apply keeps the applied manifest,
// key included, in its last-applied-configuration annotation. Install removes the key
// from there too (and only the key), in the same tested JSON Patch, and the deployed
// check refuses a Secret that still has it.
func TestApplyRemovesTheKeyFromTheLastAppliedConfiguration(t *testing.T) {
	manifests := map[string]string{
		"stringData": `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"gofer-secrets","namespace":"gofer"},"stringData":{"AI_TOKEN":"custom-key","SESSION_SECRET":"s"}}`,
		"data":       `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"gofer-secrets","namespace":"gofer"},"data":{"AI_TOKEN":"` + webKey + `","SESSION_SECRET":"cw=="}}`,
	}
	for name, manifest := range manifests {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, customConns, webKey)
			c.annotateWebSecret(manifest)
			err, out := c.run("apply", "MODEL_GATEWAY_UPSTREAM="+customUp)
			if err != nil {
				t.Fatalf("apply: %v\n%s", err, out)
			}
			if !strings.Contains(out, "last-applied") {
				t.Errorf("apply did not tell the operator to fix the source manifest:\n%s", out)
			}
			var saved map[string]any
			if err := json.Unmarshal([]byte(c.webAnnotation()), &saved); err != nil {
				t.Fatalf("annotation is not JSON: %v: %q", err, c.webAnnotation())
			}
			field := saved[name].(map[string]any)
			if _, ok := field["AI_TOKEN"]; ok || strings.Contains(c.webAnnotation(), "custom-key") || strings.Contains(c.webAnnotation(), webKey) {
				t.Fatalf("the annotation still holds the key: %s", c.webAnnotation())
			}
			if field["SESSION_SECRET"] == nil || saved["kind"] != "Secret" {
				t.Fatalf("the annotation lost more than the key: %s", c.webAnnotation())
			}
			if _, ok := c.web()["AI_TOKEN"]; ok {
				t.Fatal("gofer-secrets still holds AI_TOKEN")
			}
		})
	}
	t.Run("re-applied meanwhile", func(t *testing.T) {
		c := newCluster(t, customConns, webKey)
		c.annotateWebSecret(manifests["stringData"])
		err, out := c.run("apply", "MODEL_GATEWAY_UPSTREAM="+customUp, "MOCK_REAPPLY=rollout status deployment/gofer-model-gateway")
		if err == nil {
			t.Fatalf("apply succeeded although gofer-secrets changed under it:\n%s", out)
		}
		if c.web()["AI_TOKEN"] != webKey || !strings.Contains(c.webAnnotation(), "reapplied") {
			t.Fatal("the refused patch changed gofer-secrets")
		}
		if has(c.calls(), "rollout restart statefulset/gofer") {
			t.Fatal("gofer restarted")
		}
	})
	t.Run("an annotation without the key is left alone", func(t *testing.T) {
		c := newCluster(t, customConns, webKey)
		clean := `{"apiVersion":"v1","kind":"Secret","stringData":{"SESSION_SECRET":"s"}}`
		c.annotateWebSecret(clean)
		if err, out := c.run("apply", "MODEL_GATEWAY_UPSTREAM="+customUp); err != nil {
			t.Fatalf("apply: %v\n%s", err, out)
		}
		if c.webAnnotation() != clean+"\n" {
			t.Fatalf("annotation changed: %q", c.webAnnotation())
		}
	})
	t.Run("check refuses a Secret that still has it", func(t *testing.T) {
		c, _ := install(t)
		c.annotateWebSecret(manifests["stringData"])
		err, out := c.run("check")
		if err == nil || !strings.Contains(out, "last-applied") {
			t.Fatalf("check = %v, %s; want a refusal naming the last-applied configuration", err, out)
		}
	})
}

// shippedGateway returns the Deployment in deploy/k8s/model-gateway/gateway.yaml as
// JSON-ready data, as the API server would serve it back.
func shippedGateway(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "k8s", "model-gateway", "gateway.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			t.Fatalf("no Deployment in gateway.yaml: %v", err)
		}
		if doc["kind"] == "Deployment" {
			return doc
		}
	}
}

// Once the base is applied the gofer namespace enforces Pod Security "restricted". A
// gateway installed before that keeps serving from its old pod, but its next pod would
// be refused, so preflight (make deploy) and pod-security (make dev-secrets) stop,
// writing nothing, until model-gateway-apply has updated its template.
func TestPreflightRefusesAGatewayTheNamespaceWouldRefuse(t *testing.T) {
	c, _ := install(t)
	if err := os.WriteFile(filepath.Join(c.state, "deployment.root"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"preflight", "pod-security"} {
		if err, out := c.run(cmd); err == nil || !strings.Contains(out, "make model-gateway-apply KUBECONFIG=<file> AI_TOKEN=") {
			t.Fatalf("%s with a gateway that does not set runAsNonRoot = %v, %s; want a refusal naming make model-gateway-apply ... AI_TOKEN=", cmd, err, out)
		}
	}
	for _, call := range c.calls() {
		if !strings.HasPrefix(call, "get ") && !strings.HasPrefix(call, "-n gofer get ") {
			t.Fatalf("wrote before refusing: %s", call)
		}
	}
	// model-gateway-apply, with no AI_TOKEN in the shell, updates the template and
	// keeps the gateway's key; then the deploy goes ahead.
	key := c.gatewayKey()
	if err, out := c.run("apply"); err != nil {
		t.Fatalf("apply: %v\n%s", err, out)
	}
	if c.gatewayKey() != key {
		t.Fatalf("apply changed the gateway key to %q", c.gatewayKey())
	}
	for _, cmd := range []string{"preflight", "pod-security"} {
		if err, out := c.run(cmd); err != nil {
			t.Fatalf("%s after model-gateway-apply: %v\n%s", cmd, err, out)
		}
	}
	// Without a gateway there is nothing to check.
	if err, out := newCluster(t, customConns, webKey).run("pod-security"); err != nil {
		t.Fatalf("pod-security without the gateway: %v\n%s", err, out)
	}
}

// The check judges the gateway manifest gofer ships, and the one before it (no
// runAsNonRoot), the way it judges an installed Deployment.
func TestPodSecurityJudgesTheShippedGateway(t *testing.T) {
	c, _ := install(t)
	set := func(d map[string]any) {
		b, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(c.state, "deployment.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d := shippedGateway(t)
	set(d)
	if err, out := c.run("pod-security"); err != nil {
		t.Fatalf("pod-security refused the shipped gateway: %v\n%s", err, out)
	}
	podSC := d["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["securityContext"].(map[string]any)
	delete(podSC, "runAsNonRoot")
	set(d)
	if err, out := c.run("pod-security"); err == nil {
		t.Fatalf("pod-security accepted the gateway without runAsNonRoot:\n%s", out)
	}
	ctrSC := d["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)["securityContext"].(map[string]any)
	// With the pod's unset, every container setting it is enough.
	ctrSC["runAsNonRoot"] = true
	set(d)
	if err, out := c.run("pod-security"); err != nil {
		t.Fatalf("pod-security refused a gateway whose every container sets runAsNonRoot: %v\n%s", err, out)
	}
	// An explicit false at the pod refuses the pod, whatever the containers say.
	podSC["runAsNonRoot"] = false
	set(d)
	if err, out := c.run("pod-security"); err == nil {
		t.Fatalf("pod-security accepted a pod with runAsNonRoot: false:\n%s", out)
	}
	// A container that opts out undoes the pod's setting.
	podSC["runAsNonRoot"] = true
	ctrSC["runAsNonRoot"] = false
	set(d)
	if err, out := c.run("pod-security"); err == nil {
		t.Fatalf("pod-security accepted a container with runAsNonRoot: false:\n%s", out)
	}
}
