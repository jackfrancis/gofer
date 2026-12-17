package registrypurge_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeAz records every call and answers the few the purge targets read. The task list
// always holds other tasks, one of them a name gofer-purge is a prefix of; MOCK_TASK=1
// adds gofer-purge, whose timer runs on MOCK_SCHEDULE (default "0 4 * * 0"). Image locks are state, kept in $MOCK_DIR/registry-locks as
// "<host> <image>" lines, so several runs share one registry. MOCK_FAIL names one
// call that fails (create, update, timer, registry, list: throttled; lock, unlock,
// show); MOCK_FAIL_IMAGE one image whose lock is refused. MOCK_SLOW sleeps before
// each image call, to interleave parallel runs.
const fakeAz = `#!/bin/sh
printf 'az %s\n' "$*" >> "$MOCK_DIR/calls"
# host: --name, with --suffix after a dash, as az builds the login server.
host() {
	n=$(printf '%s\n' "$*" | sed -n 's/.*--name \([^ ]*\).*/\1/p')
	s=$(printf '%s\n' "$*" | sed -n 's/.*--suffix \([^ ]*\).*/\1/p')
	echo "$n${s:+-$s}.azurecr.io"
}
image() { printf '%s\n' "$*" | sed -n 's/.*--image \([^ ]*\).*/\1/p'; }
locks="$MOCK_DIR/registry-locks"
touch "$locks"
case "$*" in
# The sleep holds no output, so a call stopped mid-sleep leaves nothing open.
"acr repository "*) [ -z "$MOCK_SLOW" ] || sleep "$MOCK_SLOW" </dev/null >/dev/null 2>&1 ;;
esac
case "$*" in
"acr show "*)
	[ "$MOCK_FAIL" != registry ] || { echo "ERROR: The resource was not found" >&2; exit 1; } ;;
"acr task list "*)
	[ "$MOCK_FAIL" != list ] || { echo "ERROR: (TooManyRequests) Too many requests" >&2; exit 1; }
	echo sc-purge
	echo gofer-purge-old
	[ -z "$MOCK_TASK" ] || echo gofer-purge ;;
"acr task show "*)
	echo "a purge target read the task with show" >&2; exit 1 ;;
"acr task create "*)
	[ "$MOCK_FAIL" != create ] || { echo "ERROR: (BadRequest) invalid schedule" >&2; exit 1; } ;;
"acr task update "*)
	[ "$MOCK_FAIL" != update ] || { echo "ERROR: (BadRequest) refused" >&2; exit 1; } ;;
"acr task timer list "*)
	[ "$MOCK_FAIL" != timer-list ] || { echo "ERROR: (TooManyRequests) Too many requests" >&2; exit 1; }
	echo "${MOCK_SCHEDULE:-0 4 * * 0}" ;;
"acr task timer update "*)
	[ "$MOCK_FAIL" != timer ] || { echo "ERROR: (BadRequest) invalid schedule" >&2; exit 1; }
	# As the registry does: a timer cannot be set to the schedule it already has.
	case "$*" in *"--schedule ${MOCK_SCHEDULE:-0 4 * * 0} "*)
		echo "(DuplicateTimerTriggersNotSupported) Cannot create multiple timer triggers with the same schedule" >&2; exit 1 ;;
	esac ;;
"acr repository show "*)
	[ "$MOCK_FAIL" != show ] || { echo "ERROR: (TooManyRequests) Too many requests" >&2; exit 1; }
	if grep -qxF "$(host "$@") $(image "$@")" "$locks"; then echo false; else echo true; fi ;;
"acr repository update "*"--delete-enabled false"*)
	[ "$MOCK_FAIL" != lock ] || { echo "ERROR: (DENIED) not allowed" >&2; exit 1; }
	[ "$(image "$@")" != "$MOCK_FAIL_IMAGE" ] || { echo "ERROR: (DENIED) not allowed" >&2; exit 1; }
	grep -qxF "$(host "$@") $(image "$@")" "$locks" || echo "$(host "$@") $(image "$@")" >> "$locks" ;;
"acr repository update "*"--delete-enabled true"*)
	[ "$MOCK_FAIL" != unlock ] || { echo "ERROR: (DENIED) not allowed" >&2; exit 1; }
	grep -vxF "$(host "$@") $(image "$@")" "$locks" > "$locks.$$" || true
	mv "$locks.$$" "$locks" ;;
esac
exit 0
`

// fakeKubectl records every call. It answers what protect.sh reads of the cluster:
// the images of the StatefulSet, the snapshot CronJob (none when empty) and the
// AgentApp, from $MOCK_DIR/web, snapshot and runtime (a test changes them between
// runs, as a deploy would). MOCK_KFAIL names a call that fails. It keeps the
// ConfigMap gofer-image-locks in $MOCK_DIR/cm.json as the API server would: create
// refuses an existing one, and replace one whose resourceVersion is not the stored
// one (a mkdir lock keeps parallel calls atomic). The purge targets need no cluster,
// so they may call it not at all.
const fakeKubectl = `#!/bin/sh
printf 'kubectl %s\n' "$*" >> "$MOCK_DIR/calls"
fail() { echo "error: the server is currently unable to handle the request" >&2; exit 1; }
cm="$MOCK_DIR/cm.json"
atomic() {
	while ! mkdir "$MOCK_DIR/cm.lock" 2>/dev/null; do sleep 0.01; done
	trap 'rmdir "$MOCK_DIR/cm.lock"' EXIT
}
case "$*" in
*"config view"*) echo https://fake ;;
*"get statefulset gofer "*)
	[ "$MOCK_KFAIL" != statefulset ] || fail
	cat "$MOCK_DIR/web" 2>/dev/null || true ;;
*"get cronjob gofer-snapshot "*)
	[ "$MOCK_KFAIL" != cronjob ] || fail
	cat "$MOCK_DIR/snapshot" 2>/dev/null || true ;;
*"get agentapp gofer "*)
	[ "$MOCK_KFAIL" != agentapp ] || fail
	cat "$MOCK_DIR/runtime" 2>/dev/null || true ;;
*"get configmap gofer-image-locks "*)
	[ "$MOCK_KFAIL" != configmap ] || fail
	cat "$cm" 2>/dev/null || { echo 'Error from server (NotFound): configmaps "gofer-image-locks" not found' >&2; exit 1; } ;;
*" create -f -"*)
	[ "$MOCK_KFAIL" != create ] || fail
	atomic
	in=$(cat)
	[ ! -f "$cm" ] || { echo 'Error from server (AlreadyExists): configmaps "gofer-image-locks" already exists' >&2; exit 1; }
	printf '%s\n' "$in" | jq '.metadata.resourceVersion = "1"' > "$cm"
	echo configmap/gofer-image-locks ;;
*" replace -f -"*)
	[ "$MOCK_KFAIL" != replace ] || fail
	# replace-once-locked: fail every write once the registry holds a lock.
	[ "$MOCK_KFAIL" != replace-once-locked ] || [ ! -s "$MOCK_DIR/registry-locks" ] || fail
	atomic
	in=$(cat)
	want=$(jq -r '.metadata.resourceVersion' "$cm")
	got=$(printf '%s\n' "$in" | jq -r '.metadata.resourceVersion')
	[ "$want" = "$got" ] || { echo 'Error from server (Conflict): Operation cannot be fulfilled on configmaps "gofer-image-locks": the object has been modified; please apply your changes to the latest version and try again' >&2; exit 1; }
	printf '%s\n' "$in" | jq --arg v "$((want + 1))" '.metadata.resourceVersion = $v' > "$cm"
	echo configmap/gofer-image-locks ;;
*) exit 1 ;;
esac
`

const (
	registry     = "fakeregistry"
	subscription = "00000000-0000-0000-0000-000000000000"
	// The purge command the defaults build, as az receives it.
	defaultCmd = `acr purge --filter 'gofer:.*' --filter 'gofer-runtime:.*' --ago 1d --min-tags 0 --untagged --min-untagged-manifests 0`
)

type result struct {
	output string
	err    error
	calls  []string
}

func (r result) has(part string) bool { return r.index(part) >= 0 }

// index returns the position of the first call containing part, or -1.
func (r result) index(part string) int {
	for i, c := range r.calls {
		if strings.Contains(c, part) {
			return i
		}
	}
	return -1
}

// run drives the real make target with az and kubectl replaced by the fakes, found
// through PATH. No registry or cluster is touched. Arguments are make's command line.
// Only registry-protect may call kubectl.
func run(t *testing.T, env []string, args ...string) result {
	t.Helper()
	r := runTool(t, env, "make", append([]string{"--no-print-directory", "SHELL=/bin/sh"}, args...)...)
	if len(args) == 0 || args[0] != "registry-protect" {
		for _, c := range r.calls {
			if strings.HasPrefix(c, "kubectl ") {
				t.Errorf("a purge target called kubectl: %s", c)
			}
		}
	}
	return r
}

// runTool runs a command from the repository root with fresh fakes first on PATH.
func runTool(t *testing.T, env []string, name string, args ...string) result {
	t.Helper()
	return newWorld(t).run(t, env, name, args...)
}

// world is one fake registry and cluster that several runs share.
type world string

func newWorld(t *testing.T) world {
	t.Helper()
	for _, tool := range []string{"make", "awk", "bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("registry purge tests need %s: %v", tool, err)
		}
	}
	dir := t.TempDir()
	for name, body := range map[string]string{"az": fakeAz, "kubectl": fakeKubectl} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return world(dir)
}

// set writes one of the world's state files (web, snapshot, runtime, cm.json,
// registry-locks).
func (w world) set(t *testing.T, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(string(w), name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (w world) get(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(string(w), name))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

// run runs a command in the world; its calls are the ones since the last run.
func (w world) run(t *testing.T, env []string, name string, args ...string) result {
	t.Helper()
	dir := string(w)
	_ = os.Remove(filepath.Join(dir, "calls"))
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = filepath.Clean(filepath.Join(wd, "../.."))
	cmd.Env = append([]string{
		"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + dir, "LC_ALL=C",
		"MOCK_DIR=" + dir,
	}, env...)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("%s timed out: %s", name, out)
	}
	r := result{output: string(out), err: err}
	if b, readErr := os.ReadFile(filepath.Join(dir, "calls")); readErr == nil {
		r.calls = strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	return r
}

func target(goal string, overrides ...string) []string {
	return append([]string{goal, "ACR_NAME=" + registry, "ACR_SUBSCRIPTION=" + subscription}, overrides...)
}

// Every value is refused in make, before az (or any other command) runs.
func TestRefusesBadValuesBeforeAz(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		args       []string
	}{
		{"no registry", "set ACR_NAME", []string{"registry-check"}},
		{"registry with a dot", "ACR_NAME must be", []string{"registry-check", "ACR_NAME=fake.azurecr.io"}},
		{"registry with quotes", "ACR_NAME must be", []string{"registry-check", `ACR_NAME=x"; id; "`}},
		{"subscription", "ACR_SUBSCRIPTION must be", target("registry-check", "ACR_SUBSCRIPTION=1;id")},
		{"repository with a dot", "PURGE_REPOS must be", target("registry-check", "PURGE_REPOS=sc.")},
		{"repository with a quote", "PURGE_REPOS must be", target("registry-check", "PURGE_REPOS=gofer 'x")},
		{"repository flag", "PURGE_REPOS must be", target("registry-check", "PURGE_REPOS=-x")},
		{"no repository", "PURGE_REPOS must be", target("registry-check", "PURGE_REPOS=")},
		// acr purge reads --min-tags as a Go integer literal: 00 keeps nothing, 010 is
		// eight, 08 is an error.
		{"keep 00", "PURGE_KEEP must be", target("registry-check", "PURGE_KEEP=00")},
		{"keep 010", "PURGE_KEEP must be", target("registry-check", "PURGE_KEEP=010")},
		{"keep 08", "PURGE_KEEP must be", target("registry-check", "PURGE_KEEP=08")},
		{"keep word", "PURGE_KEEP must be", target("registry-check", "PURGE_KEEP=x")},
		{"keep two words", "PURGE_KEEP must be", target("registry-check", "PURGE_KEEP=1 2")},
		{"ago without unit", "PURGE_AGO must be", target("registry-check", "PURGE_AGO=14")},
		{"ago unit only", "PURGE_AGO must be", target("registry-check", "PURGE_AGO=d")},
		{"ago twice", "PURGE_AGO must be", target("registry-check", "PURGE_AGO=1d2d")},
		{"ago leading zero", "PURGE_AGO must be", target("registry-check", "PURGE_AGO=014d")},
		{"ago 00d", "PURGE_AGO must be", target("registry-check", "PURGE_AGO=00d")},
		{"untagged", "PURGE_UNTAGGED must be", target("registry-check", "PURGE_UNTAGGED=yes")},
		{"untagged empty", "PURGE_UNTAGGED must be", target("registry-check", "PURGE_UNTAGGED=")},
		{"untagged false true", "PURGE_UNTAGGED must be", target("registry-check", "PURGE_UNTAGGED=false true")},
		{"untagged true false", "PURGE_UNTAGGED must be", target("registry-check", "PURGE_UNTAGGED=true false")},
		{"untagged comment", "PURGE_UNTAGGED must be", target("registry-check", "PURGE_UNTAGGED=false # previously true")},
		{"ago two words", "PURGE_AGO must be", target("registry-check", "PURGE_AGO=14d 1d")},
		{"subscription two words", "ACR_SUBSCRIPTION must be", target("registry-check", "ACR_SUBSCRIPTION="+subscription+" "+subscription)},
		{"registry two words", "ACR_NAME must be", []string{"registry-check", "ACR_NAME=a b"}},
		{"schedule fields", "PURGE_SCHEDULE must be", target("registry-check", "PURGE_SCHEDULE=0 4 * *")},
		{"schedule letters", "PURGE_SCHEDULE must be", target("registry-check", "PURGE_SCHEDULE=0 4 * * x")},
		{"schedule backquote", "PURGE_SCHEDULE must be", target("registry-check", "PURGE_SCHEDULE=0 4 * * `id`")},
		{"schedule minute", "in range", target("registry-check", "PURGE_SCHEDULE=60 4 * * 0")},
		{"schedule hour", "in range", target("registry-check", "PURGE_SCHEDULE=0 25 * * 0")},
		{"schedule day", "in range", target("registry-check", "PURGE_SCHEDULE=0 4 32 * 0")},
		{"schedule day zero", "in range", target("registry-check", "PURGE_SCHEDULE=0 4 0 * 0")},
		{"schedule month", "in range", target("registry-check", "PURGE_SCHEDULE=0 4 * 13 0")},
		{"schedule weekday", "in range", target("registry-check", "PURGE_SCHEDULE=0 4 * * 7")},
		{"schedule step zero", "in range", target("registry-check", "PURGE_SCHEDULE=*/0 4 * * 0")},
		{"schedule value step", "in range", target("registry-check", "PURGE_SCHEDULE=5/15 4 * * 0")},
		{"schedule backward range", "in range", target("registry-check", "PURGE_SCHEDULE=0 4-2 * * 0")},
		{"schedule empty item", "in range", target("registry-check", "PURGE_SCHEDULE=0 4 * * 0,")},
		{"schedule double slash", "in range", target("registry-check", "PURGE_SCHEDULE=*/5/5 4 * * 0")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, goal := range []string{"registry-check", "registry-purge-dry-run", "registry-purge-apply", "registry-purge-runs", "registry-purge-down"} {
				args := append([]string{goal}, tc.args[1:]...)
				r := run(t, nil, args...)
				if r.err == nil {
					t.Fatalf("%s passed: %s", goal, r.output)
				}
				if !strings.Contains(r.output, "ERROR: "+tc.want) && !strings.Contains(r.output, tc.want) {
					t.Errorf("%s: output lacks %q: %s", goal, tc.want, r.output)
				}
				if len(r.calls) > 0 {
					t.Errorf("%s ran %v before refusing", goal, r.calls)
				}
			}
		})
	}
}

func TestAcceptsValidValues(t *testing.T) {
	for _, overrides := range [][]string{
		nil,
		{"PURGE_AGO=0d"},
		{"PURGE_KEEP=0"},
		{"PURGE_KEEP=1", "PURGE_AGO=1d"},
		{"PURGE_REPOS=team/gofer team/gofer_runtime"},
		{"PURGE_SCHEDULE=*/15 0-23/2 1,15 1-12 0-6"},
		{"PURGE_SCHEDULE=59 23 31 12 6"},
		{"PURGE_UNTAGGED=false"},
		{"ACR_SUBSCRIPTION="},
	} {
		r := run(t, nil, target("registry-check", overrides...)...)
		if r.err != nil {
			t.Errorf("%v refused: %s", overrides, r.output)
		}
	}
}

func TestUnknownRegistryRunsNothingElse(t *testing.T) {
	r := run(t, []string{"MOCK_FAIL=registry"}, target("registry-purge-apply")...)
	if r.err == nil || !strings.Contains(r.output, "registry "+registry+" not found") {
		t.Fatalf("want a refusal: %v %s", r.err, r.output)
	}
	if len(r.calls) != 1 || !strings.HasPrefix(r.calls[0], "az acr show --name "+registry+" --subscription "+subscription) {
		t.Errorf("calls: %v", r.calls)
	}
}

// The dry run is the task's own command with --dry-run, run once in the registry.
func TestDryRunRunsTheTaskCommand(t *testing.T) {
	r := run(t, nil, target("registry-purge-dry-run")...)
	if r.err != nil {
		t.Fatal(r.output)
	}
	want := "az acr run --registry " + registry + " --subscription " + subscription + " --cmd " + defaultCmd + " --dry-run /dev/null"
	if !r.has(want) {
		t.Errorf("want %q in %v", want, r.calls)
	}

	r = run(t, nil, target("registry-purge-dry-run", "PURGE_UNTAGGED=false", "PURGE_AGO=0d", "PURGE_KEEP=3")...)
	if r.err != nil {
		t.Fatal(r.output)
	}
	want = "--cmd acr purge --filter 'gofer:.*' --filter 'gofer-runtime:.*' --ago 0d --min-tags 3 --dry-run /dev/null"
	if !r.has(want) || r.has("--untagged") {
		t.Errorf("want %q and no --untagged in %v", want, r.calls)
	}
}

func TestApplyCreatesAMissingTask(t *testing.T) {
	r := run(t, nil, target("registry-purge-apply")...)
	if r.err != nil {
		t.Fatal(r.output)
	}
	want := "az acr task create --name gofer-purge --registry " + registry + " --subscription " + subscription +
		" --context /dev/null --cmd " + defaultCmd + " --schedule 0 4 * * 0 --timeout 3600 -o none"
	if !r.has(want) {
		t.Errorf("want %q in %v", want, r.calls)
	}
	if r.has("task delete") || r.has("task update") {
		t.Errorf("calls: %v", r.calls)
	}
}

// Whether the task exists is read from a task list that succeeded: a failed read
// (throttling, an outage) creates nothing, since a create replaces a task of that
// name, and changes nothing.
func TestApplyChangesNothingWhenTheListFails(t *testing.T) {
	for _, task := range []string{"", "1"} {
		r := run(t, []string{"MOCK_FAIL=list", "MOCK_TASK=" + task}, target("registry-purge-apply")...)
		if r.err == nil || !strings.Contains(r.output, "nothing was changed") {
			t.Errorf("task %q: want a refusal: %v %s", task, r.err, r.output)
		}
		if r.has("task create") || r.has("task update") || r.has("timer update") || r.has("task delete") {
			t.Errorf("task %q: changed the task: %v", task, r.calls)
		}
		if strings.Contains(r.output, "(UTC), keeping") {
			t.Errorf("task %q: reported success: %s", task, r.output)
		}
	}
}

// An existing task is updated in place, never deleted and created again.
func TestApplyUpdatesTheTaskInPlace(t *testing.T) {
	r := run(t, []string{"MOCK_TASK=1"}, target("registry-purge-apply", "PURGE_SCHEDULE=30 2 * * 6")...)
	if r.err != nil {
		t.Fatal(r.output)
	}
	update := r.index("az acr task update --name gofer-purge --registry " + registry + " --subscription " + subscription +
		" --context /dev/null --cmd " + defaultCmd + " --timeout 3600 -o none")
	timer := r.index("az acr task timer update --name gofer-purge --registry " + registry + " --subscription " + subscription +
		" --timer-name t1 --schedule 30 2 * * 6 -o none")
	if update < 0 || timer < update {
		t.Errorf("want the command updated, then the timer: %v", r.calls)
	}
	if r.has("task delete") || r.has("task create") {
		t.Errorf("calls: %v", r.calls)
	}
}

// Re-applying with the schedule the timer already has updates the command and
// leaves the timer alone: the registry refuses to set a timer to its own schedule.
// When the timer cannot be read, apply sets the schedule as before.
func TestApplyLeavesAnUnchangedScheduleAlone(t *testing.T) {
	r := run(t, []string{"MOCK_TASK=1"}, target("registry-purge-apply")...)
	if r.err != nil {
		t.Fatal(r.output)
	}
	if !r.has("az acr task update ") || r.has("timer update") || !strings.Contains(r.output, "schedule unchanged") {
		t.Errorf("want the command updated and the timer left alone: %v %s", r.calls, r.output)
	}
	r = run(t, []string{"MOCK_TASK=1", "MOCK_SCHEDULE=0 3 * * 0"}, target("registry-purge-apply")...)
	if r.err != nil || !r.has("--timer-name t1 --schedule 0 4 * * 0") {
		t.Errorf("a changed schedule was not set: %v %v %s", r.err, r.calls, r.output)
	}
	r = run(t, []string{"MOCK_TASK=1", "MOCK_FAIL=timer-list", "MOCK_SCHEDULE=0 3 * * 0"}, target("registry-purge-apply")...)
	if r.err != nil || !r.has("--timer-name t1 --schedule 0 4 * * 0") {
		t.Errorf("an unreadable timer did not fall back to setting the schedule: %v %v %s", r.err, r.calls, r.output)
	}
}

// A refused change never removes the task that was there.
func TestApplyFailureKeepsTheTask(t *testing.T) {
	for _, tc := range []struct {
		fail, task, want string
	}{
		{"update", "1", "the task is unchanged"},
		{"timer", "1", "old schedule"},
		{"create", "", ""},
	} {
		r := run(t, []string{"MOCK_FAIL=" + tc.fail, "MOCK_TASK=" + tc.task}, target("registry-purge-apply", "PURGE_SCHEDULE=30 2 * * 6")...)
		if r.err == nil {
			t.Errorf("%s: apply passed: %s", tc.fail, r.output)
		}
		if !strings.Contains(r.output, tc.want) {
			t.Errorf("%s: output lacks %q: %s", tc.fail, tc.want, r.output)
		}
		if r.has("task delete") {
			t.Errorf("%s: deleted the task: %v", tc.fail, r.calls)
		}
		if tc.task == "1" && r.has("task create") {
			t.Errorf("%s: created over the existing task: %v", tc.fail, r.calls)
		}
		if tc.fail == "update" && r.has("timer update") {
			t.Errorf("update failed but the timer was changed: %v", r.calls)
		}
		if strings.Contains(r.output, "(UTC), keeping") {
			t.Errorf("%s: reported success: %s", tc.fail, r.output)
		}
	}
}

func TestRunsAndDown(t *testing.T) {
	r := run(t, nil, target("registry-purge-runs")...)
	if r.err != nil || !r.has("az acr task list-runs --name gofer-purge --registry "+registry+" --subscription "+subscription+" --top 10 -o table") {
		t.Errorf("runs: %v %v %s", r.err, r.calls, r.output)
	}
	r = run(t, []string{"MOCK_TASK=1"}, target("registry-purge-down")...)
	if r.err != nil || !r.has("az acr task delete --name gofer-purge --registry "+registry+" --subscription "+subscription+" --yes") {
		t.Errorf("down: %v %v %s", r.err, r.calls, r.output)
	}
}
