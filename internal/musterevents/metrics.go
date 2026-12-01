package musterevents

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/giantswarm/muster/v5/pkg/logging"
	"github.com/giantswarm/muster/v5/pkg/observability"
)

// metrics holds the instruments of muster's own event sources. Exported
// via the Prometheus OTel exporter the cursor size becomes
// muster_mcp_events_tool_changed_cursor_size_bytes.
type metrics struct {
	cursorSize metric.Int64Histogram
}

// newMetrics creates the instruments; one that cannot be created is logged
// and left nil, and recording on it does nothing.
func newMetrics() *metrics {
	m := &metrics{}
	var err error
	m.cursorSize, err = otel.Meter(observability.TracerName).Int64Histogram("muster.mcp_events.tool_changed.cursor_size",
		metric.WithDescription("Size of the cursors core_tool_changed returns, which carry the snapshot of a subscription's items; above 256 KiB a poll is refused (outcome exceeded)."),
		metric.WithUnit("By"),
		metric.WithExplicitBucketBoundaries(256, 1024, 4096, 16384, 65536, 131072, 262144),
	)
	if err != nil {
		logging.Warn("MusterEvents", "create muster.mcp_events.tool_changed.cursor_size histogram: %v", err)
	}
	return m
}

// recordCursor records the size of a cursor a poll encoded, and whether it
// was refused for its size.
func (m *metrics) recordCursor(ctx context.Context, size int, err error) {
	if m == nil || m.cursorSize == nil {
		return
	}
	outcome := "ok"
	if err != nil {
		outcome = "exceeded"
	}
	m.cursorSize.Record(ctx, int64(size), metric.WithAttributes(attribute.String("outcome", outcome)))
}
