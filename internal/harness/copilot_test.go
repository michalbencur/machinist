package harness

import (
	"bytes"
	"math"
	"strings"
	"testing"
)

// copilotStream is a Copilot CLI run with the usage rows a 1.0.x CLI writes:
// one model call reported twice (assistant.usage and session.usage_record
// share an apiCallId and must not be summed) and one reported once. A failing
// command, an edit, a hidden reasoning block and an unknown event are added.
const copilotStream = `{"type":"session.start","data":{"sessionId":"s1","selectedModel":"gpt-5.4","context":{"cwd":"/work"}},"id":"e1","timestamp":"2026-12-01T10:00:00Z"}
{"type":"user.message","data":{"content":"ignored echo of the prompt"}}
{"type":"assistant.message","data":{"model":"gpt-5.4","content":"Looking at the retry.","outputTokens":12}}
{"type":"tool.execution_start","data":{"toolCallId":"c1","toolName":"shell","arguments":{"command":"go test ./..."}}}
{"type":"tool.execution_complete","data":{"toolCallId":"c1","success":false}}
{"type":"tool.execution_start","data":{"toolCallId":"c2","toolName":"edit","arguments":{"path":"/work/upload.go","old_str":"a","new_str":"b"}}}
{"type":"tool.execution_complete","data":{"toolCallId":"c2","success":true}}
{"type":"assistant.reasoning","data":{"content":"hidden thinking"}}
{"type":"session.usage_record","data":{"usage":{"model":"gpt-5.4","apiCallId":"a1","inputTokens":1000,"outputTokens":120,"cacheReadTokens":800,"cacheWriteTokens":50,"copilotUsage":{"totalNanoAiu":5000000000}}}}
{"type":"assistant.usage","data":{"usage":{"model":"gpt-5.4","apiCallId":"a1","inputTokens":1000,"outputTokens":120,"cacheReadTokens":800,"cacheWriteTokens":50,"copilotUsage":{"totalNanoAiu":5000000000}}}}
{"type":"session.usage_record","data":{"usage":{"model":"gpt-5.4","apiCallId":"a2","inputTokens":500,"outputTokens":30,"copilotUsage":{"totalNanoAiu":1000000000}}}}
not json at all
{"type":"session.shutdown","data":{"shutdownType":"normal","totalPremiumRequests":2}}
{"type":"result","exitCode":0,"usage":{"premiumRequests":2,"totalApiDurationMs":185000,"sessionDurationMs":192400}}
`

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
		"{\"type\":\"session.shutdown\",\"data\":{\"shutdownType\":\"normal\",\"totalPremiumRequests\":2}}",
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
	const stream = `{"type":"session.usage_record","data":{"usage":{"apiCallId":"a1","inputTokens":100,"outputTokens":10,"copilotUsage":{"totalNanoAiu":1000000000}}}}
{"type":"session.usage_record","data":{"usage":{"apiCallId":"a2","inputTokens":50,"outputTokens":5}}}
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
	const stream = `{"type":"assistant.usage","data":{"usage":{"apiCallId":"a1","inputTokens":100,"outputTokens":10}}}
{"type":"session.usage_record","data":{"usage":{"apiCallId":"a1","inputTokens":100,"outputTokens":10,"copilotUsage":{"totalNanoAiu":2000000000}}}}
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
	const stream = `{"type":"session.start","data":{"sessionId":"s1"}}
{"type":"assistant.message","data":{"content":"Halfway.","outputTokens":40}}
{"type":"assistant.message","data":{"content":"Done.","outputTokens":7}}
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
	const stream = `{"type":"session.error","data":{"message":"Not authorized: token does not have Copilot Requests"}}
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
