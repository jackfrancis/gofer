package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// A reasoning model on the Responses API returns a reasoning item with its function
// call; the follow-up must carry that item back, before the call, or the provider
// refuses it (HTTP 400), as this stub does. The converser's second round replays
// round one's output verbatim, then the tool result, and the review posts.
func TestResponsesReplaysReasoningAcrossToolRounds(t *testing.T) {
	reasoning := `{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"opaque-state"}`
	call := `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"github_read_file","arguments":"{\"path\":\"a\"}"}`
	rounds := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rounds++
		var req struct {
			Input []json.RawMessage `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if rounds == 1 {
			_, _ = io.WriteString(w, `{"output":[`+reasoning+`,`+call+`]}`)
			return
		}
		// Round two: the reasoning item, verbatim, then its call, then the result.
		var at = -1
		for i, it := range req.Input {
			var probe struct {
				Type, ID, CallID, EncryptedContent string
			}
			_ = json.Unmarshal(it, &probe)
			if probe.Type == "reasoning" && probe.ID == "rs_1" {
				at = i
			}
		}
		ok := at >= 0 && at+2 < len(req.Input)
		if ok {
			var next, out struct {
				Type   string `json:"type"`
				CallID string `json:"call_id"`
				Output string `json:"output"`
			}
			var rs struct {
				EncryptedContent string `json:"encrypted_content"`
			}
			_ = json.Unmarshal(req.Input[at], &rs)
			_ = json.Unmarshal(req.Input[at+1], &next)
			_ = json.Unmarshal(req.Input[at+2], &out)
			ok = rs.EncryptedContent == "opaque-state" &&
				next.Type == "function_call" && next.CallID == "call_1" &&
				out.Type == "function_call_output" && out.CallID == "call_1" && out.Output != ""
		}
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"Item 'fc_1' of type 'function_call' was provided without its required 'reasoning' item: 'rs_1'."}}`)
			return
		}
		_, _ = io.WriteString(w, `{"output":[{"type":"message","content":[{"type":"output_text","text":"the review"}]}]}`)
	}))
	defer srv.Close()

	c := NewConverser(Config{Endpoint: srv.URL + "/responses", Model: "m", Token: "t", Efforts: map[string]string{worklist.EffortMax: "max"}})
	tools := &fakeToolBox{result: "file body"}
	reply, err := c.Reply(worklist.WithEffort(context.Background(), worklist.EffortMax), worklist.WorkItem{ID: "i"}, "", "", nil, "review this", tools)
	if err != nil {
		t.Fatalf("Reply: %v", err)
	}
	if reply != "the review" || rounds != 2 || len(tools.invoked) != 1 {
		t.Fatalf("reply %q after %d rounds and %d tool calls, want the review after 2 and 1", reply, rounds, len(tools.invoked))
	}
}
