package worklist

import (
	"context"
	"encoding/json"
	"testing"
)

// A turn answers at the level the user asked for, else its kind's: reviews and
// review drafts at max, everything else at medium.
func TestEffortLevel(t *testing.T) {
	for name, tc := range map[string]struct {
		m    Message
		want string
	}{
		"discuss turn":                  {Message{Role: RoleUser}, EffortMedium},
		"discuss turn asking for max":   {Message{Role: RoleUser, Effort: EffortMax}, EffortMax},
		"discuss turn asking medium":    {Message{Role: RoleUser, Effort: EffortMedium}, EffortMedium},
		"unknown asked level":           {Message{Role: RoleUser, Effort: "turbo"}, EffortMedium},
		"review request":                {Message{Role: RoleUser, Kind: KindReviewRequest}, EffortMax},
		"2nd opinion":                   {Message{Role: RoleUser, Kind: KindReviewRequest, Content: IndependentReviewPrompt}, EffortMax},
		"draft review request":          {Message{Role: RoleUser, Kind: KindDraftReviewRequest}, EffortMax},
		"synthesis request":             {Message{Role: RoleUser, Kind: KindSynthesisRequest}, EffortMedium},
		"review asked at medium stands": {Message{Role: RoleUser, Kind: KindReviewRequest, Effort: EffortMedium}, EffortMedium},
	} {
		if got := tc.m.EffortLevel(); got != tc.want {
			t.Errorf("%s: EffortLevel() = %q, want %q", name, got, tc.want)
		}
	}
}

func TestEffortContext(t *testing.T) {
	ctx := context.Background()
	if got := EffortFrom(ctx); got != "" {
		t.Fatalf("a bare context carries %q, want none", got)
	}
	if got := EffortFrom(WithEffort(ctx, EffortMax)); got != EffortMax {
		t.Fatalf("EffortFrom = %q, want max", got)
	}
	if got := EffortFrom(WithEffort(ctx, "turbo")); got != "" {
		t.Fatalf("an unknown level reads as %q, want none", got)
	}
}

// The asked effort is stored with the turn (so a retry answers at it), never set by
// a run's reply.
func TestEffortStoredOnTurnNotReply(t *testing.T) {
	raw, _ := json.Marshal(Message{ID: "q", Role: RoleUser, Effort: EffortMax})
	var back Message
	if err := json.Unmarshal(raw, &back); err != nil || back.Effort != EffortMax {
		t.Fatalf("round trip lost the effort: %s -> %+v (%v)", raw, back, err)
	}
	if raw, _ := json.Marshal(Message{ID: "q", Role: RoleUser}); json.Valid(raw) && containsKey(raw, "effort") {
		t.Fatalf("a turn with no effort encodes one: %s", raw)
	}

	it := WorkItem{ID: "a", Thread: []Message{{ID: "q1", Role: RoleUser, Content: "q", At: t0, Effort: EffortMax}}}
	if _, err := AppendReply(&it, "q1", Message{ID: "r1", Role: RoleAgent, Content: "answer", At: t3, Effort: EffortMax}); err != nil {
		t.Fatal(err)
	}
	if got := it.Thread[len(it.Thread)-1]; got.ID != "r1" || got.Effort != "" {
		t.Fatalf("the stored reply is %+v, want r1 with no effort", got)
	}
	if it.Thread[0].Effort != EffortMax {
		t.Fatal("the question lost its effort")
	}
}

func containsKey(raw []byte, key string) bool {
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	_, ok := m[key]
	return ok
}
