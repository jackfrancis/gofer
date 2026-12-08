package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// The drafter sends the conversation (never a hidden turn or a notice) and the diff
// as delimited data, asks for JSON, and parses the answer, fenced or not.
func TestReviewDrafter(t *testing.T) {
	var req chatRequest
	answer := "```json\n" + `{"comments":[{"path":" a.go ","line":3,"side":"RIGHT","body":"Rename."}],"general":["Add a test."," "],"excluded":["Naming: m1 and m2 disagree."],"approve":true,"approve_basis":" r1 "}` + "\n```"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		b, _ := json.Marshal(answer)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":` + string(b) + `}}]}`))
	}))
	defer srv.Close()
	d := NewReviewDrafter(Config{Endpoint: srv.URL, Model: "m", Token: "t", Client: srv.Client()})
	in := worklist.DraftInput{
		Item:        worklist.WorkItem{GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Title: "fix", Author: "alice"}},
		ViewerLogin: "octocat",
		History: []worklist.Message{
			{Role: worklist.RoleUser, Content: "review?"},
			{ID: "r1", Role: worklist.RoleAgent, Content: "rename it", Model: "m1", Head: "0123456789abcdef0123456789abcdef01234567", Base: "main"},
			{Role: worklist.RoleAgent, Content: "older answer"},
			{Role: worklist.RoleUser, Content: "hidden aside", Hidden: true},
			{Role: worklist.RoleAgent, Content: "sign in", Notice: worklist.NoticeReconnect},
		},
		Diff:    "### a.go (modified)\n[R3] +x\n",
		Head:    "89abcdef0123456789abcdef0123456789abcdef",
		Base:    "main",
		Current: map[string]bool{"r1": true},
	}
	got, err := d.DraftReview(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Comments) != 1 || got.Comments[0].Path != "a.go" || got.Comments[0].Line != 3 {
		t.Errorf("comments = %+v", got.Comments)
	}
	if !got.Approve || got.ApproveBasis != "r1" {
		t.Errorf("the approval was not parsed with its basis: %v %q", got.Approve, got.ApproveBasis)
	}
	if !strings.Contains(draftSystem, "whether or not \"approve\" is true") {
		t.Error("the drafter is not told to name the recommendation when it declines")
	}
	if len(got.General) != 1 || len(got.Excluded) != 1 {
		t.Errorf("general %v, excluded %v", got.General, got.Excluded)
	}
	if req.ResponseFormat == nil || req.ResponseFormat.Type != "json_object" || req.Messages[0].Content != draftSystem {
		t.Errorf("request = %+v", req)
	}
	prompt := req.Messages[1].Content
	for _, want := range []string{"o/r #1", "[user]: review?", "[assistant id=\"r1\", model m1, read commit 0123456789abcdef0123456789abcdef01234567 against main, current]: rename it", "Base branch (any approval is of the head against this branch): main", "[assistant, read commit unknown]: older answer", "Head commit (the diff below and any approval are of this commit): 89abcdef0123456789abcdef0123456789abcdef", "<<<BEGIN DIFF>>>\n### a.go (modified)\n[R3] +x\n<<<END DIFF>>>", "octocat"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "hidden aside") || strings.Contains(prompt, "sign in") {
		t.Errorf("a hidden turn or notice reached the prompt:\n%s", prompt)
	}
}

// A drafter that declines to approve still names the recommendation it declined
// (an outdated one), so the run can say why: the name never approves by itself.
func TestReviewDrafterKeepsTheRecommendationOfADecline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := json.Marshal(`{"comments":[],"general":[],"excluded":[],"approve":false,"approve_basis":" r1 "}`)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":` + string(b) + `}}]}`))
	}))
	defer srv.Close()
	got, err := NewReviewDrafter(Config{Endpoint: srv.URL, Model: "m", Token: "t", Client: srv.Client()}).DraftReview(context.Background(), worklist.DraftInput{Item: worklist.WorkItem{GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	if got.Approve || got.ApproveBasis != "r1" {
		t.Errorf("approve %v, basis %q; want a decline naming r1", got.Approve, got.ApproveBasis)
	}
}

// A conversation cut short is said to be: the drafter is told earlier turns were left
// out, and that only what it is shown can make a point agreed.
func TestDraftPromptSaysWhenTheConversationIsPartial(t *testing.T) {
	in := worklist.DraftInput{Item: worklist.WorkItem{GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1}}}
	const note = "Only the newest part of the conversation is shown"
	if strings.Contains(draftPrompt(in), note) {
		t.Error("a whole conversation is called partial")
	}
	in.Partial = true
	if !strings.Contains(draftPrompt(in), note) {
		t.Error("a partial conversation is not called partial")
	}
}
