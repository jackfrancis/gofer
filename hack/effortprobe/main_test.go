package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	if !honored(rs) {
		t.Fatal("the probe missed that reasoning grows with the effort")
	}
	if honored([]result{{effort: "low", status: 200, reasoning: -1}, {effort: "high", status: 200, reasoning: -1}}) {
		t.Fatal("unreported reasoning counted as honored")
	}
}
