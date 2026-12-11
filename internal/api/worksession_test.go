package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/principal"
	"github.com/jackfrancis/gofer/internal/worklist"
	"github.com/jackfrancis/gofer/internal/worksession"
)

// A session read is bounded as a whole, as encoded: MaxItems members whose stored
// titles run to 400 KiB, items as large, filters with long values, and a thread
// of turns that escape to six times their size still encode within MaxReadBytes, far
// inside the agent plane's 8 MiB cap, and the read still ends with the turn to answer.
func TestSessionReadIsBounded(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	huge := strings.Repeat("<", 400<<10) // "<" encodes as <: six bytes each
	store := worklist.NewMemoryStore()
	var members []worksession.Member
	for i := range worksession.MaxItems {
		it := worklist.WorkItem{ID: fmt.Sprintf("i%02d", i), Type: worklist.TypePullRequest,
			GitHub:  worklist.GitHubRef{Repo: "o/" + strings.Repeat("r", 300), Number: i + 1, IssueID: int64(i + 1), Title: huge, State: "open"},
			Signals: worklist.Signals{Labels: []string{huge}}}
		if i%2 == 0 {
			store.Seed("u1", it) // half stored, half unavailable
		}
		m := worksession.MemberOf(it)
		m.Title = huge // a session stored before titles were cut
		members = append(members, m)
	}
	many := make([]string, 1000)
	for i := range many {
		many[i] = fmt.Sprintf("%04d", i) + strings.Repeat("x", 1000)
	}
	s := worksession.Session{ID: worksession.Key(worksession.Filters{}, members), Items: members, CreatedAt: at, UpdatedAt: at,
		Filters: worksession.Filters{Projects: worksession.Facet{Values: many}, Labels: worksession.Facet{All: true}, Authors: worksession.Facet{Values: many}}}
	for i := range 10 {
		s.Thread = append(s.Thread,
			worklist.Message{ID: fmt.Sprintf("q%d", i), Role: worklist.RoleUser, Content: strings.Repeat("<", 16<<10), At: at},
			worklist.Message{ID: fmt.Sprintf("a%d", i), Role: worklist.RoleAgent, ReplyTo: fmt.Sprintf("q%d", i), Content: huge, Model: huge, At: at})
	}
	s.Thread = append(s.Thread,
		worklist.Message{ID: "small", Role: worklist.RoleUser, Content: "a short question", At: at},
		worklist.Message{ID: "small-a", Role: worklist.RoleAgent, ReplyTo: "small", Content: "a short answer", At: at},
		worklist.Message{ID: "last", Role: worklist.RoleUser, Content: strings.Repeat("<", 16<<10), At: at})
	sessions := worksession.NewMemoryStore()
	if err := sessions.Update(ctx, "u1", s.ID, func(cur *worksession.Session, _ bool) (bool, error) {
		*cur = s
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}

	h := NewSessionHandler(sessions, store)
	req := httptest.NewRequest(http.MethodGet, "/agent/session?id="+s.ID+"&turn=last", nil)
	req = req.WithContext(principal.NewContext(req.Context(), &principal.Principal{ActingUserID: "u1"}))
	rec := httptest.NewRecorder()
	h.Read(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if n := rec.Body.Len(); n > worksession.MaxReadBytes+1<<10 {
		t.Fatalf("the encoded read is %d bytes, over %d", n, worksession.MaxReadBytes)
	}
	var out SessionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	th := out.Read.Session.Thread
	if !out.Found || len(th) == 0 || th[len(th)-1].ID != "last" || len(out.Read.Briefs) != worksession.MaxItems || len(out.Read.Session.Items) != worksession.MaxItems {
		t.Fatalf("the read keeps every member, a brief each, and ends with the turn to answer: found %v, %d turns, %d briefs", out.Found, len(th), len(out.Read.Briefs))
	}
	if len(th) < 3 || th[len(th)-2].ID != "small-a" {
		t.Fatalf("history that fits is kept, got %d turns", len(th))
	}
}
