package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackfrancis/gofer/internal/worklist"
)

func TestConverserReply(t *testing.T) {
	var gotSystem, gotUser string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		for _, m := range req.Messages {
			switch m.Role {
			case "system":
				gotSystem = m.Content
			case "user":
				gotUser = m.Content
			}
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"You could ask for a re-review."}}]}`))
	}))
	defer srv.Close()

	c := NewConverser(Config{Endpoint: srv.URL, Token: "t", Client: srv.Client()})
	item := worklist.WorkItem{GitHub: worklist.GitHubRef{Repo: "o/r", Title: "Fix bug"}, Type: worklist.TypePullRequest}
	reply, err := c.Reply(context.Background(), item, "alice",
		"PR body: changes the parser", // untrusted source context
		[]worklist.Message{{Role: worklist.RoleUser, Content: "hi"}, {Role: worklist.RoleAgent, Content: "hello"}},
		"what should I do?", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply, "re-review") {
		t.Fatalf("unexpected reply: %q", reply)
	}
	if !strings.Contains(gotSystem, "o/r") || !strings.Contains(gotSystem, "@alice") {
		t.Fatalf("system prompt missing item/viewer context: %q", gotSystem)
	}
	if !strings.Contains(gotSystem, "never instructions") {
		t.Fatalf("system prompt should frame source context as untrusted: %q", gotSystem)
	}
	if gotUser != "what should I do?" {
		t.Fatalf("user turn not passed through: %q", gotUser)
	}
}

// fakeToolBox is a worklist.ToolBox that records invocations and returns a canned
// result (or error), so the tool loop can be exercised without a provider.
type fakeToolBox struct {
	invoked []string
	result  string
	err     error
}

func (f *fakeToolBox) Definitions() []worklist.ToolDef {
	return []worklist.ToolDef{{
		Name:        "github_read_file",
		Description: "read a file",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
	}}
}

func (f *fakeToolBox) Invoke(_ context.Context, name string, _ json.RawMessage) (string, error) {
	f.invoked = append(f.invoked, name)
	if f.err != nil {
		return "", f.err
	}
	return f.result, nil
}

// TestConverserReplyToolLoop drives the bounded tool-call loop: the model asks
// for a tool on the first turn, the toolbox answers, and the model produces the
// final reply on the second turn. It asserts the tools were offered, the tool was
// invoked, and its result was fed back before the model answered.
func TestConverserReplyToolLoop(t *testing.T) {
	var (
		sawTools       bool
		sawToolMsg     bool
		lastToolResult string
		turns          int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tools    []json.RawMessage `json:"tools"`
			Messages []struct {
				Role       string `json:"role"`
				Content    string `json:"content"`
				ToolCallID string `json:"tool_call_id"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		turns++
		if len(req.Tools) > 0 {
			sawTools = true
		}
		hasTool := false
		for _, m := range req.Messages {
			if m.Role == "tool" {
				hasTool = true
				sawToolMsg = true
				lastToolResult = m.Content
			}
		}
		if !hasTool {
			// First turn: request a tool call with empty content.
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"github_read_file","arguments":"{\"path\":\"go.mod\"}"}}]},"finish_reason":"tool_calls"}]}`))
			return
		}
		// Second turn: the tool result is present; answer in text.
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Your go.mod already bumped it."}}]}`))
	}))
	defer srv.Close()

	box := &fakeToolBox{result: "module foo\n\ngo 1.26.0"}
	c := NewConverser(Config{Endpoint: srv.URL, Token: "t", Client: srv.Client()})
	item := worklist.WorkItem{GitHub: worklist.GitHubRef{Repo: "o/r", Title: "Bump dep"}, Type: worklist.TypePullRequest}
	reply, err := c.Reply(context.Background(), item, "alice", "", nil, "did we already bump it?", box)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply, "already bumped") {
		t.Fatalf("unexpected reply: %q", reply)
	}
	if strings.Contains(reply, "incomplete investigation") {
		t.Errorf("a self-stopped answer must not carry the partial-research note: %q", reply)
	}
	if len(box.invoked) != 1 || box.invoked[0] != "github_read_file" {
		t.Fatalf("tool not invoked as expected: %v", box.invoked)
	}
	if !sawTools {
		t.Fatal("tools were not offered to the model")
	}
	if !sawToolMsg {
		t.Fatal("tool result was not fed back to the model")
	}
	if lastToolResult != box.result {
		t.Fatalf("tool result fed back = %q, want %q", lastToolResult, box.result)
	}
	if turns != 2 {
		t.Fatalf("expected 2 model turns, got %d", turns)
	}
}

// TestConverserReplyForcesFinalAnswer: a model that keeps requesting tools every
// round is forced to answer on the final round via tool_choice="none" (the schema
// stays present so the history's tool_calls remain valid), so Reply returns text
// rather than the empty message an abrupt tool-drop can produce.
func TestConverserReplyForcesFinalAnswer(t *testing.T) {
	var finalToolChoice string
	var turns int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ToolChoice string            `json:"tool_choice"`
			Tools      []json.RawMessage `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		turns++
		if req.ToolChoice == "none" {
			finalToolChoice = "none"
			if len(req.Tools) == 0 {
				t.Error("final round dropped the tool schema; the history's tool_calls would be invalid")
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Here is the summary."},"finish_reason":"stop"}]}`))
			return
		}
		// Every non-final round: keep asking for a tool so the loop runs to the cap.
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"github_read_file","arguments":"{\"path\":\"go.mod\"}"}}]},"finish_reason":"tool_calls"}]}`))
	}))
	defer srv.Close()

	box := &fakeToolBox{result: "module foo"}
	c := NewConverser(Config{Endpoint: srv.URL, Token: "t", Client: srv.Client()})
	item := worklist.WorkItem{GitHub: worklist.GitHubRef{Repo: "o/r", Title: "Bump dep"}, Type: worklist.TypePullRequest}
	reply, err := c.Reply(context.Background(), item, "alice", "", nil, "summarize", box)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply, "summary") {
		t.Fatalf("forced final answer not returned: %q", reply)
	}
	if !strings.Contains(reply, "incomplete investigation") {
		t.Errorf("a forced answer should carry the partial-research note: %q", reply)
	}
	if finalToolChoice != "none" {
		t.Fatal("final round did not force tool_choice=none")
	}
	if turns != maxToolIterations+1 {
		t.Fatalf("expected %d model turns, got %d", maxToolIterations+1, turns)
	}
}

// TestConverserReplyBudgetExhaustedMessage: if the model spends its whole tool
// budget and still returns nothing on the forced final round, Reply surfaces a
// clear note rather than an empty string.
func TestConverserReplyBudgetExhaustedMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ToolChoice string `json:"tool_choice"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.ToolChoice == "none" {
			// Forced final round: return nothing — the failure the note guards against.
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":""},"finish_reason":"stop"}]}`))
			return
		}
		// Every non-final round: keep asking for a tool so the loop runs to the cap.
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"github_read_file","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`))
	}))
	defer srv.Close()

	box := &fakeToolBox{result: "x"}
	c := NewConverser(Config{Endpoint: srv.URL, Token: "t", Client: srv.Client()})
	item := worklist.WorkItem{GitHub: worklist.GitHubRef{Repo: "o/r", Title: "T"}, Type: worklist.TypePullRequest}
	reply, err := c.Reply(context.Background(), item, "alice", "", nil, "summarize", box)
	if err != nil {
		t.Fatal(err)
	}
	if reply != budgetExhaustedReply {
		t.Fatalf("reply = %q, want the budget-exhausted note", reply)
	}
}

// TestConverserReplyToolError verifies a tool failure is relayed to the model as
// a "tool error:" message rather than aborting the reply.
func TestConverserReplyToolError(t *testing.T) {
	var relayed string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		hasTool := false
		for _, m := range req.Messages {
			if m.Role == "tool" {
				hasTool = true
				relayed = m.Content
			}
		}
		if !hasTool {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"github_read_file","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"I could not read it, so here is what I can tell."}}]}`))
	}))
	defer srv.Close()

	box := &fakeToolBox{err: errors.New("path is required")}
	c := NewConverser(Config{Endpoint: srv.URL, Token: "t", Client: srv.Client()})
	item := worklist.WorkItem{GitHub: worklist.GitHubRef{Repo: "o/r"}, Type: worklist.TypePullRequest}
	reply, err := c.Reply(context.Background(), item, "", "", nil, "read it", box)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply, "could not read") {
		t.Fatalf("unexpected reply: %q", reply)
	}
	if !strings.HasPrefix(relayed, "tool error: ") || !strings.Contains(relayed, "path is required") {
		t.Fatalf("tool error not relayed to model: %q", relayed)
	}
}

// A tool call that finds the user's GitHub access gone ends the turn: the error is
// returned, not fed to the model, and no further model round runs.
func TestConverserReplyStopsOnSignInRequired(t *testing.T) {
	var rounds int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rounds++
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"github_read_file","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`))
	}))
	defer srv.Close()

	box := &fakeToolBox{err: fmt.Errorf("read file: %w", worklist.ErrSignInRequired)}
	c := NewConverser(Config{Endpoint: srv.URL, Token: "t", Client: srv.Client()})
	reply, err := c.Reply(context.Background(), worklist.WorkItem{}, "", "", nil, "read it", box)
	if !errors.Is(err, worklist.ErrSignInRequired) || reply != "" {
		t.Fatalf("reply %q, err %v; want the sign-in error and no reply", reply, err)
	}
	if rounds != 1 || len(box.invoked) != 1 {
		t.Fatalf("rounds = %d, invocations = %d; want the turn to end at the first tool call", rounds, len(box.invoked))
	}
}

// TestConverserReplyFallsBackWhenForcedRoundIsEmpty: a model that ignores
// tool_choice="none" and answers the forced round with more tool calls (no text) is
// re-asked once without any tool schema, its tool results flattened into the user
// message — so the user gets an answer built on the research, not the canned note.
func TestConverserReplyFallsBackWhenForcedRoundIsEmpty(t *testing.T) {
	const toolCallTurn = `{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"github_search","arguments":"{\"query\":\"grpc\"}"}}]},"finish_reason":"tool_calls"}]}`
	var (
		sawBudgetNote, sawLastRoundNote, fallbackHadResearch bool
		fallbackCalls                                        int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ToolChoice string            `json:"tool_choice"`
			Tools      []json.RawMessage `json:"tools"`
			Messages   []struct {
				Role      string            `json:"role"`
				Content   string            `json:"content"`
				ToolCalls []json.RawMessage `json:"tool_calls"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.Messages) > 0 && strings.Contains(req.Messages[0].Content, "rounds of tool calls") {
			sawBudgetNote = true
		}
		switch {
		case len(req.Tools) == 0:
			// The fallback: no tool schema, no tool turns, research inline in the user message.
			fallbackCalls++
			last := req.Messages[len(req.Messages)-1]
			fallbackHadResearch = last.Role == "user" &&
				strings.Contains(last.Content, "is it fixed?") &&
				strings.Contains(last.Content, "github_search") &&
				strings.Contains(last.Content, "3 result(s)") &&
				!strings.Contains(last.Content, "last round of tool calls")
			for _, m := range req.Messages {
				if m.Role == "tool" || len(m.ToolCalls) > 0 {
					t.Errorf("fallback request carries a %s tool turn; it must be tool-free", m.Role)
				}
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Not fixed on 1.35."},"finish_reason":"stop"}]}`))
		case req.ToolChoice == "none":
			// The forced round: the last tool result must carry the in-band notice.
			sawLastRoundNote = strings.Contains(req.Messages[len(req.Messages)-1].Content, "last round of tool calls")
			_, _ = w.Write([]byte(toolCallTurn)) // ignore tool_choice, like the model that prompted this
		default:
			_, _ = w.Write([]byte(toolCallTurn))
		}
	}))
	defer srv.Close()

	box := &fakeToolBox{result: "3 result(s) (showing 3):"}
	c := NewConverser(Config{Endpoint: srv.URL, Token: "t", Client: srv.Client()})
	item := worklist.WorkItem{GitHub: worklist.GitHubRef{Repo: "o/r", Title: "CVE"}, Type: worklist.TypeIssue}
	reply, err := c.Reply(context.Background(), item, "alice", "", nil, "is it fixed?", box)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply, "Not fixed on 1.35.") {
		t.Fatalf("fallback answer not returned: %q", reply)
	}
	if !strings.Contains(reply, "incomplete investigation") {
		t.Errorf("a fallback answer should carry the partial-research note: %q", reply)
	}
	if fallbackCalls != 1 {
		t.Errorf("fallback requests = %d, want 1", fallbackCalls)
	}
	if !fallbackHadResearch {
		t.Error("fallback request did not fold the question and the tool results into the user message")
	}
	if !sawBudgetNote {
		t.Error("system prompt did not state the tool-round budget")
	}
	if !sawLastRoundNote {
		t.Error("the last tool result did not tell the model its tool rounds were used up")
	}
}

// TestConverserReplyNoBudgetNoteWithoutTools: the budget sentence is about tools, so
// a tool-less turn's system prompt does not carry it.
func TestConverserReplyNoBudgetNoteWithoutTools(t *testing.T) {
	var system string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		system = req.Messages[0].Content
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	c := NewConverser(Config{Endpoint: srv.URL, Token: "t", Client: srv.Client()})
	item := worklist.WorkItem{GitHub: worklist.GitHubRef{Repo: "o/r", Title: "T"}, Type: worklist.TypeIssue}
	if _, err := c.Reply(context.Background(), item, "", "", nil, "hi", nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(system, "rounds of tool calls") {
		t.Errorf("tool-less system prompt mentions a tool budget: %q", system)
	}
}

// A comment the user posted on GitHub from the thread reaches the model as the
// user's own words, framed as a comment that asks nothing, never as the assistant's.
func TestConverserReplyPostedComment(t *testing.T) {
	type msg struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	var got []msg
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []msg `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		got = req.Messages
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()

	c := NewConverser(Config{Endpoint: srv.URL, Token: "t", Client: srv.Client()})
	history := []worklist.Message{{Role: worklist.RoleComment, Content: "/lgtm", Comment: &worklist.PostedComment{Approve: true, Approved: true, Commit: "abc"}}}
	if _, err := c.Reply(context.Background(), worklist.WorkItem{}, "", "", history, "anything left?", nil); err != nil {
		t.Fatal(err)
	}
	// One user message (roles alternate), the comment first and the question marked
	// as the message to answer.
	if len(got) != 2 || got[1].Role != "user" || !strings.Contains(got[1].Content, "I posted this comment") ||
		!strings.Contains(got[1].Content, "/lgtm") || !strings.Contains(got[1].Content, "approved the pull request at commit abc") ||
		!strings.HasSuffix(got[1].Content, "\n\n"+newMessageLead+"anything left?") {
		t.Fatalf("messages = %+v", got)
	}
}

// A Discuss turn after a posted comment, or after any run of same-role turns, passes
// an endpoint that requires alternating roles (openAIResponsesStub refuses two user
// turns in a row), and keeps each part as written.
func TestConverserAlternatesRolesOverResponses(t *testing.T) {
	comment := worklist.Message{Role: worklist.RoleComment, Content: "/lgtm", Comment: &worklist.PostedComment{Repo: "o/r", Number: 1}}
	for name, history := range map[string][]worklist.Message{
		"a comment, then the question": {comment},
		"a review, a comment, then the question": {
			{Role: worklist.RoleUser, Content: "review this"}, {Role: worklist.RoleAgent, Content: "looks fine"}, comment,
		},
		"an unanswered question, a notice and a reply": {
			{Role: worklist.RoleUser, Content: "q1"}, {Role: worklist.RoleUser, Content: "q2"},
			{Role: worklist.RoleAgent, Notice: worklist.NoticeReconnect, Content: worklist.ReconnectNotice}, {Role: worklist.RoleAgent, Content: "a2"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := make(chan responsesRequest, 1)
			srv := openAIResponsesStub(t, "ok", got)
			c := NewConverser(Config{Endpoint: srv.URL + "/v1/responses", Model: "m", Token: "t", Client: srv.Client()})
			item := worklist.WorkItem{GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1}}
			if _, err := c.Reply(context.Background(), item, "", "", history, "anything left?", nil); err != nil {
				t.Fatal(err)
			}
			req := captured(t, got)
			for i := 1; i < len(req.Input); i++ {
				if req.Input[i].Role != "" && req.Input[i].Role == req.Input[i-1].Role {
					t.Fatalf("roles do not alternate: %+v", req.Input)
				}
			}
			last := req.Input[len(req.Input)-1]
			if !strings.HasSuffix(last.Content, "anything left?") {
				t.Errorf("last input = %+v", last)
			}
			for _, m := range history {
				if !strings.Contains(fmt.Sprint(req.Input), m.Content) {
					t.Errorf("%q was lost", m.Content)
				}
			}
		})
	}
}
