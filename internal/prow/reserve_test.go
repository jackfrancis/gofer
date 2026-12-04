package prow

import (
	"context"
	"strings"
	"testing"
	"time"
)

// Under a deadline that already leaves the answer's time (WithoutReserve, the
// converser's tool deadline), a fetch spends up to that deadline: the session's
// TimeReserve is not taken off it again, also inside an operation's own budget.
func TestTimeoutWithoutReserve(t *testing.T) {
	s := NewSession(nil, Limits{})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if _, err := s.timeout(ctx); err == nil || !strings.Contains(err.Error(), "not enough time left") {
		t.Fatalf("90s left with the 2m reserve: err = %v, want a refusal", err)
	}
	marked := WithoutReserve(ctx)
	got, err := s.timeout(marked)
	if err != nil || got != s.lim.FetchTimeout {
		t.Fatalf("90s left, already reserved: %v, %v; want the %v fetch timeout", got, err, s.lim.FetchTimeout)
	}
	bctx, bcancel := withBudget(marked, 10*time.Second)
	defer bcancel()
	if got, err := s.timeout(bctx); err != nil || got > 10*time.Second || got < 9*time.Second {
		t.Fatalf("inside a 10s budget: %v, %v; want about 10s", got, err)
	}
	short, scancel := context.WithTimeout(WithoutReserve(context.Background()), 20*time.Second)
	defer scancel()
	if got, err := s.timeout(short); err != nil || got > 20*time.Second || got < 19*time.Second {
		t.Fatalf("20s left, already reserved: %v, %v; want about 20s", got, err)
	}
}
