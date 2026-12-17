package registrypurge_test

import (
	"strings"
	"testing"
)

// The registry applied the release, but gofer lost the response. Another
// operator then locked the now-unused tag by hand. This is not the old lock.
func TestLostReleaseDoesNotUndoLaterManualLock(t *testing.T) {
	w := newWorld(t)
	oldWeb, newWeb, rt := acr+"gofer:aaa1111", acr+"gofer:bbb2222", acr+"gofer-runtime:aaa1111"
	oldKey := host + " gofer:aaa1111"
	w.deploy(t, oldWeb, rt)
	w.cluster(t, newWeb, newWeb, rt)
	wrapRegistryTool(t, w, "az", `
"$MOCK_DIR/az-fake" "$@" || exit $?
case "$*" in
*"--delete-enabled true"*)
    if [ "$LOSE_RELEASE_REPLY" = 1 ]; then echo 'connection reset before response' >&2; exit 1; fi ;;
esac
`)
	first := w.protect(t, "LOSE_RELEASE_REPLY=1")
	if first.err == nil || w.isLocked(t, oldKey) || !strings.Contains(first.output, "left in flight") {
		t.Fatalf("expected an applied release with a lost response: %s", first.output)
	}
	// Advance past the recovery deadline without a multi-minute sleep.
	w.editRecord(t, "releasing", func(entries []string) []string {
		if len(entries) != 1 || !strings.HasPrefix(entries[0], oldKey+" ") {
			t.Fatalf("expected an in-flight release for %s, got %v", oldKey, entries)
		}
		return []string{oldKey + " 1"}
	})
	// The registry has finished the first request. This fresh manual lock is
	// placed before the next sync, not while another holder is working.
	w.set(t, "registry-locks", w.get(t, "registry-locks")+oldKey+"\n")
	for i := 0; i < 2; i++ {
		r := w.protect(t)
		if r.err != nil {
			t.Fatalf("sync %d: %s", i+1, r.output)
		}
		if !w.isLocked(t, oldKey) {
			t.Fatalf("sync %d removed the later manual lock: %s", i+1, r.output)
		}
	}
}

// When the delayed release really did remove the lock and no manual lock
// replaced it, protect the image on rollback or forget it if no longer used.
func TestExpiredReleaseOfNowUnlockedImage(t *testing.T) {
	for _, rollback := range []bool{true, false} {
		w := newWorld(t)
		rt := acr + "gofer-runtime:aaa1111"
		w.deploy(t, acr+"gofer:bbb2222", rt)
		oldKey := host + " gofer:aaa1111"
		w.editRecord(t, "releasing", func([]string) []string { return []string{oldKey + " 1"} })
		if rollback {
			w.cluster(t, acr+"gofer:aaa1111", "", rt)
		}
		r := w.protect(t)
		if r.err != nil || w.isLocked(t, oldKey) != rollback {
			t.Fatalf("rollback %v: %v %s", rollback, r.err, r.output)
		}
		equal(t, "no uncertainty after confirmed unlock", w.acquiring(t), nil)
		w.consistent(t)
	}
}
