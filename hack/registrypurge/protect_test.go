package registrypurge_test

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	host    = registry + ".azurecr.io"
	acr     = host + "/"
	digestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

var protectEnv = []string{"KUBE_NS=gofer", "PURGE_REPOS=gofer gofer-runtime"}

var deploys atomic.Int64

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

func (w world) isLocked(t *testing.T, hostImage string) bool {
	t.Helper()
	for _, l := range w.locked(t) {
		if l == hostImage {
			return true
		}
	}
	return false
}

// record is the ConfigMap's recorded locks ("<host> <image>"), claims ("<host>
// <image> <deploy> <until>") and holder.
func (w world) record(t *testing.T) (locks, claims []string, holder string) {
	t.Helper()
	raw := w.get(t, "cm.json")
	if raw == "" {
		return nil, nil, ""
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &cm); err != nil {
		t.Fatal(err)
	}
	return lines(cm.Data["locks"]), lines(cm.Data["claims"]), cm.Data["holder"]
}

// consistent: every lock the record holds is set on the registry, and the record is
// free.
func (w world) consistent(t *testing.T) {
	t.Helper()
	locks, _, holder := w.record(t)
	for _, l := range locks {
		if !w.isLocked(t, l) {
			t.Errorf("the record holds %q, which the registry does not", l)
		}
	}
	if holder != "" {
		t.Errorf("the record is still held: %q", holder)
	}
}

// recordedAll: after a failure, every lock on the registry that this script could
// have set is in the record (a refused or unconfirmed lock may be recorded and not
// set: it fails closed), and the record is free.
func (w world) recordedAll(t *testing.T, manual ...string) {
	t.Helper()
	locks, _, holder := w.record(t)
	have := strings.Join(append(locks, w.acquiring(t)...), "|")
outer:
	for _, l := range w.locked(t) {
		for _, m := range manual {
			if l == m {
				continue outer
			}
		}
		if !strings.Contains(have, l) {
			t.Errorf("%s is locked but not recorded: %v", l, locks)
		}
	}
	if holder != "" {
		t.Errorf("the record is still held: %q", holder)
	}
}

// acquiring is the record's unconfirmed lock attempts.
func (w world) acquiring(t *testing.T) []string {
	t.Helper()
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if raw := w.get(t, "cm.json"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &cm); err != nil {
			t.Fatal(err)
		}
	}
	return lines(cm.Data["acquiring"])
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

// deployEnv is what make deploy gives the script for one deploy.
func deployEnv(web, runtime string) []string {
	return []string{"PROTECT_DEPLOY=1", fmt.Sprintf("PROTECT_DEPLOY_ID=d%d", deploys.Add(1)), "IMAGE=" + web, "RUNTIME_IMAGE=" + runtime}
}

// deploy does what make deploy does around its apply: lock, apply, sync.
func (w world) deploy(t *testing.T, web, runtime string) {
	t.Helper()
	env := deployEnv(web, runtime)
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
	locks, claims, _ := w.record(t)
	equal(t, "recorded", locks, entries(host+" gofer:b6a58de", host+" gofer-runtime:33e2141"))
	equal(t, "claims", claims, nil)
	w.consistent(t)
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
	locks, claims, _ := w.record(t)
	equal(t, "recorded", locks, entries(host+" gofer:ccc3333", host+" gofer-runtime:ccc3333"))
	equal(t, "claims after every deploy synced", claims, nil)
	w.consistent(t)
}

// The first review's interleaving: deploys A and B lock, B applies, then both sync,
// in either order. The cluster runs B, so B stays locked.
func TestLateSyncKeepsTheNewerDeploy(t *testing.T) {
	for _, bFirst := range []bool{true, false} {
		w := newWorld(t)
		w.deploy(t, acr+"gofer:old0000", acr+"gofer-runtime:old0000")
		a := deployEnv(acr+"gofer:aaa1111", acr+"gofer-runtime:aaa1111")
		b := deployEnv(acr+"gofer:bbb2222", acr+"gofer-runtime:bbb2222")
		for _, env := range [][]string{a, b} {
			if r := w.script(t, "lock", env...); r.err != nil {
				t.Fatal(r.output)
			}
		}
		w.cluster(t, acr+"gofer:bbb2222", acr+"gofer:bbb2222", acr+"gofer-runtime:bbb2222")
		order := [][]string{a, b}
		if bFirst {
			order = [][]string{b, a}
		}
		for _, env := range order {
			if r := w.script(t, "sync", env...); r.err != nil {
				t.Fatal(r.output)
			}
		}
		equal(t, "locked", w.locked(t), entries(host+" gofer:bbb2222", host+" gofer-runtime:bbb2222"))
		w.consistent(t)
	}
}

// Claims belong to deploys, not images (the second review's three cases).
func TestClaimsBelongToDeploys(t *testing.T) {
	// A deploy that reuses the running runtime tag keeps it claimed, though another
	// deploy replaces what runs before the first one applies.
	w := newWorld(t)
	w.deploy(t, acr+"gofer:old0000", acr+"gofer-runtime:old0000")
	d1 := deployEnv(acr+"gofer:aaa1111", acr+"gofer-runtime:old0000")
	if r := w.script(t, "lock", d1...); r.err != nil {
		t.Fatal(r.output)
	}
	w.deploy(t, acr+"gofer:bbb2222", acr+"gofer-runtime:bbb2222")
	if !w.isLocked(t, host+" gofer-runtime:old0000") || !w.isLocked(t, host+" gofer:aaa1111") {
		t.Errorf("a deploy in progress lost its images: %v", w.locked(t))
	}
	w.cluster(t, acr+"gofer:aaa1111", acr+"gofer:aaa1111", acr+"gofer-runtime:old0000")
	if r := w.script(t, "sync", d1...); r.err != nil {
		t.Fatal(r.output)
	}
	equal(t, "locked once the first deploy is done", w.locked(t), entries(host+" gofer:aaa1111", host+" gofer-runtime:old0000"))
	w.consistent(t)

	// Two deploys share a runtime tag: one's sync never ends the other's claim.
	w = newWorld(t)
	w.deploy(t, acr+"gofer:old0000", acr+"gofer-runtime:old0000")
	d1 = deployEnv(acr+"gofer:aaa1111", acr+"gofer-runtime:shared1")
	d2 := deployEnv(acr+"gofer:bbb2222", acr+"gofer-runtime:shared1")
	for _, env := range [][]string{d1, d2} {
		if r := w.script(t, "lock", env...); r.err != nil {
			t.Fatal(r.output)
		}
	}
	if r := w.script(t, "sync", d1...); r.err != nil { // d1 gave up: the cluster still runs old
		t.Fatal(r.output)
	}
	if !w.isLocked(t, host+" gofer-runtime:shared1") || !w.isLocked(t, host+" gofer:bbb2222") {
		t.Errorf("one deploy's sync ended the other's claim: %v", w.locked(t))
	}
	if w.isLocked(t, host+" gofer:aaa1111") {
		t.Errorf("the deploy that gave up kept its image: %v", w.locked(t))
	}

	// make registry-protect settles no deploy's claims, whatever its environment
	// holds.
	w = newWorld(t)
	w.deploy(t, acr+"gofer:old0000", acr+"gofer-runtime:old0000")
	d1 = deployEnv(acr+"gofer:aaa1111", acr+"gofer-runtime:aaa1111")
	if r := w.script(t, "lock", d1...); r.err != nil {
		t.Fatal(r.output)
	}
	if r := w.protect(t, d1...); r.err != nil {
		t.Fatal(r.output)
	}
	if !w.isLocked(t, host+" gofer:aaa1111") || !w.isLocked(t, host+" gofer-runtime:aaa1111") {
		t.Errorf("registry-protect settled a deploy's claims from its environment: %v", w.locked(t))
	}
}

// Another deploy's claim survives a sync until its grace ends.
func TestClaimsSurviveUntilTheirGraceEnds(t *testing.T) {
	w := newWorld(t)
	w.deploy(t, acr+"gofer:aaa1111", acr+"gofer-runtime:aaa1111")
	if r := w.script(t, "lock", deployEnv(acr+"gofer:bbb2222", acr+"gofer-runtime:aaa1111")...); r.err != nil {
		t.Fatal(r.output)
	}
	if r := w.protect(t); r.err != nil {
		t.Fatal(r.output)
	}
	equal(t, "locked while B is in progress", w.locked(t),
		entries(host+" gofer:aaa1111", host+" gofer-runtime:aaa1111", host+" gofer:bbb2222"))
	// B's deploy died: its grace ends, and the next sync releases its image.
	w.expireClaims(t)
	if r := w.protect(t); r.err != nil {
		t.Fatal(r.output)
	}
	equal(t, "locked after B's grace", w.locked(t), entries(host+" gofer:aaa1111", host+" gofer-runtime:aaa1111"))
	if _, claims, _ := w.record(t); len(claims) > 0 {
		t.Errorf("ended claims are kept: %v", claims)
	}
	w.consistent(t)
}

// expireClaims ends the grace of every recorded claim.
func (w world) expireClaims(t *testing.T) {
	t.Helper()
	w.editRecord(t, "claims", func(ls []string) []string {
		var out []string
		for _, l := range ls {
			f := strings.Fields(l)
			out = append(out, strings.Join(append(f[:3], "1"), " "))
		}
		return out
	})
}

// editRecord rewrites one of the record's line lists, as if another run had.
func (w world) editRecord(t *testing.T, key string, edit func([]string) []string) {
	t.Helper()
	var cm map[string]any
	if err := json.Unmarshal([]byte(w.get(t, "cm.json")), &cm); err != nil {
		t.Fatal(err)
	}
	data := cm["data"].(map[string]any)
	s, _ := data[key].(string)
	data[key] = strings.Join(edit(lines(s)), "\n")
	b, err := json.Marshal(cm)
	if err != nil {
		t.Fatal(err)
	}
	w.set(t, "cm.json", string(b))
}

// The second review's stale holder: run A's hold lapses during a slow registry call,
// B takes over and protects what now runs, and A, resuming, changes nothing more.
func TestReplacedHolderChangesNothingMore(t *testing.T) {
	w := newWorld(t)
	w.deploy(t, acr+"gofer:zzz9999", acr+"gofer-runtime:zzz9999")
	w.deploy(t, acr+"gofer:xxx1111", acr+"gofer-runtime:xxx1111")
	w.set(t, "registry-locks", w.get(t, "registry-locks")+host+" gofer:zzz9999\n"+host+" gofer-runtime:zzz9999\n")
	w.editRecord(t, "locks", func(ls []string) []string {
		return append(ls, host+" gofer:zzz9999", host+" gofer-runtime:zzz9999")
	})
	var a result
	done := make(chan struct{})
	go func() {
		defer close(done)
		a = w.script(t, "sync", "HOLD_TTL=1", "MOCK_SLOW=3")
	}()
	time.Sleep(500 * time.Millisecond)
	// A rollback by hand while A works: the cluster now runs Z, which A read as
	// replaced.
	w.cluster(t, acr+"gofer:zzz9999", acr+"gofer:zzz9999", acr+"gofer-runtime:zzz9999")
	if r := w.script(t, "sync", "PROTECT_WAIT=20"); r.err != nil {
		t.Fatalf("B: %s", r.output)
	}
	<-done
	if a.err == nil || !strings.Contains(a.output, "took over") && !strings.Contains(a.output, "taken over") {
		t.Errorf("A went on after it was replaced: %v %s", a.err, a.output)
	}
	if !w.isLocked(t, host+" gofer:zzz9999") || !w.isLocked(t, host+" gofer-runtime:zzz9999") {
		t.Errorf("a running image was released: %v", w.locked(t))
	}
	w.consistent(t)
}

// Two syncs at once, interleaved by a slow registry: the record serializes them, so
// what runs ends locked and the replaced images released.
func TestParallelSyncsKeepWhatRuns(t *testing.T) {
	for round := 0; round < 3; round++ {
		w := newWorld(t)
		a := deployEnv(acr+"gofer:aaa1111", acr+"gofer-runtime:aaa1111")
		if r := w.script(t, "lock", a...); r.err != nil {
			t.Fatal(r.output)
		}
		w.cluster(t, acr+"gofer:aaa1111", acr+"gofer:aaa1111", acr+"gofer-runtime:aaa1111")
		if r := w.script(t, "sync", a...); r.err != nil {
			t.Fatal(r.output)
		}
		b := deployEnv(acr+"gofer:bbb2222", acr+"gofer-runtime:bbb2222")
		if r := w.script(t, "lock", b...); r.err != nil {
			t.Fatal(r.output)
		}
		w.cluster(t, acr+"gofer:bbb2222", acr+"gofer:bbb2222", acr+"gofer-runtime:bbb2222")
		var wg sync.WaitGroup
		results := make([]result, 3)
		for i, env := range [][]string{
			append([]string{"MOCK_SLOW=0.05"}, b...),
			append([]string{"MOCK_SLOW=0.05"}, a...),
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
		w.consistent(t)
	}
}

// A lock set just before another is refused is recorded, so a retry knows it as its
// own and a later deploy releases it (the second review's partial failure).
func TestPartialFailureRecordsWhatWasLocked(t *testing.T) {
	w := newWorld(t)
	w.cluster(t, acr+"gofer:xxx1111", "", acr+"gofer-runtime:xxx1111")
	// The runtime image is locked first (images go in sorted order), the web one refused.
	r := w.protect(t, "MOCK_FAIL_IMAGE=gofer:xxx1111")
	if r.err == nil {
		t.Fatalf("passed: %s", r.output)
	}
	w.recordedAll(t)
	if !w.isLocked(t, host+" gofer-runtime:xxx1111") {
		t.Errorf("the first lock was not set: %v", w.locked(t))
	}
	if r = w.protect(t); r.err != nil {
		t.Fatal(r.output)
	}
	if strings.Contains(r.output, "someone else") {
		t.Errorf("the retry took its own lock for someone else's: %s", r.output)
	}
	w.deploy(t, acr+"gofer:yyy2222", acr+"gofer-runtime:yyy2222")
	equal(t, "locked", w.locked(t), entries(host+" gofer:yyy2222", host+" gofer-runtime:yyy2222"))
	w.consistent(t)
}

// A run waits for the record's holder, and gives up without changing anything; a
// holder past its time is replaced.
func TestHeldRecordIsWaitedFor(t *testing.T) {
	w := newWorld(t)
	w.cluster(t, acr+"gofer:bbb2222", "", acr+"gofer-runtime:bbb2222")
	w.set(t, "cm.json", `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"gofer-image-locks","resourceVersion":"7"},`+
		`"data":{"holder":"other-1 99999999999","locks":"`+host+` gofer:aaa1111","claims":""}}`)
	w.set(t, "registry-locks", host+" gofer:aaa1111\n")
	r := w.protect(t, "PROTECT_WAIT=1")
	if r.err == nil || !strings.Contains(r.output, "holds gofer-image-locks") {
		t.Fatalf("want a refusal: %v %s", r.err, r.output)
	}
	if r.has("acr repository update") {
		t.Errorf("changed the registry: %v", r.calls)
	}
	if _, _, holder := w.record(t); holder != "other-1 99999999999" {
		t.Errorf("the other holder was replaced: %q", holder)
	}

	w.set(t, "cm.json", strings.Replace(w.get(t, "cm.json"), "99999999999", "1", 1))
	if r = w.protect(t, "PROTECT_WAIT=1"); r.err != nil {
		t.Fatal(r.output)
	}
	equal(t, "locked", w.locked(t), entries(host+" gofer:bbb2222", host+" gofer-runtime:bbb2222"))
	w.consistent(t)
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
	if !w.isLocked(t, "abcde-h4sh.azurecr.io gofer-runtime:1") {
		t.Errorf("locked: %v", w.locked(t))
	}
	r := w.script(t, "lock", deployEnv("abcde-h4sh.azurecr.io/gofer:2", "abcde-h4sh.azurecr.io/gofer-runtime:1")...)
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
		r := w.script(t, "lock", deployEnv(ref, acr+"gofer-runtime:1")...)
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
		{"lock refused", "refused to lock", []string{"MOCK_FAIL=lock"}, [3]string{}},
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
				if !w.isLocked(t, l) {
					t.Errorf("%s is no longer locked", l)
				}
			}
			w.recordedAll(t)
		})
	}
}

// lock, as make deploy runs it before applying anything: a refused lock stops the
// deploy; images on any other registry call nothing at all; it is make deploy's only.
func TestLockBeforeDeploy(t *testing.T) {
	w := newWorld(t)
	r := w.script(t, "lock", append([]string{"MOCK_FAIL=lock"}, deployEnv(acr+"gofer:abc1234", acr+"gofer-runtime:abc1234")...)...)
	if r.err == nil || !strings.Contains(r.output, "refused to lock") {
		t.Errorf("a refused lock must stop the deploy: %v %s", r.err, r.output)
	}
	for _, mode := range []string{"lock", "sync"} {
		r = newWorld(t).script(t, mode, deployEnv("localhost/gofer:dev", "ghcr.io/you/gofer-runtime:v1")...)
		if r.err != nil || len(r.calls) > 0 {
			t.Errorf("%s: want no calls for other registries: %v %v %s", mode, r.err, r.calls, r.output)
		}
	}
	r = newWorld(t).script(t, "lock", "IMAGE="+acr+"gofer:1", "RUNTIME_IMAGE="+acr+"gofer-runtime:1")
	if r.err == nil || len(r.calls) > 0 {
		t.Errorf("lock without a deploy: %v %v", r.err, r.calls)
	}
}

// make deploy locks the new images before it applies anything and releases the old
// ones only after it applied everything, both under one deploy ID;
// REGISTRY_PROTECT=false does neither.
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
	id := func(l string) string {
		i := strings.Index(l, `PROTECT_DEPLOY_ID="`)
		if i < 0 {
			return ""
		}
		rest := l[i+len(`PROTECT_DEPLOY_ID="`):]
		return rest[:strings.Index(rest, `"`)]
	}
	if id(ls[lock]) == "" || id(ls[lock]) != id(ls[syncAt]) {
		t.Errorf("lock and sync name different deploys: %q %q", id(ls[lock]), id(ls[syncAt]))
	}
	if !strings.Contains(ls[syncAt], `IMAGE="`+acr+`gofer:abc1234"`) {
		t.Errorf("the sync does not name the deploy's images: %s", ls[syncAt])
	}

	r = runTool(t, nil, "make", append([]string{"-n", "--no-print-directory", "KUBE_CONTEXT=review-fake", "deploy-apply", "REGISTRY_PROTECT=false"}, images...)...)
	if r.err != nil || strings.Contains(r.output, "protect.sh") {
		t.Errorf("want no locking: %v %s", r.err, r.output)
	}
}

// A release whose call runs past RELEASE_TIMEOUT is stopped and left in flight: no
// run takes the record over before its deadline. If a lock is present afterwards,
// preserve it with or without a rollback: the script cannot tell who set it.
func TestStoppedReleaseIsDecidedAgain(t *testing.T) {
	for _, rollback := range []bool{true, false} {
		w := newWorld(t)
		w.deploy(t, acr+"gofer:aaa1111", acr+"gofer-runtime:aaa1111")
		b := deployEnv(acr+"gofer:bbb2222", acr+"gofer-runtime:aaa1111")
		if r := w.script(t, "lock", b...); r.err != nil {
			t.Fatal(r.output)
		}
		w.cluster(t, acr+"gofer:bbb2222", acr+"gofer:bbb2222", acr+"gofer-runtime:aaa1111")
		r := w.script(t, "sync", append(b, "RELEASE_TIMEOUT=1", "RELEASE_MARGIN=3", "MOCK_SLOW=5")...)
		if r.err == nil || !strings.Contains(r.output, "left in flight") {
			t.Fatalf("want the release stopped: %v %s", r.err, r.output)
		}
		if !w.isLocked(t, host+" gofer:aaa1111") {
			t.Fatalf("the stopped release landed: %v", w.locked(t))
		}
		if rollback {
			w.cluster(t, acr+"gofer:aaa1111", acr+"gofer:aaa1111", acr+"gofer-runtime:aaa1111")
		}
		start := time.Now()
		r = w.protect(t, "PROTECT_WAIT=20")
		if r.err != nil {
			t.Fatal(r.output)
		}
		if time.Since(start) < 2*time.Second {
			t.Errorf("the next run did not wait for the release's deadline: %s", r.output)
		}
		unknown := host + " gofer:aaa1111"
		if !w.isLocked(t, unknown) {
			t.Errorf("rollback %v: released a lock of uncertain ownership; %s", rollback, r.output)
		}
		equal(t, "still unconfirmed", w.acquiring(t), entries(unknown))
		w.consistent(t)
		if _, _, holder := w.record(t); holder != "" {
			t.Errorf("held: %q", holder)
		}
	}
}

// A failed record write after a registry update leaves the acquisition visible
// but ownership uncertain. A later deploy must not release the ambiguous lock.
func TestFailedWriteAfterALockKeepsItRecorded(t *testing.T) {
	w := newWorld(t)
	w.cluster(t, acr+"gofer:xxx1111", "", acr+"gofer-runtime:xxx1111")
	r := w.protect(t, "MOCK_KFAIL=replace-once-locked", "HOLD_TTL=1")
	if r.err == nil {
		t.Fatalf("passed: %s", r.output)
	}
	locks, _, _ := w.record(t)
	recorded := append(locks, w.acquiring(t)...)
	for _, l := range w.locked(t) {
		if !strings.Contains(strings.Join(recorded, "|"), l) {
			t.Errorf("%s is locked but not recorded: %v", l, recorded)
		}
	}
	time.Sleep(1100 * time.Millisecond) // the failed run's hold passes
	if r = w.protect(t, "PROTECT_WAIT=10"); r.err != nil {
		t.Fatal(r.output)
	}
	unknown := host + " gofer-runtime:xxx1111"
	equal(t, "still unconfirmed", w.acquiring(t), entries(unknown))
	w.deploy(t, acr+"gofer:yyy2222", acr+"gofer-runtime:yyy2222")
	equal(t, "locked", w.locked(t), entries(unknown, host+" gofer:yyy2222", host+" gofer-runtime:yyy2222"))
	w.consistent(t)
}
