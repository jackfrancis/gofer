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
//
// already is how much of the body the caller has read before (sniffBody's blank
// space), which counts against maxStreamBytes.
func readResponsesStream(body io.Reader, already int) ([]byte, error) {
	r := bufio.NewReaderSize(body, streamBufSize)
	var (
		data      bytes.Buffer // the current event's data lines, joined
		done      = map[int]json.RawMessage{}
		doneBytes int  // the size of the items in done, which may stand in for the output
		overflow  bool // the done items outgrew maxBody: none is kept, and none can stand in
		total     = already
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
			if ev.OutputIndex != nil && len(ev.Item) > 0 && !overflow {
				doneBytes += len(ev.Item) - len(done[*ev.OutputIndex])
				done[*ev.OutputIndex] = append(json.RawMessage(nil), ev.Item...)
				if doneBytes > maxBody {
					// They could never stand in for the output (withStreamedOutput holds
					// it to maxBody): stop keeping them rather than hold up to the
					// stream's whole allowance. A completion with its own output still
					// answers.
					overflow, done, doneBytes = true, nil, 0
				}
			}
		case "response.completed":
			// A missing response, or JSON null (a non-empty RawMessage), is no answer.
			if !isJSONObject(ev.Response) {
				return nil, false, errors.New("responses stream: response.completed carried no response object")
			}
			out, err := withStreamedOutput(ev.Response, done, doneBytes, overflow)
			return out, err == nil, err
		case "response.failed", "response.incomplete":
			return nil, false, streamFailure(ev.Type, ev.Response)
		case "error":
			msg, code := ev.Message, ev.Code
			if ev.Error != nil {
				msg, code = ev.Error.Message, ev.Error.Code
			}
			return nil, false, fmt.Errorf("responses stream error: %s", errorExcerpt([]byte(joinNonEmpty(code, msg))))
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
// reported done (doneBytes in all) standing in for its output when that is empty;
// overflow says they outgrew maxBody and were dropped. The response returned, rebuilt
// or not, is held to maxBody, as a reply that is not streamed is: it is kept and
// replayed on the next model call.
func withStreamedOutput(resp json.RawMessage, done map[int]json.RawMessage, doneBytes int, overflow bool) ([]byte, error) {
	if len(done) == 0 && !overflow {
		return resp, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(resp, &obj); err != nil || obj == nil {
		return nil, errors.New("responses stream: response.completed carried no response object")
	}
	var out []json.RawMessage
	if json.Unmarshal(obj["output"], &out) == nil && len(out) > 0 {
		return resp, nil
	}
	if overflow || doneBytes > maxBody {
		return nil, errStreamTooLarge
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
		return nil, fmt.Errorf("responses stream: rebuild output: %w", err)
	}
	obj["output"] = b
	merged, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("responses stream: rebuild response: %w", err)
	}
	if len(merged) > maxBody {
		return nil, errStreamTooLarge
	}
	return merged, nil
}

// isJSONObject reports whether raw is a JSON object (not null, an array or a scalar).
func isJSONObject(raw json.RawMessage) bool {
	t := bytes.TrimLeft(raw, " \t\r\n")
	return len(t) > 0 && t[0] == '{' && json.Valid(raw)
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
	return fmt.Errorf("responses stream: %s: %s", kind, errorExcerpt([]byte(why)))
}

// streamBufSize is the read buffer for a Responses reply; a longer line is still read
// whole (readResponsesStream).
const streamBufSize = 64 << 10

// sniffBody skips the blank space a reply's body opens with and reports whether the
// body is a JSON object rather than an event stream, from the first byte that is not
// blank: a JSON reply opens with "{", and an event stream with a field name or a
// comment (":"). It reads only what has arrived, one byte at a time, so a stream whose
// first event is slow is never held up waiting for a fixed prefix. The blank space it
// skipped counts against the limit of the format it opens, so the caller is told how
// much: a JSON reply's maxBody, the skip included (at maxBody or more no reply fits
// behind it), or a stream's maxStreamBytes (its blank lines are separators, not part
// of an event, so they count toward the whole stream only). Past maxStreamBytes it is
// errStreamTooLarge whatever follows.
func sniffBody(r *bufio.Reader) (isJSON bool, skipped int, err error) {
	for {
		b, rerr := r.ReadByte()
		if rerr != nil {
			return true, skipped, nil // empty: the JSON path reports it, as before
		}
		switch b {
		case ' ', '\t', '\r', '\n':
			skipped++
			if skipped > maxStreamBytes {
				return false, skipped, errStreamTooLarge
			}
			continue
		}
		_ = r.UnreadByte()
		if b == '{' && skipped >= maxBody {
			return true, skipped, errStreamTooLarge
		}
		return b == '{', skipped, nil
	}
}

// maxErrorExcerpt bounds how much of an error response's body an error carries: a
// front end's error page (GitHub's is several kilobytes of HTML) says nothing more
// than its status, and would otherwise fill the run's log.
const maxErrorExcerpt = 512

// errorExcerpt is an error message or response body, trimmed, cut to
// maxErrorExcerpt bytes on a character boundary, with an HTML page replaced by its
// title.
func errorExcerpt(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if hasPrefixFoldASCII(s, "<!doctype html") || hasPrefixFoldASCII(s, "<html") {
		title := ""
		// The tags are matched ignoring ASCII case only, so every offset is one into
		// s itself: Unicode case mapping can change a string's length.
		if i := indexFoldASCII(s, "<title>"); i >= 0 {
			rest := s[i+len("<title>"):]
			if j := indexFoldASCII(rest, "</title>"); j > 0 {
				title = strings.Join(strings.Fields(rest[:j]), " ")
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

// lowerASCII lowers an ASCII letter and leaves every other byte as it is.
func lowerASCII(b byte) byte {
	if 'A' <= b && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

// hasPrefixFoldASCII reports whether s starts with prefix, an ASCII string, ignoring
// ASCII case.
func hasPrefixFoldASCII(s, prefix string) bool {
	return len(s) >= len(prefix) && indexFoldASCII(s[:len(prefix)], prefix) == 0
}

// indexFoldASCII is the byte offset in s of the first match of sub, an ASCII string,
// ignoring ASCII case, or -1.
func indexFoldASCII(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		j := 0
		for j < len(sub) && lowerASCII(s[i+j]) == lowerASCII(sub[j]) {
			j++
		}
		if j == len(sub) {
			return i
		}
	}
	return -1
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
