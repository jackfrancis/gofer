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
	"time"
)

// sse writes one server-sent event the way the Responses API does: an event line
// naming the type, a data line with the JSON, and a blank line; then flushes, so the
// client reads it while the stream is still open.
func sse(w http.ResponseWriter, v map[string]any) {
	b, _ := json.Marshal(v)
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", v["type"], b)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

var (
	streamReasoning = map[string]any{"type": "reasoning", "id": "rs_1", "summary": []any{}, "encrypted_content": "opaque"}
	streamMessage   = map[string]any{"type": "message", "role": "assistant", "id": "msg_1",
		"content": []any{map[string]any{"type": "output_text", "text": `{"comments":[]}`}}}
)

// streamServer answers every request with the events write sends, as an event
// stream, recording whether the request asked for one.
func streamServer(t *testing.T, asked *responsesRequest, write func(http.ResponseWriter)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asked != nil {
			_ = json.NewDecoder(r.Body).Decode(asked)
		}
		if !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			t.Errorf("Accept = %q, want it to admit text/event-stream", r.Header.Get("Accept"))
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		write(w)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A streamed reply is read to its response.completed event, whose response is parsed
// as a reply that is not streamed: the answer's text, and every output item verbatim
// for the replay (the reasoning item included). The request asks for the stream.
// Progress events, deltas and comments in between change nothing.
func TestResponsesChatReadsStream(t *testing.T) {
	var asked responsesRequest
	srv := streamServer(t, &asked, func(w http.ResponseWriter) {
		sse(w, map[string]any{"type": "response.created", "response": map[string]any{"status": "in_progress", "output": []any{}}})
		fmt.Fprint(w, ": keep-alive\n\n")
		sse(w, map[string]any{"type": "response.output_item.added", "output_index": 0, "item": streamReasoning})
		sse(w, map[string]any{"type": "response.output_item.done", "output_index": 0, "item": streamReasoning})
		sse(w, map[string]any{"type": "response.output_text.delta", "output_index": 1, "delta": `{"comm`})
		sse(w, map[string]any{"type": "response.output_item.done", "output_index": 1, "item": streamMessage})
		sse(w, map[string]any{"type": "response.completed", "response": map[string]any{
			"status": "completed", "output": []any{streamReasoning, streamMessage}}})
	})
	msg, err := responsesChat(context.Background(), srv.Client(), srv.URL+"/responses", "tok",
		chatRequest{Model: "m", Messages: []chatMessage{{Role: "user", Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !asked.Stream {
		t.Error("the request did not ask for a stream")
	}
	if msg.Content != `{"comments":[]}` {
		t.Errorf("content = %q", msg.Content)
	}
	if len(msg.items) != 2 || !strings.Contains(string(msg.items[0]), `"encrypted_content":"opaque"`) {
		t.Fatalf("items = %s, want the reasoning item and the message, verbatim", msg.items)
	}
}

// A streamed tool call is parsed as one in a reply that is not streamed.
func TestResponsesChatStreamedToolCall(t *testing.T) {
	call := map[string]any{"type": "function_call", "call_id": "c1", "name": "lookup", "arguments": `{"q":"x"}`}
	srv := streamServer(t, nil, func(w http.ResponseWriter) {
		sse(w, map[string]any{"type": "response.output_item.done", "output_index": 0, "item": call})
		sse(w, map[string]any{"type": "response.completed", "response": map[string]any{"output": []any{call}}})
	})
	msg, err := responsesChat(context.Background(), srv.Client(), srv.URL+"/responses", "tok",
		chatRequest{Model: "m", Messages: []chatMessage{{Role: "user", Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].ID != "c1" || msg.ToolCalls[0].Function.Name != "lookup" {
		t.Fatalf("tool calls = %+v", msg.ToolCalls)
	}
}

// A completed event that leaves its output out still yields the answer: the items the
// stream reported done stand in for it, in output_index order whatever order they
// arrived in.
func TestResponsesStreamOutputFromDoneItems(t *testing.T) {
	srv := streamServer(t, nil, func(w http.ResponseWriter) {
		sse(w, map[string]any{"type": "response.output_item.done", "output_index": 1, "item": streamMessage})
		sse(w, map[string]any{"type": "response.output_item.done", "output_index": 0, "item": streamReasoning})
		sse(w, map[string]any{"type": "response.completed", "response": map[string]any{"status": "completed"}})
	})
	msg, err := responsesChat(context.Background(), srv.Client(), srv.URL+"/responses", "tok",
		chatRequest{Model: "m", Messages: []chatMessage{{Role: "user", Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if msg.Content != `{"comments":[]}` || len(msg.items) != 2 || !strings.Contains(string(msg.items[0]), `"reasoning"`) {
		t.Fatalf("content %q, items %s; want the message's text and both items, reasoning first", msg.Content, msg.items)
	}
}

// A stream that fails, is cut short, or reports an error is an error, never an empty
// answer, and the error says why.
func TestResponsesStreamFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(http.ResponseWriter)
		want  string
	}{
		{"failed", func(w http.ResponseWriter) {
			sse(w, map[string]any{"type": "response.failed", "response": map[string]any{
				"status": "failed", "error": map[string]any{"code": "server_error", "message": "the model crashed"}}})
		}, "response.failed: server_error: the model crashed"},
		{"incomplete", func(w http.ResponseWriter) {
			sse(w, map[string]any{"type": "response.incomplete", "response": map[string]any{
				"status": "incomplete", "incomplete_details": map[string]any{"reason": "max_output_tokens"}}})
		}, "response.incomplete: max_output_tokens"},
		{"error event", func(w http.ResponseWriter) {
			sse(w, map[string]any{"type": "error", "code": "rate_limit_exceeded", "message": "slow down"})
		}, "rate_limit_exceeded: slow down"},
		{"cut short", func(w http.ResponseWriter) {
			sse(w, map[string]any{"type": "response.output_item.done", "output_index": 0, "item": streamMessage})
		}, "ended before the response completed"},
		{"not JSON", func(w http.ResponseWriter) {
			fmt.Fprint(w, "data: {not json\n\n")
		}, "decode responses stream event"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := streamServer(t, nil, tc.write)
			_, err := responsesChat(context.Background(), srv.Client(), srv.URL+"/responses", "tok",
				chatRequest{Model: "m", Messages: []chatMessage{{Role: "user", Content: "hi"}}})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

// An event far longer than the reader's buffer (a long answer in one data line) is
// read whole; one past maxBody, or a stream past maxStreamBytes, is refused.
func TestResponsesStreamBounds(t *testing.T) {
	long := strings.Repeat("x", 300<<10)
	srv := streamServer(t, nil, func(w http.ResponseWriter) {
		sse(w, map[string]any{"type": "response.completed", "response": map[string]any{"output": []any{
			map[string]any{"type": "message", "content": []any{map[string]any{"type": "output_text", "text": long}}}}}})
	})
	msg, err := responsesChat(context.Background(), srv.Client(), srv.URL+"/responses", "tok",
		chatRequest{Model: "m", Messages: []chatMessage{{Role: "user", Content: "hi"}}})
	if err != nil || msg.Content != long {
		t.Fatalf("a 300 KiB answer in one event: err %v, content %d bytes", err, len(msg.Content))
	}

	huge := strings.Repeat("x", maxBody+1)
	srv = streamServer(t, nil, func(w http.ResponseWriter) {
		sse(w, map[string]any{"type": "response.completed", "response": map[string]any{"output": huge}})
	})
	if _, err := responsesChat(context.Background(), srv.Client(), srv.URL+"/responses", "tok",
		chatRequest{Model: "m", Messages: []chatMessage{{Role: "user", Content: "hi"}}}); !errors.Is(err, errStreamTooLarge) {
		t.Fatalf("an event past maxBody: err = %v, want errStreamTooLarge", err)
	}

	delta := strings.Repeat("y", 512<<10)
	srv = streamServer(t, nil, func(w http.ResponseWriter) {
		for range maxStreamBytes/len(delta) + 2 {
			sse(w, map[string]any{"type": "response.output_text.delta", "delta": delta})
		}
	})
	if _, err := responsesChat(context.Background(), srv.Client(), srv.URL+"/responses", "tok",
		chatRequest{Model: "m", Messages: []chatMessage{{Role: "user", Content: "hi"}}}); !errors.Is(err, errStreamTooLarge) {
		t.Fatalf("a stream past maxStreamBytes: err = %v, want errStreamTooLarge", err)
	}
}

// The stream is read as it arrives: a reply whose events are spread over time
// completes once its last event lands, and the call's deadline bounds the whole
// stream, so one that never completes ends with the context.
func TestResponsesStreamReadAsItArrives(t *testing.T) {
	srv := streamServer(t, nil, func(w http.ResponseWriter) {
		for i := range 3 {
			sse(w, map[string]any{"type": "response.output_item.done", "output_index": i, "item": streamReasoning})
			time.Sleep(50 * time.Millisecond)
		}
		sse(w, map[string]any{"type": "response.completed", "response": map[string]any{"output": []any{streamMessage}}})
	})
	msg, err := responsesChat(context.Background(), srv.Client(), srv.URL+"/responses", "tok",
		chatRequest{Model: "m", Messages: []chatMessage{{Role: "user", Content: "hi"}}})
	if err != nil || msg.Content != `{"comments":[]}` {
		t.Fatalf("err %v, content %q", err, msg.Content)
	}

	stop := make(chan struct{})
	defer close(stop)
	srv = streamServer(t, nil, func(w http.ResponseWriter) {
		sse(w, map[string]any{"type": "response.created", "response": map[string]any{}})
		<-stop
	})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := responsesChat(ctx, srv.Client(), srv.URL+"/responses", "tok",
		chatRequest{Model: "m", Messages: []chatMessage{{Role: "user", Content: "hi"}}}); err == nil {
		t.Fatal("a stream that never completed returned no error")
	}
}

// A provider that ignores the stream request and answers with the response object
// itself is read as before.
func TestResponsesChatPlainJSONStillRead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		b, _ := json.Marshal(map[string]any{"output": []any{streamMessage}})
		_, _ = w.Write(b)
	}))
	defer srv.Close()
	msg, err := responsesChat(context.Background(), srv.Client(), srv.URL+"/responses", "tok",
		chatRequest{Model: "m", Messages: []chatMessage{{Role: "user", Content: "hi"}}})
	if err != nil || msg.Content != `{"comments":[]}` {
		t.Fatalf("err %v, content %q", err, msg.Content)
	}
}

// An error response's body is cut to an excerpt, and a front end's HTML error page
// (GitHub's 504 is several kilobytes) is named by its title, not dumped into the log.
func TestResponsesErrorExcerpt(t *testing.T) {
	page := "<!DOCTYPE html>\n<html><head><title>Unicorn! &middot; GitHub</title><style>" + strings.Repeat("body{} ", 2000) + "</style></head></html>"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusGatewayTimeout)
		_, _ = w.Write([]byte(page))
	}))
	defer srv.Close()
	_, err := responsesChat(context.Background(), srv.Client(), srv.URL+"/responses", "tok",
		chatRequest{Model: "m", Messages: []chatMessage{{Role: "user", Content: "hi"}}})
	if err == nil || !strings.Contains(err.Error(), "responses status 504") || !strings.Contains(err.Error(), "Unicorn! &middot; GitHub") || len(err.Error()) > 200 {
		t.Fatalf("err = %v, want the status and the page's title, briefly", err)
	}

	long := strings.Repeat("é", maxErrorExcerpt)
	if got := errorExcerpt([]byte(long)); len(got) > maxErrorExcerpt+len("…") || !strings.HasSuffix(got, "…") || !strings.HasPrefix(long, strings.TrimSuffix(got, "…")) {
		t.Fatalf("excerpt of a long body = %d bytes %q..., want it cut on a character boundary", len(got), got[:20])
	}
}

// A JSON reply labelled as an event stream (agentgateway relays a provider that
// ignores the stream request this way) is read as the response object it is: the
// body, not its label, decides. Leading blank space changes nothing.
func TestResponsesJSONLabelledAsStream(t *testing.T) {
	srv := streamServer(t, nil, func(w http.ResponseWriter) {
		b, _ := json.Marshal(map[string]any{"output": []any{streamMessage}})
		_, _ = w.Write(append([]byte("\n  "), b...))
	})
	msg, err := responsesChat(context.Background(), srv.Client(), srv.URL+"/responses", "tok",
		chatRequest{Model: "m", Messages: []chatMessage{{Role: "user", Content: "hi"}}})
	if err != nil || msg.Content != `{"comments":[]}` {
		t.Fatalf("err %v, content %q", err, msg.Content)
	}
}

// A completion whose response is null is no answer, with or without the items the
// stream reported done: an error, never a panic or an empty reply.
func TestResponsesStreamNullCompletion(t *testing.T) {
	for name, withDone := range map[string]bool{"with done items": true, "without": false} {
		t.Run(name, func(t *testing.T) {
			srv := streamServer(t, nil, func(w http.ResponseWriter) {
				if withDone {
					sse(w, map[string]any{"type": "response.output_item.done", "output_index": 0, "item": streamMessage})
				}
				sse(w, map[string]any{"type": "response.completed", "response": nil})
			})
			_, err := responsesChat(context.Background(), srv.Client(), srv.URL+"/responses", "tok",
				chatRequest{Model: "m", Messages: []chatMessage{{Role: "user", Content: "hi"}}})
			if err == nil || !strings.Contains(err.Error(), "no response object") {
				t.Fatalf("err = %v, want no response object", err)
			}
		})
	}
}

// Output rebuilt from done items is held to maxBody like any reply, though each item
// alone fits: it is kept and replayed on the next model call.
func TestResponsesStreamRebuiltOutputBounded(t *testing.T) {
	big := func(i int) map[string]any {
		return map[string]any{"type": "reasoning", "id": fmt.Sprint("rs_", i), "encrypted_content": strings.Repeat("z", 600<<10)}
	}
	srv := streamServer(t, nil, func(w http.ResponseWriter) {
		sse(w, map[string]any{"type": "response.output_item.done", "output_index": 0, "item": big(0)})
		sse(w, map[string]any{"type": "response.output_item.done", "output_index": 1, "item": big(1)})
		sse(w, map[string]any{"type": "response.completed", "response": map[string]any{"status": "completed"}})
	})
	if _, err := responsesChat(context.Background(), srv.Client(), srv.URL+"/responses", "tok",
		chatRequest{Model: "m", Messages: []chatMessage{{Role: "user", Content: "hi"}}}); !errors.Is(err, errStreamTooLarge) {
		t.Fatalf("err = %v, want errStreamTooLarge for 1.2 MiB of rebuilt output", err)
	}

	// An item reported done twice counts once, at its latest size.
	srv = streamServer(t, nil, func(w http.ResponseWriter) {
		sse(w, map[string]any{"type": "response.output_item.done", "output_index": 0, "item": big(0)})
		sse(w, map[string]any{"type": "response.output_item.done", "output_index": 0, "item": streamMessage})
		sse(w, map[string]any{"type": "response.output_item.done", "output_index": 1, "item": big(1)})
		sse(w, map[string]any{"type": "response.completed", "response": map[string]any{"status": "completed"}})
	})
	if _, err := responsesChat(context.Background(), srv.Client(), srv.URL+"/responses", "tok",
		chatRequest{Model: "m", Messages: []chatMessage{{Role: "user", Content: "hi"}}}); err != nil {
		t.Fatalf("an item replaced by a smaller one: err = %v, want the 600 KiB output accepted", err)
	}
}

// An HTML page's title is found at its own offsets: text whose Unicode lowercase is
// longer (İ) or that is not valid UTF-8 before the title moves nothing, and nothing
// panics.
func TestErrorExcerptHTMLTitleOffsets(t *testing.T) {
	page := "<!DOCTYPE HTML><html lang=tr><head><meta name=x content=\"" + strings.Repeat("İ", 40) + "\xff\xfe\">" +
		"<TITLE>Hata &middot; Sunucu</TITLE></head><body>" + strings.Repeat("İ", 400) + "</body></html>"
	got := errorExcerpt([]byte(page))
	if !strings.Contains(got, `titled "Hata &middot; Sunucu"`) {
		t.Fatalf("excerpt = %q, want the page's own title", got)
	}
	if got := errorExcerpt([]byte("<html><title>" + strings.Repeat("İ", 10))); !strings.HasPrefix(got, "an HTML page (") {
		t.Fatalf("an unclosed title: %q", got)
	}
}

// A streamed failure's diagnostic is cut to an excerpt like an HTTP error's, keeping
// the event type and the code.
func TestResponsesStreamErrorsBounded(t *testing.T) {
	long := strings.Repeat("diagnostic ", 2000)
	for _, tc := range []struct {
		name  string
		event map[string]any
		want  string
	}{
		{"error event", map[string]any{"type": "error", "code": "server_error", "message": long}, "responses stream error: server_error: diagnostic"},
		{"failed", map[string]any{"type": "response.failed", "response": map[string]any{
			"error": map[string]any{"code": "server_error", "message": long}}}, "response.failed: server_error: diagnostic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := streamServer(t, nil, func(w http.ResponseWriter) { sse(w, tc.event) })
			_, err := responsesChat(context.Background(), srv.Client(), srv.URL+"/responses", "tok",
				chatRequest{Model: "m", Messages: []chatMessage{{Role: "user", Content: "hi"}}})
			if err == nil || !strings.Contains(err.Error(), tc.want) || len(err.Error()) > maxErrorExcerpt+100 {
				t.Fatalf("err (%d bytes) = %.120q..., want it bounded and to start with %q", len(fmt.Sprint(err)), fmt.Sprint(err), tc.want)
			}
		})
	}
}

// However much blank space a reply opens with, its first other byte decides: a JSON
// reply behind 4 KiB, or 100 KiB, of newlines is still read, and so is a stream
// behind blank lines.
func TestResponsesSniffPastBlankSpace(t *testing.T) {
	jsonReply, _ := json.Marshal(map[string]any{"output": []any{streamMessage}})
	completed, _ := json.Marshal(map[string]any{"type": "response.completed", "response": map[string]any{"output": []any{streamMessage}}})
	for _, tc := range []struct {
		name string
		body string
	}{
		{"JSON behind 4 KiB", strings.Repeat("\n", 4<<10) + string(jsonReply)},
		{"JSON behind 100 KiB", strings.Repeat("\r\n", 50<<10) + string(jsonReply)},
		{"stream behind blank lines", strings.Repeat("\n", 8<<10) + "data: " + string(completed) + "\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := streamServer(t, nil, func(w http.ResponseWriter) { _, _ = w.Write([]byte(tc.body)) })
			msg, err := responsesChat(context.Background(), srv.Client(), srv.URL+"/responses", "tok",
				chatRequest{Model: "m", Messages: []chatMessage{{Role: "user", Content: "hi"}}})
			if err != nil || msg.Content != `{"comments":[]}` {
				t.Fatalf("err %v, content %q", err, msg.Content)
			}
		})
	}

	// Each format's own limit holds: a stream's blank lines are separators counted
	// toward the whole stream, so a small stream behind more than maxBody of them is
	// read; a JSON reply behind as much fits nowhere; nothing does past maxStreamBytes.
	for _, tc := range []struct {
		name    string
		body    string
		wantErr bool
	}{
		{"stream behind 2 MiB of blank lines", strings.Repeat("\n", 2<<20) + "data: " + string(completed) + "\n\n", false},
		{"JSON behind maxBody of blank space", strings.Repeat(" ", maxBody) + string(jsonReply), true},
		{"anything past maxStreamBytes", strings.Repeat("\n", maxStreamBytes+1) + "data: " + string(completed) + "\n\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := streamServer(t, nil, func(w http.ResponseWriter) { _, _ = w.Write([]byte(tc.body)) })
			msg, err := responsesChat(context.Background(), srv.Client(), srv.URL+"/responses", "tok",
				chatRequest{Model: "m", Messages: []chatMessage{{Role: "user", Content: "hi"}}})
			if tc.wantErr {
				if !errors.Is(err, errStreamTooLarge) {
					t.Fatalf("err = %v, want errStreamTooLarge", err)
				}
				return
			}
			if err != nil || msg.Content != `{"comments":[]}` {
				t.Fatalf("err %v, content %q", err, msg.Content)
			}
		})
	}
}

// Once the done items outgrow maxBody none is kept any longer, since they could never
// stand in for the output: a completion that carries its own output still answers,
// and one that leaves it out is refused as too large.
func TestResponsesStreamDropsOversizedFallback(t *testing.T) {
	big := func(i int) map[string]any {
		return map[string]any{"type": "reasoning", "id": fmt.Sprint("rs_", i), "encrypted_content": strings.Repeat("z", 600<<10)}
	}
	for _, tc := range []struct {
		name     string
		response map[string]any
		wantErr  error
	}{
		{"completion with its own output", map[string]any{"output": []any{streamMessage}}, nil},
		{"completion without output", map[string]any{"status": "completed"}, errStreamTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := streamServer(t, nil, func(w http.ResponseWriter) {
				for i := range 4 { // 2.4 MiB of items, each within maxBody
					sse(w, map[string]any{"type": "response.output_item.done", "output_index": i, "item": big(i)})
				}
				sse(w, map[string]any{"type": "response.completed", "response": tc.response})
			})
			msg, err := responsesChat(context.Background(), srv.Client(), srv.URL+"/responses", "tok",
				chatRequest{Model: "m", Messages: []chatMessage{{Role: "user", Content: "hi"}}})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil || msg.Content != `{"comments":[]}` {
				t.Fatalf("err %v, content %q", err, msg.Content)
			}
		})
	}
}
