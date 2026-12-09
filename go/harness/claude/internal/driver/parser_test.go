package driver

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/kagent-dev/kagent/go/harness/claude/config"
)

const pinnedClaudeVersion = "2.1.329"

func TestParseJSONLStreamingAndDeduplication(t *testing.T) {
	b, err := os.ReadFile("../../testdata/stream-success.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	for _, reader := range []io.Reader{bytes.NewReader(b), &fragmentReader{data: b, size: 3}} {
		var events []Event
		if err := parseJSONL(t.Context(), reader, 4096, map[string]modelUsage{}, nil, func(event Event) error {
			events = append(events, event)
			return nil
		}); err != nil {
			t.Fatalf("parseJSONL() error = %v", err)
		}
		var text strings.Builder
		for _, event := range events {
			if event.Kind == EventTextDelta {
				text.WriteString(event.Text)
			}
		}
		if text.String() != "hello" {
			t.Errorf("streamed text = %q, want hello", text.String())
		}
		if events[0].Kind != EventSessionStarted || events[len(events)-1].Kind != EventCompleted {
			t.Errorf("event boundaries = %q..%q", events[0].Kind, events[len(events)-1].Kind)
		}
	}
}

func TestParseJSONLBedrockTextAfterThinkingIsNotDuplicated(t *testing.T) {
	input := strings.Join([]string{
		`{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_bdrk"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"..."}}}`,
		`{"type":"assistant","message":{"id":"msg_bdrk","content":[{"type":"thinking","thinking":"..."}]}}`,
		`{"type":"stream_event","event":{"type":"content_block_stop","index":0}}`,
		`{"type":"stream_event","event":{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"alpha"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":" beta gamma"}}}`,
		`{"type":"assistant","message":{"id":"msg_bdrk","content":[{"type":"text","text":"alpha beta gamma"}]}}`,
		`{"type":"stream_event","event":{"type":"content_block_stop","index":1}}`,
		`{"type":"stream_event","event":{"type":"message_stop"}}`,
		`{"type":"result","subtype":"success","result":"alpha beta gamma"}`,
	}, "\n") + "\n"

	var text strings.Builder
	if err := parseJSONL(t.Context(), strings.NewReader(input), 4096, map[string]modelUsage{}, nil, func(event Event) error {
		if event.Kind == EventTextDelta {
			text.WriteString(event.Text)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if text.String() != "alpha beta gamma" {
		t.Fatalf("streamed text = %q, want alpha beta gamma", text.String())
	}
}

func TestParseJSONLTerminalFailure(t *testing.T) {
	b, err := os.ReadFile("../../testdata/stream-error.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var last Event
	if err := parseJSONL(t.Context(), bytes.NewReader(b), 4096, map[string]modelUsage{}, nil, func(event Event) error { last = event; return nil }); err != nil {
		t.Fatal(err)
	}
	if last.Kind != EventFailed || last.SafeMessage != "budget limit reached" {
		t.Fatalf("last event = %#v", last)
	}
}

func TestParseJSONLBuiltInToolLifecycle(t *testing.T) {
	input := strings.Join([]string{
		`{"type":"system","subtype":"init","session_id":"11111111-1111-4111-8111-111111111111"}`,
		`{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_tool"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"tool-1","name":"Read","input":{}}}}`,
		`{"type":"assistant","message":{"id":"msg_tool","content":[{"type":"tool_use","id":"tool-1","name":"Read","input":{"file_path":"/data/workspace/README.md"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-1","content":"file contents","is_error":false}]}}`,
		`{"type":"assistant","message":{"id":"msg_edit","content":[{"type":"tool_use","id":"tool-2","name":"Edit","input":{"file_path":"/data/workspace/missing.md"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-2","content":[{"type":"text","text":"file not found"}],"is_error":true}]}}`,
		`{"type":"assistant","message":{"id":"msg_done","content":[{"type":"text","text":"done"}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"done"}`,
	}, "\n") + "\n"
	var events []Event
	if err := parseJSONL(t.Context(), strings.NewReader(input), 4096, map[string]modelUsage{}, nil, func(event Event) error {
		events = append(events, event)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var tools []Event
	for _, event := range events {
		if event.Kind == EventToolActivity {
			tools = append(tools, event)
		}
	}
	if len(tools) != 4 {
		t.Fatalf("tool events = %#v, want two calls and results", tools)
	}
	if tools[0].ToolPhase != "started" || tools[0].ToolID != "tool-1" || tools[0].ToolName != "Read" || tools[0].Metadata["file_path"] != "/data/workspace/README.md" {
		t.Fatalf("tool call = %#v", tools[0])
	}
	if tools[1].ToolPhase != "completed" || tools[1].ToolID != "tool-1" || tools[1].ToolName != "Read" || tools[1].ToolResult != "file contents" || tools[1].ToolError {
		t.Fatalf("tool result = %#v", tools[1])
	}
	if tools[2].ToolPhase != "started" || tools[2].ToolID != "tool-2" || tools[2].ToolName != "Edit" {
		t.Fatalf("second tool call = %#v", tools[2])
	}
	if tools[3].ToolPhase != "completed" || tools[3].ToolID != "tool-2" || tools[3].ToolName != "Edit" || !tools[3].ToolError {
		t.Fatalf("failed tool result = %#v", tools[3])
	}
}

func TestParseJSONLIgnoresSubagentTaskNotificationResult(t *testing.T) {
	input := strings.Join([]string{
		`{"type":"system","subtype":"init","session_id":"11111111-1111-4111-8111-111111111111"}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"parent done","session_id":"parent"}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"child done","session_id":"child","origin":{"kind":"task-notification"}}`,
	}, "\n") + "\n"
	var terminal []Event
	if err := parseJSONL(t.Context(), strings.NewReader(input), 4096, map[string]modelUsage{}, nil, func(event Event) error {
		if event.Kind == EventCompleted || event.Kind == EventFailed {
			terminal = append(terminal, event)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(terminal) != 1 || terminal[0].Kind != EventCompleted || terminal[0].SessionID != "parent" {
		t.Fatalf("terminal events = %#v, want only the parent result", terminal)
	}
}

func TestParseJSONLRejectsInvalidToolLifecycle(t *testing.T) {
	tests := []struct {
		name  string
		lines []string
		want  string
	}{
		{
			name: "unknown result",
			lines: []string{
				`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"missing","content":"result"}]}}`,
			},
			want: "unknown tool_use id",
		},
		{
			name: "duplicate result",
			lines: []string{
				`{"type":"assistant","message":{"id":"msg","content":[{"type":"tool_use","id":"tool-1","name":"Edit","input":{}}]}}`,
				`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-1","content":"ok"}]}}`,
				`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-1","content":"again"}]}}`,
			},
			want: "more than once",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := strings.Join(tt.lines, "\n") + "\n"
			err := parseJSONL(t.Context(), strings.NewReader(input), 4096, map[string]modelUsage{}, nil, func(Event) error { return nil })
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("parseJSONL() error = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestParseJSONLErrors(t *testing.T) {
	tests := []struct {
		name  string
		input string
		max   int
		want  string
	}{
		{name: "malformed", input: "{nope}\n", max: 100, want: "decode Claude event"},
		{name: "oversized", input: strings.Repeat("x", 101) + "\n", max: 100, want: "exceeds 100 bytes"},
		{name: "missing terminal", input: `{"type":"system","subtype":"init","session_id":"11111111-1111-4111-8111-111111111111"}` + "\n", max: 1024, want: "without a terminal"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := parseJSONL(t.Context(), strings.NewReader(tt.input), tt.max, nil, nil, func(Event) error { return nil })
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("parseJSONL() error = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestParseJSONLPropagatesEmitterError(t *testing.T) {
	want := errors.New("stop")
	input := `{"type":"result","subtype":"success"}` + "\n"
	if err := parseJSONL(t.Context(), strings.NewReader(input), 1024, nil, nil, func(Event) error { return want }); !errors.Is(err, want) {
		t.Fatalf("ParseJSONL() error = %v, want %v", err, want)
	}
}

type fragmentReader struct {
	data []byte
	size int
}

func (r *fragmentReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := min(r.size, len(r.data), len(p))
	copy(p, r.data[:n])
	r.data = r.data[n:]
	return n, nil
}

func TestParseJSONLReportsReadAndFlushErrors(t *testing.T) {
	readErr, emitErr := errors.New("pipe broke"), errors.New("sink failed")
	line := `{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_1","model":"m"}}}` + "\n"
	reader := io.MultiReader(strings.NewReader(line), iotest.ErrReader(readErr))
	err := parseJSONL(t.Context(), reader, 4096, map[string]modelUsage{}, nil, func(event Event) error {
		if event.Kind == EventModelCall {
			return emitErr
		}
		return nil
	})
	if !errors.Is(err, readErr) || !errors.Is(err, emitErr) {
		t.Fatalf("ParseJSONL() error = %v, want both the read and the flush error", err)
	}
}

func TestClaudeFinishReason(t *testing.T) {
	for stopReason, want := range map[string]string{
		"end_turn":                      "stop",
		"stop_sequence":                 "stop",
		"tool_use":                      "tool_call",
		"max_tokens":                    "length",
		"model_context_window_exceeded": "length",
		"refusal":                       "content_filter",
		"pause_turn":                    "pause_turn",
		"":                              "",
	} {
		if got := claudeFinishReason(stopReason); got != want {
			t.Errorf("claudeFinishReason(%q) = %q, want %q", stopReason, got, want)
		}
	}
}

func TestParseJSONLToolResultWithImage(t *testing.T) {
	image := strings.Repeat("A", 700_000)
	result := `[{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"` + image + `"}}]`
	input := strings.Join([]string{
		`{"type":"assistant","message":{"id":"msg_tool","content":[{"type":"tool_use","id":"tool-1","name":"mcp__kagent__read_sandbox_file","input":{}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-1","content":` + result + `}]},"tool_use_result":` + result + `}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"done"}`,
	}, "\n") + "\n"
	var completed bool
	if err := parseJSONL(t.Context(), strings.NewReader(input), config.Production("", "").MaxEventBytes, nil, nil, func(event Event) error {
		completed = completed || (event.Kind == EventToolActivity && event.ToolPhase == "completed")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !completed {
		t.Fatal("the tool result carrying an image was not emitted")
	}
}

func TestParseDeferredResultAndResumedToolResult(t *testing.T) {
	deferred := `{"type":"result","subtype":"success","session_id":"session","stop_reason":"tool_deferred","deferred_tool_use":{"id":"call","name":"mcp__protected__write","input":{"value":7}}}`
	var events []Event
	if err := parseJSONL(t.Context(), strings.NewReader(deferred), 4096, map[string]modelUsage{}, nil, func(event Event) error { events = append(events, event); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Kind != EventDeferred || events[0].Deferred.ID != "call" {
		t.Fatalf("invalid deferred events: %#v", events)
	}
	resumed := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"call","content":"ok"}]}}` + "\n" + `{"type":"result","subtype":"success","session_id":"session","result":"done"}`
	var results []Event
	if err := parseJSONL(t.Context(), strings.NewReader(resumed), 4096, nil, events[0].Deferred, func(event Event) error { results = append(results, event); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 || results[0].ToolName != "mcp__protected__write" || results[0].ToolID != "call" || results[1].Kind != EventCompleted {
		t.Fatalf("invalid resumed events: %#v", results)
	}
}

func TestParseRejectsMalformedDeferredResult(t *testing.T) {
	for _, line := range []string{
		`{"type":"result","subtype":"success","session_id":"session","stop_reason":"tool_deferred"}`,
		`{"type":"result","subtype":"success","stop_reason":"tool_deferred","deferred_tool_use":{"id":"call","name":"write"}}`,
		`{"type":"result","subtype":"success","is_error":true,"session_id":"session","stop_reason":"tool_deferred","deferred_tool_use":{"id":"call","name":"write"}}`,
	} {
		if err := parseJSONL(t.Context(), strings.NewReader(line), 4096, map[string]modelUsage{}, nil, func(Event) error { return nil }); err == nil {
			t.Fatalf("malformed deferred result accepted: %s", line)
		}
	}
}

func TestParseJSONLBackgroundTaskFollowUpTurn(t *testing.T) {
	const sid = "11111111-1111-4111-8111-111111111111"
	input := strings.Join([]string{
		`{"type":"system","subtype":"init","session_id":"` + sid + `"}`,
		`{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_1","model":"m","usage":{"input_tokens":4}}}}`,
		`{"type":"assistant","message":{"id":"msg_1","content":[{"type":"tool_use","id":"tool-bg","name":"Bash","input":{"command":"sleep 1","run_in_background":true}}]}}`,
		`{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":10}}}`,
		`{"type":"system","subtype":"background_tasks_changed","tasks":[{"task_id":"b1","task_type":"local_bash"}],"session_id":"` + sid + `"}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-bg","content":"started","is_error":false}]}}`,
		`{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_2","model":"m","usage":{"input_tokens":6}}}}`,
		`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Started."}}}`,
		`{"type":"assistant","message":{"id":"msg_2","content":[{"type":"text","text":"Started."}]}}`,
		`{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}}`,
		`{"type":"result","subtype":"success","is_error":false,"session_id":"` + sid + `","result_index":0,"modelUsage":{"m":{"inputTokens":110,"outputTokens":35}}}`,
		`{"type":"system","subtype":"task_notification","task_id":"b1","status":"completed","session_id":"` + sid + `"}`,
		`{"type":"system","subtype":"background_tasks_changed","tasks":[],"session_id":"` + sid + `"}`,
		`{"type":"system","subtype":"init","session_id":"` + sid + `"}`,
		`{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_3","model":"m","usage":{"input_tokens":8}}}}`,
		`{"type":"assistant","message":{"id":"msg_3","content":[{"type":"tool_use","id":"tool-read","name":"Read","input":{"file_path":"/tmp/out"}}]}}`,
		`{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":7}}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-read","content":"done","is_error":false}]}}`,
		`{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_4","model":"m","usage":{"input_tokens":12}}}}`,
		`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Finished."}}}`,
		`{"type":"assistant","message":{"id":"msg_4","content":[{"type":"text","text":"Finished."}]}}`,
		`{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":8}}}`,
		`{"type":"result","subtype":"success","is_error":false,"session_id":"` + sid + `","result_index":1,"origin":{"kind":"task-notification"},"modelUsage":{"m":{"inputTokens":130,"outputTokens":50}}}`,
	}, "\n") + "\n"

	var (
		sessions   int
		text       strings.Builder
		tools      []string
		usageOnly  []Event
		terminal   []Event
		modelCalls int
	)
	if err := parseJSONL(t.Context(), strings.NewReader(input), 4096, map[string]modelUsage{}, nil, func(event Event) error {
		switch event.Kind {
		case EventSessionStarted:
			sessions++
		case EventTextDelta:
			text.WriteString(event.Text)
		case EventToolActivity:
			if event.ToolPhase == "started" {
				tools = append(tools, event.ToolName)
			}
		case EventModelCall:
			if event.ModelCall.UsageOnly {
				usageOnly = append(usageOnly, event)
			} else {
				modelCalls++
			}
		case EventCompleted, EventFailed, EventDeferred:
			terminal = append(terminal, event)
		}
		return nil
	}); err != nil {
		t.Fatalf("parseJSONL() error = %v", err)
	}
	if sessions != 1 {
		t.Errorf("EventSessionStarted count = %d, want 1", sessions)
	}
	if got := strings.Join(tools, ","); got != "Bash,Read" {
		t.Errorf("tools = %q, want Bash,Read", got)
	}
	if text.String() != "Started.Finished." {
		t.Errorf("text = %q, want Started.Finished. (tool call resets text run)", text.String())
	}
	if modelCalls != 4 {
		t.Errorf("modelCalls = %d, want 4", modelCalls)
	}
	// Cumulative modelUsage (130 in, 50 out) minus 4 streamed calls (30 in, 30 out) = 100 in, 20 out, emitted once.
	if len(usageOnly) != 1 || usageOnly[0].ModelCall.InputTokens != 100 || usageOnly[0].ModelCall.OutputTokens != 20 {
		t.Errorf("usageOnly = %#v, want single UsageOnly(100 in, 20 out)", usageOnly)
	}
	if len(terminal) != 1 || terminal[0].Kind != EventCompleted || terminal[0].SessionID != sid {
		t.Fatalf("terminal = %#v, want single EventCompleted(%s)", terminal, sid)
	}
}

func TestParseJSONLBackgroundTaskFollowUpWithoutToolsSeparatesText(t *testing.T) {
	const sid = "11111111-1111-4111-8111-111111111111"
	input := strings.Join([]string{
		`{"type":"system","subtype":"init","session_id":"` + sid + `"}`,
		`{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_1","model":"m"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Started."}}}`,
		`{"type":"assistant","message":{"id":"msg_1","content":[{"type":"text","text":"Started."}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"session_id":"` + sid + `","result_index":0}`,
		`{"type":"system","subtype":"init","session_id":"` + sid + `"}`,
		`{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_2","model":"m"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Done."}}}`,
		`{"type":"assistant","message":{"id":"msg_2","content":[{"type":"text","text":"Done."}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"session_id":"` + sid + `","result_index":1,"origin":{"kind":"task-notification"}}`,
	}, "\n") + "\n"

	var text strings.Builder
	if err := parseJSONL(t.Context(), strings.NewReader(input), 4096, map[string]modelUsage{}, nil, func(event Event) error {
		if event.Kind == EventTextDelta {
			text.WriteString(event.Text)
		}
		return nil
	}); err != nil {
		t.Fatalf("parseJSONL() error = %v", err)
	}
	if text.String() != "Started.\n\nDone." {
		t.Fatalf("text = %q, want %q", text.String(), "Started.\n\nDone.")
	}
}

func TestParseJSONLBackgroundTaskFollowUpEdgeCases(t *testing.T) {
	const sid = "11111111-1111-4111-8111-111111111111"
	t.Run("follow-up failure becomes terminal", func(t *testing.T) {
		input := strings.Join([]string{
			`{"type":"system","subtype":"init","session_id":"` + sid + `"}`,
			`{"type":"result","subtype":"success","is_error":false,"session_id":"` + sid + `","result_index":0}`,
			`{"type":"system","subtype":"init","session_id":"` + sid + `"}`,
			`{"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error","result":"rate limited","session_id":"` + sid + `","result_index":1,"origin":{"kind":"task-notification"}}`,
		}, "\n") + "\n"
		var last Event
		if err := parseJSONL(t.Context(), strings.NewReader(input), 4096, map[string]modelUsage{}, nil, func(event Event) error {
			last = event
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if last.Kind != EventFailed || last.SafeMessage != "rate limited" || !strings.Contains(last.Detail, "terminal_reason=api_error") {
			t.Fatalf("last = %#v, want EventFailed with rate limited", last)
		}
	})

	t.Run("truncated follow-up turn fails", func(t *testing.T) {
		input := strings.Join([]string{
			`{"type":"system","subtype":"init","session_id":"` + sid + `"}`,
			`{"type":"result","subtype":"success","is_error":false,"session_id":"` + sid + `","result_index":0}`,
			`{"type":"system","subtype":"init","session_id":"` + sid + `"}`,
		}, "\n") + "\n"
		err := parseJSONL(t.Context(), strings.NewReader(input), 4096, map[string]modelUsage{}, nil, func(Event) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "without a terminal") {
			t.Fatalf("parseJSONL() error = %v, want missing terminal error", err)
		}
	})

	t.Run("deferred tool in follow-up turn", func(t *testing.T) {
		input := strings.Join([]string{
			`{"type":"system","subtype":"init","session_id":"` + sid + `"}`,
			`{"type":"result","subtype":"success","is_error":false,"session_id":"` + sid + `","result_index":0}`,
			`{"type":"system","subtype":"init","session_id":"` + sid + `"}`,
			`{"type":"result","subtype":"success","session_id":"` + sid + `","stop_reason":"tool_deferred","deferred_tool_use":{"id":"call-2","name":"mcp__protected__write","input":{"k":"v"}},"origin":{"kind":"task-notification"}}`,
		}, "\n") + "\n"
		var last Event
		if err := parseJSONL(t.Context(), strings.NewReader(input), 4096, map[string]modelUsage{}, nil, func(event Event) error {
			last = event
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if last.Kind != EventDeferred || last.Deferred == nil || last.Deferred.ID != "call-2" {
			t.Fatalf("last = %#v, want EventDeferred(call-2)", last)
		}
	})

	t.Run("events after deferred result are rejected", func(t *testing.T) {
		for _, extra := range []string{
			`{"type":"system","subtype":"init","session_id":"` + sid + `"}`,
			`{"type":"result","subtype":"success","session_id":"` + sid + `","stop_reason":"tool_deferred","deferred_tool_use":{"id":"call-2","name":"write"}}`,
		} {
			input := strings.Join([]string{
				`{"type":"system","subtype":"init","session_id":"` + sid + `"}`,
				`{"type":"result","subtype":"success","session_id":"` + sid + `","stop_reason":"tool_deferred","deferred_tool_use":{"id":"call-1","name":"write"}}`,
				extra,
			}, "\n") + "\n"
			if err := parseJSONL(t.Context(), strings.NewReader(input), 4096, map[string]modelUsage{}, nil, func(Event) error { return nil }); err == nil {
				t.Fatalf("accepted line after deferred result: %s", extra)
			}
		}
	})
}
