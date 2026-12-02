package tracerelay

import (
	"bytes"
	"strings"

	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	resourcev1 "go.opentelemetry.io/proto/otlp/resource/v1"
	tracev1 "go.opentelemetry.io/proto/otlp/trace/v1"
)

// Limits on what one request can carry out of the cluster.
const (
	maxSpansPerRequest   = 2048
	maxAttributes        = 64
	maxEventsPerSpan     = 16
	maxLinksPerSpan      = 16
	maxArrayValues       = 16
	maxStringBytes       = 256
	maxNameBytes         = 128
	sessionIDAttribute   = "kagent.session.id"
	serviceNameAttribute = "service.name"
)

// Identity is what the controller, not the runtime, asserts about relayed spans.
type Identity struct {
	ServiceName string
	SessionID   string
}

// spanAttributes lists the span and event attributes that may leave the
// cluster: identifiers, model and tool names, token counts, and outcomes.
// Message content, tool arguments and results, system instructions, user
// identity, and request IDs are not on it.
var spanAttributes = map[string]struct{}{
	"a2a.method":                            {},
	"a2a.task.id":                           {},
	"a2a.task.state":                        {},
	"error.type":                            {},
	"exception.type":                        {},
	"gen_ai.agent.id":                       {},
	"gen_ai.agent.name":                     {},
	"gen_ai.conversation.id":                {},
	"gen_ai.main_agent.id":                  {},
	"gen_ai.main_agent.name":                {},
	"gen_ai.operation.name":                 {},
	"gen_ai.provider.name":                  {},
	"gen_ai.request.model":                  {},
	"gen_ai.response.finish_reasons":        {},
	"gen_ai.response.model":                 {},
	"gen_ai.token.modality":                 {},
	"gen_ai.tool.call.id":                   {},
	"gen_ai.tool.name":                      {},
	"gen_ai.tool.type":                      {},
	"gen_ai.usage.cache_read.input_tokens":  {},
	"gen_ai.usage.cache_write.input_tokens": {},
	"gen_ai.usage.input_tokens":             {},
	"gen_ai.usage.output_tokens":            {},
	"gen_ai.usage.reasoning.output_tokens":  {},
	"gen_ai.invoke_agent.inference_calls":   {},
	"gen_ai.invoke_agent.tool_calls":        {},
	"kagent.genai.producer":                 {},
	"kagent.inference.retry.count":          {},
	"kagent.inference.usage_partial":        {},
	"kagent.invocation.disposition":         {},
	"kagent.invocation.relationship":        {},
	"kagent.invocation.segment":             {},
	"kagent.mcp.server.name":                {},
	"kagent.runtime":                        {},
	"rpc.grpc.status_code":                  {},
	"rpc.method":                            {},
	"rpc.service":                           {},
	"rpc.system":                            {},
	"http.request.method":                   {},
	"http.response.status_code":             {},
}

// resourceAttributes lists the runtime's resource attributes that are kept.
// service.name and kagent.session.id always come from Identity.
var resourceAttributes = map[string]struct{}{
	"gen_ai.main_agent.id":   {},
	"gen_ai.main_agent.name": {},
	"gen_ai.provider.name":   {},
	"gen_ai.request.model":   {},
	"kagent.runtime":         {},
	"telemetry.sdk.language": {},
	"telemetry.sdk.name":     {},
	"telemetry.sdk.version":  {},
}

// Sanitize returns a copy of spans that carries only allowlisted data, under
// the controller's Identity, and the number of spans it dropped.
func Sanitize(in []*tracev1.ResourceSpans, identity Identity) ([]*tracev1.ResourceSpans, int) {
	var out []*tracev1.ResourceSpans
	kept, dropped := 0, 0
	for _, resourceSpans := range in {
		resource := sanitizeResource(resourceSpans.GetResource(), identity)
		var scopes []*tracev1.ScopeSpans
		for _, scopeSpans := range resourceSpans.GetScopeSpans() {
			var spans []*tracev1.Span
			for _, span := range scopeSpans.GetSpans() {
				if kept == maxSpansPerRequest || !validSpan(span) {
					dropped++
					continue
				}
				spans = append(spans, sanitizeSpan(span))
				kept++
			}
			if len(spans) == 0 {
				continue
			}
			scopes = append(scopes, &tracev1.ScopeSpans{Scope: sanitizeScope(scopeSpans.GetScope()), Spans: spans})
		}
		if len(scopes) == 0 {
			continue
		}
		out = append(out, &tracev1.ResourceSpans{Resource: resource, ScopeSpans: scopes})
	}
	return out, dropped
}

func countSpans(resourceSpans []*tracev1.ResourceSpans) int {
	count := 0
	for _, resource := range resourceSpans {
		for _, scope := range resource.GetScopeSpans() {
			count += len(scope.GetSpans())
		}
	}
	return count
}

func sanitizeResource(in *resourcev1.Resource, identity Identity) *resourcev1.Resource {
	attributes := filterAttributes(in.GetAttributes(), resourceAttributes)
	attributes = append(attributes,
		stringAttribute(serviceNameAttribute, identity.ServiceName),
		stringAttribute(sessionIDAttribute, identity.SessionID))
	return &resourcev1.Resource{Attributes: attributes}
}

func sanitizeScope(in *commonv1.InstrumentationScope) *commonv1.InstrumentationScope {
	if in == nil {
		return nil
	}
	return &commonv1.InstrumentationScope{Name: trimUTF8(in.GetName(), maxNameBytes), Version: trimUTF8(in.GetVersion(), maxNameBytes)}
}

func validSpan(span *tracev1.Span) bool {
	if span == nil || !validID(span.GetTraceId(), 16) || !validID(span.GetSpanId(), 8) {
		return false
	}
	if parent := span.GetParentSpanId(); len(parent) != 0 && !validID(parent, 8) {
		return false
	}
	return span.GetStartTimeUnixNano() != 0 && span.GetEndTimeUnixNano() >= span.GetStartTimeUnixNano()
}

func validID(id []byte, size int) bool {
	return len(id) == size && !bytes.Equal(id, make([]byte, size))
}

// sanitizeSpan keeps the span's structure, timing, kind, and status code.
// It drops trace state, the status message, and link attributes, which a
// runtime can fill with free text.
func sanitizeSpan(in *tracev1.Span) *tracev1.Span {
	out := &tracev1.Span{
		TraceId:           in.GetTraceId(),
		SpanId:            in.GetSpanId(),
		ParentSpanId:      in.GetParentSpanId(),
		Flags:             in.GetFlags(),
		Name:              trimUTF8(in.GetName(), maxNameBytes),
		Kind:              in.GetKind(),
		StartTimeUnixNano: in.GetStartTimeUnixNano(),
		EndTimeUnixNano:   in.GetEndTimeUnixNano(),
		Attributes:        filterAttributes(in.GetAttributes(), spanAttributes),
	}
	if code := in.GetStatus().GetCode(); code != tracev1.Status_STATUS_CODE_UNSET {
		out.Status = &tracev1.Status{Code: code}
	}
	for _, event := range in.GetEvents() {
		if len(out.Events) == maxEventsPerSpan {
			break
		}
		out.Events = append(out.Events, &tracev1.Span_Event{
			TimeUnixNano: event.GetTimeUnixNano(),
			Name:         trimUTF8(event.GetName(), maxNameBytes),
			Attributes:   filterAttributes(event.GetAttributes(), spanAttributes),
		})
	}
	for _, link := range in.GetLinks() {
		if len(out.Links) == maxLinksPerSpan {
			break
		}
		if validID(link.GetTraceId(), 16) && validID(link.GetSpanId(), 8) {
			out.Links = append(out.Links, &tracev1.Span_Link{TraceId: link.GetTraceId(), SpanId: link.GetSpanId(), Flags: link.GetFlags()})
		}
	}
	return out
}

func filterAttributes(in []*commonv1.KeyValue, allowed map[string]struct{}) []*commonv1.KeyValue {
	var out []*commonv1.KeyValue
	seen := make(map[string]struct{}, len(in))
	for _, attribute := range in {
		if len(out) == maxAttributes {
			break
		}
		key := attribute.GetKey()
		if _, ok := allowed[key]; !ok {
			continue
		}
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		value, ok := sanitizeValue(attribute.GetValue())
		if !ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, &commonv1.KeyValue{Key: key, Value: value})
	}
	return out
}

// sanitizeValue keeps scalars and short string arrays, and truncates strings.
func sanitizeValue(in *commonv1.AnyValue) (*commonv1.AnyValue, bool) {
	switch value := in.GetValue().(type) {
	case *commonv1.AnyValue_StringValue:
		return stringValue(value.StringValue), true
	case *commonv1.AnyValue_BoolValue:
		return &commonv1.AnyValue{Value: &commonv1.AnyValue_BoolValue{BoolValue: value.BoolValue}}, true
	case *commonv1.AnyValue_IntValue:
		return &commonv1.AnyValue{Value: &commonv1.AnyValue_IntValue{IntValue: value.IntValue}}, true
	case *commonv1.AnyValue_DoubleValue:
		return &commonv1.AnyValue{Value: &commonv1.AnyValue_DoubleValue{DoubleValue: value.DoubleValue}}, true
	case *commonv1.AnyValue_ArrayValue:
		var values []*commonv1.AnyValue
		for _, item := range value.ArrayValue.GetValues() {
			if len(values) == maxArrayValues {
				break
			}
			if text, ok := item.GetValue().(*commonv1.AnyValue_StringValue); ok {
				values = append(values, stringValue(text.StringValue))
			}
		}
		if len(values) == 0 {
			return nil, false
		}
		return &commonv1.AnyValue{Value: &commonv1.AnyValue_ArrayValue{ArrayValue: &commonv1.ArrayValue{Values: values}}}, true
	default:
		return nil, false
	}
}

func stringValue(value string) *commonv1.AnyValue {
	return &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{StringValue: trimUTF8(strings.TrimSpace(value), maxStringBytes)}}
}

func stringAttribute(key, value string) *commonv1.KeyValue {
	return &commonv1.KeyValue{Key: key, Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{StringValue: value}}}
}
