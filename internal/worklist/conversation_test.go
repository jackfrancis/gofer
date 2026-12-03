package worklist

import (
	"slices"
	"testing"
	"time"
)

func TestParseVerdict(t *testing.T) {
	cases := []struct {
		name        string
		in          string
		wantVerdict string
		wantClean   string
	}{
		{"agreement", "AGREEMENT\nBoth reviews concur.", VerdictAgree, "Both reviews concur."},
		{"disagreement", "DISAGREEMENT\nThey differ on tests.", VerdictDisagree, "They differ on tests."},
		{"lowercase + markdown", "**agreement**\nYep.", VerdictAgree, "Yep."},
		{"leading blank lines", "\n\nDISAGREEMENT\nNope.", VerdictDisagree, "Nope."},
		{"no token", "Both reviews mostly agree, though.", "", "Both reviews mostly agree, though."},
		{"token mid-word not matched", "AGREEMENTS are common\nrest", "", "AGREEMENTS are common\nrest"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v, clean := ParseVerdict(c.in)
			if v != c.wantVerdict || clean != c.wantClean {
				t.Fatalf("ParseVerdict(%q) = (%q, %q), want (%q, %q)", c.in, v, clean, c.wantVerdict, c.wantClean)
			}
		})
	}
}

// The review-state helpers classify a PR's thread deterministically off the Kind
// markers and verdict field, driving the toolbar counts and the radar badges.
func TestReviewStateHelpers(t *testing.T) {
	now := time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)
	stale := 5 * time.Minute
	rr := func(at time.Time) Message { return Message{Role: RoleUser, Kind: KindReviewRequest, At: at} }
	sr := func(at time.Time) Message { return Message{Role: RoleUser, Kind: KindSynthesisRequest, At: at} }
	ag := func(at time.Time) Message { return Message{Role: RoleAgent, At: at} }
	pr := func(thread ...Message) WorkItem { return WorkItem{Type: TypePullRequest, Thread: thread} }

	// Unreviewed PR: needs a first review, not a second opinion.
	if u := pr(); !u.NeedsReview(now, StaleAfter(stale)) || u.HasReview() || u.NeedsSecondOpinion(now, StaleAfter(stale)) {
		t.Error("empty PR should need a first review only")
	}

	// A freshly pending review is in flight — not re-dispatched.
	if f := pr(rr(now.Add(-1 * time.Minute))); f.NeedsReview(now, StaleAfter(stale)) {
		t.Error("a freshly pending review should not be re-dispatched")
	}

	// A stale pending review is treated as failed — eligible for retry.
	if s := pr(rr(now.Add(-10 * time.Minute))); !s.NeedsReview(now, StaleAfter(stale)) {
		t.Error("a stale pending review should be eligible again")
	}

	// Reviewed once: eligible for a second opinion, no verdict yet.
	once := pr(rr(now.Add(-10*time.Minute)), ag(now.Add(-9*time.Minute)))
	if once.NeedsReview(now, StaleAfter(stale)) {
		t.Error("a reviewed PR should not need a first review")
	}
	if !once.HasReview() || !once.NeedsSecondOpinion(now, StaleAfter(stale)) {
		t.Error("a reviewed-once PR should be eligible for a second opinion")
	}
	if once.HasSecondOpinion() || once.ReviewVerdict() != "" {
		t.Error("a reviewed-once PR has no synthesis verdict yet")
	}

	// Synthesized (agree): reports its verdict, not offered again.
	syn := pr(rr(now.Add(-10*time.Minute)), ag(now.Add(-9*time.Minute)), sr(now.Add(-8*time.Minute)), Message{Role: RoleAgent, Verdict: VerdictAgree, At: now.Add(-7 * time.Minute)})
	if !syn.HasSecondOpinion() || syn.ReviewVerdict() != VerdictAgree {
		t.Error("a synthesized PR should report its verdict")
	}
	if syn.NeedsSecondOpinion(now, StaleAfter(stale)) {
		t.Error("a synthesized PR should not be offered a second opinion again")
	}

	// A discuss-only thread is not a review.
	chat := pr(Message{Role: RoleUser, Content: "hi", At: now.Add(-10 * time.Minute)}, ag(now.Add(-9*time.Minute)))
	if chat.HasReview() {
		t.Error("a discussion is not a review")
	}
	if !chat.NeedsReview(now, StaleAfter(stale)) {
		t.Error("a discussed-but-unreviewed PR still needs a review")
	}

	// Issues are never subject to PR review actions.
	iss := WorkItem{Type: TypeIssue, Thread: []Message{rr(now.Add(-10 * time.Minute)), ag(now.Add(-9 * time.Minute))}}
	if iss.NeedsReview(now, StaleAfter(stale)) || iss.NeedsSecondOpinion(now, StaleAfter(stale)) {
		t.Error("issues are not subject to PR review actions")
	}
}

// A reply that lands after a newer turn still answers the turn it names, so review
// state and pending detection follow the reply links, not adjacency.
func TestOutOfOrderReplies(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	stale := 5 * time.Minute
	w := WorkItem{Type: TypePullRequest, Thread: []Message{
		{ID: "r", Role: RoleUser, Kind: KindReviewRequest, Content: "review", At: now.Add(-2 * time.Minute)},
		{ID: "f", Role: RoleUser, Content: "follow-up", At: now.Add(-time.Minute)},
		{ID: "a", ReplyTo: "r", Role: RoleAgent, Content: "the review", Model: "x", At: now.Add(-30 * time.Second)},
	}}
	if !w.HasReview() || w.FirstReviewModel() != "x" {
		t.Fatalf("the review answered out of order must count: HasReview=%v FirstReviewModel=%q", w.HasReview(), w.FirstReviewModel())
	}
	if !w.Answered("r") || w.Answered("f") {
		t.Fatal("r is answered and f is not, whatever their positions")
	}
	if !w.ReplyPending(now, StaleAfter(stale)) {
		t.Fatal("the unanswered follow-up is still pending, though the thread ends on an agent turn")
	}
	if w.ReplyStalled(now, StaleAfter(stale)) {
		t.Fatal("a fresh follow-up is not stalled")
	}
	if !w.ReplyStalled(now.Add(10*time.Minute), StaleAfter(stale)) || w.ReplyPending(now.Add(10*time.Minute), StaleAfter(stale)) {
		t.Fatal("once old, the unanswered follow-up is stalled, not pending")
	}

	// Answering the follow-up clears both.
	w.Thread = append(w.Thread, Message{ID: "b", ReplyTo: "f", Role: RoleAgent, Content: "answer", At: now})
	if w.ReplyPending(now, StaleAfter(stale)) || w.ReplyStalled(now.Add(10*time.Minute), StaleAfter(stale)) {
		t.Fatal("every turn is answered")
	}
}

// Turns stored before turns had IDs or replies recorded their target keep their old
// meaning: a reply answers the user turn directly before it, and turns are told apart
// by position even when their timestamps are equal.
func TestLegacyTurns(t *testing.T) {
	w := WorkItem{Type: TypePullRequest, Thread: []Message{
		{Role: RoleUser, Kind: KindReviewRequest, Content: "review"},
		{Role: RoleAgent, Content: "the review", Model: "y"},
		{Role: RoleUser, Content: "follow-up"}, // same (zero) timestamp as the first turn
	}}
	if !w.HasReview() || w.FirstReviewModel() != "y" {
		t.Fatalf("a legacy adjacent reply must count: HasReview=%v FirstReviewModel=%q", w.HasReview(), w.FirstReviewModel())
	}
	if w.TurnKey(0) == w.TurnKey(2) {
		t.Fatal("legacy turns with equal timestamps must have distinct keys")
	}
	if !w.Answered(w.TurnKey(0)) || w.Answered(w.TurnKey(2)) {
		t.Fatal("the first turn is answered and the follow-up is not")
	}
	if i, ok := w.TurnIndex(w.TurnKey(2)); !ok || i != 2 {
		t.Fatalf("TurnIndex(TurnKey(2)) = %d, %v", i, ok)
	}
}

// A reconnect notice replies to a turn without answering it: review state does not
// count it, the turn is neither pending nor stalled, and a later real answer still
// counts. AppendReply keeps the notice marker, but no marker gofer does not know.
func TestReconnectNotice(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	it := WorkItem{ID: "a", Type: TypePullRequest, Thread: []Message{
		{ID: "q1", Role: RoleUser, Kind: KindReviewRequest, Content: "review", At: now.Add(-time.Minute)},
	}}
	notice := Message{ID: "n1", Role: RoleAgent, Notice: NoticeReconnect, Content: ReconnectNotice, At: now}
	if changed, err := AppendReply(&it, "q1", notice); err != nil || !changed {
		t.Fatalf("append notice: %v %v", changed, err)
	}
	if it.Thread[1].Notice != NoticeReconnect {
		t.Fatal("the notice marker was dropped")
	}
	if it.Answered("q1") || it.HasReview() {
		t.Error("a notice counted as an answer")
	}
	if it.ReplyPending(now, StaleAfter(time.Hour)) || it.ReplyStalled(now.Add(2*time.Hour), StaleAfter(time.Hour)) {
		t.Error("a noticed turn reads as pending or stalled")
	}
	if !it.NeedsReconnect() {
		t.Error("NeedsReconnect = false after a reconnect notice")
	}
	if !it.NeedsReview(now, StaleAfter(time.Hour)) {
		t.Error("a PR whose review got only a notice should still need a review")
	}
	if changed, _ := AppendReply(&it, "q1", Message{ID: "r1", Content: "the review", At: now.Add(time.Minute)}); !changed {
		t.Fatal("a real answer after a notice was dropped")
	}
	if !it.Answered("q1") || !it.HasReview() || it.NeedsReconnect() {
		t.Error("the real answer after the notice does not count")
	}

	forged := WorkItem{ID: "b", Thread: []Message{{ID: "q", Role: RoleUser, Content: "q", At: now}}}
	_, _ = AppendReply(&forged, "q", Message{ID: "x", Notice: "something-else", Content: "hi", At: now})
	if forged.Thread[1].Notice != "" || !forged.Answered("q") {
		t.Errorf("an unknown notice marker survived: %+v", forged.Thread[1])
	}
}

// UndoRetry restores a refused attempt's turn only while it still carries exactly
// that attempt and is unanswered: a later attempt, or an answer, wins.
func TestUndoRetry(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	prev := now.Add(-10 * time.Minute)
	stalled := func() WorkItem {
		return WorkItem{ID: "i", Thread: []Message{{ID: "t1", Role: RoleUser, Content: "q", Attempt: "a0", At: prev}}}
	}

	it := stalled()
	st, ok := it.RetryStalled(now, StaleAfter(5*time.Minute))
	if !ok || st.Key != "t1" || st.Item != "i" || !it.Thread[0].At.Equal(now) || it.Thread[0].Attempt == "a0" || it.Thread[0].Attempt == "" {
		t.Fatalf("RetryStalled = %+v %v, turn %+v: want a new attempt", st, ok, it.Thread[0])
	}
	it = stalled()
	stamp := it.Restamp(0, now)
	if !it.UndoRetry(stamp) || !it.Thread[0].At.Equal(prev) || it.Thread[0].Attempt != "a0" {
		t.Fatalf("UndoRetry must restore this attempt's turn, got %+v", it.Thread[0])
	}

	later := stalled()
	stamp = later.Restamp(0, now)
	later.Restamp(0, now) // another attempt since, at the same time
	if later.UndoRetry(stamp) {
		t.Fatal("UndoRetry must leave a later attempt alone")
	}

	answered := stalled()
	stamp = answered.Restamp(0, now)
	answered.Thread = append(answered.Thread, Message{ID: "a1", ReplyTo: "t1", Role: RoleAgent, Content: "a", At: now})
	if answered.UndoRetry(stamp) {
		t.Fatal("UndoRetry must leave an answered turn alone")
	}

	hidden := stalled()
	hidden.Thread[0].Hidden = true
	if _, ok := hidden.RetryStalled(now, StaleAfter(5*time.Minute)); ok || !hidden.Thread[0].At.Equal(prev) {
		t.Fatal("RetryStalled must not retry a hidden turn")
	}
}

// A turn a run is known to be answering still (Window.Running) stays pending past
// the heuristic window, however old: a slow model is not a stalled one. It is
// neither stalled nor retryable, and holds the bulk actions off, until the window
// stops naming it; then the heuristic decides again. A notice still ends it.
func TestWindowRunningKeepsASlowTurnPending(t *testing.T) {
	now := time.Date(2026, 12, 3, 1, 36, 0, 0, time.UTC)
	stale := StaleAfter(5 * time.Minute)
	running := Window{After: 5 * time.Minute, Running: map[string]bool{"q1": true}}
	it := WorkItem{ID: "a", Type: TypePullRequest, Thread: []Message{
		{ID: "q1", Role: RoleUser, Kind: KindReviewRequest, Content: "review", Attempt: "a1", At: now.Add(-6 * time.Minute)},
	}}

	if it.ReplyPending(now, stale) || !it.ReplyStalled(now, stale) {
		t.Fatal("past the heuristic window with no run known, the turn should read as stalled")
	}
	if !it.ReplyPending(now, running) {
		t.Error("a turn a run is still answering is not pending")
	}
	if it.ReplyStalled(now, running) {
		t.Error("a turn a run is still answering reads as stalled")
	}
	if _, ok := it.RetryableTurn(now, running); ok {
		t.Error("a turn a run is still answering is offered for retry")
	}
	if it.NeedsReview(now, running) {
		t.Error("a review still being answered counts as needing one")
	}
	if it.ReplyPending(now, Window{After: 5 * time.Minute, Running: map[string]bool{"other": true}}) {
		t.Error("another turn's run kept this turn pending")
	}

	// A refused attempt is not pending, unless a run is answering the turn after all.
	refused := it
	refused.Thread = slices.Clone(it.Thread)
	refused.Thread[0].At = now.Add(-time.Minute)
	refused.Thread[0].Refused, refused.Thread[0].RefusedAttempt = true, "a1"
	if refused.ReplyPending(now, stale) || !refused.ReplyStalled(now, stale) {
		t.Error("a refused attempt should be retryable at once")
	}
	if !refused.ReplyPending(now, running) || refused.ReplyStalled(now, running) {
		t.Error("a turn a run is answering is pending even if a later dispatch was refused")
	}

	// The run's notice ends the attempt whatever the window says.
	noticed := it
	noticed.Thread = append(slices.Clone(it.Thread), Message{ID: "n1", Role: RoleAgent, ReplyTo: "q1", Attempt: "a1", Notice: NoticePanelInputs, Content: PanelInputsNotice, At: now})
	if noticed.ReplyPending(now, running) {
		t.Error("a noticed turn reads as pending while the window names its run")
	}
}

// LiveRuns.Window follows a turn by its own ID wherever its run was dispatched (a
// rename moves the conversation to a new item ID while the run works), but a legacy
// position key, which every thread repeats, only at the run's own item.
func TestLiveRunsFollowAMovedTurnByItsID(t *testing.T) {
	moved := WorkItem{ID: "github:o/new#1", Thread: []Message{
		{ID: "t1", Role: RoleUser, Content: "review"},
	}}
	runs := NewLiveRuns([]TurnRef{{Item: "github:o/old#1", Turn: "t1"}})
	if win := runs.Window(moved, time.Minute); !win.Running["t1"] || win.After != time.Minute {
		t.Fatalf("a run dispatched before the move does not count for its turn: %+v", win)
	}

	legacy := WorkItem{ID: "github:o/new#1", Thread: []Message{{Role: RoleUser, Content: "review"}}}
	if win := NewLiveRuns([]TurnRef{{Item: "github:o/old#1", Turn: "pos:0"}}).Window(legacy, time.Minute); win.Running["pos:0"] {
		t.Fatal("another item's run answering a position key counts for this thread")
	}
	if win := NewLiveRuns([]TurnRef{{Item: "github:o/new#1", Turn: "pos:0"}}).Window(legacy, time.Minute); !win.Running["pos:0"] {
		t.Fatal("this item's run answering a position key does not count")
	}
	if win := NewLiveRuns([]TurnRef{{Item: "github:o/new#1", Turn: "other"}}).Window(moved, time.Minute); len(win.Running) != 0 {
		t.Fatalf("a run answering no turn of this thread counts: %+v", win.Running)
	}
}

// RunUndecided names only the turns whose pending state a run can change: an
// unanswered turn past the window, or a refused one. A younger turn is pending
// whatever its run does, so a caller asks the backend nothing for it; an answered or
// noticed turn is settled. RunAwaited applies the same rules to each run, with
// LiveRuns' rule for whose run it is.
func TestRunUndecidedSkipsTurnsAgeDecides(t *testing.T) {
	now := time.Date(2026, 12, 3, 2, 0, 0, 0, time.UTC)
	after := 5 * time.Minute
	it := WorkItem{ID: "a", Thread: []Message{
		{ID: "old", Role: RoleUser, Content: "q", At: now.Add(-time.Hour)},
		{ID: "ans", Role: RoleAgent, ReplyTo: "old", Content: "a", At: now.Add(-time.Hour)},
		{ID: "stuck", Role: RoleUser, Content: "q", Attempt: "a1", At: now.Add(-10 * time.Minute)},
		{ID: "n", Role: RoleUser, Content: "q", Attempt: "a2", At: now.Add(-10 * time.Minute)},
		{ID: "nn", Role: RoleAgent, ReplyTo: "n", Attempt: "a2", Notice: NoticePanelInputs, Content: PanelInputsNotice, At: now},
		{ID: "fresh", Role: RoleUser, Content: "q", At: now.Add(-time.Minute)},
	}}
	if got := it.RunUndecided(now, after); len(got) != 1 || !got["stuck"] {
		t.Fatalf("RunUndecided = %v, want only the unanswered turn past the window", got)
	}
	awaited := it.RunAwaited(now, after)
	if !awaited(TurnRef{Item: "a", Turn: "stuck"}) || !awaited(TurnRef{Item: "moved-from", Turn: "stuck"}) {
		t.Error("a run answering the undecided turn, here or before a move, is not asked about")
	}
	if awaited(TurnRef{Item: "a", Turn: "fresh"}) {
		t.Error("a run answering a turn age already decides is asked about")
	}

	young := WorkItem{ID: "b", Thread: []Message{{ID: "q", Role: RoleUser, Content: "q", At: now.Add(-time.Minute)}}}
	if got := young.RunUndecided(now, after); got != nil {
		t.Fatalf("a young turn needs a backend call: %v", got)
	}
	if young.RunAwaited(now, after)(TurnRef{Item: "b", Turn: "q"}) {
		t.Fatal("a young turn's run is asked about")
	}
	young.Thread[0].Attempt, young.Thread[0].Refused, young.Thread[0].RefusedAttempt = "a1", true, "a1"
	if got := young.RunUndecided(now, after); !got["q"] {
		t.Fatalf("a refused turn's run can still change its state, got %v", got)
	}
}
