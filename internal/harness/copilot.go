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
	// paths and URLs separately. --secret-env-vars keeps the Copilot token out
	// of the agent's shell. --no-auto-update keeps an immutable runner image
	// from fetching a new CLI mid-step.
	args := []string{"copilot", "--output-format", "json", "--no-ask-user", "--allow-all-tools", "--allow-all-paths", "--allow-all-urls", "--secret-env-vars=COPILOT_GITHUB_TOKEN", "--no-auto-update"}
	if request.Model != "" {
		args = append(args, "--model", request.Model)
	}
	return args, request.System + "\n\n# The task\n\n" + request.Prompt
}

// isCopilotEvent reports whether a parsed line is one of the CLI's own
// events. GitHub publishes no schema for this stream, and a 1.0.x run writes
// dozens of event types, most of them deltas and status changes (CLI 1.0.129
// wrote 30 kinds and over 600 lines for a two-file review). The envelope is
// stable: a type and a timestamp, or the terminal result. Most types are dotted, but not all: an
// authenticated run also writes prompt_cache_break, about 10 KB a line. The
// formatter turns the events it knows into lines and drops the rest, so the
// log stays readable; any line that is not an event passes through.
func isCopilotEvent(e copilotEvent) bool {
	return e.Type == "result" || (e.Type != "" && e.Timestamp != "")
}

type copilotEvent struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Data      struct {
		SelectedModel string `json:"selectedModel"`
		NewModel      string `json:"newModel"`
		Model         string `json:"model"`
		Content       string `json:"content"`
		Message       string `json:"message"`
		OutputTokens  int64  `json:"outputTokens"`
		ToolName      string `json:"toolName"`
		ToolCallID    string `json:"toolCallId"`
		// Arguments is an object for most tools and a patch string for
		// apply_patch.
		Arguments    json.RawMessage `json:"arguments"`
		Success      *bool           `json:"success"`
		Usage        *copilotUsage   `json:"usage"`
		TotalNanoAiu float64         `json:"totalNanoAiu"`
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
	// session.usage_checkpoint carries the session's running bill.
	var sessionNanoAiu float64
	tools := map[string]string{}
	err := eachLine(r, w, cwd, func(line string) ([]string, bool) {
		var e copilotEvent
		if !strings.HasPrefix(line, "{") || json.Unmarshal([]byte(line), &e) != nil || !isCopilotEvent(e) {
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
			// The CLI starts on "auto"; the model it picks arrives with the
			// first message.
			if e.Data.NewModel != "" && e.Data.NewModel != "auto" {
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
		case "session.usage_checkpoint":
			sessionNanoAiu = max(sessionNanoAiu, e.Data.TotalNanoAiu)
			return nil, true
		case "session.error", "error":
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
	} else if messageTokens > 0 || sessionNanoAiu > 0 {
		// CLI 1.0.129 writes no per-call usage rows: the per-message output
		// tokens are the only token counts it gives.
		usage = &Usage{Tokens: messageTokens, CostUnknown: true}
	}
	if usage != nil && sessionNanoAiu > 0 {
		// The session's own running total is the whole bill, priced or not
		// per call.
		usage.Cost, usage.CostUnknown = sessionNanoAiu/nanoAiuPerUSD, false
	}
	return withModel(usage, model), err
}

// copilotAction names one tool call in a few words.
func copilotAction(e copilotEvent, cwd string) string {
	var arguments map[string]any
	_ = json.Unmarshal(e.Data.Arguments, &arguments)
	text := func(key string) string {
		value, _ := arguments[key].(string)
		return value
	}
	path := func() string { return relative(cwd, text("path")) }
	switch e.Data.ToolName {
	case "bash", "shell":
		return "Run " + firstLine(text("command"), 160)
	case "apply_patch":
		var patch string
		_ = json.Unmarshal(e.Data.Arguments, &patch)
		if action := patchAction(patch, cwd); action != "" {
			return action
		}
	case "edit":
		return "Edit " + path()
	case "create":
		return "Write " + path()
	case "view":
		return "Read " + path()
	case "grep", "rg":
		return "Search for " + firstLine(text("pattern"), 120)
	case "glob":
		return "Find " + firstLine(text("pattern"), 120)
	}
	return "Use " + e.Data.ToolName
}

// patchAction names the first file an apply_patch call touches: a patch's
// "*** Add File:", "*** Update File:" and "*** Delete File:" headers.
func patchAction(patch, cwd string) string {
	verbs := []struct{ header, verb string }{{"*** Add File: ", "Write "}, {"*** Update File: ", "Edit "}, {"*** Delete File: ", "Delete "}}
	for _, line := range strings.Split(patch, "\n") {
		for _, v := range verbs {
			if file, ok := strings.CutPrefix(line, v.header); ok {
				return v.verb + relative(cwd, strings.TrimSpace(file))
			}
		}
	}
	return ""
}
