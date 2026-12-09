package llm

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"unicode/utf8"
)

// Why the Responses transport streams: a call that is not streamed sends no byte back
// until the model has finished, and GitHub Copilot's front end gives up on a request
// that has sent nothing for about ten minutes (a 504 with its "Unicorn!" page). A
// draft review of a large pull request at max effort takes longer than that before
// its answer starts. Streamed, the provider answers at once and sends a progress
// event every few seconds while the model reasons (each reasoning item as it is
// done), so the connection is never silent for long. gofer still uses only the final
// response: the response.completed event carries the whole response object, the same
// one a call that is not streamed returns, and it is parsed exactly as that is.

// maxStreamBytes bounds everything one streamed reply may send, deltas included,
// which repeat the final response's text several times over. The final response
// itself is still held to maxBody.
const maxStreamBytes = 16 * maxBody

// errStreamTooLarge is a stream that went past maxStreamBytes, or an event past
// maxBody, before its response completed.
var errStreamTooLarge = errors.New("responses stream too large")

// streamEvent is the part of a Responses stream event gofer reads.
type streamEvent struct {
	Type     string          `json:"type"`
	Response json.RawMessage `json:"response"`
	// Item and OutputIndex are a response.output_item.done event's output item and
	// its place in the response's output.
	Item        json.RawMessage `json:"item"`
	OutputIndex *int            `json:"output_index"`
	// Message and Code are an error event's; some providers nest them under Error.
	Message string `json:"message"`
	Code    string `json:"code"`
	Error   *struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	} `json:"error"`
}

// streamedResponse is the part of a response object a failed or incomplete stream
// explains itself with.
type streamedResponse struct {
	Error *struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	} `json:"error"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
}

// readResponsesStream reads a Responses API event stream (server-sent events) and
// returns the final response object, as a call that is not streamed would have
// returned it. The object comes from the response.completed event; when that event's
// output is empty, the output items the stream reported done (by their output_index)
// stand in for it, so a provider that leaves the final output out still yields the
// answer and its reasoning items. response.failed, response.incomplete and an error
// event are errors, and so is a stream that ends without completing.
func readResponsesStream(body io.Reader) ([]byte, error) {
	r := bufio.NewReaderSize(body, 64<<10)
	var (
		data  bytes.Buffer // the current event's data lines, joined
		done  = map[int]json.RawMessage{}
		total int
	)
	dispatch := func() ([]byte, bool, error) {
		defer data.Reset()
		if data.Len() == 0 || bytes.Equal(data.Bytes(), []byte("[DONE]")) {
			return nil, false, nil
		}
		var ev streamEvent
		if err := json.Unmarshal(data.Bytes(), &ev); err != nil {
			return nil, false, fmt.Errorf("decode responses stream event: %w", err)
		}
		switch ev.Type {
		case "response.output_item.done":
			if ev.OutputIndex != nil && len(ev.Item) > 0 {
				done[*ev.OutputIndex] = append(json.RawMessage(nil), ev.Item...)
			}
		case "response.completed":
			if len(ev.Response) == 0 {
				return nil, false, errors.New("responses stream: response.completed carried no response")
			}
			return withStreamedOutput(ev.Response, done), true, nil
		case "response.failed", "response.incomplete":
			return nil, false, streamFailure(ev.Type, ev.Response)
		case "error":
			msg, code := ev.Message, ev.Code
			if ev.Error != nil {
				msg, code = ev.Error.Message, ev.Error.Code
			}
			return nil, false, fmt.Errorf("responses stream error: %s", joinNonEmpty(code, msg))
		}
		return nil, false, nil
	}
	// readLine returns the next line whole, however long, within the bounds.
	readLine := func() ([]byte, error) {
		var line []byte
		for {
			chunk, err := r.ReadSlice('\n')
			total += len(chunk)
			if total > maxStreamBytes || len(line)+len(chunk) > maxBody+len("data: \r\n") {
				return nil, errStreamTooLarge
			}
			line = append(line, chunk...)
			if err != bufio.ErrBufferFull {
				return line, err
			}
		}
	}
	for {
		line, err := readLine()
		if errors.Is(err, errStreamTooLarge) {
			return nil, err
		}
		trimmed := bytes.TrimRight(line, "\r\n")
		switch {
		case len(trimmed) == 0 && len(line) > 0:
			// A blank line ends the event.
			if out, ok, derr := dispatch(); derr != nil || ok {
				return out, derr
			}
		case bytes.HasPrefix(trimmed, []byte("data:")):
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			v := bytes.TrimPrefix(trimmed, []byte("data:"))
			data.Write(bytes.TrimPrefix(v, []byte(" ")))
			if data.Len() > maxBody {
				return nil, errStreamTooLarge
			}
		}
		// Other fields (event:, id:, retry:) and comments (":") carry nothing gofer
		// reads: the event's type is also in its data.
		if err == io.EOF {
			// A last event with no blank line after it still counts.
			if out, ok, derr := dispatch(); derr != nil || ok {
				return out, derr
			}
			return nil, errors.New("responses stream ended before the response completed")
		}
		if err != nil {
			return nil, fmt.Errorf("read responses stream: %w", err)
		}
	}
}

// withStreamedOutput returns the completed response, with the output items the stream
// reported done standing in for its output when that is empty.
func withStreamedOutput(resp json.RawMessage, done map[int]json.RawMessage) []byte {
	if len(done) == 0 {
		return resp
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(resp, &obj) != nil {
		return resp
	}
	var out []json.RawMessage
	if json.Unmarshal(obj["output"], &out) == nil && len(out) > 0 {
		return resp
	}
	idx := make([]int, 0, len(done))
	for i := range done {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	out = out[:0]
	for _, i := range idx {
		out = append(out, done[i])
	}
	b, err := json.Marshal(out)
	if err != nil {
		return resp
	}
	obj["output"] = b
	merged, err := json.Marshal(obj)
	if err != nil {
		return resp
	}
	return merged
}

// streamFailure words a response.failed or response.incomplete event.
func streamFailure(kind string, resp json.RawMessage) error {
	var r streamedResponse
	_ = json.Unmarshal(resp, &r)
	why := ""
	switch {
	case r.Error != nil:
		why = joinNonEmpty(r.Error.Code, r.Error.Message)
	case r.IncompleteDetails != nil:
		why = r.IncompleteDetails.Reason
	}
	if why == "" {
		return fmt.Errorf("responses stream: %s", kind)
	}
	return fmt.Errorf("responses stream: %s: %s", kind, why)
}

// isEventStream reports whether a Content-Type names a server-sent event stream.
func isEventStream(contentType string) bool {
	mt, _, _ := strings.Cut(contentType, ";")
	return strings.EqualFold(strings.TrimSpace(mt), "text/event-stream")
}

// maxErrorExcerpt bounds how much of an error response's body an error carries: a
// front end's error page (GitHub's is several kilobytes of HTML) says nothing more
// than its status, and would otherwise fill the run's log.
const maxErrorExcerpt = 512

// errorExcerpt is an error response's body, trimmed, cut to maxErrorExcerpt bytes on
// a character boundary, with an HTML page replaced by its title.
func errorExcerpt(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if lower := strings.ToLower(s); strings.HasPrefix(lower, "<!doctype html") || strings.HasPrefix(lower, "<html") {
		title := ""
		if i := strings.Index(lower, "<title>"); i >= 0 {
			if j := strings.Index(lower[i:], "</title>"); j > 0 {
				title = strings.Join(strings.Fields(s[i+len("<title>"):i+j]), " ")
			}
		}
		if title == "" {
			return fmt.Sprintf("an HTML page (%d bytes)", len(raw))
		}
		s = fmt.Sprintf("an HTML page titled %q (%d bytes)", title, len(raw))
	}
	if len(s) <= maxErrorExcerpt {
		return s
	}
	cut := maxErrorExcerpt
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func joinNonEmpty(parts ...string) string {
	var kept []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			kept = append(kept, p)
		}
	}
	if len(kept) == 0 {
		return "unknown"
	}
	return strings.Join(kept, ": ")
}
