package webui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// (Reproduced in the PR #70 review.) A deep link to an archived Discuss thread is useful for reading its history,
// but it must not offer or accept new work that the agent plane will never read.
func TestArchivedThreadIsReadOnly(t *testing.T) {
	ctx := context.Background()
	store := worklist.NewMemoryStore()
	a := ghItem(1, "Archived discussion")
	a.GitHub.IssueID = 101
	a.ID = worklist.ArchivedID(a)
	a.Meta.CompletedAt = time.Now().UTC()
	a.Thread = []worklist.Message{{ID: "q", Role: worklist.RoleUser, Content: "Earlier question"}, {ID: "r", Role: worklist.RoleAgent, ReplyTo: "q", Content: "Earlier answer"}}
	store.Seed(owner, a)
	pipeline := &recordPipeline{}
	h := New(fakeSessions{&session.User{ID: owner}}, store, pipeline, nil, true, nil)
	page := httptest.NewRecorder()
	h.Thread(page, httptest.NewRequest(http.MethodGet, "/items/thread?id="+url.QueryEscape(a.ID), nil))
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "Earlier answer") {
		t.Fatalf("archive history was not readable: %d", page.Code)
	}
	if strings.Contains(page.Body.String(), `class="zz-chat-form"`) {
		t.Error("archived thread offers the chat composer")
	}
	req := httptest.NewRequest(http.MethodPost, "/items/thread", strings.NewReader(url.Values{"id": {a.ID}, "content": {"Follow-up for the old PR"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	post := httptest.NewRecorder()
	h.ThreadPost(post, req)
	if len(pipeline.turns) != 0 {
		ref := pipeline.turns[0]
		_, found, err := worklist.ReadItem(ctx, store, owner, ref.Item, ref.Turn)
		t.Errorf("post dispatched %d run(s), response %d; agent can load the turn: %v (err=%v)", len(pipeline.turns), post.Code, found, err)
	}
}
