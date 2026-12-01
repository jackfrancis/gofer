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

// AppendComment stores only a RoleComment turn, on any of the owner's items, hidden
// ones included.
func TestAppendComment(t *testing.T) {
	store := NewMemoryStore()
	hidden := WorkItem{ID: "h", Meta: Metadata{HiddenAt: time.Now()}}
	store.Seed("o", WorkItem{ID: "a"}, hidden)
	ctx := context.Background()
	if ok, err := AppendComment(ctx, store, "o", "a", postedTurn("c", t0)); !ok || err != nil {
		t.Fatalf("append = %v %v", ok, err)
	}
	if ok, _ := AppendComment(ctx, store, "o", "h", postedTurn("c2", t0)); !ok {
		t.Error("a hidden item's comment was not recorded")
	}
	if ok, _ := AppendComment(ctx, store, "o", "a", Message{ID: "u", Role: RoleUser, Content: "q"}); ok {
		t.Error("AppendComment stored a question")
	}
	if ok, _ := AppendComment(ctx, store, "other", "a", postedTurn("c3", t0)); ok {
		t.Error("another owner's item took the comment")
	}
	it, _, _ := store.Get(ctx, "o", "a")
	if len(it.Thread) != 1 || it.Thread[0].ID != "c" {
		t.Errorf("thread = %+v", it.Thread)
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
