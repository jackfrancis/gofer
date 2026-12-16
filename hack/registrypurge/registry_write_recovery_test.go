package registrypurge_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Interpose on one of this world's fakes. Do not replace the registry, cluster,
// or ConfigMap implementation: only change when the client gets its reply.
func wrapRegistryTool(t *testing.T, w world, tool, body string) {
	t.Helper()
	path := filepath.Join(string(w), tool)
	if err := os.Rename(path, path+"-fake"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0700); err != nil {
		t.Fatal(err)
	}
}

// The API server has saved data.releasing but kubectl has not returned yet.
// A rollback completes after both deadlines. The original sync must not then
// start a fresh, full-length az release using its expired reservation.
func TestDelayedReleaseRecordReply(t *testing.T) {
	w := newWorld(t)
	oldWeb, newWeb, rt := acr+"gofer:aaa1111", acr+"gofer:bbb2222", acr+"gofer-runtime:aaa1111"
	w.deploy(t, oldWeb, rt)
	w.cluster(t, newWeb, newWeb, rt)
	wrapRegistryTool(t, w, "kubectl", `
"$MOCK_DIR/kubectl-fake" "$@" || exit $?
case "$*" in
*" replace -f -"*)
    if [ "$DELAY_RELEASE_REPLY" = 1 ] && jq -e '(.data.releasing // "") != ""' "$MOCK_DIR/cm.json" >/dev/null; then
        echo waiting > "$MOCK_DIR/waiting"
        n=0
        while [ ! -f "$MOCK_DIR/resume" ] && [ "$n" -lt 400 ]; do sleep .05; n=$((n+1)); done
    fi ;;
esac
`)
	done := make(chan result, 1)
	go func() {
		done <- w.script(t, "sync", "HOLD_TTL=1", "RELEASE_TIMEOUT=1", "RELEASE_MARGIN=1", "DELAY_RELEASE_REPLY=1")
	}()
	deadline := time.Now().Add(15 * time.Second)
	for w.get(t, "waiting") == "" {
		select {
		case r := <-done:
			t.Fatalf("did not observe the release reservation: %v %s", r.err, r.output)
		case <-time.After(25 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			w.set(t, "resume", "")
			<-done
			t.Fatal("timed out waiting for the release reservation")
		}
	}
	time.Sleep(3100 * time.Millisecond) // timestamps are whole seconds
	w.cluster(t, oldWeb, oldWeb, rt)
	rollback := w.protect(t, "PROTECT_WAIT=1")
	w.set(t, "resume", "")
	original := <-done
	if rollback.err != nil {
		// A design that refuses takeover while a release is uncertain is safe too.
		if strings.Contains(rollback.output, "in flight") || strings.Contains(rollback.output, "holds gofer-image-locks") {
			return
		}
		t.Fatal(rollback.output)
	}
	if !w.isLocked(t, host+" gofer:aaa1111") {
		t.Fatalf("old sync unlocked the live image after the rollback succeeded\nrollback: %s\nold sync (%v): %s", rollback.output, original.err, original.output)
	}
	w.consistent(t)
}

// A transport failure is not proof that the registry did not apply a lock.
func TestLostLockResponse(t *testing.T) {
	w := newWorld(t)
	w.cluster(t, acr+"gofer:aaa1111", "", acr+"gofer-runtime:aaa1111")
	wrapRegistryTool(t, w, "az", `
"$MOCK_DIR/az-fake" "$@" || exit $?
case "$*" in
*"--delete-enabled false"*)
    if [ "$LOSE_LOCK_REPLY" = 1 ]; then echo 'connection reset before response' >&2; exit 1; fi ;;
esac
`)
	w.protect(t, "LOSE_LOCK_REPLY=1")
	if len(w.locked(t)) == 0 {
		t.Fatal("expected the registry to have applied the lock")
	}
	if r := w.protect(t); r.err != nil {
		t.Fatal(r.output)
	}
	// An operator setting the lock after a failed request would look the same.
	unknown := host + " gofer-runtime:aaa1111"
	equal(t, "still unconfirmed", w.acquiring(t), entries(unknown))
	w.deploy(t, acr+"gofer:bbb2222", acr+"gofer-runtime:bbb2222")
	equal(t, "locks after switching to B", w.locked(t), entries(unknown, host+" gofer:bbb2222", host+" gofer-runtime:bbb2222"))
	// Once the operator clears it, the next sync should drop the attempt.
	w.set(t, "registry-locks", strings.Replace(w.get(t, "registry-locks"), unknown+"\n", "", 1))
	if r := w.protect(t); r.err != nil {
		t.Fatal(r.output)
	}
	equal(t, "attempts after manual cleanup", w.acquiring(t), nil)
}

// The registry has accepted a release but the client loses the connection
// before seeing a response. Deliver the accepted write after a fast rollback.
func TestLostUnlockResponse(t *testing.T) {
	w := newWorld(t)
	oldWeb, newWeb, rt := acr+"gofer:aaa1111", acr+"gofer:bbb2222", acr+"gofer-runtime:aaa1111"
	w.deploy(t, oldWeb, rt)
	w.cluster(t, newWeb, newWeb, rt)
	wrapRegistryTool(t, w, "az", `
case "$*" in
*"--delete-enabled true"*)
    if [ "$LOSE_UNLOCK_REPLY" = 1 ]; then
        printf '%s\n' "$@" > "$MOCK_DIR/accepted"
        echo 'connection reset before response' >&2
        exit 1
    fi ;;
esac
exec "$MOCK_DIR/az-fake" "$@"
`)
	w.protect(t, "LOSE_UNLOCK_REPLY=1")
	request := strings.TrimSpace(w.get(t, "accepted"))
	if request == "" {
		t.Fatal("expected a release request")
	}
	w.cluster(t, oldWeb, oldWeb, rt)
	rollback := w.protect(t, "PROTECT_WAIT=1")
	if r := w.run(t, nil, filepath.Join(string(w), "az-fake"), strings.Split(request, "\n")...); r.err != nil {
		t.Fatal(r.output)
	}
	if rollback.err != nil {
		if strings.Contains(rollback.output, "in flight") || strings.Contains(rollback.output, "holds gofer-image-locks") {
			return
		}
		t.Fatal(rollback.output)
	}
	if !w.isLocked(t, host+" gofer:aaa1111") {
		t.Fatalf("late release unlocked the live web image after a successful rollback: %s", rollback.output)
	}
}

// The unlock landed but its final ConfigMap write did not. The scheduled purge
// ran before recovery. An image-specific absence is not a retryable refusal.
func TestReconcileAlreadyPurgedRelease(t *testing.T) {
	w := newWorld(t)
	w.deploy(t, acr+"gofer:bbb2222", acr+"gofer-runtime:bbb2222")
	w.editRecord(t, "releasing", func([]string) []string {
		return []string{host + " gofer:aaa1111 1"}
	})
	wrapRegistryTool(t, w, "az", `
case "$*" in
*"--image gofer:aaa1111"*)
    echo 'ERROR: (TAG_UNKNOWN) tag aaa1111 not found in repository gofer' >&2
    exit 1 ;;
esac
exec "$MOCK_DIR/az-fake" "$@"
`)
	first := w.protect(t)
	if retry := w.protect(t); retry.err != nil {
		t.Fatalf("already-purged tag prevents recovery\nfirst: %s\nretry: %s", first.output, retry.output)
	}
	w.consistent(t)
}
