// Package tracerelay accepts spans from verified runtime actors on the
// controller's gRPC API and re-exports a filtered copy with the controller's
// own OTLP exporter. Runtimes then need no route to a collector, and a
// runtime cannot choose the service name, resource, or attributes that leave
// the cluster.
package tracerelay

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	collectortracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc/codes"
	_ "google.golang.org/grpc/encoding/gzip" // Runtimes compress OTLP requests with gzip.
	"google.golang.org/grpc/status"

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/core/pkg/auth"
	"github.com/kagent-dev/kagent/go/pkg/logging"
)

// DefaultServiceName is the service.name of relayed spans when the
// configuration does not set one.
const DefaultServiceName = "kagent-harness"

// maxConcurrentExports bounds the controller's upstream export work. A runtime
// beyond it gets ResourceExhausted and keeps its spans for a later batch.
const maxConcurrentExports = 8

// Server implements the OTLP TraceService for runtime actors.
type Server struct {
	collectortracev1.UnimplementedTraceServiceServer
	client      otlptrace.Client
	serviceName string
	slots       chan struct{}
}

// New builds and starts the controller's relay exporter. It returns nil when
// the relay is disabled.
func New(ctx context.Context, cfg *configv1.TraceRelayConfig) (*Server, error) {
	if !cfg.GetEnabled() {
		return nil, nil
	}
	client, err := newClient(cfg.GetExporter())
	if err != nil {
		return nil, err
	}
	if err := client.Start(ctx); err != nil {
		return nil, fmt.Errorf("start trace relay exporter: %w", err)
	}
	return NewWithClient(client, cfg.GetServiceName()), nil
}

// NewWithClient relays to a started client.
func NewWithClient(client otlptrace.Client, serviceName string) *Server {
	return &Server{client: client, serviceName: cmp.Or(serviceName, DefaultServiceName), slots: make(chan struct{}, maxConcurrentExports)}
}

func newClient(exporter *configv1.OTLPConfig) (otlptrace.Client, error) {
	endpoint, err := url.Parse(exporter.GetEndpoint())
	if err != nil || endpoint.Host == "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") {
		return nil, errors.New("trace_relay.exporter.endpoint must be an HTTP(S) URL")
	}
	timeout := exporter.GetTimeout().AsDuration()
	switch cmp.Or(exporter.GetProtocol(), "grpc") {
	case "grpc":
		options := []otlptracegrpc.Option{otlptracegrpc.WithEndpointURL(exporter.GetEndpoint())}
		if timeout > 0 {
			options = append(options, otlptracegrpc.WithTimeout(timeout))
		}
		return otlptracegrpc.NewClient(options...), nil
	case "http/protobuf":
		options := []otlptracehttp.Option{otlptracehttp.WithEndpointURL(exporter.GetEndpoint())}
		if timeout > 0 {
			options = append(options, otlptracehttp.WithTimeout(timeout))
		}
		return otlptracehttp.NewClient(options...), nil
	default:
		return nil, fmt.Errorf("unsupported trace_relay.exporter.protocol %q", exporter.GetProtocol())
	}
}

// Export filters the spans of one verified runtime actor and exports them.
// An upstream failure is reported as rejected spans, not as an error, so a
// runtime does not retry spans the controller could not deliver.
func (s *Server) Export(ctx context.Context, request *collectortracev1.ExportTraceServiceRequest) (*collectortracev1.ExportTraceServiceResponse, error) {
	session, ok := auth.AuthSessionFrom(ctx)
	if !ok || session.Principal().RuntimeBinding == nil || session.Principal().RuntimeBinding.SessionID == "" {
		return nil, status.Error(codes.PermissionDenied, "runtime actor identity is required")
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		return nil, status.Error(codes.ResourceExhausted, "trace relay is busy")
	}
	spans, rejected := Sanitize(request.GetResourceSpans(), Identity{ServiceName: s.serviceName, SessionID: session.Principal().RuntimeBinding.SessionID})
	accepted := countSpans(spans)
	if accepted > 0 {
		if err := s.client.UploadTraces(ctx, spans); err != nil {
			logging.FromContext(ctx).WarnContext(ctx, "trace relay export failed", "error", err, "spans", accepted)
			rejected += accepted
		}
	}
	response := &collectortracev1.ExportTraceServiceResponse{}
	if rejected > 0 {
		response.PartialSuccess = &collectortracev1.ExportTracePartialSuccess{
			RejectedSpans: int64(rejected),
			ErrorMessage:  "the controller dropped spans it could not accept or export",
		}
	}
	return response, nil
}

// Shutdown flushes and stops the relay exporter.
func (s *Server) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	return s.client.Stop(ctx)
}

func trimUTF8(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	value = value[:limit]
	// Drop a rune the cut split.
	return strings.ToValidUTF8(value, "")
}
