// Command effortprobe asks each configured chat model, directly at its provider, what
// it does with a reasoning effort: whether it accepts or refuses each candidate
// value, and how much it reasons at each (the reasoning tokens its usage reports, and
// the time). Its output is what to put in a connection's "effort" mapping in
// AI_CONNECTIONS.
//
//	AI_TOKEN=... go run ./hack/effortprobe            # the shipped AI_CONNECTIONS
//	AI_TOKEN=... AI_CONNECTIONS='[...]' go run ./hack/effortprobe
//
// It sends each request as gofer's converser does (internal/llm): on chat
// completions, reasoning_effort and no temperature (the baseline, with no effort,
// sends temperature 0.3); on the Responses API, reasoning.effort and never a
// temperature; and the Copilot integration header on api.githubcopilot.com. It needs
// the provider's token: behind the model gateway, point it at the provider, not the
// gateway.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jackfrancis/gofer/internal/config"
)

// candidates are the effort values providers use, lowest first.
var candidates = []string{"low", "medium", "high", "xhigh", "max"}

// prompt asks for a little reasoning, so a model that honors the effort reasons more
// at a higher one.
const prompt = "A bat and a ball cost $1.10 together; the bat costs $1.00 more than the ball. " +
	"Also: what is the smallest positive integer n for which n*n + n + 41 is not prime? " +
	"Answer both in one short line, no working."

const callTimeout = 5 * time.Minute // gofer's defaultModelTimeout

type result struct {
	effort    string // "" for none
	temp      bool   // the request carried temperature 0.3
	status    int
	ok        bool // a successful model response: HTTP 200 and an answer in the API's envelope (answered)
	secs      float64
	out       int // output tokens
	reasoning int // reasoning tokens, -1 when the usage does not say
	err       string
}

func main() {
	token := strings.TrimSpace(os.Getenv("AI_TOKEN"))
	if token == "" {
		fail("set AI_TOKEN to the provider token gofer uses (gofer-secrets' AI_TOKEN)")
	}
	conns := os.Getenv("AI_CONNECTIONS")
	if strings.TrimSpace(conns) == "" {
		conns = shippedConnections()
	}
	loaded, err := config.LoadConnections(func(k string) string {
		return map[string]string{"AI_TOKEN": token, "AI_CONNECTIONS": conns}[k]
	})
	if err != nil {
		fail(err.Error())
	}
	client := &http.Client{Timeout: callTimeout}
	suggested := map[string]map[string]map[string]string{}
	for _, c := range loaded {
		responses := strings.Contains(strings.ToLower(mustPath(c.Endpoint)), "/responses")
		for _, model := range c.Models {
			fmt.Fprintf(os.Stderr, "probing %s on %s ...\n", model, c.Endpoint)
			var rs []result
			for _, effort := range append([]string{""}, candidates...) {
				// gofer sends a temperature only on chat completions, and never with an
				// effort (chatRequest.MarshalJSON).
				rs = append(rs, call(client, c.Endpoint, token, model, effort, !responses && effort == ""))
			}
			report(c.Endpoint, model, rs)
			if m := suggest(rs); m != nil {
				if suggested[c.Endpoint] == nil {
					suggested[c.Endpoint] = map[string]map[string]string{}
				}
				suggested[c.Endpoint][model] = m
			}
		}
	}
	fmt.Println("Suggested effort mappings (accepted values only; check the reasoning column says they are honored):")
	for _, c := range loaded {
		if m := suggested[c.Endpoint]; len(m) > 0 {
			b, _ := json.Marshal(m)
			fmt.Printf("  %s\n    \"effort\": %s\n", c.Endpoint, b)
		} else {
			fmt.Printf("  %s\n    (none: leave \"effort\" out)\n", c.Endpoint)
		}
	}
}

// call sends one request as gofer's transport would and measures it.
func call(client *http.Client, endpoint, token, model, effort string, temp bool) result {
	r := result{effort: effort, temp: temp, reasoning: -1}
	var body map[string]any
	if strings.Contains(strings.ToLower(mustPath(endpoint)), "/responses") {
		body = map[string]any{"model": model, "input": []any{map[string]any{"role": "user", "content": prompt}}}
		if effort != "" {
			body["reasoning"] = map[string]any{"effort": effort}
		}
	} else {
		body = map[string]any{"model": model, "messages": []any{map[string]any{"role": "user", "content": prompt}}}
		if temp {
			body["temperature"] = 0.3
		}
		if effort != "" {
			body["reasoning_effort"] = effort
		}
	}
	raw, _ := json.Marshal(body)
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		// A malformed endpoint: report it for this model and go on to the next.
		r.err = display("building the request: "+err.Error(), token)
		return r
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if u, err := url.Parse(endpoint); err == nil && strings.EqualFold(u.Host, "api.githubcopilot.com") {
		req.Header.Set("Copilot-Integration-Id", "copilot-developer-cli")
	}
	start := time.Now()
	resp, err := client.Do(req)
	r.secs = time.Since(start).Seconds()
	if err != nil {
		r.err = display(err.Error(), token)
		return r
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	r.status = resp.StatusCode
	if err != nil {
		r.err = display("reading the answer: "+err.Error(), token)
		return r
	}
	if resp.StatusCode != http.StatusOK {
		r.err = display(errMessage(b), token)
		return r
	}
	if why := answered(b, strings.Contains(strings.ToLower(mustPath(endpoint)), "/responses")); why != "" {
		r.err = display("HTTP 200 without an answer: "+why, token)
		return r
	}
	r.ok = true
	var u struct {
		Usage struct {
			CompletionTokens int `json:"completion_tokens"`
			OutputTokens     int `json:"output_tokens"`
			CompletionDetail *struct {
				Reasoning int `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
			OutputDetail *struct {
				Reasoning int `json:"reasoning_tokens"`
			} `json:"output_tokens_details"`
		} `json:"usage"`
	}
	_ = json.Unmarshal(b, &u)
	r.out = u.Usage.CompletionTokens + u.Usage.OutputTokens
	switch {
	case u.Usage.CompletionDetail != nil:
		r.reasoning = u.Usage.CompletionDetail.Reasoning
	case u.Usage.OutputDetail != nil:
		r.reasoning = u.Usage.OutputDetail.Reasoning
	}
	return r
}

// answered returns "" when body is a successful answer in the selected API's
// envelope, else why not: an HTTP 200 alone proves nothing (a Responses reply can
// say status "failed", carry an error and no output).
func answered(body []byte, responses bool) string {
	if responses {
		var r struct {
			Status string `json:"status"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
			Output []struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"output"`
		}
		if err := json.Unmarshal(body, &r); err != nil {
			return "undecodable: " + err.Error()
		}
		if r.Error != nil {
			return "error " + r.Error.Message
		}
		if r.Status != "" && r.Status != "completed" {
			return "status " + r.Status
		}
		for _, o := range r.Output {
			for _, c := range o.Content {
				if c.Type == "output_text" && strings.TrimSpace(c.Text) != "" {
					return ""
				}
			}
		}
		return "no output text"
	}
	var c struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &c); err != nil {
		return "undecodable: " + err.Error()
	}
	if c.Error != nil {
		return "error " + c.Error.Message
	}
	// Copilot can split one assistant turn across choices, and gofer's transport
	// reads them all: any choice with text is an answer.
	for _, ch := range c.Choices {
		if strings.TrimSpace(ch.Message.Content) != "" {
			return ""
		}
	}
	return "no answer text"
}

func report(endpoint, model string, rs []result) {
	fmt.Printf("\n%s  (%s)\n", model, endpoint)
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "effort\ttemperature\tstatus\tseconds\toutput tok\treasoning tok\terror")
	for _, r := range rs {
		effort, temp, reasoning := r.effort, "-", "?"
		if effort == "" {
			effort = "(none)"
		}
		if r.temp {
			temp = "0.3"
		}
		if r.reasoning >= 0 {
			reasoning = fmt.Sprint(r.reasoning)
		}
		status := fmt.Sprint(r.status)
		if r.status == 0 {
			status = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%.1f\t%d\t%s\t%s\n", effort, temp, status, r.secs, r.out, reasoning, r.err)
	}
	_ = w.Flush()
	fmt.Println("  " + verdict(rs))
}

// verdict says whether the model honors the effort. Reasoning tokens that grow with
// it say so outright. Where the usage does not report them (Copilot's chat
// completions, whose output tokens include the thinking), output tokens that grow at
// least growthFactor-fold from the lowest accepted effort to the highest say it
// likely does; anything else is unclear.
func verdict(rs []result) string {
	var ok []result // accepted efforts, lowest first
	for _, r := range rs {
		if r.effort != "" && r.ok {
			ok = append(ok, r)
		}
	}
	if len(ok) < 2 {
		return "NOTE: fewer than two effort values were accepted: nothing to compare."
	}
	lo, hi := ok[0], ok[len(ok)-1]
	if lo.reasoning >= 0 && hi.reasoning >= 0 {
		if hi.reasoning > lo.reasoning {
			return fmt.Sprintf("Reasoning grows with the effort (%d tokens at %s, %d at %s): the model honors it.", lo.reasoning, lo.effort, hi.reasoning, hi.effort)
		}
		return fmt.Sprintf("NOTE: reasoning does not grow with the effort (%d tokens at %s, %d at %s): the model may ignore it.", lo.reasoning, lo.effort, hi.reasoning, hi.effort)
	}
	if lo.out > 0 && float64(hi.out) >= growthFactor*float64(lo.out) {
		return fmt.Sprintf("Reasoning tokens are not reported, but output grows with the effort (%d tokens at %s, %d at %s): the model likely honors it. Check the middle values too.", lo.out, lo.effort, hi.out, hi.effort)
	}
	return fmt.Sprintf("NOTE: reasoning tokens are not reported and output barely grows (%d tokens at %s, %d at %s): unclear whether the model honors the effort; compare the times.", lo.out, lo.effort, hi.out, hi.effort)
}

// growthFactor is how much the output must grow, from the lowest accepted effort to
// the highest, for verdict to read unreported reasoning as honored.
const growthFactor = 2.0

// suggest maps gofer's levels to the accepted values: medium to "medium", max to the
// highest accepted candidate. Nil when nothing is accepted.
func suggest(rs []result) map[string]string {
	ok := map[string]bool{}
	for _, r := range rs {
		if r.effort != "" && r.ok {
			ok[r.effort] = true
		}
	}
	m := map[string]string{}
	if ok["medium"] {
		m[config.EffortMedium] = "medium"
	}
	for i := len(candidates) - 1; i >= 0; i-- {
		if ok[candidates[i]] {
			m[config.EffortMax] = candidates[i]
			break
		}
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// errMessage is a refusal's message (or its whole body), unredacted and uncut:
// display redacts, then shortens.
func errMessage(b []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(b, &e) == nil && e.Error.Message != "" {
		return e.Error.Message
	}
	return string(b)
}

// display readies provider text for printing: the token redacted from the whole text
// first, then the text shortened, so a cut can never leave part of a token behind.
func display(s, token string) string { return oneLine(scrub(s, token)) }

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 140 {
		s = s[:140] + "..."
	}
	return s
}

// scrub keeps the token out of anything printed.
func scrub(s, token string) string { return strings.ReplaceAll(s, token, "[AI_TOKEN]") }

func mustPath(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	return u.Path
}

// shippedConnections reads AI_CONNECTIONS from the base ConfigMap, run from the repo
// root.
func shippedConnections() string {
	b, err := os.ReadFile("deploy/k8s/base/configmap.yaml")
	if err != nil {
		fail("AI_CONNECTIONS is unset and deploy/k8s/base/configmap.yaml is unreadable (run from the repo root): " + err.Error())
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "AI_CONNECTIONS:"); ok {
			return strings.Trim(strings.TrimSpace(v), "'")
		}
	}
	fail("no AI_CONNECTIONS in deploy/k8s/base/configmap.yaml")
	return ""
}

func fail(msg string) {
	fmt.Fprintln(os.Stderr, "effortprobe:", msg)
	os.Exit(2)
}
