package worklist

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// storedPanelPrompt is the panel's text as threads stored it before PR #91, copied
// here rather than read from earlierPanelPrompts: an accidental edit of that entry
// must fail this test, since real stored turns carry exactly these bytes.
const storedPanelPrompt = "Give an independent review of this PR. There may be other humans actively reviewing the PR. Your value is to thoroughly review in detail, especially areas of ambiguity, and to make a practical assessment of the PR quality's readiness for acceptance, or if not, some concrete suggestions for next steps."

// typoPanelPrompt is the panel's text as threads stored it before ReviewCriteria's
// "captures" typo was fixed (PR #110), copied here for the same reason.
const typoPanelPrompt = "Give an independent review of this PR. Earlier reviews in this conversation may exist, which you are not shown; reviews submitted on GitHub are part of the context you are given, and other humans may be actively reviewing the PR too. Your value is to thoroughly review in detail, especially areas of ambiguity, and to make a practical assessment of the PR quality's readiness for acceptance, or if not, some concrete suggestions for next steps. Check that any changes to source code serve the intentions of the PR as expressed in the title and description, and no more. Feel free to suggest an improved (concise) title. If the description text is unclear or inconsistent, or if the source changes are not appropriately scoped, say so. Backwards-compatibility (especially API breakage), idiomatic consistency, and maintainability is more important than theoretical code perfection, or even general best practices, if those objectives are in conflict. Ideally new behaviors are captures with net new tests, so that behavioral changes do not sneak in (unit test scenarios represent user expectations, sometimes literally)."

func panelThread() []Message {
	return []Message{
		{ID: "q1", Role: RoleUser, Content: "Can you review this PR?", Kind: KindReviewRequest, At: t0},
		{ID: "r1", Role: RoleAgent, ReplyTo: "q1", Content: "first review", At: t0},
		{ID: "p1", Role: RoleUser, Content: IndependentReviewPrompt, Kind: KindReviewRequest, At: t1},
		{ID: "r2", Role: RoleAgent, ReplyTo: "p1", Content: "blind review", At: t2},
	}
}

func TestChainSynthesis(t *testing.T) {
	cases := map[string]struct {
		edit     func(*WorkItem)
		answered string
		want     bool
	}{
		"panel review answered after an earlier review": {func(*WorkItem) {}, "p1", true},
		// The earlier review ran long and lands after the panel's blind one.
		"earlier review answered last": {func(w *WorkItem) {
			w.Thread = []Message{w.Thread[0], w.Thread[2], w.Thread[3], w.Thread[1]}
		}, "q1", true},
		"a turn that is not a review": {func(w *WorkItem) {
			w.Thread = append(w.Thread, Message{ID: "d1", Role: RoleUser, Content: "thoughts?", At: t2}, Message{ID: "d2", Role: RoleAgent, ReplyTo: "d1", Content: "some", At: t2})
		}, "d1", false},
		"panel text sent as a Discuss turn": {func(w *WorkItem) { w.Thread[2].Kind = "" }, "p1", false},
		// A panel review stored before the panel's text changed is still one.
		"panel review stored with an earlier text": {func(w *WorkItem) { w.Thread[2].Content = storedPanelPrompt }, "p1", true},
		"panel review stored with the typo text":   {func(w *WorkItem) { w.Thread[2].Content = typoPanelPrompt }, "p1", true},
		"two ordinary reviews, no panel review":    {func(w *WorkItem) { w.Thread[2].Content = "Can you review this PR?" }, "p1", false},
		"already covered by a synthesis": {func(w *WorkItem) {
			w.Thread = append(w.Thread, Message{ID: "s1", Role: RoleUser, Content: SynthesisPrompt, Kind: KindSynthesisRequest, Reviews: []string{"q1", "p1"}, At: t2})
		}, "q1", false},
		"covered by a synthesis stored before Reviews": {func(w *WorkItem) {
			w.Thread = append(w.Thread, Message{ID: "s1", Role: RoleUser, Content: SynthesisPrompt, Kind: KindSynthesisRequest, At: t2})
		}, "p1", false},
		"a second panel after a synthesis": {func(w *WorkItem) {
			w.Thread = append(w.Thread,
				Message{ID: "s1", Role: RoleUser, Content: SynthesisPrompt, Kind: KindSynthesisRequest, Reviews: []string{"q1", "p1"}, At: t2},
				Message{ID: "p2", Role: RoleUser, Content: IndependentReviewPrompt, Kind: KindReviewRequest, At: t2},
				Message{ID: "r3", Role: RoleAgent, ReplyTo: "p2", Content: "another blind review", Model: "c", At: t2})
		}, "p2", true},
		"every review by the same model": {func(w *WorkItem) {
			w.Thread[1].Model, w.Thread[3].Model = "b", "b"
		}, "p1", false},
		"reviews by different models": {func(w *WorkItem) {
			w.Thread[1].Model, w.Thread[3].Model = "a", "b"
		}, "p1", true},
		"panel review with no earlier review": {func(w *WorkItem) {
			w.Thread = w.Thread[2:]
		}, "p1", false},
		"earlier review hidden": {func(w *WorkItem) { w.Thread[1].Hidden = true }, "p1", false},
		"earlier review unanswered": {func(w *WorkItem) {
			w.Thread = append(w.Thread[:1], w.Thread[2:]...)
		}, "p1", false},
		"panel answered only by a notice": {func(w *WorkItem) {
			w.Thread[3].Notice = NoticeReconnect
		}, "p1", false},
		"panel review hidden": {func(w *WorkItem) { w.Thread[2].Hidden = true }, "p1", false},
		"item hidden":         {func(w *WorkItem) { w.Meta.HiddenAt = t2 }, "p1", false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w := WorkItem{ID: "a", Type: TypePullRequest, Thread: panelThread()}
			tc.edit(&w)
			n := len(w.Thread)
			key, ok := ChainSynthesis(&w, tc.answered, t2)
			if ok != tc.want {
				t.Fatalf("chained = %v, want %v", ok, tc.want)
			}
			if !ok {
				if len(w.Thread) != n || key != "" {
					t.Fatalf("nothing chained, so nothing appended; got %q and %+v", key, w.Thread)
				}
				return
			}
			last := w.Thread[len(w.Thread)-1]
			if len(w.Thread) != n+1 || last.ID != key || last.Kind != KindSynthesisRequest || last.Role != RoleUser || last.Content != SynthesisPrompt || !last.At.Equal(t2) {
				t.Fatalf("want one synthesis request appended under %q, got %+v", key, w.Thread)
			}
			var want []string
			for i, m := range w.Thread[:n] {
				if m.Role == RoleUser && m.Kind == KindReviewRequest && !m.Hidden && w.Answered(w.TurnKey(i)) {
					want = append(want, w.TurnKey(i))
				}
			}
			if !slices.Equal(last.Reviews, want) {
				t.Fatalf("the synthesis names every visible answered review: got %v, want %v", last.Reviews, want)
			}
			if !w.SynthesisReady(key) {
				t.Fatal("a freshly chained synthesis has its reviews")
			}
			if !w.ReplyPending(t2, StaleAfter(5*t1.Sub(t0))) {
				t.Fatal("the chained synthesis turn awaits its answer")
			}
		})
	}
}

// ApplyReplyAndChain stores the answer and its synthesis turn together, and only for
// a turn's first answer: a resent or late second answer chains nothing.
func TestApplyReplyAndChainOnce(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryStore()
	th := panelThread()[:3]
	s.Seed("u1", WorkItem{ID: "a", Type: TypePullRequest, Thread: th})
	ref, err := ApplyReplyAndChain(ctx, s, "u1", "a", "p1", Message{ID: "r2", Content: "blind review", At: t2}, t2)
	key := ref.Turn
	if err != nil || key == "" {
		t.Fatalf("want a synthesis turn, got %q, %v", key, err)
	}
	for _, again := range []Message{
		{ID: "r2", Content: "blind review", At: t2},          // a resend
		{ID: "r3", Content: "a late retry's answer", At: t2}, // a second answer
	} {
		if k, err := ApplyReplyAndChain(ctx, s, "u1", "a", "p1", again, t2); err != nil || k.Turn != "" {
			t.Fatalf("a second delivery must chain nothing, got %q, %v", k, err)
		}
	}
	got, _ := s.List(ctx, "u1")
	if n := len(got[0].Thread); n != 5 {
		t.Fatalf("want the answer and one synthesis turn, got %d turns: %+v", n, got[0].Thread)
	}
	// ApplyReply never chains.
	s.Seed("u1", WorkItem{ID: "b", Type: TypePullRequest, Thread: th})
	if err := ApplyReply(ctx, s, "u1", "b", "p1", Message{ID: "r2", Content: "blind review", At: t2}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.List(ctx, "u1")
	for _, it := range got {
		if it.ID == "b" && len(it.Thread) != 4 {
			t.Fatalf("ApplyReply must not chain, got %+v", it.Thread)
		}
	}
}

// The radar's verdict is the newest synthesis round's, read through its reply link,
// whatever order the answers landed in.
func TestReviewVerdictFollowsTheNewestRound(t *testing.T) {
	th := append(panelThread(),
		Message{ID: "s1", Role: RoleUser, Content: SynthesisPrompt, Kind: KindSynthesisRequest, Reviews: []string{"q1", "p1"}, At: t2},
		Message{ID: "p2", Role: RoleUser, Content: IndependentReviewPrompt, Kind: KindReviewRequest, At: t2},
		Message{ID: "r3", Role: RoleAgent, ReplyTo: "p2", Content: "third review", At: t2},
		Message{ID: "s2", Role: RoleUser, Content: SynthesisPrompt, Kind: KindSynthesisRequest, Reviews: []string{"q1", "p1", "p2"}, At: t2},
	)
	w := WorkItem{ID: "a", Type: TypePullRequest, Thread: th}
	newer := Message{ID: "v2", Role: RoleAgent, ReplyTo: "s2", Content: "they differ", Verdict: VerdictDisagree, At: t2}
	older := Message{ID: "v1", Role: RoleAgent, ReplyTo: "s1", Content: "they agree", Verdict: VerdictAgree, At: t2}

	w.Thread = append(w.Thread, older)
	if got := w.ReviewVerdict(); got != VerdictAgree {
		t.Fatalf("with only the first round answered, want its verdict, got %q", got)
	}
	w.Thread = append(th, newer, older) // the older round's answer lands last
	if got := w.ReviewVerdict(); got != VerdictDisagree {
		t.Fatalf("a late answer to an older round must not replace the newer verdict, got %q", got)
	}
}

// A synthesis is ready only while every review it names is visible and answered.
func TestSynthesisReady(t *testing.T) {
	base := append(panelThread(), Message{ID: "s1", Role: RoleUser, Content: SynthesisPrompt, Kind: KindSynthesisRequest, Reviews: []string{"q1", "p1"}, At: t2})
	cases := map[string]struct {
		edit func(*WorkItem)
		want bool
	}{
		"all there":                {func(*WorkItem) {}, true},
		"a review's answer hidden": {func(w *WorkItem) { w.Thread[1].Hidden = true }, false},
		"a review request hidden":  {func(w *WorkItem) { w.Thread[2].Hidden = true }, false},
		"a review gone":            {func(w *WorkItem) { w.Thread = w.Thread[2:] }, false},
		"legacy, naming none":      {func(w *WorkItem) { w.Thread[len(w.Thread)-1].Reviews = nil }, true},
		// A legacy request's comparison is rebuilt from the visible reviews before it:
		// with one hidden, a single review is left, which compares with nothing.
		"legacy, one review left": {func(w *WorkItem) { w.Thread[len(w.Thread)-1].Reviews = nil; w.Thread[1].Hidden = true }, false},
		"naming a single review":  {func(w *WorkItem) { w.Thread[len(w.Thread)-1].Reviews = []string{"p1"} }, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w := WorkItem{ID: "a", Thread: slices.Clone(base)}
			tc.edit(&w)
			if got := w.SynthesisReady("s1"); got != tc.want {
				t.Fatalf("SynthesisReady = %v, want %v", got, tc.want)
			}
		})
	}
}

// A failed synthesis stays retryable after the owner writes again, and after a
// notice declined it; once retried (re-stamped) it is pending, not retryable.
func TestRetryableSynthesis(t *testing.T) {
	stale := 5 * time.Minute
	now := t2.Add(time.Hour)
	th := append(panelThread(),
		Message{ID: "s1", Role: RoleUser, Content: SynthesisPrompt, Kind: KindSynthesisRequest, Reviews: []string{"q1", "p1"}, At: t2},
		Message{ID: "d1", Role: RoleUser, Content: "and the tests?", At: t2},
		Message{ID: "d2", Role: RoleAgent, ReplyTo: "d1", Content: "they pass", At: t2},
	)
	w := WorkItem{ID: "a", Thread: th}
	if _, ok := w.RetryableTurn(now, StaleAfter(stale)); ok {
		t.Fatal("the last turn is answered: RetryableTurn offers nothing")
	}
	i, ok := w.RetryableSynthesis(now, StaleAfter(stale))
	if !ok || w.TurnKey(i) != "s1" {
		t.Fatalf("the stranded synthesis must be retryable, got %d %v", i, ok)
	}
	if _, ok := w.RetryableSynthesis(t2.Add(time.Minute), StaleAfter(stale)); ok {
		t.Fatal("a synthesis still plausibly in flight is not retryable")
	}

	// Declined for a hidden review: not retryable until it is unhidden.
	w.Thread = append(slices.Clone(th), Message{ID: "n1", Role: RoleAgent, ReplyTo: "s1", Notice: NoticePanelInputs, Content: PanelInputsNotice, At: t2.Add(time.Second)})
	w.Thread[1].Hidden = true
	if _, ok := w.RetryableSynthesis(t2.Add(time.Minute), StaleAfter(stale)); ok {
		t.Fatal("a synthesis missing a review is not retryable")
	}
	w.Thread[1].Hidden = false
	if _, ok := w.RetryableSynthesis(t2.Add(time.Minute), StaleAfter(stale)); !ok {
		t.Fatal("a declined synthesis is retryable at once once its reviews are back")
	}
	if w.ReplyPending(t2.Add(time.Minute), StaleAfter(stale)) {
		t.Fatal("a declined synthesis is not pending")
	}
	// The retry starts a new attempt: the notice ended the earlier one, so the turn is
	// pending again and not offered twice.
	retry := t2.Add(2 * time.Minute)
	stamp := w.Restamp(4, retry)
	if !w.ReplyPending(retry, StaleAfter(stale)) {
		t.Fatal("a retried synthesis is pending")
	}
	if _, ok := w.RetryableSynthesis(retry, StaleAfter(stale)); ok {
		t.Fatal("a just-retried synthesis is not retryable again")
	}
	// The earlier attempt's run finishes late and posts its notice after the retry
	// (whatever its clock says): the retry is still in flight.
	w.Thread = append(w.Thread, Message{ID: "n0", Role: RoleAgent, ReplyTo: "s1", Notice: NoticePanelInputs, Content: PanelInputsNotice, At: retry.Add(time.Second)})
	if !w.ReplyPending(retry, StaleAfter(stale)) {
		t.Fatal("a late notice from an earlier attempt must not end the retry")
	}
	// The retry's own notice ends it.
	w.Thread = append(w.Thread, Message{ID: "n2", Role: RoleAgent, ReplyTo: "s1", Notice: NoticePanelInputs, Attempt: stamp.Attempt, Content: PanelInputsNotice, At: retry})
	if w.ReplyPending(retry, StaleAfter(stale)) {
		t.Fatal("the retry's own notice ends it")
	}

	// Answered, or superseded by a newer synthesis: nothing to retry.
	w.Thread = append(slices.Clone(th), Message{ID: "v1", Role: RoleAgent, ReplyTo: "s1", Content: "agree", Verdict: VerdictAgree, At: t2})
	if _, ok := w.RetryableSynthesis(now, StaleAfter(stale)); ok {
		t.Fatal("an answered synthesis is not retryable")
	}
}

// The read a synthesis run gets keeps the reviews it compares, however much
// discussion came since; one hidden is left out, and the run declines.
func TestThreadWindowKeepsSynthesisReviews(t *testing.T) {
	th := panelThread()
	for i := range 40 {
		id := strings.Repeat("x", 3) + string(rune('a'+i%26)) + string(rune('a'+i/26))
		th = append(th,
			Message{ID: "u" + id, Role: RoleUser, Content: strings.Repeat("chat ", 400), At: t2},
			Message{ID: "g" + id, Role: RoleAgent, ReplyTo: "u" + id, Content: strings.Repeat("reply ", 400), At: t2})
	}
	th = append(th, Message{ID: "s1", Role: RoleUser, Content: SynthesisPrompt, Kind: KindSynthesisRequest, Reviews: []string{"q1", "p1"}, At: t2})
	w := WorkItem{ID: "a", Type: TypePullRequest, Thread: th}

	budget := encodedSize(Project(w)) + 20<<10 // room for a few turns only
	win := ThreadWindow(w, "s1", budget)
	if !win.SynthesisReady("s1") {
		t.Fatalf("the window must keep both reviews and their answers, got %d turns", len(win.Thread))
	}
	if win.Thread[len(win.Thread)-1].ID != "s1" || len(win.Thread) >= len(th) {
		t.Fatalf("the window ends at the synthesis and is cut, got %d of %d turns", len(win.Thread), len(th))
	}
	for i := 1; i < len(win.Thread); i++ {
		a, _ := w.TurnIndex(win.Thread[i-1].ID)
		b, _ := w.TurnIndex(win.Thread[i].ID)
		if a >= b {
			t.Fatal("the window keeps thread order")
		}
	}

	w.Thread[3].Hidden = true // the blind review's answer
	if win := ThreadWindow(w, "s1", budget); win.SynthesisReady("s1") {
		t.Fatal("a hidden review is not sent, so the run must decline")
	}
}

// A draft-review request's read is the ordinary newest-first window, never a review
// kept out of order (which would push out a later word disagreeing with it): the
// request names the latest review before it and carries its revision, so the run
// tells a review that did not fit (DraftBasis.Read false) from none, and judges the
// revision either way. A review landing after the request is not the one named.
func TestThreadWindowNamesTheLatestReviewForADraft(t *testing.T) {
	th := []Message{
		{ID: "q1", Role: RoleUser, Content: "review", Kind: KindReviewRequest, At: t1},
		{ID: "a1", Role: RoleAgent, ReplyTo: "q1", Content: "old review", Head: "aaaa", Base: "main", Diff: strings.Repeat("1", 64), At: t1},
		{ID: "q2", Role: RoleUser, Content: "review", Kind: KindReviewRequest, At: t2},
		{ID: "hold", Role: RoleUser, Content: "Do not approve yet.", At: t2}, // posted while the review stalled
		{ID: "a2", Role: RoleAgent, ReplyTo: "q2", Content: "LGTM", Head: "bbbb", Base: "main", Diff: strings.Repeat("2", 64), At: t2},
	}
	for i := range 40 {
		id := string(rune('a'+i%26)) + string(rune('a'+i/26))
		th = append(th,
			Message{ID: "u" + id, Role: RoleUser, Content: strings.Repeat("chat ", 400), At: t2},
			Message{ID: "g" + id, Role: RoleAgent, ReplyTo: "u" + id, Content: strings.Repeat("reply ", 400), At: t2})
	}
	th = append(th, Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest, At: t2},
		Message{ID: "q3", Role: RoleUser, Content: "review", Kind: KindReviewRequest, At: t2},
		Message{ID: "a3", Role: RoleAgent, ReplyTo: "q3", Content: "newer review", Head: "cccc", Base: "main", Diff: strings.Repeat("3", 64), At: t2})
	w := WorkItem{ID: "a", Type: TypePullRequest, Thread: th}
	reviewed := Revision{"bbbb", "main", strings.Repeat("2", 64)}

	// The whole conversation fits: the review is read, with every turn since its request.
	whole := ThreadWindow(w, "d", MaxItemBytes)
	n := len(whole.Thread)
	if b := whole.DraftBasis(n - 1); !b.Review || !b.Read || b.Revision != reviewed || whole.OmitsTurns(-1, n-1) {
		t.Fatalf("whole: %d turns, basis %+v, omits %v", n, b, whole.OmitsTurns(-1, n-1))
	}
	if _, ok := w.TurnIndex("d"); !ok || w.Thread[len(w.Thread)-3].Reviews != nil || w.Thread[len(w.Thread)-3].Head != "" {
		t.Fatal("the read wrote into the stored request")
	}

	// It does not fit: the newest turns are read, contiguous, the first marked as
	// following turns left out; the review is named, with its revision, but not read.
	win := ThreadWindow(w, "d", encodedSize(Project(w))+40<<10)
	n = len(win.Thread)
	if win.Thread[n-1].ID != "d" || n >= len(th) || !win.Thread[0].Omitted || win.OmitsTurns(0, n-1) {
		t.Fatalf("cut: %d turns, first omitted %v, later omitted %v", n, win.Thread[0].Omitted, win.OmitsTurns(0, n-1))
	}
	if _, ok := win.TurnIndex("hold"); ok {
		t.Fatal("fixture: the hold should not fit")
	}
	if b := win.DraftBasis(n - 1); !b.Review || b.Read || b.Revision != reviewed || !b.Covers(reviewed) || b.Covers(Revision{"cccc", "main", strings.Repeat("3", 64)}) {
		t.Fatalf("cut: basis %+v", b)
	}
	if win.LatestReviewAt() >= 0 {
		t.Error("cut: a review was kept out of order")
	}
	if encodedSize(win) > encodedSize(Project(w))+40<<10 {
		t.Error("cut: the window is over budget")
	}

	// No visible review before the request: none is named.
	w.Thread[2].Hidden = true
	if b := ThreadWindow(w, "d", MaxItemBytes); b.DraftBasis(len(b.Thread)-1).Revision.Head != "aaaa" {
		t.Error("with the latest review hidden, the one before it is named")
	}
	w.Thread[0].Hidden = true
	if b := ThreadWindow(w, "d", MaxItemBytes); b.DraftBasis(len(b.Thread)-1).Review || !b.DraftBasis(len(b.Thread)-1).Named {
		t.Error("with every review hidden, one is named, or none is said to be")
	}
	// A read without the mark comes from an older web tier, which names nothing:
	// it says nothing about whether there is a review.
	older := whole
	older.Thread = slices.Clone(whole.Thread)
	older.Thread[len(older.Thread)-1].Reviews, older.Thread[len(older.Thread)-1].BasisNamed = nil, false
	if b := older.DraftBasis(len(older.Thread) - 1); b.Named || b.Review {
		t.Errorf("an older web tier's read: basis %+v", b)
	}
	if !whole.DraftBasis(len(whole.Thread) - 1).Named {
		t.Error("the read does not say it names the review")
	}
}

// In a read cut short, an answer whose question was left out is unpaired: alone it
// is no evidence of agreement. An answer whose question the read holds is not, nor
// is one to a hidden question in a read that left nothing out before it.
func TestUnpairedAnswers(t *testing.T) {
	th := []Message{
		{ID: "q", Role: RoleUser, Content: "rename x?"},
		{ID: "no", Role: RoleUser, Content: "No, keep x."},
		{ID: "a", ReplyTo: "q", Role: RoleAgent, Content: "Please rename x to y."}, // answered late
	}
	for i := range 40 {
		id := strconv.Itoa(i)
		th = append(th,
			Message{ID: "u" + id, Role: RoleUser, Content: strings.Repeat("chat ", 400)},
			Message{ID: "g" + id, Role: RoleAgent, ReplyTo: "u" + id, Content: strings.Repeat("reply ", 400)})
	}
	th = append(th, Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest})
	w := WorkItem{ID: "a", Type: TypePullRequest, Thread: th}
	// Cut the read so that the late answer is its first turn: its question and the
	// rejection are left out.
	var win WorkItem
	for b := encodedSize(w); b > 0; b -= 16 {
		win = ThreadWindow(w, "d", b)
		if len(win.Thread) < 2 || win.Thread[0].ID == "a" {
			break
		}
	}
	if len(win.Thread) < 2 || win.Thread[0].ID != "a" {
		t.Fatal("fixture: no budget makes the late answer the read's first turn")
	}
	if !win.Thread[len(win.Thread)-1].BasisNamed {
		t.Fatal("fixture: the read does not name its basis")
	}
	n := len(win.Thread)
	if u := win.Unpaired(n - 1); len(u) != 1 || !u[0] {
		t.Errorf("unpaired in the cut read = %v, want only the late answer", u)
	}
	// An older web tier marks no omission: an answer whose question it does not hold
	// is unpaired all the same.
	legacy := win
	legacy.Thread = slices.Clone(win.Thread)
	legacy.Thread[0].Omitted, legacy.Thread[n-1].BasisNamed = false, false
	if u := legacy.Unpaired(n - 1); len(u) != 1 || !u[0] {
		t.Errorf("unpaired in an older web tier's read = %v, want only the late answer", u)
	}
	whole := ThreadWindow(w, "d", MaxItemBytes)
	hidden := whole
	hidden.Thread = slices.Clone(whole.Thread)
	hidden.Thread = hidden.Thread[1:] // the question hidden: not in the read, and no gap marked
	if u := hidden.Unpaired(len(hidden.Thread) - 1); len(u) != 0 {
		t.Errorf("an answer to a hidden question is unpaired: %v", u)
	}
	if u := whole.Unpaired(len(whole.Thread) - 1); len(u) != 0 {
		t.Errorf("an answer with its question is unpaired: %v", u)
	}
}

// The first reviewer is the first visible one: a hidden review, or a review whose
// answer is hidden, is out of the conversation and does not count.
func TestFirstReviewModelIsTheFirstVisible(t *testing.T) {
	th := panelThread()
	th[1].Model, th[3].Model = "a", "b"
	w := WorkItem{ID: "a", Thread: th}
	if got := w.FirstReviewModel(); got != "a" {
		t.Fatalf("FirstReviewModel = %q, want a", got)
	}
	w.Thread[1].Hidden = true
	if got := w.FirstReviewModel(); got != "b" {
		t.Fatalf("with a's answer hidden, FirstReviewModel = %q, want b", got)
	}
	w.Thread[1].Hidden, w.Thread[0].Hidden = false, true
	if got := w.FirstReviewModel(); got != "b" {
		t.Fatalf("with a's request hidden, FirstReviewModel = %q, want b", got)
	}
}

// A legacy synthesis (no recorded reviews) names its comparison from the whole thread
// before the read is trimmed: when one of six large reviews does not fit, the read
// still names all six, so it is not ready and the run declines rather than compare
// five.
func TestThreadWindowNamesLegacyReviewsBeforeTrimming(t *testing.T) {
	big := strings.Repeat("r", 750<<10)
	var th []Message
	for i := range 6 {
		q := "q" + string(rune('0'+i))
		th = append(th,
			Message{ID: q, Role: RoleUser, Kind: KindReviewRequest, Content: "Can you review this PR?", At: t0},
			Message{ID: "r" + q, ReplyTo: q, Role: RoleAgent, Content: big, At: t0})
	}
	th = append(th, Message{ID: "s1", Role: RoleUser, Kind: KindSynthesisRequest, Content: SynthesisPrompt, At: t1})
	w := WorkItem{ID: "a", Type: TypePullRequest, Thread: th}
	if !w.SynthesisReady("s1") {
		t.Fatal("the stored thread holds all six reviews")
	}
	win := ThreadWindow(w, "s1", MaxItemBytes)
	if got := win.Thread[len(win.Thread)-1].Reviews; len(got) != 6 {
		t.Fatalf("the read must name all six reviews, got %v", got)
	}
	if win.SynthesisReady("s1") || w.SynthesisFits("s1") {
		t.Fatal("five of six reviews must not pass as the comparison")
	}
	w.Thread = append(slices.Clone(th[2:12]), th[12]) // five reviews fit
	if !w.SynthesisFits("s1") {
		t.Fatal("five reviews that fit are a comparison")
	}
	if w.Thread[len(w.Thread)-1].Reviews != nil {
		t.Fatal("the read names the reviews on its copy; the stored turn is unchanged")
	}
}

// A retry that shared a run already in flight puts the earlier attempt back and keeps
// the new time; a later attempt, or an answer, wins.
func TestRevertAttempt(t *testing.T) {
	now := t2.Add(time.Hour)
	w := WorkItem{ID: "i", Thread: []Message{{ID: "t1", Role: RoleUser, Content: "q", Attempt: "a0", At: t0}}}
	s := w.Restamp(0, now)
	if !w.RevertAttempt(s) || w.Thread[0].Attempt != "a0" || !w.Thread[0].At.Equal(now) {
		t.Fatalf("RevertAttempt must restore the attempt and keep the time, got %+v", w.Thread[0])
	}
	s = w.Restamp(0, now)
	w.Restamp(0, now)
	if w.RevertAttempt(s) {
		t.Fatal("RevertAttempt must leave a later attempt alone")
	}
}

// Reviews that overlapped answer out of position; the comparison still pairs each
// request with its own answer, so the model gets alternating turns.
func TestSynthesisInputsPairsOverlappingReviews(t *testing.T) {
	w := WorkItem{ID: "a", Thread: []Message{
		{ID: "q1", Role: RoleUser, Kind: KindReviewRequest, Content: "Can you review this PR?", At: t0},
		{ID: "p1", Role: RoleUser, Kind: KindReviewRequest, Content: IndependentReviewPrompt, At: t0},
		{ID: "rp", ReplyTo: "p1", Role: RoleAgent, Content: "blind review", At: t1},
		{ID: "rq", ReplyTo: "q1", Role: RoleAgent, Content: "first review", At: t1},
		{ID: "s1", Role: RoleUser, Kind: KindSynthesisRequest, Content: SynthesisPrompt, Reviews: []string{"p1", "q1"}, At: t2},
	}}
	for _, legacy := range []bool{false, true} {
		if legacy {
			w.Thread[4].Reviews = nil
		}
		in, ok := w.SynthesisInputs("s1")
		var got []string
		for _, m := range in {
			got = append(got, m.ID)
		}
		if want := []string{"q1", "rq", "p1", "rp"}; !ok || !slices.Equal(got, want) {
			t.Fatalf("legacy=%v: inputs = %v %v, want request/answer pairs %v", legacy, got, ok, want)
		}
	}
}

// A legacy request's comparison is the reviews answered before it was asked: one
// that finished after the consensus was requested is not part of that round, so the
// round is still ready (and fits) without it.
func TestLegacySynthesisLeavesOutLateAnswers(t *testing.T) {
	w := WorkItem{ID: "a", Type: TypePullRequest, Thread: append(panelThread(),
		Message{ID: "q3", Role: RoleUser, Kind: KindReviewRequest, Content: "Can you review this PR?", At: t2},
		Message{ID: "s1", Role: RoleUser, Kind: KindSynthesisRequest, Content: SynthesisPrompt, At: t2},
		Message{ID: "r3", ReplyTo: "q3", Role: RoleAgent, Content: "a late review", At: t2},
	)}
	in, ok := w.SynthesisInputs("s1")
	if !ok || len(in) != 4 {
		t.Fatalf("want the two reviews answered before the round, got %+v %v", in, ok)
	}
	if !w.SynthesisFits("s1") {
		t.Fatal("a short legacy round must fit, so Retry is offered")
	}
}

// Every text the panel ever posted stays a panel review, so a review stored before a
// change of the text still chains its synthesis and gets a blind retry.
func TestIsPanelReviewKeepsEarlierTexts(t *testing.T) {
	for name, text := range map[string]string{
		"current":        IndependentReviewPrompt,
		"before PR #91":  storedPanelPrompt,
		"before PR #110": typoPanelPrompt,
	} {
		m := Message{Role: RoleUser, Kind: KindReviewRequest, Content: text}
		if !m.IsPanelReview() {
			t.Errorf("%s: a review request with this text is not a panel review", name)
		}
		m.Kind = ""
		if m.IsPanelReview() {
			t.Errorf("%s: the text sent as a Discuss turn is a panel review", name)
		}
	}
	if typoPanelPrompt == IndependentReviewPrompt {
		t.Error("the typo text is the current text")
	}
}
