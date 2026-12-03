package worklist

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// postedTurn is a RoleComment turn recording a comment the owner posted.
func postedTurn(id string, at time.Time) Message {
	return Message{ID: id, Role: RoleComment, Content: "lgtm, thanks", Comment: &PostedComment{URL: "https://github.com/o/r/pull/1#c"}, At: at}
}

// A posted comment is neither a question nor an answer: nothing waits on it, no
// retry or Discuss run picks it, a run cannot answer it, and it never reads as an
// answer whose question a read left out.
func TestPostedCommentAsksNothing(t *testing.T) {
	now := time.Now()
	it := WorkItem{ID: "a", Thread: []Message{
		{ID: "q", Role: RoleUser, Content: "review this", At: now.Add(-time.Hour)},
		{ID: "r", Role: RoleAgent, ReplyTo: "q", Content: "looks fine", At: now.Add(-time.Hour)},
		postedTurn("c", now),
	}}
	if it.ReplyPending(now, StaleAfter(time.Minute)) || it.ReplyStalled(now.Add(time.Hour), StaleAfter(time.Minute)) {
		t.Error("a posted comment waits for a reply")
	}
	if i, ok := it.LastUserTurn(); !ok || it.TurnKey(i) != "q" {
		t.Errorf("LastUserTurn = %d %v", i, ok)
	}
	if _, ok := it.RetryableTurn(now.Add(time.Hour), StaleAfter(time.Minute)); ok {
		t.Error("a posted comment is retryable")
	}
	if !it.HasDiscussion() {
		t.Error("the answered review no longer counts")
	}
	if changed, _ := AppendReply(&it, "c", Message{ID: "x", Content: "answering a comment", At: now}); changed {
		t.Error("a run answered a posted comment")
	}
	win := it
	win.Thread[2].Omitted = true // as a read that left turns out before it marks it
	if got := win.Unpaired(len(win.Thread)); len(got) != 0 {
		t.Errorf("Unpaired = %v", got)
	}
	if w := ThreadWindow(it, LatestUserTurn, MaxItemBytes); len(w.Thread) != 2 || w.Thread[0].ID != "q" {
		t.Errorf("a Discuss read for the latest question = %+v", w.Thread)
	}
	if w := ThreadWindow(it, "", MaxItemBytes); len(w.Thread) != 3 || w.Thread[2].Role != RoleComment || w.Thread[2].Comment == nil {
		t.Errorf("research reads %+v", w.Thread)
	}
}

// A later question's read holds the comment before it, as the owner's word.
func TestPostedCommentInAQuestionsRead(t *testing.T) {
	now := time.Now()
	it := WorkItem{ID: "a", Thread: []Message{postedTurn("c", now), {ID: "q", Role: RoleUser, Content: "and now?", At: now}}}
	w := ThreadWindow(it, "q", MaxItemBytes)
	if len(w.Thread) != 2 || w.Thread[0].Role != RoleComment {
		t.Fatalf("read = %+v", w.Thread)
	}
}

// A run's reply can never carry a posted comment's record.
func TestAppendReplyDropsAPostedComment(t *testing.T) {
	it := WorkItem{ID: "a", Thread: []Message{{ID: "q", Role: RoleUser, Content: "q", At: t0}}}
	if changed, err := AppendReply(&it, "q", Message{ID: "r", Role: RoleComment, Content: "a", Comment: &PostedComment{Approved: true}, At: t3}); err != nil || !changed {
		t.Fatalf("append = %v %v", changed, err)
	}
	if r := it.Thread[1]; r.Role != RoleAgent || r.Comment != nil {
		t.Errorf("reply = %+v", r)
	}
}

// pendingTurn is a comment being posted to o/r#1.
func pendingTurn(id string, at time.Time) Message {
	return Message{ID: id, Role: RoleComment, Content: "lgtm", Comment: &PostedComment{Pending: true, Repo: "o/r", Number: 1}, At: at}
}

// failingStore fails every write.
type failingStore struct{ *MemoryStore }

func (failingStore) Update(context.Context, string, func([]WorkItem) ([]WorkItem, error)) error {
	return errors.New("store unavailable")
}

// AppendComment stores only a pending RoleComment turn with an ID, recording its
// destination, on an item on the radar that still names it.
func TestAppendComment(t *testing.T) {
	store := NewMemoryStore()
	at := func(id, repo string, n int) WorkItem {
		return WorkItem{ID: id, GitHub: GitHubRef{Repo: repo, Number: n, State: "open"}}
	}
	hidden := at("h", "o/r", 2)
	hidden.Meta.HiddenAt = time.Now()
	closed := at("x", "o/r", 3)
	closed.GitHub.State, closed.Meta.CompletedAt = "closed", time.Now()
	store.Seed("o", at("a", "o/r", 1), hidden, closed)
	ctx := context.Background()
	dest := CommentDestination{Repo: "O/R", Number: 1}
	msg := pendingTurn("c", t0)
	msg.Comment.Repo, msg.Comment.Number = "", 0
	if ok, err := AppendComment(ctx, store, "o", "a", dest, msg); !ok || err != nil {
		t.Fatalf("append = %v %v", ok, err)
	}
	for name, tc := range map[string]struct {
		id   string
		dest CommentDestination
		msg  Message
		own  string
	}{
		"a hidden item":  {"h", CommentDestination{Repo: "o/r", Number: 2}, pendingTurn("c2", t0), "o"},
		"a closed item":  {"x", CommentDestination{Repo: "o/r", Number: 3}, pendingTurn("c3", t0), "o"},
		"a question":     {"a", dest, Message{ID: "u", Role: RoleUser, Content: "q"}, "o"},
		"a settled turn": {"a", dest, postedTurn("s", t0), "o"},
		"no ID":          {"a", dest, Message{Role: RoleComment, Content: "x", Comment: &PostedComment{Pending: true}}, "o"},
		"another owner":  {"a", dest, pendingTurn("c4", t0), "other"},
		"another repo":   {"a", CommentDestination{Repo: "new/project", Number: 1}, pendingTurn("c5", t0), "o"},
		"another number": {"a", CommentDestination{Repo: "o/r", Number: 10}, pendingTurn("c6", t0), "o"},
		"no destination": {"a", CommentDestination{}, pendingTurn("c7", t0), "o"},
	} {
		if ok, _ := AppendComment(ctx, store, tc.own, tc.id, tc.dest, tc.msg); ok {
			t.Errorf("%s: stored", name)
		}
	}
	it, _, _ := store.Get(ctx, "o", "a")
	if len(it.Thread) != 1 || it.Thread[0].ID != "c" || it.Thread[0].Comment.Repo != "O/R" || it.Thread[0].Comment.Number != 1 {
		t.Errorf("thread = %+v %+v", it.Thread, it.Thread[0].Comment)
	}
}

// A pending comment is replaced by a new turn at the end of the thread, after the
// turns written meanwhile, carrying the destination the pending turn recorded, while
// the item still names it (hidden since or not); otherwise it is removed.
func TestSettleComment(t *testing.T) {
	ctx := context.Background()
	seed := func() *MemoryStore {
		store := NewMemoryStore()
		store.Seed("o", WorkItem{ID: "a", GitHub: GitHubRef{Repo: "o/r", Number: 1}, Thread: []Message{
			pendingTurn("c", t0), {ID: "q", Role: RoleUser, Content: "meanwhile", At: t2},
		}})
		return store
	}
	store := seed()
	_ = store.Update(ctx, "o", func(cur []WorkItem) ([]WorkItem, error) {
		cur[0].Meta.HiddenAt = t2 // hidden while the comment was on its way
		return cur, nil
	})
	if ok, err := SettleComment(ctx, store, "o", "a", "c", PostedComment{Pending: true, URL: "u", Approve: true, Approved: true, Repo: "x/y", Number: 9}, t3); !ok || err != nil {
		t.Fatalf("settle = %v %v", ok, err)
	}
	it, _, _ := store.Get(ctx, "o", "a")
	if len(it.Thread) != 2 || it.Thread[0].ID != "q" {
		t.Fatalf("thread = %+v", it.Thread)
	}
	got := it.Thread[1]
	if got.ID == "c" || got.ID == "" || got.Content != "lgtm" || !got.At.Equal(t3) || got.Comment.Pending || got.Comment.URL != "u" ||
		!got.Comment.Approved || got.Comment.Repo != "o/r" || got.Comment.Number != 1 {
		t.Fatalf("settled = %+v %+v", got, got.Comment)
	}
	if ok, _ := SettleComment(ctx, store, "o", "a", "c", PostedComment{}, t3); ok {
		t.Error("a settled comment settled again")
	}

	store = seed()
	_ = store.Update(ctx, "o", func(cur []WorkItem) ([]WorkItem, error) {
		cur[0].GitHub.Repo, cur[0].GitHub.Number = "new/project", 10
		return cur, nil
	})
	if ok, _ := SettleComment(ctx, store, "o", "a", "c", PostedComment{URL: "u"}, t3); ok {
		t.Error("a comment was recorded on an item that names another pull request")
	}
	if it, _, _ := store.Get(ctx, "o", "a"); len(it.Thread) != 1 || it.Thread[0].ID != "q" {
		t.Errorf("the pending turn stays on the moved item: %+v", it.Thread)
	}
}

// A comment GitHub did not take is removed; one already gone counts as removed; a
// toggled one is not removed, which would move the visibility revision back; and a
// failed write says so.
func TestDropPendingComment(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	toggled := pendingTurn("t", t0)
	toggled.HiddenRev = 1
	settled := postedTurn("s", t0)
	store.Seed("o", WorkItem{ID: "a", Thread: []Message{pendingTurn("c", t0), toggled, settled}})
	if gone, err := DropPendingComment(ctx, store, "o", "a", "c"); !gone || err != nil {
		t.Fatalf("drop = %v %v", gone, err)
	}
	if gone, err := DropPendingComment(ctx, store, "o", "a", "c"); !gone || err != nil {
		t.Errorf("an absent turn = %v %v", gone, err)
	}
	if gone, err := DropPendingComment(ctx, store, "o", "a", "t"); gone || err != nil {
		t.Errorf("a toggled turn = %v %v", gone, err)
	}
	if gone, err := DropPendingComment(ctx, failingStore{store}, "o", "a", "t"); gone || err == nil {
		t.Errorf("a failed write = %v %v", gone, err)
	}
	if it, _, _ := store.Get(ctx, "o", "a"); len(it.Thread) != 2 || it.Thread[0].ID != "t" || it.Thread[1].ID != "s" || it.VisibilityRev() != 1 {
		t.Errorf("thread = %+v", it.Thread)
	}
}

// A pending comment is in flight for its window; no model read ever holds it, so
// research and drafts are judged by the settled turn that replaces it.
func TestPendingCommentWithheldFromModels(t *testing.T) {
	now := time.Now()
	it := WorkItem{Thread: []Message{pendingTurn("c", now.Add(-time.Minute)), postedTurn("s", now)}}
	if !it.CommentInFlight(0, now, 5*time.Minute) || it.CommentInFlight(0, now, 30*time.Second) || it.CommentInFlight(1, now, time.Hour) || it.CommentInFlight(5, now, time.Hour) {
		t.Error("CommentInFlight")
	}
	q := Message{ID: "q", Role: RoleUser, Content: "and?", At: now}
	th := WorkItem{ID: "a", GitHub: GitHubRef{Repo: "o/r", Number: 1}, Thread: []Message{pendingTurn("c", now), q}}
	for name, w := range map[string]WorkItem{"Discuss": ThreadWindow(th, "q", MaxItemBytes), "research": ThreadWindow(th, "", MaxItemBytes)} {
		if len(w.Thread) != 1 || w.Thread[0].ID != "q" || w.Thread[0].Omitted {
			t.Errorf("%s read = %+v", name, w.Thread)
		}
	}
	if ResearchStale(WorkItem{GitHub: GitHubRef{State: "open"}, Thread: []Message{pendingTurn("c", now)}}) {
		t.Error("a thread of only a pending comment has something to research")
	}
}

// Research that read the thread while a comment was pending is stale once it
// settles, though it never read the pending turn.
func TestSettledCommentMakesResearchStale(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	item := WorkItem{ID: "a", GitHub: GitHubRef{Repo: "o/r", Number: 1, State: "open"}, Thread: []Message{
		{ID: "q", Role: RoleUser, Content: "q", At: t0}, {ID: "r", Role: RoleAgent, ReplyTo: "q", Content: "r", At: t0},
		pendingTurn("c", t1),
	}}
	item.Signals.Research = &ResearchAdjustment{Relevance: 1, Impact: 1, Engagement: 1, Urgency: 1, AppliedAt: t2, Turns: []string{"q", "r"}}
	if ResearchStale(item) {
		t.Fatal("research is stale over a pending comment it could not read")
	}
	store.Seed("o", item)
	if ok, _ := SettleComment(ctx, store, "o", "a", "c", PostedComment{Approve: true, Approved: true}, t3); !ok {
		t.Fatal("settle")
	}
	settled, _, _ := store.Get(ctx, "o", "a")
	if !ResearchStale(settled) {
		t.Error("research that read the thread before the comment settled is not stale")
	}
}

// A draft offered while a comment was pending is not redundant once the comment
// settles; one the comment was refused for still is.
func TestSettledCommentAfterADraft(t *testing.T) {
	ctx := context.Background()
	base := draftPR(
		Message{ID: "q0", Role: RoleUser, Content: "leave out the rename"},
		Message{ID: "d1", Role: RoleUser, Kind: KindDraftReviewRequest, Content: "draft", At: t1, ReadRevKnown: true},
		Message{ID: "a1", ReplyTo: "d1", Role: RoleAgent, Content: "drafted", Draft: pinned("x")},
	)
	base.Thread = append(base.Thread, pendingTurn("c", t3))
	if !base.RedraftRedundant() {
		t.Fatal("a pending comment made a redraft worthwhile")
	}
	for name, settle := range map[string]bool{"settled": true, "refused": false} {
		store := NewMemoryStore()
		store.Seed("o", base)
		if settle {
			_, _ = SettleComment(ctx, store, "o", base.ID, "c", PostedComment{}, t3)
		} else {
			_, _ = DropPendingComment(ctx, store, "o", base.ID, "c")
		}
		got, _, _ := store.Get(ctx, "o", base.ID)
		if got.RedraftRedundant() == settle {
			t.Errorf("%s: RedraftRedundant = %v", name, got.RedraftRedundant())
		}
	}
}

// A model reads a posted comment as the owner's words, said on the GitHub item it
// went to, saying so when that is not this item, with what became of the approval.
func TestPostedCommentText(t *testing.T) {
	m := postedTurn("c", t0)
	m.Comment.Repo, m.Comment.Number = "o/r", 1
	got := PostedCommentText(m, "O/R", 1)
	if !strings.Contains(got, "I posted this comment on GitHub, on o/r#1.") || !strings.Contains(got, "not a question for you") || !strings.HasSuffix(got, "lgtm, thanks") {
		t.Errorf("text = %q", got)
	}
	m.Comment = &PostedComment{Repo: "o/r", Number: 1, Unknown: true, Approve: true, ApproveUnknown: true, Commit: "abc"}
	got = PostedCommentText(m, "o/r", 1)
	for _, want := range []string{"may not have posted", "tried to approve o/r#1", "may or may not be approved", "at commit abc"} {
		if !strings.Contains(got, want) {
			t.Errorf("text lacks %q: %q", want, got)
		}
	}
	main := PostedCommentText(Message{Content: "x", Comment: &PostedComment{Repo: "o/r", Number: 1, Approve: true, Approved: true, Commit: "abc", Base: "main"}}, "o/r", 1)
	release := PostedCommentText(Message{Content: "x", Comment: &PostedComment{Repo: "o/r", Number: 1, Approve: true, Approved: true, Commit: "abc", Base: "release"}}, "o/r", 1)
	if !strings.Contains(main, "at commit abc against base branch main.") || main == release {
		t.Errorf("approvals of one head against two bases read %q and %q", main, release)
	}
	m.Comment = &PostedComment{Repo: "o/r", Number: 1, Approve: true, Approved: true}
	got = PostedCommentText(m, "new/project", 10)
	if !strings.Contains(got, "on o/r#1, a different GitHub item from the one this conversation is now about") || !strings.Contains(got, "I then approved o/r#1.") {
		t.Errorf("text for a moved item = %q", got)
	}
	m.Comment = &PostedComment{Pending: true, Approve: true}
	if got := PostedCommentText(m, "o/r", 1); !strings.Contains(got, "may not have posted") || strings.Contains(got, "approved") {
		t.Errorf("pending text = %q", got)
	}
}
