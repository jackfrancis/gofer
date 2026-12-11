package storage

import (
	"fmt"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/worklist"
	"github.com/jackfrancis/gofer/internal/worksession"
)

// The SQLite store keeps a session whole, lists it without its thread, most recently
// active first, drops the least recently active past the bound, and deletes.
func TestWorkSessionStore(t *testing.T) {
	db := open(t, t.TempDir())
	s := db.WorkSessions()
	at := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	f := worksession.Filters{Projects: worksession.Facet{All: true}, Labels: worksession.Facet{All: true}, Authors: worksession.Facet{Values: []string{"marosset"}}}
	members := worksession.Members([]worklist.WorkItem{{ID: "a", GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, IssueID: 1}}})
	fresh := worksession.New(f, members, at)
	id := fresh.ID
	if err := s.Update(ctx, "u1", id, func(sess *worksession.Session, exists bool) (bool, error) {
		if exists {
			t.Fatal("no session yet")
		}
		*sess = fresh
		return true, sess.AppendUser(worklist.Message{ID: "q", Content: "hello", At: at}, worksession.Choice{Model: "m"})
	}); err != nil {
		t.Fatal(err)
	}
	got, found, err := s.Get(ctx, "u1", id)
	if err != nil || !found || len(got.Thread) != 1 || got.Thread[0].Content != "hello" || got.Filters.Authors.Values[0] != "marosset" {
		t.Fatalf("get: %+v %v %v", got, found, err)
	}
	if _, found, _ := s.Get(ctx, "u2", id); found {
		t.Fatal("another owner sees none")
	}
	// A change fn reports as none writes nothing.
	_ = s.Update(ctx, "u1", id, func(sess *worksession.Session, _ bool) (bool, error) {
		sess.Thread = nil
		return false, nil
	})
	if got, _, _ := s.Get(ctx, "u1", id); len(got.Thread) != 1 || got.Choices["q"].Model != "m" {
		t.Fatal("an unchanged update must not write")
	}
	for i := range worksession.MaxSessions {
		other := fmt.Sprintf("%032x", i+1)
		if err := s.Update(ctx, "u1", other, func(sess *worksession.Session, _ bool) (bool, error) {
			sess.UpdatedAt = at.Add(time.Duration(i+1) * time.Minute)
			return true, sess.AppendUser(worklist.Message{ID: "q", Content: "hi"}, worksession.Choice{})
		}); err != nil {
			t.Fatal(err)
		}
	}
	if sums, _ := s.List(ctx, "u1"); len(sums) != worksession.MaxSessions+1 {
		t.Fatalf("Update drops nothing: want %d sessions, got %d", worksession.MaxSessions+1, len(sums))
	}
	// A session whose only turn is taken back is removed.
	last := fmt.Sprintf("%032x", worksession.MaxSessions)
	if err := s.Update(ctx, "u1", last, func(sess *worksession.Session, _ bool) (bool, error) {
		return sess.DropTurn("q"), nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := s.Get(ctx, "u1", last); found {
		t.Fatal("a session left with no turn is removed")
	}
	if err := s.Update(ctx, "u1", last, func(sess *worksession.Session, _ bool) (bool, error) {
		sess.UpdatedAt = at.Add(time.Duration(worksession.MaxSessions) * time.Minute)
		return true, sess.AppendUser(worklist.Message{ID: "q", Content: "hi"}, worksession.Choice{})
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Evict(ctx, "u1", at); err != nil {
		t.Fatal(err)
	}
	sums, err := s.List(ctx, "u1")
	if err != nil || len(sums) != worksession.MaxSessions {
		t.Fatalf("want %d sessions, got %d (%v)", worksession.MaxSessions, len(sums), err)
	}
	if _, found, _ := s.Get(ctx, "u1", id); found {
		t.Fatal("the least recently active session is dropped past the bound")
	}
	if sums[0].ID != fmt.Sprintf("%032x", worksession.MaxSessions) {
		t.Fatalf("most recently active first, got %s", sums[0].ID)
	}
	if err := s.Delete(ctx, "u1", sums[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := s.Get(ctx, "u1", sums[0].ID); found {
		t.Fatal("deleted")
	}
	// The worklist store hands out the same sessions.
	if sums2, _ := db.Worklist().WorkSessions().List(ctx, "u1"); len(sums2) != worksession.MaxSessions-1 {
		t.Fatalf("the worklist's session store is the database's, got %d", len(sums2))
	}
	// A listed summary carries the first message.
	if err := s.Update(ctx, "u3", id, func(sess *worksession.Session, _ bool) (bool, error) {
		*sess = fresh
		return true, sess.AppendUser(worklist.Message{ID: "q", Content: "first words", At: at}, worksession.Choice{})
	}); err != nil {
		t.Fatal(err)
	}
	if sums, _ := s.List(ctx, "u3"); len(sums) != 1 || sums[0].First != "first words" || sums[0].Turns != 1 || len(sums[0].Items) != 1 {
		t.Fatalf("summary: %+v", sums)
	}
}
