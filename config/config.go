package config

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/kelseyhightower/envconfig"
)

// Config represents the comprehensive configuration for the server.Server
type Config struct {
	// Core settings
	LogLevel     string        `envconfig:"LOG_LEVEL" default:"info"`
	CloseTimeout time.Duration `envconfig:"CLOSE_TIMEOUT" default:"10s"`

	// HTTP transport budgets for the gateway server.
	//
	// ReadHeaderTimeout alone does NOT make a server safe: it bounds the
	// HEADERS, so it stops the classic slow-header Slowloris and does nothing
	// about a slow BODY. Measured against a service built on this module on
	// 2026-09-05: two slow-body requests ran for roughly 183 s and 420 s and
	// BOTH were ended by the client — the server never terminated either, on a
	// public unauthenticated endpoint.
	//
	// HTTPReadTimeout covers headers AND body, which is the one that closes
	// that hole. It defaults to a real value rather than zero because unbounded
	// is the defect, not the neutral choice; a service that genuinely accepts
	// slow client-streaming uploads raises it deliberately.
	//
	// HTTPWriteTimeout defaults to 0 on purpose. It bounds the whole response,
	// so any non-zero value caps a server-streaming RPC at that duration — a
	// default there would silently truncate legitimate long streams, which is a
	// worse failure than the one being fixed.
	HTTPReadTimeout       time.Duration `envconfig:"HTTP_READ_TIMEOUT" default:"30s"`
	HTTPReadHeaderTimeout time.Duration `envconfig:"HTTP_READ_HEADER_TIMEOUT" default:"5s"`
	HTTPWriteTimeout      time.Duration `envconfig:"HTTP_WRITE_TIMEOUT" default:"0s"`
	HTTPIdleTimeout       time.Duration `envconfig:"HTTP_IDLE_TIMEOUT" default:"120s"`

	// Server addresses
	GRPCAddress    string `envconfig:"GRPC_ADDRESS" default:":9090"`
	HTTPAddress    string `envconfig:"HTTP_ADDRESS" default:":8080"`
	MetricsAddress string `envconfig:"METRICS_ADDRESS" default:":9091"`
	PprofEnabled   bool   `envconfig:"PPROF_ENABLED" default:"true"`
	PprofAddress   string `envconfig:"PPROF_ADDRESS" default:":6060"`

	// Feature flags
	ReflectionEnabled  bool `envconfig:"REFLECTION_ENABLED" default:"true"`
	HealthCheckEnabled bool `envconfig:"HEALTH_CHECK_ENABLED" default:"true"`

	// RecoveryDisabled lets a panic in a gRPC call end the process. By default
	// it is recovered, logged, counted and answered with codes.Internal. The
	// field is a negative so that a Config built by hand keeps the protection.
	RecoveryDisabled bool `envconfig:"GRPC_RECOVERY_DISABLED" default:"false"`
	// RequestLogging writes one log line per gRPC call
	RequestLogging bool `envconfig:"GRPC_REQUEST_LOGGING" default:"false"`
	// CallSpansDisabled stops the server from recording a span for every gRPC
	// call, health checks included, while the tracing provider stays up for the
	// spans the application starts itself. Use it when the application already
	// records its calls, with otelgrpc for example.
	CallSpansDisabled bool `envconfig:"GRPC_CALL_SPANS_DISABLED" default:"false"`
	// SplashDisabled stops the banner printed to stdout at startup
	SplashDisabled bool `envconfig:"SPLASH_DISABLED" default:"false"`

	// Swagger configuration
	SwaggerEnabled  bool   `envconfig:"SWAGGER_ENABLED" default:"true"`
	SwaggerDir      string `envconfig:"SWAGGER_DIR" default:"./api"`
	SwaggerBasePath string `envconfig:"SWAGGER_BASE_PATH" default:"/"`

	// Service information for telemetry
	ServiceName    string `envconfig:"SERVICE_NAME" default:"netgex"`
	ServiceVersion string `envconfig:"SERVICE_VERSION" default:"0.0.0"`
	Environment    string `envconfig:"ENVIRONMENT" default:"development"`

	// Telemetry configuration
	Telemetry TelemetryConfig
}

// TelemetryConfig holds all observability configuration settings
type TelemetryConfig struct {
	// Tracing configuration
	Tracing TracingConfig
	// Metrics configuration
	Metrics MetricsConfig
	// Logging configuration
	Logging LoggingConfig
	// Profiling configuration
	Profiling ProfilingConfig
	// OpenTelemetry configuration (unified approach)
	OTEL OTELConfig
}

// TracingConfig configures distributed tracing
type TracingConfig struct {
	Enabled      bool          `envconfig:"TRACING_ENABLED" default:"false"`
	Backend      string        `envconfig:"TRACING_BACKEND" default:"none"` // "otlp", "jaeger", "none"
	Endpoint     string        `envconfig:"TRACING_ENDPOINT" default:"localhost:4318"`
	Insecure     bool          `envconfig:"TRACING_INSECURE" default:"true"`
	SampleRate   float64       `envconfig:"TRACING_SAMPLE_RATE" default:"1.0"`
	BatchSize    int           `envconfig:"TRACING_BATCH_SIZE" default:"100"`
	BatchTimeout time.Duration `envconfig:"TRACING_BATCH_TIMEOUT" default:"5s"`
}

// MetricsConfig configures metrics collection
type MetricsConfig struct {
	Enabled  bool   `envconfig:"METRICS_ENABLED" default:"false"`
	Backend  string `envconfig:"METRICS_BACKEND" default:"prometheus"` // "prometheus", "otlp", "none"
	Endpoint string `envconfig:"METRICS_ENDPOINT" default:"localhost:4318"`
	Insecure bool   `envconfig:"METRICS_INSECURE" default:"true"`
	Path     string `envconfig:"METRICS_PATH" default:"/metrics"`
	// Port has no effect: Config.MetricsAddress is where the metrics are served
	Port      int    `envconfig:"METRICS_PORT" default:"9091"`
	Namespace string `envconfig:"METRICS_NAMESPACE" default:"netgex"`
}

// LoggingConfig configures what telemetry does with the logger of the server. The
// level, the format and the output are those of the logger itself: set them on the
// one given to server.WithLogger, or use Config.LogLevel for the default logger.
type LoggingConfig struct {
	// Enabled adds the service attributes to the lines telemetry writes
	Enabled bool `envconfig:"LOGGING_ENABLED" default:"true"`
	// Backend "global" also makes the logger the default one of slog; any other
	// value changes nothing
	Backend string `envconfig:"LOGGING_BACKEND" default:"stdout"`
	// The settings below have no effect
	Endpoint string `envconfig:"LOGGING_ENDPOINT" default:""`
	Level    string `envconfig:"LOGGING_LEVEL" default:"info"`
	Format   string `envconfig:"LOGGING_FORMAT" default:"json"`
	FilePath string `envconfig:"LOGGING_FILE_PATH" default:""`
}

// ProfilingConfig configures continuous profiling
type ProfilingConfig struct {
	Enabled  bool   `envconfig:"PROFILING_ENABLED" default:"false"`
	Backend  string `envconfig:"PROFILING_BACKEND" default:"none"` // "pyroscope", "otlp", "none"
	Endpoint string `envconfig:"PROFILING_ENDPOINT" default:"http://localhost:4040"`
	// SampleRate has no effect: the profiler always samples 100 times a second
	SampleRate float64 `envconfig:"PROFILING_SAMPLE_RATE" default:"1.0"`
	// Types are the profiles to send. For "mutex" and "block" the application turns the
	// sampling on itself, with runtime.SetMutexProfileFraction and SetBlockProfileRate.
	Types string `envconfig:"PROFILING_TYPES" default:"cpu,heap"` // Comma-separated: "cpu,heap,goroutine,mutex,block"
}

// OTELConfig configures OpenTelemetry as a unified observability provider
type OTELConfig struct {
	Enabled bool `envconfig:"OTEL_ENABLED" default:"false"`
	// Endpoint, like those of tracing and metrics with OTLP, is host:port, for which
	// Insecure selects http or https, or a URL with either. The path of a signal, such as
	// /v1/traces, is added to that of the URL. An http URL needs Insecure too.
	Endpoint string `envconfig:"OTEL_ENDPOINT" default:"localhost:4318"`
	Insecure bool   `envconfig:"OTEL_INSECURE" default:"true"`
	Headers  string `envconfig:"OTEL_HEADERS" default:""` // Format: "key1=value1,key2=value2"
	// Protocol has no effect: OTLP is sent over HTTP
	Protocol string `envconfig:"OTEL_PROTOCOL" default:"http"`

	// Signal-specific configuration
	TracesEnabled  bool          `envconfig:"OTEL_TRACES_ENABLED" default:"true"`
	MetricsEnabled bool          `envconfig:"OTEL_METRICS_ENABLED" default:"true"`
	LogsEnabled    bool          `envconfig:"OTEL_LOGS_ENABLED" default:"false"`
	SampleRate     float64       `envconfig:"OTEL_SAMPLE_RATE" default:"1.0"`
	BatchSize      int           `envconfig:"OTEL_BATCH_SIZE" default:"100"`
	BatchTimeout   time.Duration `envconfig:"OTEL_BATCH_TIMEOUT" default:"5s"`
}

// NewConfig creates a new Config with default values
func NewConfig() *Config {
	return &Config{
		LogLevel:              "info",
		CloseTimeout:          10 * time.Second,
		HTTPReadTimeout:       30 * time.Second,
		HTTPReadHeaderTimeout: 5 * time.Second,
		HTTPWriteTimeout:      0,
		HTTPIdleTimeout:       120 * time.Second,
		GRPCAddress:           ":9090",
		HTTPAddress:           ":8080",
		MetricsAddress:        ":9091",
		PprofEnabled:          true,
		PprofAddress:          ":6060",
		ReflectionEnabled:     true,
		HealthCheckEnabled:    true,
		SwaggerEnabled:        true,
		SwaggerDir:            "./api",
		SwaggerBasePath:       "/",
		ServiceName:           "netgex",
		ServiceVersion:        "0.0.0",
		Environment:           "development",
		Telemetry: TelemetryConfig{
			Tracing: TracingConfig{
				Enabled:      false,
				Backend:      "none",
				Endpoint:     "localhost:4318",
				Insecure:     true,
				SampleRate:   1.0,
				BatchSize:    100,
				BatchTimeout: 5 * time.Second,
			},
			Metrics: MetricsConfig{
				Enabled:   false,
				Backend:   "prometheus",
				Endpoint:  "localhost:4318",
				Insecure:  true,
				Path:      "/metrics",
				Port:      9091,
				Namespace: "netgex",
			},
			Logging: LoggingConfig{
				Enabled:  true,
				Backend:  "stdout",
				Level:    "info",
				Format:   "json",
				FilePath: "",
			},
			Profiling: ProfilingConfig{
				Enabled:    false,
				Backend:    "none",
				Endpoint:   "http://localhost:4040",
				SampleRate: 1.0,
				Types:      "cpu,heap",
			},
			OTEL: OTELConfig{
				Enabled:        false,
				Endpoint:       "localhost:4318",
				Insecure:       true,
				Headers:        "",
				Protocol:       "http",
				TracesEnabled:  true,
				MetricsEnabled: true,
				LogsEnabled:    false,
				SampleRate:     1.0,
				BatchSize:      100,
				BatchTimeout:   5 * time.Second,
			},
		},
	}
}

// LoadFromEnv loads configuration from environment variables. Each has the name in the tag
// of its field: with a prefix, <PREFIX>_NAME is read, and NAME when that is not set. A
// variable that is not chosen is not looked at, so it may have any value.
func LoadFromEnv(prefix string) (*Config, error) {
	cfg := NewConfig()
	if prefix != "" {
		prefix = strings.ToUpper(prefix) + "_"
	}
	var s settings
	s.add(reflect.ValueOf(cfg).Elem(), "", prefix, prefix)

	// envconfig reads the variable in the tag of a field: give it fields with the chosen ones
	chosen := reflect.New(reflect.StructOf(s.fields))
	if err := envconfig.Process("", chosen.Interface()); err != nil {
		return cfg, err
	}
	for i, value := range s.values {
		value.Set(chosen.Elem().Field(i))
	}
	return cfg, nil
}

// settings are all fields of a configuration, those of the structs in it too.
type settings struct {
	values []reflect.Value
	fields []reflect.StructField
}

// add takes the fields of from. Its path is the names of the fields around it, and nested
// the prefix of the names envconfig itself would give, such as TELEMETRY_METRICS_NAME.
func (s *settings) add(from reflect.Value, path, nested, prefix string) {
	for i := range from.NumField() {
		field := from.Type().Field(i)
		if field.Type.Kind() == reflect.Struct {
			s.add(from.Field(i), path+field.Name, nested+strings.ToUpper(field.Name)+"_", prefix)
			continue
		}
		name := field.Tag.Get("envconfig")
		variable := name
		for _, candidate := range []string{nested + name, prefix + name} {
			if _, set := os.LookupEnv(candidate); set {
				variable = candidate
				break
			}
		}
		s.values = append(s.values, from.Field(i))
		s.fields = append(s.fields, reflect.StructField{
			Name: path + field.Name, Type: field.Type,
			Tag: reflect.StructTag(fmt.Sprintf("envconfig:%q default:%q", variable, field.Tag.Get("default"))),
		})
	}
}
