package telemetry

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// schemeTLS is the scheme of an address with TLS.
const schemeTLS = "https"

// defaultEndpoint is the one of an empty setting, as in a config.Config built by hand.
const defaultEndpoint = "localhost:4318"

// The errors do not repeat the endpoint, which may have a password in it.
var (
	errEndpoint = errors.New("the OTLP endpoint must be host:port or a URL with http or https, without a user, a query or a fragment")
	errRedirect = errors.New("the OTLP endpoint redirects from https to http")
	errInsecure = errors.New("the OTLP endpoint is an http:// URL and the insecure setting is off: use https, or turn it on")
)

// signalURL returns the address that a signal, "traces" or "metrics", is sent to.
// The endpoint is a host and a port, for which insecure selects http or https, or a URL,
// which says so itself and may have a path before the usual one of the signal. The address
// is always complete: the exporters take what it lacks from the OTEL_EXPORTER_OTLP_*
// variables, and those could turn a connection meant to be secure into plain text.
func signalURL(endpoint string, insecure bool, signal string) (string, error) {
	if endpoint = strings.TrimSpace(endpoint); endpoint == "" {
		endpoint = defaultEndpoint
	}
	if !strings.Contains(endpoint, "://") {
		scheme := "https://"
		if insecure {
			scheme = "http://"
		}
		endpoint = scheme + endpoint
	}
	u, err := url.Parse(endpoint)
	switch {
	case err != nil, u.Hostname() == "", u.User != nil, !overHTTP(u), u.RawQuery != "", u.Fragment != "":
		return "", errEndpoint
	case u.Scheme != schemeTLS && !insecure:
		return "", errInsecure
	}
	// The endpoint may be the address of one signal, and be used for both
	path := strings.TrimRight(u.Path, "/")
	path = strings.TrimSuffix(strings.TrimSuffix(path, "/v1/traces"), "/v1/metrics")
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: path + "/v1/" + signal}).String(), nil
}

// overHTTP reports whether u is an address of HTTP, with TLS or without.
func overHTTP(u *url.URL) bool { return u.Scheme == "http" || u.Scheme == schemeTLS }

// keepTLS returns what chooses the proxy for each request of an exporter, as usual, and
// refuses one without TLS when address has it: a redirect to http would take the headers
// along. The exporters have no option for redirects that leaves their TLS settings alone.
func keepTLS(address string) func(*http.Request) (*url.URL, error) {
	secure := strings.HasPrefix(address, "https://")
	return func(r *http.Request) (*url.URL, error) {
		if secure && r.URL.Scheme != schemeTLS {
			return nil, errRedirect
		}
		return http.ProxyFromEnvironment(r)
	}
}

// traceExportOptions says where the spans go, and that they go as protobuf, as the
// metrics do: the exporter of the spans alone would follow OTEL_EXPORTER_OTLP_PROTOCOL.
func traceExportOptions(endpoint string, insecure bool) ([]otlptracehttp.Option, error) {
	address, err := signalURL(endpoint, insecure, "traces")
	return []otlptracehttp.Option{
		otlptracehttp.WithEndpointURL(address),
		otlptracehttp.WithProxy(keepTLS(address)),
		otlptracehttp.WithEncoding(otlptracehttp.EncodingProtobuf),
	}, err
}

// metricExportOptions says where the metrics go.
func metricExportOptions(endpoint string, insecure bool) ([]otlpmetrichttp.Option, error) {
	address, err := signalURL(endpoint, insecure, "metrics")
	return []otlpmetrichttp.Option{
		otlpmetrichttp.WithEndpointURL(address),
		otlpmetrichttp.WithProxy(keepTLS(address)),
	}, err
}

// batching bounds the batches of spans. Anything but a positive number leaves the default
// of the SDK: it would export without a pause for a timeout of zero, and panic for a
// negative size.
func batching(size int, timeout time.Duration) []sdktrace.BatchSpanProcessorOption {
	var opts []sdktrace.BatchSpanProcessorOption
	if size > 0 {
		opts = append(opts, sdktrace.WithMaxExportBatchSize(size))
	}
	if timeout > 0 {
		opts = append(opts, sdktrace.WithBatchTimeout(timeout))
	}
	return opts
}
