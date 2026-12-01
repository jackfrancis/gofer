package worklist

import (
	"context"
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
	if it.ReplyPending(now, time.Minute) || it.ReplyStalled(now.Add(time.Hour), time.Minute) {
		t.Error("a posted comment waits for a reply")
	}
	if i, ok := it.LastUserTurn(); !ok || it.TurnKey(i) != "q" {
		t.Errorf("LastUserTurn = %d %v", i, ok)
	}
	if _, ok := it.RetryableTurn(now.Add(time.Hour), time.Minute); ok {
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

// AppendComment stores only a RoleComment turn with an ID, on any of the owner's
// items (hidden ones included) that still names the comment's destination.
func TestAppendComment(t *testing.T) {
	store := NewMemoryStore()
	at := func(id, repo string, n int) WorkItem {
		return WorkItem{ID: id, GitHub: GitHubRef{Repo: repo, Number: n}}
	}
	hidden := at("h", "o/r", 2)
	hidden.Meta.HiddenAt = time.Now()
	store.Seed("o", at("a", "o/r", 1), hidden)
	ctx := context.Background()
	dest := CommentDestination{Repo: "O/R", Number: 1}
	if ok, err := AppendComment(ctx, store, "o", "a", dest, postedTurn("c", t0)); !ok || err != nil {
		t.Fatalf("append = %v %v", ok, err)
	}
	if ok, _ := AppendComment(ctx, store, "o", "h", CommentDestination{Repo: "o/r", Number: 2}, postedTurn("c2", t0)); !ok {
		t.Error("a hidden item's comment was not recorded")
	}
	for name, tc := range map[string]struct {
		dest CommentDestination
		msg  Message
		own  string
	}{
		"a question":     {dest, Message{ID: "u", Role: RoleUser, Content: "q"}, "o"},
		"no ID":          {dest, Message{Role: RoleComment, Content: "x"}, "o"},
		"another owner":  {dest, postedTurn("c3", t0), "other"},
		"another repo":   {CommentDestination{Repo: "new/project", Number: 1}, postedTurn("c4", t0), "o"},
		"another number": {CommentDestination{Repo: "o/r", Number: 10}, postedTurn("c5", t0), "o"},
		"no destination": {CommentDestination{}, postedTurn("c6", t0), "o"},
	} {
		if ok, _ := AppendComment(ctx, store, tc.own, "a", tc.dest, tc.msg); ok {
			t.Errorf("%s: stored", name)
		}
	}
	it, _, _ := store.Get(ctx, "o", "a")
	if len(it.Thread) != 1 || it.Thread[0].ID != "c" {
		t.Errorf("thread = %+v", it.Thread)
	}
}

// pendingTurn is a comment being posted.
func pendingTurn(id string, at time.Time) Message {
	return Message{ID: id, Role: RoleComment, Content: "lgtm", Comment: &PostedComment{Pending: true}, At: at}
}

// A pending comment is settled with its outcome, keeping the turns written after it,
// only while the item still names its destination; otherwise it is removed.
func TestSettleComment(t *testing.T) {
	ctx := context.Background()
	dest := CommentDestination{Repo: "o/r", Number: 1}
	seed := func() *MemoryStore {
		store := NewMemoryStore()
		store.Seed("o", WorkItem{ID: "a", GitHub: GitHubRef{Repo: "o/r", Number: 1}, Thread: []Message{
			pendingTurn("c", t0), {ID: "q", Role: RoleUser, Content: "meanwhile", At: t2},
		}})
		return store
	}
	store := seed()
	if ok, err := SettleComment(ctx, store, "o", "a", "c", dest, PostedComment{Pending: true, URL: "u", Approve: true, Approved: true}); !ok || err != nil {
		t.Fatalf("settle = %v %v", ok, err)
	}
	it, _, _ := store.Get(ctx, "o", "a")
	if len(it.Thread) != 2 || it.Thread[0].Comment.Pending || it.Thread[0].Comment.URL != "u" || !it.Thread[0].Comment.Approved || it.Thread[1].ID != "q" {
		t.Fatalf("thread = %+v", it.Thread)
	}
	if ok, _ := SettleComment(ctx, store, "o", "a", "c", dest, PostedComment{}); ok {
		t.Error("a settled comment settled again")
	}

	store = seed()
	_ = store.Update(ctx, "o", func(cur []WorkItem) ([]WorkItem, error) {
		cur[0].GitHub.Repo, cur[0].GitHub.Number = "new/project", 10
		return cur, nil
	})
	if ok, _ := SettleComment(ctx, store, "o", "a", "c", dest, PostedComment{URL: "u"}); ok {
		t.Error("a comment was recorded on an item that names another pull request")
	}
	if it, _, _ := store.Get(ctx, "o", "a"); len(it.Thread) != 1 || it.Thread[0].ID != "q" {
		t.Errorf("the pending turn stays on the moved item: %+v", it.Thread)
	}
}

// A comment GitHub did not take is removed, unless the owner toggled it, which
// removing would move the visibility revision back.
func TestDropPendingComment(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	toggled := pendingTurn("t", t0)
	toggled.HiddenRev = 1
	settled := postedTurn("s", t0)
	store.Seed("o", WorkItem{ID: "a", Thread: []Message{pendingTurn("c", t0), toggled, settled}})
	if ok, err := DropPendingComment(ctx, store, "o", "a", "c"); !ok || err != nil {
		t.Fatalf("drop = %v %v", ok, err)
	}
	for _, key := range []string{"t", "s", "missing"} {
		if ok, _ := DropPendingComment(ctx, store, "o", "a", key); ok {
			t.Errorf("dropped %s", key)
		}
	}
	if it, _, _ := store.Get(ctx, "o", "a"); len(it.Thread) != 2 || it.Thread[0].ID != "t" || it.Thread[1].ID != "s" || it.VisibilityRev() != 1 {
		t.Errorf("thread = %+v", it.Thread)
	}
}

// A pending comment is in flight for its window, then reads as interrupted; a
// model reads either as possibly not posted, and no approval outcome is claimed.
func TestPendingComment(t *testing.T) {
	now := time.Now()
	it := WorkItem{Thread: []Message{pendingTurn("c", now.Add(-time.Minute)), postedTurn("s", now)}}
	if !it.CommentInFlight(0, now, 5*time.Minute) || it.CommentInFlight(0, now, 30*time.Second) || it.CommentInFlight(1, now, time.Hour) || it.CommentInFlight(5, now, time.Hour) {
		t.Error("CommentInFlight")
	}
	m := pendingTurn("c", now)
	m.Comment.Approve = true
	if got := PostedCommentText(m); !strings.Contains(got, "may not have posted") || strings.Contains(got, "approve") {
		t.Errorf("text = %q", got)
	}
}

// A model reads a posted comment as the owner's words, said on GitHub, with what
// became of the approval.
func TestPostedCommentText(t *testing.T) {
	m := postedTurn("c", t0)
	if got := PostedCommentText(m); !strings.Contains(got, "I posted this comment") || !strings.Contains(got, "not a question for you") || !strings.HasSuffix(got, "lgtm, thanks") {
		t.Errorf("text = %q", got)
	}
	m.Comment = &PostedComment{Unknown: true, Approve: true, ApproveUnknown: true, Commit: "abc"}
	got := PostedCommentText(m)
	for _, want := range []string{"may not have posted", "may or may not be approved", "at commit abc"} {
		if !strings.Contains(got, want) {
			t.Errorf("text lacks %q: %q", want, got)
		}
	}
	m.Comment = &PostedComment{Approve: true, Approved: true}
	if got := PostedCommentText(m); !strings.Contains(got, "I then approved the pull request.") {
		t.Errorf("text = %q", got)
	}
}
