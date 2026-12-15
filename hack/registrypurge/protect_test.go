package registrypurge_test

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
)

const (
	host    = registry + ".azurecr.io"
	acr     = host + "/"
	digestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

var protectEnv = []string{"KUBE_NS=gofer", "PURGE_REPOS=gofer gofer-runtime"}

// cluster sets what the fake cluster runs: the StatefulSet and the snapshot CronJob
// (web; snapshot empty means no CronJob) and the AgentApp.
func (w world) cluster(t *testing.T, web, snapshot, runtime string) {
	t.Helper()
	w.set(t, "web", web+"\n")
	w.set(t, "snapshot", snapshot)
	w.set(t, "runtime", runtime)
}

// locked is the registry's locked images, "<host> <image>", sorted.
func (w world) locked(t *testing.T) []string {
	t.Helper()
	return lines(w.get(t, "registry-locks"))
}

// record is the ConfigMap's recorded locks, "<host> <image> <until>", and holder.
func (w world) record(t *testing.T) (locks []string, holder string) {
	t.Helper()
	raw := w.get(t, "cm.json")
	if raw == "" {
		return nil, ""
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &cm); err != nil {
		t.Fatal(err)
	}
	return lines(cm.Data["locks"]), cm.Data["holder"]
}

func lines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	sort.Strings(out)
	return out
}

func entries(hostImages ...string) []string {
	out := append([]string(nil), hostImages...)
	sort.Strings(out)
	return out
}

// script runs protect.sh as make runs it.
func (w world) script(t *testing.T, mode string, env ...string) result {
	t.Helper()
	return w.run(t, append(append([]string{}, protectEnv...), env...), "bash",
		"hack/registrypurge/protect.sh", mode, "kubectl", "--context", "review-fake")
}

// protect runs make registry-protect.
func (w world) protect(t *testing.T, env ...string) result {
	t.Helper()
	return w.run(t, env, "make", "--no-print-directory", "SHELL=/bin/sh", "registry-protect", "KUBE_CONTEXT=review-fake")
}

// deploy does what make deploy does around its apply: lock, apply, sync.
func (w world) deploy(t *testing.T, web, runtime string) {
	t.Helper()
	env := []string{"PROTECT_DEPLOY=1", "IMAGE=" + web, "RUNTIME_IMAGE=" + runtime}
	if r := w.script(t, "lock", env...); r.err != nil {
		t.Fatalf("lock: %s", r.output)
	}
	w.cluster(t, web, web, runtime)
	if r := w.script(t, "sync", env...); r.err != nil {
		t.Fatalf("sync: %s", r.output)
	}
}

func equal(t *testing.T, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("%s: got %q, want %q", what, got, want)
	}
}

// registry-protect locks what runs and records it; the record is free afterwards.
func TestProtectLocksWhatRuns(t *testing.T) {
	w := newWorld(t)
	w.cluster(t, acr+"gofer:b6a58de", acr+"gofer:b6a58de", acr+"gofer-runtime:33e2141")
	r := w.protect(t)
	if r.err != nil {
		t.Fatal(r.output)
	}
	equal(t, "locked", w.locked(t), entries(host+" gofer:b6a58de", host+" gofer-runtime:33e2141"))
	locks, holder := w.record(t)
	equal(t, "recorded", locks, entries(host+" gofer:b6a58de 0", host+" gofer-runtime:33e2141 0"))
	if holder != "" {
		t.Errorf("the record is still held: %q", holder)
	}
}

// A deploy releases only what it replaced; a lock set by hand, even on an image the
// cluster ran, is never released.
func TestDeployReleasesOnlyItsOwnLocks(t *testing.T) {
	w := newWorld(t)
	w.set(t, "registry-locks", host+" gofer:manual\n"+host+" gofer-runtime:handheld\n")
	w.deploy(t, acr+"gofer:aaa1111", acr+"gofer-runtime:aaa1111")
	w.deploy(t, acr+"gofer:bbb2222", acr+"gofer-runtime:handheld")
	equal(t, "locked", w.locked(t), entries(host+" gofer:manual", host+" gofer-runtime:handheld", host+" gofer:bbb2222"))
	w.deploy(t, acr+"gofer:ccc3333", acr+"gofer-runtime:ccc3333")
	equal(t, "locked after the handheld image was replaced", w.locked(t),
		entries(host+" gofer:manual", host+" gofer-runtime:handheld", host+" gofer:ccc3333", host+" gofer-runtime:ccc3333"))
	locks, _ := w.record(t)
	equal(t, "recorded", locks, entries(host+" gofer:ccc3333 0", host+" gofer-runtime:ccc3333 0"))
}

// The review's interleaving: deploy A locks and applies, deploy B locks, applies and
// syncs, then A's sync runs late. The cluster runs B, so B stays locked.
func TestLateSyncKeepsTheNewerDeploy(t *testing.T) {
	a := []string{"PROTECT_DEPLOY=1", "IMAGE=" + acr + "gofer:aaa1111", "RUNTIME_IMAGE=" + acr + "gofer-runtime:aaa1111"}
	b := []string{"PROTECT_DEPLOY=1", "IMAGE=" + acr + "gofer:bbb2222", "RUNTIME_IMAGE=" + acr + "gofer-runtime:bbb2222"}
	for _, order := range [][2][]string{{a, b}, {b, a}} {
		w := newWorld(t)
		w.deploy(t, acr+"gofer:old0000", acr+"gofer-runtime:old0000")
		for _, env := range [][]string{a, b} {
			if r := w.script(t, "lock", env...); r.err != nil {
				t.Fatal(r.output)
			}
		}
		w.cluster(t, acr+"gofer:bbb2222", acr+"gofer:bbb2222", acr+"gofer-runtime:bbb2222")
		for _, env := range order {
			if r := w.script(t, "sync", env...); r.err != nil {
				t.Fatal(r.output)
			}
		}
		equal(t, "locked", w.locked(t), entries(host+" gofer:bbb2222", host+" gofer-runtime:bbb2222"))
	}
}

// Another deploy's pending lock survives a sync until its grace ends.
func TestPendingLocksSurviveUntilTheirGraceEnds(t *testing.T) {
	w := newWorld(t)
	w.deploy(t, acr+"gofer:aaa1111", acr+"gofer-runtime:aaa1111")
	if r := w.script(t, "lock", "PROTECT_DEPLOY=1", "IMAGE="+acr+"gofer:bbb2222", "RUNTIME_IMAGE="+acr+"gofer-runtime:aaa1111"); r.err != nil {
		t.Fatal(r.output)
	}
	if r := w.protect(t); r.err != nil {
		t.Fatal(r.output)
	}
	equal(t, "locked while B is pending", w.locked(t),
		entries(host+" gofer:aaa1111", host+" gofer-runtime:aaa1111", host+" gofer:bbb2222"))
	locks, _ := w.record(t)
	for _, l := range locks {
		if strings.HasPrefix(l, host+" gofer-runtime:aaa1111 ") && !strings.HasSuffix(l, " 0") {
			t.Errorf("a running image was turned into a pending one: %q", l)
		}
	}
	// B's deploy died: its grace ends, and the next sync releases it.
	w.expire(t, host+" gofer:bbb2222")
	if r := w.protect(t); r.err != nil {
		t.Fatal(r.output)
	}
	equal(t, "locked after B's grace", w.locked(t), entries(host+" gofer:aaa1111", host+" gofer-runtime:aaa1111"))
}

// expire ends the grace of a recorded pending lock ("<host> <image>").
func (w world) expire(t *testing.T, hostImage string) {
	t.Helper()
	var cm map[string]any
	if err := json.Unmarshal([]byte(w.get(t, "cm.json")), &cm); err != nil {
		t.Fatal(err)
	}
	data := cm["data"].(map[string]any)
	var out []string
	found := false
	for _, l := range lines(data["locks"].(string)) {
		if strings.HasPrefix(l, hostImage+" ") {
			l, found = hostImage+" 1", true
		}
		out = append(out, l)
	}
	if !found {
		t.Fatalf("%s is not recorded", hostImage)
	}
	data["locks"] = strings.Join(out, "\n")
	b, err := json.Marshal(cm)
	if err != nil {
		t.Fatal(err)
	}
	w.set(t, "cm.json", string(b))
}

// Two syncs at once, interleaved by a slow registry: the record serializes them, so
// what runs ends locked and the replaced images released.
func TestParallelSyncsKeepWhatRuns(t *testing.T) {
	for round := 0; round < 3; round++ {
		w := newWorld(t)
		w.deploy(t, acr+"gofer:aaa1111", acr+"gofer-runtime:aaa1111")
		b := []string{"PROTECT_DEPLOY=1", "IMAGE=" + acr + "gofer:bbb2222", "RUNTIME_IMAGE=" + acr + "gofer-runtime:bbb2222"}
		if r := w.script(t, "lock", b...); r.err != nil {
			t.Fatal(r.output)
		}
		w.cluster(t, acr+"gofer:bbb2222", acr+"gofer:bbb2222", acr+"gofer-runtime:bbb2222")
		var wg sync.WaitGroup
		results := make([]result, 3)
		for i, env := range [][]string{
			append([]string{"MOCK_SLOW=0.05"}, b...),
			{"MOCK_SLOW=0.05", "PROTECT_DEPLOY=1", "IMAGE=" + acr + "gofer:aaa1111", "RUNTIME_IMAGE=" + acr + "gofer-runtime:aaa1111"},
			{"MOCK_SLOW=0.05"},
		} {
			wg.Add(1)
			go func(i int, env []string) {
				defer wg.Done()
				results[i] = w.script(t, "sync", env...)
			}(i, env)
		}
		wg.Wait()
		for i, r := range results {
			if r.err != nil {
				t.Fatalf("round %d, sync %d: %s", round, i, r.output)
			}
		}
		equal(t, fmt.Sprintf("round %d: locked", round), w.locked(t), entries(host+" gofer:bbb2222", host+" gofer-runtime:bbb2222"))
		if _, holder := w.record(t); holder != "" {
			t.Errorf("round %d: the record is still held: %q", round, holder)
		}
	}
}

// A run waits for the record's holder, and gives up without changing anything; a
// holder past its time is replaced.
func TestHeldRecordIsWaitedFor(t *testing.T) {
	w := newWorld(t)
	w.cluster(t, acr+"gofer:bbb2222", "", acr+"gofer-runtime:bbb2222")
	w.set(t, "cm.json", `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"gofer-image-locks","resourceVersion":"7"},`+
		`"data":{"holder":"other-1 99999999999","locks":"`+host+` gofer:aaa1111 0"}}`)
	w.set(t, "registry-locks", host+" gofer:aaa1111\n")
	r := w.protect(t, "PROTECT_WAIT=1")
	if r.err == nil || !strings.Contains(r.output, "holds gofer-image-locks") {
		t.Fatalf("want a refusal: %v %s", r.err, r.output)
	}
	if r.has("acr repository update") {
		t.Errorf("changed the registry: %v", r.calls)
	}
	if _, holder := w.record(t); holder != "other-1 99999999999" {
		t.Errorf("the other holder was replaced: %q", holder)
	}

	w.set(t, "cm.json", strings.Replace(w.get(t, "cm.json"), "99999999999", "1", 1))
	if r = w.protect(t, "PROTECT_WAIT=1"); r.err != nil {
		t.Fatal(r.output)
	}
	equal(t, "locked", w.locked(t), entries(host+" gofer:bbb2222", host+" gofer-runtime:bbb2222"))
}

// A deploy into other repositories (a staging copy) never releases what gofer's
// repositories hold for another cluster, and says it is outside PURGE_REPOS.
func TestOtherRepositoriesReleaseNothingElse(t *testing.T) {
	w := newWorld(t)
	w.set(t, "registry-locks", host+" gofer:prod\n"+host+" gofer-runtime:prod\n")
	w.deploy(t, acr+"team/gofer:staging", acr+"team/gofer-runtime:staging")
	r := w.protect(t)
	if r.err != nil {
		t.Fatal(r.output)
	}
	if !strings.Contains(r.output, "outside PURGE_REPOS") {
		t.Errorf("no warning: %s", r.output)
	}
	equal(t, "locked", w.locked(t), entries(host+" gofer:prod", host+" gofer-runtime:prod",
		host+" team/gofer:staging", host+" team/gofer-runtime:staging"))
}

// Azure addresses: the hashed form and :443 are the registry they name; any other
// Azure form stops the run before anything is locked or released.
func TestAzureAddresses(t *testing.T) {
	w := newWorld(t)
	w.deploy(t, "abcde-h4sh.azurecr.io/gofer:1", "ABCDE-H4SH.AZURECR.IO:443/gofer-runtime:1")
	if !strings.Contains(strings.Join(w.locked(t), "|"), "abcde-h4sh.azurecr.io gofer-runtime:1") {
		t.Errorf("locked: %v", w.locked(t))
	}
	r := w.script(t, "lock", "IMAGE=abcde-h4sh.azurecr.io/gofer:2")
	if !r.has("--name abcde --suffix h4sh --image gofer:2") {
		t.Errorf("az was not given the hashed address: %v", r.calls)
	}

	w = newWorld(t)
	w.deploy(t, acr[:len(acr)-1]+":443/gofer:1", acr+"gofer-runtime:1")
	w.cluster(t, acr+"gofer:1", "", acr+"gofer-runtime:1")
	if r := w.protect(t); r.err != nil {
		t.Fatal(r.output)
	}
	equal(t, "the same image at :443 and without", w.locked(t), entries(host+" gofer:1", host+" gofer-runtime:1"))

	for _, ref := range []string{
		registry + ".azurecr.cn/gofer:1",
		registry + ".privatelink.azurecr.io/gofer:1",
		host + ":5000/gofer:1",
		"a.b.azurecr.io/gofer:1",
	} {
		w := newWorld(t)
		r := w.script(t, "lock", "PROTECT_DEPLOY=1", "IMAGE="+ref, "RUNTIME_IMAGE="+acr+"gofer-runtime:1")
		if r.err == nil || !strings.Contains(r.output, "unsupported Azure registry address") {
			t.Errorf("%s: want a refusal: %v %s", ref, r.err, r.output)
		}
		if len(r.calls) > 0 {
			t.Errorf("%s: acted before refusing: %v", ref, r.calls)
		}
	}
}

// A digest reference locks the manifest, beside the tag when both are named.
func TestDigestReferences(t *testing.T) {
	w := newWorld(t)
	w.deploy(t, acr+"gofer:1@"+digestA, acr+"gofer-runtime@"+digestA)
	equal(t, "locked", w.locked(t), entries(host+" gofer:1", host+" gofer@"+digestA, host+" gofer-runtime@"+digestA))
}

// Whatever cannot be read or locked, nothing is released, and the record is freed.
func TestNothingReleasedOnFailure(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		env        []string
		cluster    [3]string
	}{
		{"statefulset read", "could not read the gofer StatefulSet", []string{"MOCK_KFAIL=statefulset"}, [3]string{}},
		{"cronjob read", "could not read the gofer-snapshot CronJob", []string{"MOCK_KFAIL=cronjob"}, [3]string{}},
		{"agentapp read", "could not read the gofer AgentApp", []string{"MOCK_KFAIL=agentapp"}, [3]string{}},
		{"record read", "could not read gofer-image-locks", []string{"MOCK_KFAIL=configmap"}, [3]string{}},
		{"no web image", "names no image", nil, [3]string{"", "", acr + "gofer-runtime:bbb2222"}},
		{"no runtime image", "names no image", nil, [3]string{acr + "gofer:bbb2222", "", ""}},
		{"lock refused", "could not lock", []string{"MOCK_FAIL=lock"}, [3]string{}},
		{"lock state unreadable", "could not read " + host, []string{"MOCK_FAIL=show"}, [3]string{}},
		{"unreadable reference", "cannot read the image reference", nil, [3]string{acr + "Gofer:1", "", acr + "gofer-runtime:bbb2222"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.deploy(t, acr+"gofer:aaa1111", acr+"gofer-runtime:aaa1111")
			before := w.locked(t)
			c := tc.cluster
			if c == [3]string{} {
				c = [3]string{acr + "gofer:bbb2222", "", acr + "gofer-runtime:bbb2222"}
			}
			w.cluster(t, c[0], c[1], c[2])
			r := w.protect(t, tc.env...)
			if r.err == nil {
				t.Fatalf("passed: %s", r.output)
			}
			if !strings.Contains(r.output, tc.want) {
				t.Errorf("output lacks %q: %s", tc.want, r.output)
			}
			if r.has("--delete-enabled true") {
				t.Errorf("released something: %v", r.calls)
			}
			for _, l := range before {
				if !strings.Contains(strings.Join(w.locked(t), "|"), l) {
					t.Errorf("%s is no longer locked", l)
				}
			}
			if _, holder := w.record(t); holder != "" {
				t.Errorf("the record is still held: %q", holder)
			}
		})
	}
}

// lock, as make deploy runs it before applying anything: a refused lock stops the
// deploy; images on any other registry call nothing at all.
func TestLockBeforeDeploy(t *testing.T) {
	w := newWorld(t)
	r := w.script(t, "lock", "PROTECT_DEPLOY=1", "MOCK_FAIL=lock", "IMAGE="+acr+"gofer:abc1234", "RUNTIME_IMAGE="+acr+"gofer-runtime:abc1234")
	if r.err == nil || !strings.Contains(r.output, "could not lock") {
		t.Errorf("a refused lock must stop the deploy: %v %s", r.err, r.output)
	}
	for _, mode := range []string{"lock", "sync"} {
		r = newWorld(t).script(t, mode, "PROTECT_DEPLOY=1", "IMAGE=localhost/gofer:dev", "RUNTIME_IMAGE=ghcr.io/you/gofer-runtime:v1")
		if r.err != nil || len(r.calls) > 0 {
			t.Errorf("%s: want no calls for other registries: %v %v %s", mode, r.err, r.calls, r.output)
		}
	}
}

// make deploy locks the new images before it applies anything and releases the old
// ones only after it applied everything; REGISTRY_PROTECT=false does neither.
func TestDeployLocksFirstAndReleasesLast(t *testing.T) {
	images := []string{"IMAGE=" + acr + "gofer:abc1234", "RUNTIME_IMAGE=" + acr + "gofer-runtime:abc1234"}
	r := runTool(t, nil, "make", append([]string{"-n", "--no-print-directory", "KUBE_CONTEXT=review-fake", "deploy-apply"}, images...)...)
	if r.err != nil {
		t.Fatal(r.output)
	}
	ls := strings.Split(r.output, "\n")
	find := func(part string) int {
		for i, l := range ls {
			if strings.Contains(l, part) {
				return i
			}
		}
		return -1
	}
	lock, syncAt := find("protect.sh lock"), find("protect.sh sync")
	firstApply, cronjob := find(" apply -f "), find("set image cronjob/gofer-snapshot")
	if lock < 0 || syncAt < 0 || firstApply < 0 || cronjob < 0 {
		t.Fatalf("missing a step: %s", r.output)
	}
	if lock > firstApply {
		t.Errorf("the images are locked after something is applied: %s", r.output)
	}
	if syncAt < cronjob {
		t.Errorf("the old images are released before the deploy is done: %s", r.output)
	}
	if !strings.Contains(ls[syncAt], "PROTECT_DEPLOY=1") || !strings.Contains(ls[syncAt], `IMAGE="`+acr+`gofer:abc1234"`) {
		t.Errorf("the sync does not name the deploy's images: %s", ls[syncAt])
	}

	r = runTool(t, nil, "make", append([]string{"-n", "--no-print-directory", "KUBE_CONTEXT=review-fake", "deploy-apply", "REGISTRY_PROTECT=false"}, images...)...)
	if r.err != nil || strings.Contains(r.output, "protect.sh") {
		t.Errorf("want no locking: %v %s", r.err, r.output)
	}
}
