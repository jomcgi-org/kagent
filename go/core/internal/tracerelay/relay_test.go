package tracerelay

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdkresource "go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	collectortracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	resourcev1 "go.opentelemetry.io/proto/otlp/resource/v1"
	tracev1 "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	grpccodes "google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/kagent-dev/kagent/go/core/pkg/auth"
	"github.com/kagent-dev/kagent/go/pkg/telemetry"
)

const testSession = "33333333-3333-4333-8333-333333333333"

type fakeClient struct {
	mu       sync.Mutex
	uploaded [][]*tracev1.ResourceSpans
	err      error
}

func (c *fakeClient) Start(context.Context) error { return nil }
func (c *fakeClient) Stop(context.Context) error  { return nil }
func (c *fakeClient) UploadTraces(_ context.Context, spans []*tracev1.ResourceSpans) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.uploaded = append(c.uploaded, spans)
	return c.err
}

type session struct{ principal auth.Principal }

func (s session) Principal() auth.Principal { return s.principal }

func runtimeContext(ctx context.Context) context.Context {
	return auth.AuthSessionTo(ctx, session{auth.Principal{ID: "actor", RuntimeBinding: &auth.RuntimeBinding{SessionID: testSession}}})
}

func str(key, value string) *commonv1.KeyValue {
	return &commonv1.KeyValue{Key: key, Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{StringValue: value}}}
}

func attributes(in []*commonv1.KeyValue) map[string]*commonv1.AnyValue {
	out := map[string]*commonv1.AnyValue{}
	for _, kv := range in {
		out[kv.GetKey()] = kv.GetValue()
	}
	return out
}

func span(name string, attrs ...*commonv1.KeyValue) *tracev1.Span {
	return &tracev1.Span{
		TraceId: []byte("0123456789abcdef"), SpanId: []byte("01234567"), Name: name,
		StartTimeUnixNano: 1, EndTimeUnixNano: 2, Attributes: attrs,
		TraceState: "vendor=secret",
		Status:     &tracev1.Status{Code: tracev1.Status_STATUS_CODE_ERROR, Message: "prompt text in an error"},
		Events: []*tracev1.Span_Event{{Name: "exception", TimeUnixNano: 2, Attributes: []*commonv1.KeyValue{
			str("exception.type", "ValueError"), str("exception.message", "secret detail"),
		}}},
		Links: []*tracev1.Span_Link{{TraceId: []byte("fedcba9876543210"), SpanId: []byte("76543210"), Attributes: []*commonv1.KeyValue{str("note", "free text")}}},
	}
}

func TestSanitizeKeepsOnlyAllowlistedData(t *testing.T) {
	in := []*tracev1.ResourceSpans{{
		Resource: &resourcev1.Resource{Attributes: []*commonv1.KeyValue{
			str("service.name", "factory-connector"), str("kagent.session.id", "forged"),
			str("kagent.runtime", "codex"), str("k8s.pod.name", "actor-pod"),
		}},
		ScopeSpans: []*tracev1.ScopeSpans{{
			Scope: &commonv1.InstrumentationScope{Name: "kagent", Attributes: []*commonv1.KeyValue{str("x", "y")}},
			Spans: []*tracev1.Span{span("chat gpt",
				str("gen_ai.request.model", "gpt-test"),
				str("gen_ai.input.messages", "the user's prompt"),
				str("gen_ai.tool.call.arguments", `{"token":"secret"}`),
				str("user.id", "someone"),
				&commonv1.KeyValue{Key: "gen_ai.usage.input_tokens", Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_IntValue{IntValue: 42}}},
				&commonv1.KeyValue{Key: "gen_ai.response.finish_reasons", Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_ArrayValue{ArrayValue: &commonv1.ArrayValue{Values: []*commonv1.AnyValue{
					{Value: &commonv1.AnyValue_StringValue{StringValue: "stop"}},
					{Value: &commonv1.AnyValue_KvlistValue{}},
				}}}}},
				&commonv1.KeyValue{Key: "gen_ai.tool.name", Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_KvlistValue{}}},
				str("gen_ai.response.model", strings.Repeat("é", 200)),
			)},
		}},
	}}
	out, dropped := Sanitize(in, Identity{ServiceName: "kagent-harness", SessionID: testSession})
	if dropped != 0 || len(out) != 1 {
		t.Fatalf("Sanitize kept %d resources and dropped %d spans", len(out), dropped)
	}
	resource := attributes(out[0].GetResource().GetAttributes())
	if len(resource) != 3 || resource["service.name"].GetStringValue() != "kagent-harness" ||
		resource["kagent.session.id"].GetStringValue() != testSession || resource["kagent.runtime"].GetStringValue() != "codex" {
		t.Fatalf("resource = %v, want the controller's identity and the runtime name only", resource)
	}
	scope := out[0].GetScopeSpans()[0]
	if len(scope.GetScope().GetAttributes()) != 0 {
		t.Fatalf("scope attributes kept: %v", scope.GetScope().GetAttributes())
	}
	got := scope.GetSpans()[0]
	attrs := attributes(got.GetAttributes())
	for _, key := range []string{"gen_ai.input.messages", "gen_ai.tool.call.arguments", "user.id", "gen_ai.tool.name"} {
		if _, ok := attrs[key]; ok {
			t.Fatalf("attribute %s left the relay", key)
		}
	}
	if attrs["gen_ai.request.model"].GetStringValue() != "gpt-test" || attrs["gen_ai.usage.input_tokens"].GetIntValue() != 42 {
		t.Fatalf("allowlisted attributes = %v", attrs)
	}
	if reasons := attrs["gen_ai.response.finish_reasons"].GetArrayValue().GetValues(); len(reasons) != 1 || reasons[0].GetStringValue() != "stop" {
		t.Fatalf("finish reasons = %v, want the string items only", reasons)
	}
	if model := attrs["gen_ai.response.model"].GetStringValue(); len(model) > maxStringBytes || !strings.HasPrefix(model, "éé") || !isValidUTF8(model) {
		t.Fatalf("long value = %q, want valid UTF-8 within %d bytes", model, maxStringBytes)
	}
	if got.GetTraceState() != "" || got.GetStatus().GetMessage() != "" || got.GetStatus().GetCode() != tracev1.Status_STATUS_CODE_ERROR {
		t.Fatalf("span state = %q, status = %v; want no free text and the error code", got.GetTraceState(), got.GetStatus())
	}
	event := attributes(got.GetEvents()[0].GetAttributes())
	if len(event) != 1 || event["exception.type"].GetStringValue() != "ValueError" {
		t.Fatalf("event attributes = %v, want exception.type only", event)
	}
	if link := got.GetLinks()[0]; len(link.GetAttributes()) != 0 || string(link.GetSpanId()) != "76543210" {
		t.Fatalf("link = %v, want its IDs without attributes", link)
	}
}

func isValidUTF8(value string) bool { return strings.ToValidUTF8(value, "�") == value }

func TestSanitizeDropsInvalidSpansAndCapsTheRequest(t *testing.T) {
	invalid := []*tracev1.Span{
		{TraceId: make([]byte, 16), SpanId: []byte("01234567"), StartTimeUnixNano: 1, EndTimeUnixNano: 1},
		{TraceId: []byte("0123456789abcdef"), SpanId: []byte("short"), StartTimeUnixNano: 1, EndTimeUnixNano: 1},
		{TraceId: []byte("0123456789abcdef"), SpanId: []byte("01234567"), ParentSpanId: []byte("x"), StartTimeUnixNano: 1, EndTimeUnixNano: 1},
		{TraceId: []byte("0123456789abcdef"), SpanId: []byte("01234567"), StartTimeUnixNano: 2, EndTimeUnixNano: 1},
		nil,
	}
	valid := make([]*tracev1.Span, maxSpansPerRequest+1)
	for i := range valid {
		valid[i] = span("ok")
	}
	out, dropped := Sanitize([]*tracev1.ResourceSpans{{ScopeSpans: []*tracev1.ScopeSpans{{Spans: append(invalid, valid...)}}}}, Identity{ServiceName: "s", SessionID: testSession})
	if kept := countSpans(out); kept != maxSpansPerRequest || dropped != len(invalid)+1 {
		t.Fatalf("kept %d and dropped %d spans, want %d and %d", kept, dropped, maxSpansPerRequest, len(invalid)+1)
	}
}

func TestExportRequiresARuntimeActor(t *testing.T) {
	client := &fakeClient{}
	server := NewWithClient(client, "")
	request := &collectortracev1.ExportTraceServiceRequest{ResourceSpans: []*tracev1.ResourceSpans{{ScopeSpans: []*tracev1.ScopeSpans{{Spans: []*tracev1.Span{span("s")}}}}}}
	for name, ctx := range map[string]context.Context{
		"anonymous": t.Context(),
		"user":      auth.AuthSessionTo(t.Context(), session{auth.Principal{ID: "user"}}),
	} {
		if _, err := server.Export(ctx, request); status.Code(err) != grpccodes.PermissionDenied {
			t.Fatalf("%s export: %v, want PermissionDenied", name, err)
		}
	}
	if len(client.uploaded) != 0 {
		t.Fatalf("spans from a non-runtime caller were exported")
	}
}

func TestExportReportsUpstreamFailureAsRejectedSpans(t *testing.T) {
	client := &fakeClient{err: errors.New("collector down")}
	server := NewWithClient(client, "")
	request := &collectortracev1.ExportTraceServiceRequest{ResourceSpans: []*tracev1.ResourceSpans{{ScopeSpans: []*tracev1.ScopeSpans{{Spans: []*tracev1.Span{span("s"), {}}}}}}}
	response, err := server.Export(runtimeContext(t.Context()), request)
	if err != nil {
		t.Fatalf("Export() error = %v, want a partial success", err)
	}
	if response.GetPartialSuccess().GetRejectedSpans() != 2 {
		t.Fatalf("rejected = %d, want the invalid span and the failed one", response.GetPartialSuccess().GetRejectedSpans())
	}
	if resource := attributes(client.uploaded[0][0].GetResource().GetAttributes()); resource["service.name"].GetStringValue() != DefaultServiceName {
		t.Fatalf("service.name = %v, want %s", resource["service.name"], DefaultServiceName)
	}
}

// The runtime's relay exporter reaches the controller's TraceService with
// gzip and the placeholder credential that Substrate replaces.
func TestRuntimeRelayExporterReachesTheController(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	client := &fakeClient{}
	var authorization []string
	grpcServer := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		authorization = md.Get("authorization")
		return handler(runtimeContext(ctx), req)
	}))
	collectortracev1.RegisterTraceServiceServer(grpcServer, NewWithClient(client, "relayed"))
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(grpcServer.Stop)

	exporter, err := telemetry.RelayExporter(t.Context(), "http://"+listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter), sdktrace.WithResource(sdkresource.NewSchemaless(attribute.String("service.name", "forged"))))
	_, s := provider.Tracer("test").Start(t.Context(), "invoke_agent")
	s.SetAttributes(attribute.String("gen_ai.operation.name", "invoke_agent"), attribute.String("gen_ai.input.messages", "secret"))
	s.SetStatus(codes.Error, "detail")
	s.End()
	if err := provider.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}

	if len(authorization) != 1 || authorization[0] != "Bearer placeholder" {
		t.Fatalf("authorization = %v, want the placeholder Substrate replaces", authorization)
	}
	if len(client.uploaded) != 1 {
		t.Fatalf("uploads = %d, want 1", len(client.uploaded))
	}
	resource := attributes(client.uploaded[0][0].GetResource().GetAttributes())
	got := client.uploaded[0][0].GetScopeSpans()[0].GetSpans()[0]
	attrs := attributes(got.GetAttributes())
	if resource["service.name"].GetStringValue() != "relayed" || got.GetName() != "invoke_agent" ||
		attrs["gen_ai.operation.name"].GetStringValue() != "invoke_agent" || attrs["gen_ai.input.messages"] != nil {
		t.Fatalf("relayed resource %v span %v", resource, got)
	}
}
