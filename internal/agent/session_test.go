package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/api"
	"github.com/jackfrancis/gofer/internal/principal"
	"github.com/jackfrancis/gofer/internal/worklist"
	"github.com/jackfrancis/gofer/internal/worksession"
)

// sessionConverser answers a work session's turn, recording what it was given.
type sessionConverser struct {
	fakeConverser
	gotSession worksession.Session
	gotBriefs  []string
	calls      int
}

func (c *sessionConverser) SessionReply(_ context.Context, s worksession.Session, briefs []string, _ string, history []worklist.Message, userText string, tools worklist.ToolBox) (string, error) {
	c.calls++
	c.gotSession, c.gotBriefs, c.gotUser, c.gotHistory, c.gotTools = s, briefs, userText, history, tools
	return c.reply, nil
}

// A work session run reads its turn's window and a summary of each member through
// the agent plane, and posts its answer there, once: a second run for the answered
// turn calls no model. A member whose ID now holds another GitHub item is marked
// unavailable, never summarized from the item now at its path.
func TestRunSessionThroughPlane(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	store := worklist.NewMemoryStore()
	a := worklist.WorkItem{ID: "a", Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, IssueID: 1, Title: "A", State: "open"}}
	b := worklist.WorkItem{ID: "b", Type: worklist.TypeIssue, GitHub: worklist.GitHubRef{Repo: "o/r", Number: 2, IssueID: 2, Title: "B", State: "open"}}
	members := worksession.Members([]worklist.WorkItem{a, b})
	b.GitHub.IssueID = 99 // the path now holds another GitHub item
	store.Seed("u1", a, b)
	sessions := worksession.NewMemoryStore()
	s := worksession.New(worksession.Filters{Projects: worksession.Facet{Values: []string{"o/r"}}, Labels: worksession.Facet{All: true}, Authors: worksession.Facet{All: true}}, members, at)
	if err := sessions.Update(ctx, "u1", s.ID, func(cur *worksession.Session, _ bool) (bool, error) {
		*cur = s
		_ = cur.AppendUser(worklist.Message{ID: "q1", Content: "earlier", At: at}, worksession.Choice{})
		cur.ApplyReply("q1", worklist.Message{Content: "earlier answer", At: at}, at)
		return true, cur.AppendUser(worklist.Message{ID: "q2", Content: "which first?", Effort: worklist.EffortMax, At: at}, worksession.Choice{Endpoint: "https://e", Model: "m1"})
	}); err != nil {
		t.Fatal(err)
	}
	h := api.NewSessionHandler(sessions, store)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /agent/session", h.Read)
	mux.HandleFunc("POST /agent/session/reply", h.Reply)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(principal.NewContext(r.Context(), &principal.Principal{ActingUserID: "u1"})))
	}))
	defer srv.Close()
	plane := NewPlaneClient(srv.URL, "cred", nil)

	conv := &sessionConverser{fakeConverser: fakeConverser{reply: "Start with A."}}
	p := Params{JobType: JobConverse, GitHubBaseURL: deadGitHub(t), Session: s.ID, Turn: "q2", Converser: conv, Model: "m1"}
	if err := Run(ctx, p, fakeVendor{token: "t"}, plane); err != nil {
		t.Fatal(err)
	}
	if conv.calls != 1 || conv.gotUser != "which first?" || len(conv.gotHistory) != 2 || conv.gotHistory[1].Content != "earlier answer" {
		t.Fatalf("the model gets the turn and its history, got %d calls, %q, %+v", conv.calls, conv.gotUser, conv.gotHistory)
	}
	if len(conv.gotSession.Items) != 2 || len(conv.gotBriefs) != 2 || conv.gotSession.Items[0].Number+conv.gotSession.Items[1].Number != 3 {
		t.Fatalf("both members are named, each with a brief, got %+v / %+v", conv.gotSession.Items, conv.gotBriefs)
	}
	for i, m := range conv.gotSession.Items {
		if m.ID != "" || m.Identity != "" {
			t.Errorf("the run is not sent the web tier's keys, got %+v", m)
		}
		switch b := conv.gotBriefs[i]; m.Number {
		case 1:
			if !strings.Contains(b, `"A"`) || strings.Contains(b, "unavailable") {
				t.Errorf("a is summarized from its stored state: %s", b)
			}
		case 2:
			if !strings.Contains(b, "unavailable") {
				t.Errorf("b now holds another GitHub item, so it is unavailable: %s", b)
			}
		}
	}
	if conv.gotSession.Choices != nil {
		t.Fatal("the run is not handed the web tier's model records")
	}
	if conv.gotTools == nil {
		t.Fatal("the model gets the GitHub tools")
	}
	got, _, _ := sessions.Get(ctx, "u1", s.ID)
	last := got.Thread[len(got.Thread)-1]
	if len(got.Thread) != 4 || last.Role != worklist.RoleAgent || last.ReplyTo != "q2" || last.Content != "Start with A." || last.Model != "m1" {
		t.Fatalf("the answer is stored once, replying to q2, got %+v", got.Thread)
	}
	// A second run for the same turn finds it answered and calls no model.
	if err := Run(ctx, p, fakeVendor{token: "t"}, plane); err != nil {
		t.Fatal(err)
	}
	if conv.calls != 1 {
		t.Fatalf("an answered turn calls no model, got %d calls", conv.calls)
	}
	// A sink that serves no sessions cannot answer one.
	if err := Run(ctx, p, fakeVendor{token: "t"}, &memSink{}); err == nil {
		t.Fatal("a sink without sessions must fail the run")
	}
}
