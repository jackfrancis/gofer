package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// isResponsesEndpoint reports whether endpoint speaks the OpenAI Responses API
// (POST .../responses) rather than chat-completions. The API shape is a function of
// the endpoint path, so gofer derives it here — no separate configuration — and the
// same shared token authenticates either transport. The Copilot integration header
// is host-based (targetsCopilot), independent of this path-based choice, so a Copilot
// Responses endpoint (api.githubcopilot.com/responses) gets both.
func isResponsesEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(u.Path), "/responses")
}

// setAuthHeaders sets the JSON + bearer headers common to both transports, plus the
// GitHub Copilot integration header when the host is Copilot (required by Copilot,
// unknown to other providers).
func setAuthHeaders(req *http.Request, endpoint, token string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if targetsCopilot(endpoint) {
		req.Header.Set("Copilot-Integration-Id", copilotIntegrationID)
	}
}

// --- Responses API wire types (only the fields gofer uses) ---

// responsesRequest is the request body. Temperature is deliberately omitted: the
// Responses API commonly fronts reasoning models that reject it, and the model
// default is fine for an advisory assistant.
type responsesRequest struct {
	Model        string              `json:"model"`
	Instructions string              `json:"instructions,omitempty"`
	Input        []responsesItem     `json:"input"`
	Tools        []responsesTool     `json:"tools,omitempty"`
	ToolChoice   string              `json:"tool_choice,omitempty"`
	Text         *responsesText      `json:"text,omitempty"`
	Reasoning    *responsesReasoning `json:"reasoning,omitempty"`
	// Stream is always set: a reply arrives as events from the start, so a slow
	// model's connection is never silent long enough for a front end to give up
	// (responses_stream.go).
	Stream bool `json:"stream,omitempty"`
}

// responsesReasoning carries the model's reasoning effort (chatRequest's
// ReasoningEffort).
type responsesReasoning struct {
	Effort string `json:"effort"`
}

// responsesItem is one input item: a message ({role, content}), a function_call (the
// assistant's tool request, replayed on the next round so a result can link to it),
// or a function_call_output (a tool result).
type responsesItem struct {
	Type      string `json:"type,omitempty"`
	Role      string `json:"role,omitempty"`
	Content   string `json:"content,omitempty"`
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	Output    string `json:"output,omitempty"`
	// raw, when set, is an output item of an earlier reply sent back verbatim
	// (chatMessage.items); the fields above are then empty.
	raw json.RawMessage
}

// MarshalJSON sends a replayed output item exactly as the provider returned it.
func (it responsesItem) MarshalJSON() ([]byte, error) {
	if it.raw != nil {
		return it.raw, nil
	}
	type plain responsesItem // no MarshalJSON: no recursion; raw is unexported
	return json.Marshal(plain(it))
}

// responsesTool is the Responses API's flattened function-tool schema (name and
// parameters live at the top level, not under a nested "function" object).
type responsesTool struct {
	Type        string          `json:"type"` // "function"
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type responsesText struct {
	Format responsesFormat `json:"format"`
}

type responsesFormat struct {
	Type string `json:"type"` // "json_object" | "text"
}

type responsesResponse struct {
	Output []responsesOutput `json:"output"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

type responsesOutput struct {
	Type    string `json:"type"` // "message" | "function_call" | "reasoning" | ...
	Content []struct {
		Type string `json:"type"` // "output_text"
		Text string `json:"text"`
	} `json:"content"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// jsonModeReminder is what responsesChat adds to a json_object request whose input
// messages never mention JSON.
const jsonModeReminder = "Respond with a JSON object only."

// withJSONReminder adds jsonModeReminder to the input. When the input ends with a
// user message the reminder is appended to that message's text, so the request never
// carries two user turns in a row: some self-hosted Responses servers keep message
// boundaries and serve models whose chat templates require alternating roles.
// Otherwise (the input ends with an assistant turn or a tool output, or is empty) it
// becomes a new closing user message. The items are this translation's own copies,
// so the caller's messages are unchanged.
func withJSONReminder(items []responsesItem) []responsesItem {
	if n := len(items); n > 0 && items[n-1].Type == "" && items[n-1].Role == "user" {
		items[n-1].Content += "\n\n" + jsonModeReminder
		return items
	}
	return append(items, responsesItem{Role: "user", Content: jsonModeReminder})
}

// inputMentionsJSON reports whether any input message (not a tool call or tool
// output) contains the word "json" in any case, which the Responses API requires of
// a json_object request.
func inputMentionsJSON(items []responsesItem) bool {
	for _, it := range items {
		if it.Role != "" && strings.Contains(strings.ToLower(it.Content), "json") {
			return true
		}
	}
	return false
}

// responsesChat translates gofer's neutral chatRequest into an OpenAI Responses
// request, posts it, and parses the reply back into the same chatMessage the
// chat-completions path returns — so the ranker and the converser's tool loop are
// oblivious to which transport answered.
func responsesChat(ctx context.Context, httpClient *http.Client, endpoint, token string, body chatRequest) (chatMessage, error) {
	rr := responsesRequest{Model: body.Model, ToolChoice: body.ToolChoice, Stream: true}
	if body.ReasoningEffort != "" {
		rr.Reasoning = &responsesReasoning{Effort: body.ReasoningEffort}
	}
	for _, m := range body.Messages {
		switch m.Role {
		case "system":
			// The Responses API carries the system prompt as top-level instructions.
			if rr.Instructions != "" {
				rr.Instructions += "\n\n"
			}
			rr.Instructions += m.Content
		case "tool":
			rr.Input = append(rr.Input, responsesItem{Type: "function_call_output", CallID: m.ToolCallID, Output: m.Content})
		case "assistant":
			if len(m.items) > 0 {
				// A reply of this transport: replay its output items as they came, so
				// reasoning stays with the function calls it led to.
				for _, raw := range m.items {
					rr.Input = append(rr.Input, responsesItem{raw: raw})
				}
				continue
			}
			fallthrough
		default: // user, or an assistant turn from the thread
			if strings.TrimSpace(m.Content) != "" {
				rr.Input = append(rr.Input, responsesItem{Role: m.Role, Content: m.Content})
			}
			// An assistant turn that requested tools replays each as a function_call so
			// the following function_call_output items link by call_id.
			for _, tc := range m.ToolCalls {
				rr.Input = append(rr.Input, responsesItem{
					Type: "function_call", CallID: tc.ID, Name: tc.Function.Name, Arguments: tc.Function.Arguments,
				})
			}
		}
	}
	for _, t := range body.Tools {
		rr.Tools = append(rr.Tools, responsesTool{
			Type: "function", Name: t.Function.Name, Description: t.Function.Description, Parameters: t.Function.Parameters,
		})
	}
	if body.ResponseFormat != nil && body.ResponseFormat.Type != "" {
		rr.Text = &responsesText{Format: responsesFormat{Type: body.ResponseFormat.Type}}
		// The Responses API refuses json_object mode (HTTP 400) unless an INPUT message
		// mentions JSON; the instructions do not count. Callers say "JSON" in their
		// system prompt, which this translation moved into instructions, so add the
		// word back when no input message carries it.
		if body.ResponseFormat.Type == "json_object" && !inputMentionsJSON(rr.Input) {
			rr.Input = withJSONReminder(rr.Input)
		}
	}

	reqBody, err := json.Marshal(rr)
	if err != nil {
		return chatMessage{}, fmt.Errorf("marshal responses request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return chatMessage{}, err
	}
	setAuthHeaders(req, endpoint, token)
	req.Header.Set("Accept", "text/event-stream, application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return chatMessage{}, fmt.Errorf("responses request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		return chatMessage{}, fmt.Errorf("responses status %d: %s", resp.StatusCode, errorExcerpt(raw))
	}
	// The body, not its label, says which it is: a provider that ignores the stream
	// request answers with the response object itself, and a gateway in front of it
	// may still label that text/event-stream (agentgateway does).
	reply := bufio.NewReaderSize(resp.Body, streamBufSize)
	isJSON, skipped, err := sniffBody(reply)
	if err != nil {
		return chatMessage{}, err
	}
	var raw []byte
	if isJSON {
		// The blank space skipped counts against the reply's maxBody.
		raw, err = io.ReadAll(io.LimitReader(reply, int64(maxBody-skipped)))
	} else {
		raw, err = readResponsesStream(reply, skipped)
	}
	if err != nil {
		return chatMessage{}, err
	}
	var rres responsesResponse
	if err := json.Unmarshal(raw, &rres); err != nil {
		return chatMessage{}, fmt.Errorf("decode responses reply: %w", err)
	}
	var verbatim struct {
		Output []json.RawMessage `json:"output"`
	}
	_ = json.Unmarshal(raw, &verbatim) // it decoded above, so this does too
	// Aggregate output: text from message items, tool calls from function_call items.
	// Reasoning and other item types carry no output_text; they are kept only in
	// items, for the replay.
	var (
		content   strings.Builder
		toolCalls []chatToolCall
	)
	for _, o := range rres.Output {
		if o.Type == "function_call" {
			tc := chatToolCall{ID: o.CallID, Type: "function"}
			tc.Function.Name = o.Name
			tc.Function.Arguments = o.Arguments
			toolCalls = append(toolCalls, tc)
			continue
		}
		for _, part := range o.Content {
			if part.Type == "output_text" && part.Text != "" {
				if content.Len() > 0 {
					content.WriteString("\n")
				}
				content.WriteString(part.Text)
			}
		}
	}
	return chatMessage{Role: "assistant", Content: content.String(), ToolCalls: toolCalls, raw: raw, items: verbatim.Output}, nil
}
