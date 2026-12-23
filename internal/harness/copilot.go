package harness

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

// Copilot runs GitHub's Copilot CLI headless and reads its --output-format
// json events. The prompt arrives on standard input, which the CLI reads when
// no -p prompt is given. The CLI takes no separate system prompt, so the
// instructions come first in the message, then the task, like Codex.
type Copilot struct{}

func (Copilot) Name() string { return "copilot" }

func (Copilot) Command(request Request) ([]string, string) {
	// --no-ask-user keeps the run headless. The three --allow-all flags match
	// the other harnesses' blanket permissions: Copilot checks tools, file
	// paths and URLs separately, and the control directory lies outside the
	// workspace. --no-auto-update keeps an immutable runner image from
	// fetching a new CLI mid-step.
	args := []string{"copilot", "--output-format", "json", "--no-ask-user", "--allow-all-tools", "--allow-all-paths", "--allow-all-urls", "--no-auto-update"}
	if request.Model != "" {
		args = append(args, "--model", request.Model)
	}
	return args, request.System + "\n\n# The task\n\n" + request.Prompt
}

// copilotEvents are the event types the Copilot CLI's JSONL stream writes.
// GitHub publishes no schema for this stream, so any other line passes
// through unchanged.
var copilotEvents = map[string]bool{
	"session.start": true, "session.model_change": true, "session.error": true,
	"user.message": true, "system.message": true,
	"assistant.message": true, "assistant.reasoning": true,
	"tool.execution_start": true, "tool.execution_complete": true,
	"session.usage_record": true, "assistant.usage": true,
	"result": true,
}

type copilotEvent struct {
	Type string `json:"type"`
	Data struct {
		SelectedModel string         `json:"selectedModel"`
		NewModel      string         `json:"newModel"`
		Model         string         `json:"model"`
		Content       string         `json:"content"`
		Message       string         `json:"message"`
		OutputTokens  int64          `json:"outputTokens"`
		ToolName      string         `json:"toolName"`
		ToolCallID    string         `json:"toolCallId"`
		Arguments     map[string]any `json:"arguments"`
		Success       *bool          `json:"success"`
		Usage         *copilotUsage  `json:"usage"`
	} `json:"data"`
	// The terminal result record keeps its fields at the top level, not in data.
	ExitCode int `json:"exitCode"`
	Usage    *struct {
		PremiumRequests   int64 `json:"premiumRequests"`
		SessionDurationMS int64 `json:"sessionDurationMs"`
	} `json:"usage"`
}

// copilotUsage is one model call's usage. inputTokens includes the cache
// buckets and outputTokens includes reasoningTokens, so the total is the sum
// of the two. copilotUsage bills in nano AI units: nanoAiuPerUSD of them make
// a dollar (10^9 to an AI credit, a cent a credit).
type copilotUsage struct {
	Model            string `json:"model"`
	APICallID        string `json:"apiCallId"`
	InputTokens      int64  `json:"inputTokens"`
	OutputTokens     int64  `json:"outputTokens"`
	CacheReadTokens  int64  `json:"cacheReadTokens"`
	CacheWriteTokens int64  `json:"cacheWriteTokens"`
	ReasoningTokens  int64  `json:"reasoningTokens"`
	CopilotUsage     *struct {
		TotalNanoAiu float64 `json:"totalNanoAiu"`
	} `json:"copilotUsage"`
}

const nanoAiuPerUSD = 1e11

// copilotCalls collects usage rows. One model call can arrive as both
// assistant.usage and session.usage_record under the same apiCallId; the two
// name the same counters, so keep the largest row per call and never sum them.
// Rows without an id are each their own call.
type copilotCalls struct {
	byCall map[string]copilotUsage
	plain  []copilotUsage
}

func (c *copilotCalls) add(u copilotUsage) {
	if u.APICallID == "" {
		c.plain = append(c.plain, u)
		return
	}
	if c.byCall == nil {
		c.byCall = map[string]copilotUsage{}
	}
	tokens := u.InputTokens + u.OutputTokens
	old, ok := c.byCall[u.APICallID]
	// On equal tokens prefer the row that carries the bill, so a priced
	// duplicate of an unpriced row is not dropped.
	if !ok || tokens > old.InputTokens+old.OutputTokens ||
		(tokens == old.InputTokens+old.OutputTokens && u.CopilotUsage != nil && old.CopilotUsage == nil) {
		c.byCall[u.APICallID] = u
	}
}

// total adds the collected calls. Cost is known only when every counted call
// reported AI units; a mix leaves the partial cost flagged as unknown, like
// every other harness that reports no cost at all.
func (c *copilotCalls) total() (tokens int64, cost float64, costKnown bool) {
	rows := c.plain
	for _, u := range c.byCall {
		rows = append(rows, u)
	}
	costKnown = len(rows) > 0
	for _, u := range rows {
		tokens += u.InputTokens + u.OutputTokens
		if u.CopilotUsage != nil {
			cost += u.CopilotUsage.TotalNanoAiu / nanoAiuPerUSD
		} else {
			costKnown = false
		}
	}
	return tokens, cost, costKnown
}

// Format copies the Copilot CLI's JSONL events from r to w as readable lines.
// Cost comes from the AI units its usage events report; a run whose events
// report none leaves the cost unknown, like Codex.
func (Copilot) Format(r io.Reader, w io.Writer, cwd string) (*Usage, error) {
	var model string
	var calls copilotCalls
	var messageTokens int64
	tools := map[string]string{}
	err := eachLine(r, w, cwd, func(line string) ([]string, bool) {
		var e copilotEvent
		if !strings.HasPrefix(line, "{") || json.Unmarshal([]byte(line), &e) != nil || !copilotEvents[e.Type] {
			return nil, false
		}
		switch e.Type {
		case "session.start":
			if e.Data.SelectedModel != "" {
				model = e.Data.SelectedModel
				return []string{"Copilot started with " + model}, true
			}
			return []string{"Copilot started"}, true
		case "session.model_change":
			if e.Data.NewModel != "" {
				model = e.Data.NewModel
				return []string{"Model switched to " + model}, true
			}
		case "assistant.message":
			if e.Data.Model != "" {
				model = e.Data.Model
			}
			messageTokens += e.Data.OutputTokens
			if text := strings.TrimSpace(e.Data.Content); text != "" {
				return []string{text}, true
			}
		case "assistant.reasoning", "user.message", "system.message":
			return nil, true
		case "tool.execution_start":
			tools[e.Data.ToolCallID] = e.Data.ToolName
			return []string{ActionPrefix + copilotAction(e, cwd)}, true
		case "tool.execution_complete":
			if e.Data.Success != nil && !*e.Data.Success {
				name := e.Data.ToolName
				if name == "" {
					name = tools[e.Data.ToolCallID]
				}
				if name == "" {
					name = "tool"
				}
				return []string{"  failed: " + name}, true
			}
		case "session.usage_record", "assistant.usage":
			if e.Data.Usage != nil {
				calls.add(*e.Data.Usage)
				if model == "" && e.Data.Usage.Model != "" {
					model = e.Data.Usage.Model
				}
			}
			return nil, true
		case "session.error":
			return []string{"Error: " + firstLine(e.Data.Message, 200)}, true
		case "result":
			dur := ""
			if e.Usage != nil && e.Usage.SessionDurationMS > 0 {
				dur = " in " + (time.Duration(e.Usage.SessionDurationMS) * time.Millisecond).Round(time.Second).String()
			}
			if e.ExitCode != 0 {
				return []string{fmt.Sprintf("Stopped with exit code %d%s", e.ExitCode, dur)}, true
			}
			summary := "Finished" + dur
			if e.Usage != nil && e.Usage.PremiumRequests > 0 {
				summary += fmt.Sprintf(", %d premium requests", e.Usage.PremiumRequests)
			}
			return []string{summary}, true
		}
		return nil, true
	})
	var usage *Usage
	if tokens, cost, costKnown := calls.total(); tokens > 0 || costKnown {
		usage = &Usage{Tokens: tokens, Cost: cost, CostUnknown: !costKnown}
	} else if messageTokens > 0 {
		// An older CLI reports no usage events at all; the per-message output
		// tokens are all it gives.
		usage = &Usage{Tokens: messageTokens, CostUnknown: true}
	}
	return withModel(usage, model), err
}

// copilotAction names one tool call in a few words.
func copilotAction(e copilotEvent, cwd string) string {
	text := func(key string) string {
		value, _ := e.Data.Arguments[key].(string)
		return value
	}
	path := func() string { return relative(cwd, text("path")) }
	switch e.Data.ToolName {
	case "shell":
		return "Run " + firstLine(text("command"), 160)
	case "edit":
		return "Edit " + path()
	case "create":
		return "Write " + path()
	case "view":
		return "Read " + path()
	case "grep":
		return "Search for " + firstLine(text("pattern"), 120)
	case "glob":
		return "Find " + firstLine(text("pattern"), 120)
	}
	return "Use " + e.Data.ToolName
}
