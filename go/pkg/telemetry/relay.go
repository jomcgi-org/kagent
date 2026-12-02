package telemetry

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/url"

	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"google.golang.org/grpc/credentials"
)

// RelayExporter sends spans to the controller at controlPlaneURL over
// OTLP/gRPC on the runtime's control plane route. The controller accepts them
// only from a verified runtime actor, filters them, and exports them itself.
//
// The request carries a placeholder credential. Substrate replaces it with the
// calling actor's JWT at the controller's runtime origin, as it does for the
// task store, so no credential is kept in the runtime snapshot.
func RelayExporter(ctx context.Context, controlPlaneURL string) (sdktrace.SpanExporter, error) {
	u, err := url.Parse(controlPlaneURL)
	if err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("trace relay requires an HTTP(S) control plane URL with only a scheme and authority")
	}
	options := []otlptracegrpc.Option{
		otlptracegrpc.WithEndpoint(u.Host),
		otlptracegrpc.WithHeaders(map[string]string{"authorization": "Bearer placeholder"}),
		otlptracegrpc.WithCompressor("gzip"),
		otlptracegrpc.WithTimeout(FlushTimeout),
	}
	if u.Scheme == "http" {
		options = append(options, otlptracegrpc.WithInsecure())
	} else {
		options = append(options, otlptracegrpc.WithTLSCredentials(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})))
	}
	exporter, err := otlptracegrpc.New(ctx, options...)
	if err != nil {
		return nil, fmt.Errorf("trace relay exporter: %w", err)
	}
	return exporter, nil
}
