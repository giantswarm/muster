package logging

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"sync/atomic"

	mcptoolkitlogging "github.com/giantswarm/mcp-toolkit/telemetry/logging"
	"github.com/go-logr/logr"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/giantswarm/muster/v5/pkg/observability"
)

// Shutdown drains the underlying OpenTelemetry LoggerProvider on
// graceful exit. In non-OTLP modes it is a no-op closure. Safe to call
// more than once and from multiple goroutines.
type Shutdown func(ctx context.Context) error

// LogLevel defines the severity of the log entry.
type LogLevel int

const (
	LevelDebug LogLevel = iota
	LevelInfo
	LevelWarn
	LevelError
)

func (l LogLevel) SlogLevel() slog.Level {
	switch l {
	case LevelDebug:
		return slog.LevelDebug
	case LevelInfo:
		return slog.LevelInfo
	case LevelWarn:
		return slog.LevelWarn
	case LevelError:
		return slog.LevelError
	default:
		return slog.LevelInfo // Default to INFO for unknown
	}
}

// defaultLogger is the logger every log call reads. An Init swaps it while
// other goroutines log, a test capturing the log for one, so the swap is
// atomic.
var defaultLogger atomic.Pointer[slog.Logger]

// initControllerRuntimeLogger initializes the controller-runtime logger using the provided slog handler.
// This must be called before any controller-runtime operations (informers, caches, etc.) are used,
// otherwise controller-runtime will print warnings about the logger not being initialized and
// status sync operations may fail.
//
// The function creates a logr.Logger from the slog handler and sets it as the controller-runtime
// global logger via ctrl.SetLogger(). This ensures that controller-runtime logs are properly
// routed through the muster logging infrastructure.
func initControllerRuntimeLogger(handler slog.Handler) {
	if handler == nil {
		return
	}

	// Create a logr.Logger from the slog handler
	// logr.FromSlogHandler is available in logr v1.3.0+
	logrLogger := logr.FromSlogHandler(handler)

	// Set the controller-runtime logger
	// This must be called before any controller operations to avoid warnings
	ctrl.SetLogger(logrLogger)
}

// InitForCLI initializes the logging system for CLI mode with text
// output, no OpenTelemetry plumbing. Use Init from the serve
// composition root for OTLP-aware initialisation.
//
// Args:
//   - filterLevel: minimum log level to output (Debug, Info, Warn, Error)
//   - output: writer for log output (typically os.Stdout or os.Stderr)
func InitForCLI(filterLevel LogLevel, output io.Writer) {
	// CLI mode never hits the OTLP branch, so the returned Shutdown
	// is a no-op closure and the error is always nil.
	logger, _, _ := mcptoolkitlogging.Init(context.Background(),
		mcptoolkitlogging.WithFormat(mcptoolkitlogging.FormatText),
		mcptoolkitlogging.WithLevel(filterLevel.SlogLevel()),
		mcptoolkitlogging.WithOutput(output),
	)
	defaultLogger.Store(logger)
	slog.SetDefault(logger)
	initControllerRuntimeLogger(logger.Handler())
}

// Init initialises the logging system in OpenTelemetry-aware mode and
// returns a Shutdown that drains the LoggerProvider on graceful exit.
//
// When any of OTEL_EXPORTER_OTLP_LOGS_ENDPOINT,
// OTEL_EXPORTER_OTLP_ENDPOINT, or OTEL_LOGS_EXPORTER is set, log
// records flow through OTLP and carry the active span's TraceID and
// SpanID (the OTel SDK pulls SpanContext from the ctx passed into
// InfoCtx / InfoWithAttrsCtx / etc.). Otherwise the handler is JSON
// inside a Kubernetes pod (KUBERNETES_SERVICE_HOST set), text
// otherwise — and Shutdown is a no-op closure.
//
// In OTLP mode records are also written as JSON to os.Stderr, so
// kubectl logs keeps working and a collector outage loses nothing
// locally, unless output is io.Discard (silent mode).
//
// serviceName and serviceVersion become semconv.ServiceName /
// semconv.ServiceVersion on the OTel LoggerProvider's Resource;
// standard env overrides (OTEL_SERVICE_NAME, OTEL_RESOURCE_ATTRIBUTES)
// take precedence.
func Init(ctx context.Context, filterLevel LogLevel, output io.Writer, serviceName, serviceVersion string) (Shutdown, error) {
	opts := []mcptoolkitlogging.Option{
		mcptoolkitlogging.WithLevel(filterLevel.SlogLevel()),
		mcptoolkitlogging.WithOutput(output),
		mcptoolkitlogging.WithLoggerName(observability.TracerName),
		mcptoolkitlogging.WithServiceName(serviceName),
		mcptoolkitlogging.WithServiceVersion(serviceVersion),
	}
	if output != io.Discard && otlpLogsConfigured() {
		opts = append(opts, mcptoolkitlogging.WithStderrMirror())
	}
	logger, shutdown, err := mcptoolkitlogging.Init(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("init toolkit logging: %w", err)
	}
	defaultLogger.Store(logger)
	slog.SetDefault(logger)
	initControllerRuntimeLogger(logger.Handler())
	return Shutdown(shutdown), nil
}

// otlpLogsConfigured reports whether mcp-toolkit's logging.Init runs in
// OTLP mode. It must match the toolkit's own detection: WithStderrMirror
// makes Init fail outside OTLP mode.
func otlpLogsConfigured() bool {
	return os.Getenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT") != "" ||
		os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" ||
		os.Getenv("OTEL_LOGS_EXPORTER") != ""
}

func logInternal(ctx context.Context, level LogLevel, subsystem string, err error, messageFmt string, args ...interface{}) {
	// Check if the level is enabled by the configured handler before proceeding.
	logger := defaultLogger.Load()
	if logger == nil || !logger.Enabled(ctx, level.SlogLevel()) {
		return
	}

	msg := messageFmt
	if len(args) > 0 {
		msg = fmt.Sprintf(messageFmt, args...)
	}

	var slogAttrs []slog.Attr
	slogAttrs = append(slogAttrs, slog.String("subsystem", subsystem))
	if err != nil {
		slogAttrs = append(slogAttrs, slog.String("error", err.Error()))
	}

	logger.LogAttrs(ctx, level.SlogLevel(), msg, slogAttrs...)
}

// Debug logs a debug message.
func Debug(subsystem string, messageFmt string, args ...interface{}) {
	logInternal(context.Background(), LevelDebug, subsystem, nil, messageFmt, args...)
}

// DebugCtx is like Debug but threads ctx through the slog Handler so an
// active span's TraceID and SpanID are attached to the record in OTLP
// mode.
func DebugCtx(ctx context.Context, subsystem string, messageFmt string, args ...interface{}) {
	logInternal(ctx, LevelDebug, subsystem, nil, messageFmt, args...)
}

// DebugWithAttrs logs a debug message with additional structured attributes.
func DebugWithAttrs(subsystem string, msg string, attrs ...slog.Attr) {
	logWithAttrs(context.Background(), slog.LevelDebug, subsystem, msg, attrs...)
}

// DebugWithAttrsCtx is like DebugWithAttrs but threads ctx through the
// slog Handler so an active span's TraceID and SpanID are attached to
// the record in OTLP mode.
func DebugWithAttrsCtx(ctx context.Context, subsystem string, msg string, attrs ...slog.Attr) {
	logWithAttrs(ctx, slog.LevelDebug, subsystem, msg, attrs...)
}

// Info logs an informational message.
func Info(subsystem string, messageFmt string, args ...interface{}) {
	logInternal(context.Background(), LevelInfo, subsystem, nil, messageFmt, args...)
}

// InfoCtx is like Info but threads ctx through the slog Handler so an
// active span's TraceID and SpanID are attached to the record in OTLP
// mode.
func InfoCtx(ctx context.Context, subsystem string, messageFmt string, args ...interface{}) {
	logInternal(ctx, LevelInfo, subsystem, nil, messageFmt, args...)
}

// InfoWithAttrs logs an informational message with additional structured attributes.
func InfoWithAttrs(subsystem string, msg string, attrs ...slog.Attr) {
	logWithAttrs(context.Background(), slog.LevelInfo, subsystem, msg, attrs...)
}

// InfoWithAttrsCtx is like InfoWithAttrs but threads ctx through the
// slog Handler so an active span's TraceID and SpanID are attached to
// the record in OTLP mode.
func InfoWithAttrsCtx(ctx context.Context, subsystem string, msg string, attrs ...slog.Attr) {
	logWithAttrs(ctx, slog.LevelInfo, subsystem, msg, attrs...)
}

// Warn logs a warning message.
func Warn(subsystem string, messageFmt string, args ...interface{}) {
	logInternal(context.Background(), LevelWarn, subsystem, nil, messageFmt, args...)
}

// WarnCtx is like Warn but threads ctx through the slog Handler so an
// active span's TraceID and SpanID are attached to the record in OTLP
// mode.
func WarnCtx(ctx context.Context, subsystem string, messageFmt string, args ...interface{}) {
	logInternal(ctx, LevelWarn, subsystem, nil, messageFmt, args...)
}

// WarnWithAttrs logs a warning message with additional structured attributes.
func WarnWithAttrs(subsystem string, msg string, attrs ...slog.Attr) {
	logWithAttrs(context.Background(), slog.LevelWarn, subsystem, msg, attrs...)
}

// WarnWithAttrsCtx is like WarnWithAttrs but threads ctx through the
// slog Handler so an active span's TraceID and SpanID are attached to
// the record in OTLP mode.
func WarnWithAttrsCtx(ctx context.Context, subsystem string, msg string, attrs ...slog.Attr) {
	logWithAttrs(ctx, slog.LevelWarn, subsystem, msg, attrs...)
}

func logWithAttrs(ctx context.Context, level slog.Level, subsystem string, msg string, attrs ...slog.Attr) {
	logger := defaultLogger.Load()
	if logger == nil || !logger.Enabled(ctx, level) {
		return
	}
	allAttrs := make([]slog.Attr, 0, len(attrs)+1)
	allAttrs = append(allAttrs, slog.String("subsystem", subsystem))
	allAttrs = append(allAttrs, attrs...)
	logger.LogAttrs(ctx, level, msg, allAttrs...)
}

// Error logs an error message.
func Error(subsystem string, err error, messageFmt string, args ...interface{}) {
	logInternal(context.Background(), LevelError, subsystem, err, messageFmt, args...)
}

// ErrorCtx is like Error but threads ctx through the slog Handler so an
// active span's TraceID and SpanID are attached to the record in OTLP
// mode.
func ErrorCtx(ctx context.Context, subsystem string, err error, messageFmt string, args ...interface{}) {
	logInternal(ctx, LevelError, subsystem, err, messageFmt, args...)
}

// TruncateIdentifier returns a truncated identifier (user subject, session ID, etc.)
// for secure logging. This prevents full identifiers from appearing in logs while
// still providing enough context for debugging correlation.
// Format: first 8 chars + "..." (e.g., "abc12345...")
func TruncateIdentifier(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8] + "..."
}

// RedactSecret replaces every occurrence of secret in text with a length-only
// marker. Use it on error strings produced by code that embeds the key it looked
// up -- a token store reporting "token not found: <bearer>" -- before they reach
// a log line. An empty secret leaves text unchanged.
func RedactSecret(text, secret string) string {
	if secret == "" {
		return text
	}
	return strings.ReplaceAll(text, secret, fmt.Sprintf("<redacted len=%d>", len(secret)))
}

// KeyNames renders the keys of a map, sorted and comma-separated, for log
// lines that must say which fields were present without printing what they
// held. Tool arguments and results are user data and can carry credentials
// (a token passed as a workflow input, a secret returned by a step), so a
// debug line names the keys and leaves the values out. An empty or nil map
// renders as "none".
func KeyNames[V any](m map[string]V) string {
	if len(m) == 0 {
		return "none"
	}
	return strings.Join(slices.Sorted(maps.Keys(m)), ", ")
}

// Shape describes a decoded JSON value for log lines without printing its
// contents: objects list their sorted keys, arrays and strings their length,
// everything else its Go type. Use it where a debug line used to dump user
// data with %v.
func Shape(v any) string {
	switch t := v.(type) {
	case nil:
		return "nil"
	case map[string]any:
		if len(t) == 0 {
			return "object{}"
		}
		return "object{" + KeyNames(t) + "}"
	case []any:
		return fmt.Sprintf("array(len=%d)", len(t))
	case string:
		return fmt.Sprintf("string(len=%d)", len(t))
	default:
		return fmt.Sprintf("%T", v)
	}
}

// FormatGroup renders a slog group value as "name{key=value key=value}" so a
// type can implement fmt.Stringer on top of its slog.LogValuer. Types that
// carry credentials use it so that %v and structured attrs agree on the
// redacted view instead of fmt falling back to the raw struct layout.
func FormatGroup(name string, v slog.Value) string {
	v = v.Resolve()
	if v.Kind() != slog.KindGroup {
		return name + "{" + v.String() + "}"
	}
	attrs := v.Group()
	parts := make([]string, 0, len(attrs))
	for _, a := range attrs {
		parts = append(parts, a.Key+"="+a.Value.Resolve().String())
	}
	return name + "{" + strings.Join(parts, " ") + "}"
}

// TransportSessionID returns a slog.Attr with key "transportSessionID" and a truncated MCP transport session ID.
// The last UUID group is replaced with "..." to preserve enough of the ID for log
// correlation while avoiding logging the full value.
// Format: "mcp-session-ffa8afa1-eb56-4692-98d2-d6dbc99d4a06" → "mcp-session-ffa8afa1-eb56-4692-98d2-..."
func TransportSessionID(id string) slog.Attr {
	truncated := id
	if lastDash := strings.LastIndex(id, "-"); lastDash > 0 {
		truncated = id[:lastDash+1] + "..."
	}
	return slog.String("transportSessionID", truncated)
}

// AuditEvent represents a structured audit log event for security-sensitive operations.
// These events can be collected by external audit systems for compliance monitoring.
type AuditEvent struct {
	// Action is the type of action being audited (e.g., "token_exchange", "auth_login")
	Action string
	// Outcome indicates whether the action succeeded or failed
	Outcome string // "success" or "failure"
	// Subject is the truncated user subject (sub claim from JWT)
	Subject string
	// UserID is the truncated user identifier (from JWT sub claim or extracted user ID)
	UserID string
	// Target is the target of the action (e.g., server name, endpoint)
	Target string
	// Details provides additional context-specific information
	Details string
	// Error contains the error message if Outcome is "failure"
	Error string
}

// Audit logs a structured audit event for security-sensitive operations.
// Audit events are always logged at INFO level and include a special [AUDIT] prefix
// to make them easily filterable by log aggregation systems.
//
// Example output:
// [AUDIT] action=token_exchange outcome=success subject=abc12345... user=xyz789... target=mcp-kubernetes
func Audit(event AuditEvent) {
	// Pre-allocate with expected capacity for efficiency
	parts := make([]string, 0, 7)
	parts = append(parts, "action="+event.Action)
	parts = append(parts, "outcome="+event.Outcome)
	if event.Subject != "" {
		parts = append(parts, "subject="+event.Subject)
	}
	if event.UserID != "" {
		parts = append(parts, "user="+event.UserID)
	}
	if event.Target != "" {
		parts = append(parts, "target="+event.Target)
	}
	if event.Details != "" {
		parts = append(parts, "details="+event.Details)
	}
	if event.Error != "" {
		parts = append(parts, "error="+event.Error)
	}

	logInternal(context.Background(), LevelInfo, "AUDIT", nil, "[AUDIT] %s", strings.Join(parts, " "))
}
