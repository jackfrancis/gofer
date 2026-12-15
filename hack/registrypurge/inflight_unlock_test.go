package registrypurge_test

import (
	"strings"
	"testing"
	"time"
)

// Unlike TestReplacedHolderChangesNothingMore, wait until the *unlock* has
// started. A new holder must not report a successful rollback while an older
// write can still remove the running image's protection.
func TestRollbackDuringInflightUnlock(t *testing.T) {
	w := newWorld(t)
	oldWeb, newWeb, runtime := acr+"gofer:aaa1111", acr+"gofer:bbb2222", acr+"gofer-runtime:aaa1111"
	w.deploy(t, oldWeb, runtime)
	b := deployEnv(newWeb, runtime)
	if r := w.script(t, "lock", b...); r.err != nil {
		t.Fatal(r.output)
	}
	w.cluster(t, newWeb, newWeb, runtime)
	done := make(chan result, 1)
	go func() {
		done <- w.script(t, "sync", append(b, "HOLD_TTL=1", "MOCK_SLOW=6")...)
	}()
	// fakeAz logs each invocation before sleeping, then changes the registry.
	deadline := time.Now().Add(35 * time.Second)
	for !strings.Contains(w.get(t, "calls"), "--delete-enabled true") {
		select {
		case r := <-done:
			t.Fatalf("sync finished before the unlock: %v %s", r.err, r.output)
		case <-time.After(25 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			r := <-done
			t.Fatalf("timed out waiting for unlock: %v %s", r.err, r.output)
		}
	}
	// The hold uses whole seconds and is expired strictly after its deadline.
	time.Sleep(2100 * time.Millisecond)
	w.cluster(t, oldWeb, oldWeb, runtime)
	rollback := w.protect(t, "PROTECT_WAIT=15")
	original := <-done
	if rollback.err != nil {
		t.Fatalf("rollback protection refused: %s", rollback.output)
	}
	if !w.isLocked(t, host+" gofer:aaa1111") {
		t.Fatalf("rollback web image is unlocked; registry=%v\noriginal sync (%v): %s\nrollback sync (%v): %s",
			w.locked(t), original.err, original.output, rollback.err, rollback.output)
	}
}
