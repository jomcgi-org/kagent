package driver

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/trace"

	"github.com/kagent-dev/kagent/go/harness/runtime"
)

type recordingSink struct {
	sessions []runtime.SessionStarted
	text     strings.Builder
	models   []runtime.ModelCall
	calls    []runtime.ToolCall
	results  []runtime.ToolResult
	onText   func()
}

func (s *recordingSink) SessionStarted(event runtime.SessionStarted) error {
	s.sessions = append(s.sessions, event)
	return nil
}
func (s *recordingSink) TextDelta(event runtime.TextDelta) error {
	s.text.WriteString(event.Text)
	if s.onText != nil {
		s.onText()
	}
	return nil
}
func (s *recordingSink) ToolCall(event runtime.ToolCall) error {
	s.calls = append(s.calls, event)
	return nil
}
func (s *recordingSink) ToolResult(event runtime.ToolResult) error {
	s.results = append(s.results, event)
	return nil
}
func (s *recordingSink) ModelCall(event runtime.ModelCall) { s.models = append(s.models, event) }

func TestTraceEnvironment(t *testing.T) {
	traceID, err := trace.TraceIDFromHex("0102030405060708090a0b0c0d0e0f10")
	if err != nil {
		t.Fatal(err)
	}
	spanID, err := trace.SpanIDFromHex("0102030405060708")
	if err != nil {
		t.Fatal(err)
	}
	state, err := trace.ParseTraceState("vendor=value")
	if err != nil {
		t.Fatal(err)
	}
	ctxWithTraceState := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: traceID, SpanID: spanID, TraceFlags: trace.FlagsSampled, TraceState: state,
	}))
	ctxWithoutTraceState := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: traceID, SpanID: spanID, TraceFlags: trace.FlagsSampled,
	}))
	for _, test := range []struct {
		name string
		ctx  context.Context
		want []string
	}{
		{
			name: "replace stale trace context",
			ctx:  ctxWithTraceState,
			want: []string{
				"PATH=/bin",
				"TRACEPARENT=00-0102030405060708090a0b0c0d0e0f10-0102030405060708-01",
				"TRACESTATE=vendor=value",
			},
		},
		{
			name: "remove stale trace state",
			ctx:  ctxWithoutTraceState,
			want: []string{
				"PATH=/bin",
				"TRACEPARENT=00-0102030405060708090a0b0c0d0e0f10-0102030405060708-01",
			},
		},
		{name: "remove stale trace context", ctx: t.Context(), want: []string{"PATH=/bin"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			environment := []string{"PATH=/bin", "TRACEPARENT=stale", "TRACESTATE=stale"}
			got := traceEnvironment(test.ctx, environment)
			if !slices.Equal(got, test.want) {
				t.Fatalf("trace environment = %q, want %q", got, test.want)
			}
			wantInput := []string{"PATH=/bin", "TRACEPARENT=stale", "TRACESTATE=stale"}
			if !slices.Equal(environment, wantInput) {
				t.Fatalf("input environment mutated to %q", environment)
			}
		})
	}
}

func TestProcessDriverArgumentsAndStream(t *testing.T) {
	dir := t.TempDir()
	capture := filepath.Join(dir, "args")
	executable := filepath.Join(dir, "claude")
	script := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo '2.1.329 (Claude Code)'; exit 0; fi\nprintf '%s\\n' \"$@\" > \"$CAPTURE\"\nIFS= read -r line\nprintf '%s\\n' \"$line\" > \"$CAPTURE.stdin\"\nprintf '%s\\n' '{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"11111111-1111-4111-8111-111111111111\"}' '{\"type\":\"result\",\"subtype\":\"success\",\"session_id\":\"11111111-1111-4111-8111-111111111111\"}'\ncat >/dev/null\n"
	if err := os.WriteFile(executable, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	agentsJSON := `{"reviewer":{"description":"Reviews changes","prompt":"Review carefully","tools":["Read"]}}`
	mcpConfigPath := filepath.Join(dir, "mcp.json")
	skillRoot := filepath.Join(dir, "generated-skills")
	d := NewProcessDriver(ProcessConfig{Executable: executable, ExpectedVersion: pinnedClaudeVersion, StrictVersion: true, Workspace: dir, Model: "claude-test", AppendSystemPromptFile: filepath.Join(dir, "system-prompt.txt"), AgentsJSON: agentsJSON, MCPConfigPath: mcpConfigPath, PluginDirs: []string{skillRoot, filepath.Join(dir, "plugin-a")}, Environment: []string{"CAPTURE=" + capture}, MaxEventBytes: 4096, MaxStderrBytes: 1024, InterruptGrace: time.Second})
	if err := d.Validate(t.Context()); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	sink := &recordingSink{}
	turn := runtime.Turn{Prompt: "hello", ContinuationID: "11111111-1111-4111-8111-111111111111"}
	outcome, err := d.Run(t.Context(), turn, sink)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if outcome.Failure != nil {
		t.Fatalf("Run() outcome = %#v", outcome)
	}
	args, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join(d.Args(turn), "\n") + "\n"
	if string(args) != want {
		t.Errorf("arguments = %q, want %q", args, want)
	}
	if strings.Contains(string(args), turn.Prompt) {
		t.Error("arguments carry the prompt, which belongs on stdin")
	}
	input, err := os.ReadFile(capture + ".stdin")
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"type":"user","message":{"role":"user","content":"hello"}}` + "\n"; string(input) != want {
		t.Errorf("stdin = %q, want %q", input, want)
	}
	for _, required := range []string{
		"--dangerously-skip-permissions\n",
		"--strict-mcp-config\n",
		"--input-format\nstream-json\n",
	} {
		if !strings.Contains(string(args), required) {
			t.Errorf("arguments do not contain required fixed policy flag %q", strings.TrimSpace(required))
		}
	}
	if !strings.Contains(string(args), "--agents\n"+agentsJSON+"\n") {
		t.Error("arguments do not contain compiler-owned local agents JSON")
	}
	if !strings.Contains(string(args), "--mcp-config\n"+mcpConfigPath+"\n") {
		t.Error("arguments do not contain compiler-owned MCP configuration")
	}
	if !strings.Contains(string(args), "--plugin-dir\n"+skillRoot+"\n") {
		t.Error("arguments do not expose compiler-owned skills")
	}
	if !strings.Contains(string(args), "--plugin-dir\n"+filepath.Join(dir, "plugin-a")+"\n") {
		t.Error("arguments do not load the native plugin directory")
	}
	if strings.Contains(string(args), "--permission-prompt-tool\n") {
		t.Error("arguments unexpectedly configure Claude's native permission bridge")
	}
	if len(sink.sessions) != 1 || sink.sessions[0].ContinuationID != turn.ContinuationID {
		t.Errorf("session events = %#v", sink.sessions)
	}
}

func TestProcessDriverParserFailureIncludesStderr(t *testing.T) {
	for _, test := range []struct {
		name   string
		script string
	}{
		{name: "exit before result", script: "echo 'resume failed' >&2\nexit 17\n"},
		{name: "malformed output from live process", script: "echo 'resume failed' >&2\necho 'invalid json'\nexec sleep 30\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			executable := filepath.Join(dir, "claude")
			if err := os.WriteFile(executable, []byte("#!/bin/sh\n"+test.script), 0o700); err != nil {
				t.Fatal(err)
			}
			d := NewProcessDriver(ProcessConfig{
				Executable: executable, Workspace: dir,
				MaxEventBytes: 4096, MaxStderrBytes: 1024, InterruptGrace: 50 * time.Millisecond,
			})
			started := time.Now()
			_, err := d.Run(t.Context(), runtime.Turn{Prompt: "hello"}, &recordingSink{})
			if err == nil || !strings.Contains(err.Error(), "resume failed") {
				t.Fatalf("Run() error = %v, want subprocess stderr", err)
			}
			if time.Since(started) > time.Second {
				t.Fatal("parser failure waited for the live subprocess to exit")
			}
		})
	}
}

func TestProcessDriverCancellation(t *testing.T) {
	dir := t.TempDir()
	executable := filepath.Join(dir, "claude")
	script := "#!/bin/sh\nprintf '%s\\n' '{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"11111111-1111-4111-8111-111111111111\"}'\nwhile :; do :; done\n"
	if err := os.WriteFile(executable, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	d := NewProcessDriver(ProcessConfig{Executable: executable, Workspace: dir, MaxEventBytes: 4096, MaxStderrBytes: 1024, InterruptGrace: 50 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	started := time.Now()
	_, err := d.Run(ctx, runtime.Turn{Prompt: "hello"}, &recordingSink{})
	if err != context.Canceled {
		t.Fatalf("Run() error = %v, want context canceled", err)
	}
	if time.Since(started) > time.Second {
		t.Fatalf("cancellation took too long")
	}
}

func TestProcessDriverCancellationKeepsTheOpenModelCall(t *testing.T) {
	dir, executable := writeFakeClaude(t, `#!/bin/sh
printf '%s\n' '{"type":"system","subtype":"init","session_id":"11111111-1111-4111-8111-111111111111"}'
printf '%s\n' '{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_1","model":"claude-opus-5-5","usage":{"input_tokens":5}}}}'
printf '%s\n' '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}}'
exec sleep 30
`)
	d := NewProcessDriver(ProcessConfig{
		Executable: executable, Workspace: dir,
		MaxEventBytes: 4096, MaxStderrBytes: 1024, InterruptGrace: 50 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(t.Context())
	sink := &recordingSink{onText: cancel}
	if _, err := d.Run(ctx, runtime.Turn{Prompt: "hello"}, sink); err != context.Canceled {
		t.Fatalf("Run() error = %v, want only context canceled", err)
	}
	if len(sink.models) != 1 || !sink.models[0].UsagePartial || sink.models[0].InputTokens != 5 || !sink.models[0].Canceled {
		t.Fatalf("model calls = %#v, want one canceled partial call", sink.models)
	}
}

func TestProcessDriverCrashMarksTheOpenModelCallAnError(t *testing.T) {
	dir, executable := writeFakeClaude(t, `#!/bin/sh
printf '%s\n' '{"type":"system","subtype":"init","session_id":"11111111-1111-4111-8111-111111111111"}'
printf '%s\n' '{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_1","model":"claude-opus-5-5","usage":{"input_tokens":5}}}}'
exit 1
`)
	d := NewProcessDriver(ProcessConfig{
		Executable: executable, Workspace: dir,
		MaxEventBytes: 4096, MaxStderrBytes: 1024, InterruptGrace: 50 * time.Millisecond,
	})
	sink := &recordingSink{}
	if _, err := d.Run(t.Context(), runtime.Turn{Prompt: "hello"}, sink); err == nil {
		t.Fatal("Run() succeeded, want the crash reported")
	}
	if len(sink.models) != 1 || !sink.models[0].UsagePartial || sink.models[0].Canceled || sink.models[0].StopReason != "error" {
		t.Fatalf("model calls = %#v, want one failed partial call", sink.models)
	}
}

func writeFakeClaude(t *testing.T, script string) (dir, executable string) {
	t.Helper()
	dir = t.TempDir()
	executable = filepath.Join(dir, "claude")
	if err := os.WriteFile(executable, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir, executable
}

func TestToolCallSplitsTheMCPName(t *testing.T) {
	for _, tc := range []struct {
		name, server, tool string
	}{
		{name: "mcp__kagent__k8s_get", server: "kagent", tool: "k8s_get"},
		{name: "mcp__kagent__k8s__get", server: "kagent", tool: "k8s__get"},
		{name: "mcp__kagent_tools__write", server: "kagent_tools", tool: "write"},
		{name: "Bash"},
		{name: "mcp__kagent"},
		{name: "mcp____write"},
		{name: "mcp__kagent__"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := &recordingSink{}
			if _, err := emitEvent(Event{Kind: EventToolActivity, ToolID: "toolu_1", ToolName: tc.name, ToolPhase: "started"}, sink, false); err != nil {
				t.Fatal(err)
			}
			if len(sink.calls) != 1 {
				t.Fatalf("calls = %+v, want one", sink.calls)
			}
			if call := sink.calls[0]; call.Name != tc.name || call.MCPServer != tc.server || call.MCPTool != tc.tool {
				t.Errorf("call = %+v, want server %q and tool %q", call, tc.server, tc.tool)
			}
		})
	}
}

func TestProcessDriverFailedResultExitIncludesResult(t *testing.T) {
	for _, test := range []struct {
		name   string
		result string
		want   []string
	}{
		{
			name:   "API error",
			result: `{"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error","result":"API Error: 400 the request was refused"}`,
			want:   []string{"result subtype=success terminal_reason=api_error: API Error: 400 the request was refused"},
		},
		{
			name:   "error subtype",
			result: `{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["first","second\nline"]}`,
			want:   []string{"result subtype=error_during_execution: first second line"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			executable := filepath.Join(dir, "claude")
			script := "#!/bin/sh\ncat >/dev/null\nprintf '%s\\n' '{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"11111111-1111-4111-8111-111111111111\"}' '" + test.result + "'\nexit 1\n"
			if err := os.WriteFile(executable, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			d := NewProcessDriver(ProcessConfig{
				Executable: executable, Workspace: dir,
				MaxEventBytes: 4096, MaxStderrBytes: 1024, InterruptGrace: time.Second,
			})
			_, err := d.Run(t.Context(), runtime.Turn{Prompt: "hello"}, &recordingSink{})
			if err == nil || !strings.HasPrefix(err.Error(), "claude exited with an error: exit status 1") {
				t.Fatalf("Run() error = %v, want the exit error", err)
			}
			for _, want := range test.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Run() error = %q, want it to contain %q", err, want)
				}
			}
		})
	}
}

func TestResultDetailKeepsTheEnd(t *testing.T) {
	long := strings.Repeat("é", maxResultDetail) + " the cause"
	got := resultDetail("success", "", long, nil)
	if !strings.HasSuffix(got, " the cause") || !strings.HasPrefix(got, "result subtype=success: ...") {
		t.Fatalf("resultDetail() = %q", got)
	}
	if text := strings.TrimPrefix(got, "result subtype=success: ..."); len(text) > maxResultDetail || !utf8.ValidString(text) {
		t.Fatalf("resultDetail() text has %d bytes, valid UTF-8 %v", len(text), utf8.ValidString(text))
	}
	if got := resultDetail("error_max_turns", "max_turns", "", nil); got != "result subtype=error_max_turns terminal_reason=max_turns" {
		t.Fatalf("resultDetail() = %q", got)
	}
}

func TestProcessDriverBackgroundTaskFollowUpTurn(t *testing.T) {
	dir, executable := writeFakeClaude(t, `#!/bin/sh
cat >/dev/null
printf '%s\n' '{"type":"system","subtype":"init","session_id":"11111111-1111-4111-8111-111111111111"}'
printf '%s\n' '{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_1","model":"m"}}}'
printf '%s\n' '{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}'
printf '%s\n' '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Started background timer."}}}'
printf '%s\n' '{"type":"assistant","message":{"id":"msg_1","content":[{"type":"text","text":"Started background timer."}]}}'
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"session_id":"11111111-1111-4111-8111-111111111111","result_index":0}'
printf '%s\n' '{"type":"system","subtype":"task_notification","task_id":"b1","status":"completed","session_id":"11111111-1111-4111-8111-111111111111"}'
printf '%s\n' '{"type":"system","subtype":"init","session_id":"11111111-1111-4111-8111-111111111111"}'
printf '%s\n' '{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_2","model":"m"}}}'
printf '%s\n' '{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}'
printf '%s\n' '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Timer finished."}}}'
printf '%s\n' '{"type":"assistant","message":{"id":"msg_2","content":[{"type":"text","text":"Timer finished."}]}}'
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"session_id":"11111111-1111-4111-8111-111111111111","result_index":1,"origin":{"kind":"task-notification"}}'
`)
	d := NewProcessDriver(ProcessConfig{
		Executable: executable, Workspace: dir,
		MaxEventBytes: 4096, MaxStderrBytes: 1024, InterruptGrace: time.Second,
	})
	sink := &recordingSink{}
	outcome, err := d.Run(t.Context(), runtime.Turn{Prompt: "start a timer"}, sink)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if outcome.Failure != nil {
		t.Fatalf("Run() outcome = %#v", outcome)
	}
	if len(sink.sessions) != 1 || sink.sessions[0].ContinuationID != "11111111-1111-4111-8111-111111111111" {
		t.Errorf("sessions = %#v, want single session start", sink.sessions)
	}
	if got := sink.text.String(); got != "Started background timer.\n\nTimer finished." {
		t.Errorf("text = %q, want %q", got, "Started background timer.\n\nTimer finished.")
	}
}

func TestProcessDriverRejectsSessionIDChangeOnFollowUpInit(t *testing.T) {
	dir, executable := writeFakeClaude(t, `#!/bin/sh
cat >/dev/null
printf '%s\n' '{"type":"system","subtype":"init","session_id":"11111111-1111-4111-8111-111111111111"}'
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"session_id":"11111111-1111-4111-8111-111111111111","result_index":0}'
printf '%s\n' '{"type":"system","subtype":"init","session_id":"22222222-2222-4222-8222-222222222222"}'
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"session_id":"22222222-2222-4222-8222-222222222222","result_index":1,"origin":{"kind":"task-notification"}}'
`)
	d := NewProcessDriver(ProcessConfig{
		Executable: executable, Workspace: dir,
		MaxEventBytes: 4096, MaxStderrBytes: 1024, InterruptGrace: time.Second,
	})
	_, err := d.Run(t.Context(), runtime.Turn{Prompt: "hello"}, &recordingSink{})
	if err == nil || !strings.Contains(err.Error(), "changed session ID") {
		t.Fatalf("Run() error = %v, want session ID change error", err)
	}
}
