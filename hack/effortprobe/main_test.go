package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A fake chat-completions provider that refuses "max", refuses a temperature
// alongside an effort, and reasons more at a higher effort. The probe sends an effort
// without the temperature, as gofer does, so only "max" is refused; it suggests only
// accepted values, and sees the effort honored.
func TestProbe(t *testing.T) {
	levels := map[string]int{"": 0, "low": 10, "medium": 50, "high": 200, "xhigh": 800}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		effort, _ := b["reasoning_effort"].(string)
		if _, temp := b["temperature"]; temp && effort != "" {
			http.Error(w, `{"error":{"message":"temperature is not supported with reasoning_effort"}}`, http.StatusBadRequest)
			return
		}
		n, ok := levels[effort]
		if !ok {
			http.Error(w, `{"error":{"message":"unsupported reasoning_effort"}}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": "ok"}}},
			"usage":   map[string]any{"completion_tokens": n + 5, "completion_tokens_details": map[string]any{"reasoning_tokens": n}},
		})
	}))
	defer srv.Close()
	endpoint := srv.URL + "/chat/completions"

	var rs []result
	for _, effort := range append([]string{""}, candidates...) {
		rs = append(rs, call(srv.Client(), endpoint, "tok", "m", effort, effort == ""))
	}
	for _, r := range rs {
		want := http.StatusOK
		if r.effort == "max" {
			want = http.StatusBadRequest
		}
		if r.status != want {
			t.Fatalf("effort %q: status %d (%s), want %d", r.effort, r.status, r.err, want)
		}
		if r.effort == "high" && r.reasoning != 200 {
			t.Fatalf("reasoning tokens at high = %d, want 200", r.reasoning)
		}
	}
	if got := suggest(rs); got["medium"] != "medium" || got["max"] != "xhigh" || len(got) != 2 {
		t.Fatalf("suggest = %v, want medium->medium, max->xhigh", got)
	}
	if v := verdict(rs); !strings.HasPrefix(v, "Reasoning grows") {
		t.Fatalf("verdict = %q, want honored", v)
	}
}

// Without reported reasoning tokens, the verdict reads the output tokens: steep growth
// (as Copilot's chat completions show for a model that thinks) is likely honored, a
// flat line is unclear, and a flat reported reasoning count is not honored.
func TestVerdict(t *testing.T) {
	r := func(effort string, out, reasoning int) result {
		return result{effort: effort, status: 200, ok: true, out: out, reasoning: reasoning}
	}
	for name, tc := range map[string]struct {
		rs   []result
		want string
	}{
		"unreported, steep":  {[]result{r("", 508, -1), r("low", 298, -1), r("medium", 397, -1), r("xhigh", 1964, -1), {effort: "max", status: 400}}, "Reasoning tokens are not reported, but output grows"},
		"unreported, flat":   {[]result{r("low", 119, -1), r("high", 129, -1), r("xhigh", 121, -1)}, "NOTE: reasoning tokens are not reported and output barely grows"},
		"reported, flat":     {[]result{r("low", 20, 0), r("max", 25, 0)}, "NOTE: reasoning does not grow"},
		"one value accepted": {[]result{r("medium", 20, -1), {effort: "max", status: 400}}, "NOTE: fewer than two"},
	} {
		if got := verdict(tc.rs); !strings.HasPrefix(got, tc.want) {
			t.Errorf("%s: verdict = %q, want it to start %q", name, got, tc.want)
		}
	}
}

// An HTTP 200 is not an answer: a Responses reply that says it failed, carries an
// error or has no output text is no evidence the effort was accepted, and the probe
// suggests nothing for it.
func TestProbeRequiresAnAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Reasoning *struct{ Effort string } `json:"reasoning"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		if b.Reasoning != nil && b.Reasoning.Effort == "max" {
			_, _ = w.Write([]byte(`{"status":"failed","error":{"message":"reasoning effort max is unavailable"},"output":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}],"usage":{"output_tokens":5,"output_tokens_details":{"reasoning_tokens":1}}}`))
	}))
	defer srv.Close()
	var rs []result
	for _, effort := range append([]string{""}, candidates...) {
		rs = append(rs, call(srv.Client(), srv.URL+"/responses", "tok", "m", effort, false))
	}
	for _, r := range rs {
		if r.effort == "max" && (r.ok || r.status != 200 || !strings.Contains(r.err, "HTTP 200 without an answer: error reasoning effort max is unavailable")) {
			t.Fatalf("max: %+v, want a 200 counted as no answer", r)
		}
		if r.effort == "high" && !r.ok {
			t.Fatalf("high: %+v, want an answer", r)
		}
	}
	if got := suggest(rs); got["max"] != "xhigh" {
		t.Fatalf("suggest = %v, want max->xhigh (max gave no answer)", got)
	}
	for name, body := range map[string]string{
		"chat, no choices":       `{"choices":[]}`,
		"chat, error":            `{"error":{"message":"x"},"choices":[{"message":{"content":"ok"}}]}`,
		"chat, not JSON":         `<html>`,
		"responses, no output":   `{"status":"completed","output":[]}`,
		"responses, in progress": `{"status":"in_progress","output":[{"content":[{"type":"output_text","text":"ok"}]}]}`,
	} {
		if answered([]byte(body), strings.HasPrefix(name, "responses")) == "" {
			t.Errorf("%s: counted as an answer", name)
		}
	}
	for _, body := range []string{
		`{"choices":[{"message":{"content":"ok"}}]}`,
		// Copilot can split one turn across choices: text in a later one is an answer.
		`{"choices":[{"message":{"content":""}},{"message":{"content":"ok"}}]}`,
	} {
		if why := answered([]byte(body), false); why != "" {
			t.Errorf("%s: a chat answer was refused: %s", body, why)
		}
	}
	if answered([]byte(`{"choices":[{"message":{"content":" "}},{"message":{"content":""}}]}`), false) == "" {
		t.Error("choices with no text counted as an answer")
	}
}

// The token is redacted from the whole text before it is shortened, so a cut never
// leaves a prefix of it.
func TestDisplayRedactsBeforeCutting(t *testing.T) {
	token := "ghu_" + strings.Repeat("S", 40)
	msg := strings.Repeat("x", 120) + " bad credential " + token + " rest"
	got := display(msg, token)
	if strings.Contains(got, "ghu_") || strings.Contains(got, "SSSS") {
		t.Fatalf("display leaked part of the token: %q", got)
	}
	if len(got) > 150 {
		t.Fatalf("display did not shorten: %d bytes", len(got))
	}
}

// A malformed endpoint (it passes the config's non-blank check) is reported on the
// probe's result, with the token redacted, instead of panicking, so the remaining
// models are still probed.
func TestProbeReportsAMalformedEndpoint(t *testing.T) {
	token := "ghu_secret"
	r := call(http.DefaultClient, "http://bad host/"+token+"/chat/completions", token, "m", "high", false)
	if r.ok || r.status != 0 || !strings.HasPrefix(r.err, "building the request:") {
		t.Fatalf("result = %+v, want a request-building error and no answer", r)
	}
	if strings.Contains(r.err, token) {
		t.Fatalf("the error leaked the token: %q", r.err)
	}
	if got := suggest([]result{r}); got != nil {
		t.Fatalf("suggest = %v, want nothing", got)
	}
}
