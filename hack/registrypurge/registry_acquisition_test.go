package registrypurge_test

import (
	"testing"
	"time"
)

// The first attempt never reached the registry. A human then set the lock on
// the running image before retry. A successful idempotent write on retry cannot
// tell that case apart from a lost reply to a write that actually landed.
func TestRetryDoesNotAdoptManualLockOnRunningImage(t *testing.T) {
	w := newWorld(t)
	web := acr + "gofer:aaa1111"
	manual := host + " gofer-runtime:aaa1111"
	w.cluster(t, web, "", acr+"gofer-runtime:aaa1111")
	wrapRegistryTool(t, w, "az", `
case "$*" in
*"--delete-enabled false"*"--image gofer-runtime:aaa1111"*)
    if [ "$DISCONNECT" = 1 ]; then echo 'ERROR: connection reset' >&2; exit 1; fi ;;
esac
exec "$MOCK_DIR/az-fake" "$@"
`)
	if r := w.protect(t, "DISCONNECT=1"); r.err == nil || w.isLocked(t, manual) {
		t.Fatalf("expected the initial lock not to land: %s", r.output)
	}
	w.set(t, "registry-locks", w.get(t, "registry-locks")+manual+"\n")
	retry := w.protect(t)
	if retry.err != nil {
		t.Fatalf("retry failed: %s", retry.output)
	}
	w.cluster(t, web, "", acr+"gofer-runtime:bbb2222")
	rotate := w.protect(t)
	if rotate.err != nil {
		t.Fatal(rotate.output)
	}
	if !w.isLocked(t, manual) {
		t.Fatalf("gofer released the operator's lock\nretry: %s\nrotation: %s", retry.output, rotate.output)
	}
}

// Delay the reply to the last cluster read until a newer holder has changed
// the runtime and released the old lock. The old holder must not recreate it.
func TestStaleSyncDoesNotRelockRetiredRuntime(t *testing.T) {
	w := newWorld(t)
	web := acr + "gofer:aaa1111"
	retired := host + " gofer-runtime:aaa1111"
	w.cluster(t, web, "", acr+"gofer-runtime:aaa1111")
	if r := w.protect(t); r.err != nil || !w.isLocked(t, retired) {
		t.Fatalf("initial protection: %s", r.output)
	}
	wrapRegistryTool(t, w, "kubectl", `
"$MOCK_DIR/kubectl-fake" "$@" || exit $?
case "$*" in
*"get agentapp gofer "*)
    if [ "$PAUSE_READ" = 1 ]; then
        echo paused > "$MOCK_DIR/paused"
        n=0
        while [ ! -f "$MOCK_DIR/resume" ] && [ "$n" -lt 800 ]; do sleep .05; n=$((n+1)); done
    fi ;;
esac
`)
	done := make(chan result, 1)
	go func() { done <- w.script(t, "sync", "HOLD_TTL=1", "PAUSE_READ=1") }()
	deadline := time.Now().Add(15 * time.Second)
	for w.get(t, "paused") == "" {
		select {
		case r := <-done:
			t.Fatalf("old sync did not pause: %v %s", r.err, r.output)
		case <-time.After(25 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			w.set(t, "resume", "1")
			<-done
			t.Fatal("timed out waiting for cluster read")
		}
	}
	w.cluster(t, web, "", acr+"gofer-runtime:bbb2222")
	newer := w.protect(t, "PROTECT_WAIT=15")
	released := !w.isLocked(t, retired)
	w.set(t, "resume", "1")
	older := <-done
	if newer.err != nil || !released {
		t.Fatalf("new sync failed to release the replaced image: %s", newer.output)
	}
	if w.isLocked(t, retired) {
		t.Fatalf("stale sync recreated the old lock after takeover\nnew: %s\nold: %s", newer.output, older.output)
	}
}
