package harness

import (
	"bytes"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// copilotStream is a Copilot CLI run with the usage rows a 1.0.x CLI writes:
// one model call reported twice (assistant.usage and session.usage_record
// share an apiCallId and must not be summed) and one reported once. A failing
// command, an edit, a hidden reasoning block and an unknown event (dropped)
// are added.
const copilotStream = `{"type":"session.start","data":{"sessionId":"s1","selectedModel":"gpt-5.4","context":{"cwd":"/work"}},"id":"e1","timestamp":"2026-12-01T10:00:00Z"}
{"type":"user.message","data":{"content":"ignored echo of the prompt"},"timestamp":"2026-12-01T10:00:00Z"}
{"type":"assistant.message","data":{"model":"gpt-5.4","content":"Looking at the retry.","outputTokens":12},"timestamp":"2026-12-01T10:00:00Z"}
{"type":"tool.execution_start","data":{"toolCallId":"c1","toolName":"shell","arguments":{"command":"go test ./..."}},"timestamp":"2026-12-01T10:00:00Z"}
{"type":"tool.execution_complete","data":{"toolCallId":"c1","success":false},"timestamp":"2026-12-01T10:00:00Z"}
{"type":"tool.execution_start","data":{"toolCallId":"c2","toolName":"edit","arguments":{"path":"/work/upload.go","old_str":"a","new_str":"b"}},"timestamp":"2026-12-01T10:00:00Z"}
{"type":"tool.execution_complete","data":{"toolCallId":"c2","success":true},"timestamp":"2026-12-01T10:00:00Z"}
{"type":"assistant.reasoning","data":{"content":"hidden thinking"},"timestamp":"2026-12-01T10:00:00Z"}
{"type":"session.usage_record","data":{"usage":{"model":"gpt-5.4","apiCallId":"a1","inputTokens":1000,"outputTokens":120,"cacheReadTokens":800,"cacheWriteTokens":50,"copilotUsage":{"totalNanoAiu":5000000000}}},"timestamp":"2026-12-01T10:00:00Z"}
{"type":"assistant.usage","data":{"usage":{"model":"gpt-5.4","apiCallId":"a1","inputTokens":1000,"outputTokens":120,"cacheReadTokens":800,"cacheWriteTokens":50,"copilotUsage":{"totalNanoAiu":5000000000}}},"timestamp":"2026-12-01T10:00:00Z"}
{"type":"session.usage_record","data":{"usage":{"model":"gpt-5.4","apiCallId":"a2","inputTokens":500,"outputTokens":30,"copilotUsage":{"totalNanoAiu":1000000000}}},"timestamp":"2026-12-01T10:00:00Z"}
not json at all
{"type":"session.shutdown","data":{"shutdownType":"normal","totalPremiumRequests":2},"timestamp":"2026-12-01T10:00:00Z"}
{"type":"result","exitCode":0,"usage":{"premiumRequests":2,"totalApiDurationMs":185000,"sessionDurationMs":192400}}
`

// testdata/copilot-1.0.129.jsonl is a real run of Copilot CLI 1.0.129
// reviewing a file and writing review.json to a control directory beside the
// workspace, trimmed of opaque reasoning, telemetry and most delta events.
// That CLI writes no per-call usage rows: tokens are the messages' output
// tokens and the cost is the session checkpoint's AI units.
func TestCopilotFormatsARealRun(t *testing.T) {
	stream, err := os.ReadFile(filepath.Join("testdata", "copilot-1.0.129.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	usage, err := Copilot{}.Format(bytes.NewReader(stream), &out, "/work/workspace")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		"Copilot started",
		"I’m inspecting the implementation and repository diff, then I’ll record the review result in the control directory.",
		ActionPrefix + "Read calc.py",
		ActionPrefix + "Run git --no-pager status --short && git --no-pager diff --stat && git --no-pager diff -- calc.py",
		ActionPrefix + "Read /work/control",
		ActionPrefix + "Write /work/control/review.json",
		ActionPrefix + "Read /work/control/review.json",
		ActionPrefix + "Run python3 -m json.tool review.json >/dev/null 2>&1 || true; git --no-pager status --short -- calc.py",
		ActionPrefix + "Run python3 -m json.tool /work/control/review.json >/dev/null",
		"Reviewed `calc.py`; wrote the verdict to `review.json`.",
		"Finished in 22s, 1 premium requests",
	}, "\n") + "\n"
	if out.String() != want {
		t.Fatalf("output =\n%s\nwant\n%s", out.String(), want)
	}
	// 264152000 nano AI units / 1e11 = $0.00264152.
	if usage == nil || usage.Tokens != 702 || math.Abs(usage.Cost-0.00264152) > 1e-12 || usage.CostUnknown || usage.Model != "mai-code-2-flash" {
		t.Fatalf("usage = %+v", usage)
	}
}

// Per-call usage rows (assistant.usage, session.usage_record) are not in CLI
// 1.0.129's stream but are kept for CLIs that write them: one model call
// reported twice under one apiCallId must not be summed.
func TestCopilotFormatTurnsEventsIntoLines(t *testing.T) {
	var out bytes.Buffer
	usage, err := Copilot{}.Format(strings.NewReader(copilotStream), &out, "/work")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		"Copilot started with gpt-5.4",
		"Looking at the retry.",
		ActionPrefix + "Run go test ./...",
		"  failed: shell",
		ActionPrefix + "Edit upload.go",
		"not json at all",
		"Finished in 3m12s, 2 premium requests",
	}, "\n") + "\n"
	if out.String() != want {
		t.Fatalf("output =\n%s\nwant\n%s", out.String(), want)
	}
	// a1 counts once despite two rows: 1000+120, plus a2's 500+30.
	// Cost: 5e9 + 1e9 nano AI units, 6e9/1e11 = $0.06.
	if usage == nil || usage.Tokens != 1650 || math.Abs(usage.Cost-0.06) > 1e-9 || usage.CostUnknown || usage.Model != "gpt-5.4" {
		t.Fatalf("usage = %+v", usage)
	}
}

// A run whose calls only partly report AI units keeps the partial cost but
// flags it unknown, so the dashboard never shows a knowingly low cost as
// known.
func TestCopilotPartialCostStaysUnknown(t *testing.T) {
	const stream = `{"type":"session.usage_record","data":{"usage":{"apiCallId":"a1","inputTokens":100,"outputTokens":10,"copilotUsage":{"totalNanoAiu":1000000000}}},"timestamp":"2026-12-01T10:00:00Z"}
{"type":"session.usage_record","data":{"usage":{"apiCallId":"a2","inputTokens":50,"outputTokens":5}},"timestamp":"2026-12-01T10:00:00Z"}
{"type":"result","exitCode":0}
`
	var out bytes.Buffer
	usage, err := Copilot{}.Format(strings.NewReader(stream), &out, "")
	if err != nil {
		t.Fatal(err)
	}
	if usage == nil || usage.Tokens != 165 || usage.Cost != 0.01 || !usage.CostUnknown {
		t.Fatalf("usage = %+v", usage)
	}
}

// Two rows for one call with equal tokens keep the one that carries the bill.
func TestCopilotDedupKeepsThePricedRowOnATie(t *testing.T) {
	const stream = `{"type":"assistant.usage","data":{"usage":{"apiCallId":"a1","inputTokens":100,"outputTokens":10}},"timestamp":"2026-12-01T10:00:00Z"}
{"type":"session.usage_record","data":{"usage":{"apiCallId":"a1","inputTokens":100,"outputTokens":10,"copilotUsage":{"totalNanoAiu":2000000000}}},"timestamp":"2026-12-01T10:00:00Z"}
{"type":"result","exitCode":0}
`
	var out bytes.Buffer
	usage, err := Copilot{}.Format(strings.NewReader(stream), &out, "")
	if err != nil {
		t.Fatal(err)
	}
	if usage == nil || usage.Tokens != 110 || math.Abs(usage.Cost-0.02) > 1e-9 || usage.CostUnknown {
		t.Fatalf("usage = %+v", usage)
	}
}

// An older CLI reports no usage events; the per-message output tokens are all
// it gives, and the cost stays unknown.
func TestCopilotFallsBackToMessageTokens(t *testing.T) {
	const stream = `{"type":"session.start","data":{"sessionId":"s1"},"timestamp":"2026-12-01T10:00:00Z"}
{"type":"assistant.message","data":{"content":"Halfway.","outputTokens":40},"timestamp":"2026-12-01T10:00:00Z"}
{"type":"assistant.message","data":{"content":"Done.","outputTokens":7},"timestamp":"2026-12-01T10:00:00Z"}
{"type":"result","exitCode":0,"usage":{"premiumRequests":1,"sessionDurationMs":4000}}
`
	var out bytes.Buffer
	usage, err := Copilot{}.Format(strings.NewReader(stream), &out, "/work")
	if err != nil {
		t.Fatal(err)
	}
	if usage == nil || usage.Tokens != 47 || !usage.CostUnknown || usage.Model != "" {
		t.Fatalf("usage = %+v", usage)
	}
	if !strings.Contains(out.String(), "Copilot started\n") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestCopilotReportsAFailedRun(t *testing.T) {
	const stream = `{"type":"session.error","data":{"message":"Not authorized: token does not have Copilot Requests"},"timestamp":"2026-12-01T10:00:00Z"}
{"type":"result","exitCode":1,"usage":{"sessionDurationMs":4000}}
`
	var out bytes.Buffer
	usage, err := Copilot{}.Format(strings.NewReader(stream), &out, "/work")
	if err != nil {
		t.Fatal(err)
	}
	want := "Error: Not authorized: token does not have Copilot Requests\nStopped with exit code 1 in 4s\n"
	if out.String() != want {
		t.Fatalf("output = %q, want %q", out.String(), want)
	}
	if usage != nil {
		t.Fatalf("usage = %+v, want none", usage)
	}
}

// Events the formatter does not know are dropped, dotted or not; JSON that
// is not an event still passes through.
func TestCopilotDropsUnknownEvents(t *testing.T) {
	in := `{"type":"assistant.reasoning_delta","data":{"deltaContent":"x"},"timestamp":"2026-12-24T09:21:41Z"}
{"type":"prompt_cache_break","data":{"primaryReason":"unknown"},"ephemeral":true,"timestamp":"2026-12-24T09:21:41Z"}
{"type":"note","data":{}}
`
	var out bytes.Buffer
	if _, err := (Copilot{}).Format(strings.NewReader(in), &out, ""); err != nil {
		t.Fatal(err)
	}
	if want := "{\"type\":\"note\",\"data\":{}}\n"; out.String() != want {
		t.Fatalf("got %q, want %q", out.String(), want)
	}
}

func TestCopilotFormatPassesOtherOutputThrough(t *testing.T) {
	var out bytes.Buffer
	in := "hello\n{\"not\":\"an event\"}\n{\"type\":broken\nnull\n"
	usage, err := Copilot{}.Format(strings.NewReader(in), &out, "")
	if err != nil || usage != nil {
		t.Fatalf("usage = %v, err = %v", usage, err)
	}
	if out.String() != in {
		t.Fatalf("got %q", out.String())
	}
}
