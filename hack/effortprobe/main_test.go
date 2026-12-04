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
		return result{effort: effort, status: 200, out: out, reasoning: reasoning}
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
