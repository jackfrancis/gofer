package worksession

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/worklist"
)

var t0 = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

func pr(id string, issue int64, title string) worklist.WorkItem {
	return worklist.WorkItem{ID: id, Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{Repo: "o/r", Number: int(issue), Title: title, IssueID: issue}}
}

// The key names the filters and the items, in no order: a title change keeps it, and
// so does another spelling of the same search; another item, another search or another
// filter does not.
func TestKey(t *testing.T) {
	a, b := pr("a", 1, "Alpha"), pr("b", 2, "Beta")
	f := Filters{Projects: Facet{Values: []string{"o/r", "o/q", "o/r"}}, Labels: Facet{All: true}, Authors: Facet{All: true}, Search: " CAPZ "}
	k := Key(f, Members([]worklist.WorkItem{a, b}))
	if !ValidID(k) {
		t.Fatalf("key %q has the wrong shape", k)
	}
	renamed := b
	renamed.GitHub.Title = "Beta, renamed"
	same := Filters{Projects: Facet{Values: []string{"o/q", "o/r"}}, Labels: Facet{All: true}, Authors: Facet{All: true}, Search: "capz"}
	if Key(same, Members([]worklist.WorkItem{renamed, a})) != k {
		t.Fatal("order, a title change and the search's spelling must not change the key")
	}
	other := b
	other.GitHub.IssueID = 99 // another GitHub item at the same path
	for name, k2 := range map[string]string{
		"another item":   Key(f, Members([]worklist.WorkItem{a})),
		"a reused path":  Key(f, Members([]worklist.WorkItem{a, other})),
		"another search": Key(Filters{Projects: f.Projects, Labels: f.Labels, Authors: f.Authors}, Members([]worklist.WorkItem{a, b})),
		"another filter": Key(Filters{Projects: Facet{All: true}, Labels: f.Labels, Authors: f.Authors, Search: "capz"}, Members([]worklist.WorkItem{a, b})),
		"no label":       Key(Filters{Projects: f.Projects, Labels: Facet{None: true}, Authors: f.Authors, Search: "capz"}, Members([]worklist.WorkItem{a, b})),
	} {
		if k2 == k {
			t.Errorf("%s must change the key", name)
		}
	}
	if !MatchesSearch("Add CAPZ jobs", "capz") || MatchesSearch("Bump prow", "capz") || !MatchesSearch("anything", "") {
		t.Fatal("the search is a case-insensitive substring of the title")
	}
	if n := NormalizeSearch(strings.Repeat("é", MaxSearchBytes)); len(n) > MaxSearchBytes || !strings.HasPrefix(strings.Repeat("é", MaxSearchBytes), n) {
		t.Fatalf("a long search is cut on a rune boundary, got %d bytes", len(n))
	}
}

// A turn keeps one answer; a notice says a run ended without one; the window holds
// the turn and the history before it; a dropped turn is gone only while unanswered.
func TestThread(t *testing.T) {
	s := New(Filters{Projects: Facet{All: true}, Labels: Facet{All: true}, Authors: Facet{All: true}}, Members([]worklist.WorkItem{pr("a", 1, "A")}), t0)
	q1 := worklist.Message{ID: "q1", Content: "first", At: t0}
	q2 := worklist.Message{ID: "q2", Content: "second", At: t0.Add(time.Minute)}
	if err := s.AppendUser(q1); err != nil {
		t.Fatal(err)
	}
	if m, ok := s.Unanswered(); !ok || m.ID != "q1" {
		t.Fatalf("q1 awaits an answer, got %v %v", m, ok)
	}
	if !s.ApplyReply("q1", worklist.Message{Content: "one", At: t0}, t0) || s.ApplyReply("q1", worklist.Message{Content: "two", At: t0}, t0) {
		t.Fatal("the first answer is kept, a second dropped")
	}
	if s.ApplyReply("missing", worklist.Message{Content: "x"}, t0) {
		t.Fatal("a reply to a turn that is not there is dropped")
	}
	_ = s.AppendUser(q2)
	target, history, ok := s.Window("q2")
	if !ok || target.ID != "q2" || len(history) != 2 || history[0].ID != "q1" || history[1].Content != "one" {
		t.Fatalf("the window is q2 and what came before, got %+v %+v", target, history)
	}
	if _, _, ok := s.Window("q1"); ok {
		t.Fatal("an answered turn has no window")
	}
	if !s.ApplyReply("q2", worklist.Message{Content: "sign in", Notice: worklist.NoticeReconnect}, t0) {
		t.Fatal("a notice is stored")
	}
	if _, ok := s.Unanswered(); ok {
		t.Fatal("a turn a notice ended awaits nothing")
	}
	if s.DropTurn("q1") || s.DropTurn("q2") {
		t.Fatal("an answered or noticed turn is never dropped")
	}
	q3 := worklist.Message{ID: "q3", Content: "third"}
	_ = s.AppendUser(q3)
	if !s.DropTurn("q3") || len(s.Thread) != 4 {
		t.Fatalf("an unanswered turn is dropped, got %d turns", len(s.Thread))
	}
	if sum := s.Summary(); sum.First != "first" || sum.Turns != 4 {
		t.Fatalf("the summary names the first message, got %+v", sum)
	}
	for len(s.Thread) < MaxTurns {
		s.Thread = append(s.Thread, worklist.Message{Role: worklist.RoleUser})
	}
	if err := s.AppendUser(worklist.Message{Content: "more"}); err != ErrFull {
		t.Fatalf("a full thread refuses more, got %v", err)
	}
}

// The memory store keeps MaxSessions per owner, dropping the least recently active,
// and never the one just started.
func TestMemoryStoreEvicts(t *testing.T) {
	ctx := context.Background()
	m := NewMemoryStore()
	put := func(id string, at time.Time) {
		if err := m.Update(ctx, "u", id, func(s *Session, exists bool) (bool, error) {
			s.CreatedAt, s.UpdatedAt = at, at
			return true, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range MaxSessions {
		put(fmt.Sprintf("s%03d", i), t0.Add(time.Duration(i)*time.Minute))
	}
	put("old", t0.Add(-time.Hour)) // started last, though dated earliest
	sums, _ := m.List(ctx, "u")
	if len(sums) != MaxSessions {
		t.Fatalf("want %d sessions, got %d", MaxSessions, len(sums))
	}
	if _, ok, _ := m.Get(ctx, "u", "s000"); ok {
		t.Fatal("the least recently active other session is dropped")
	}
	if _, ok, _ := m.Get(ctx, "u", "old"); !ok {
		t.Fatal("the session just started is kept")
	}
	if sums[0].ID != fmt.Sprintf("s%03d", MaxSessions-1) {
		t.Fatalf("most recently active first, got %s", sums[0].ID)
	}
	if other, _ := m.List(ctx, "v"); len(other) != 0 {
		t.Fatal("sessions are the owner's own")
	}
}
