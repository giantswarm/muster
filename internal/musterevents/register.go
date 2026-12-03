package musterevents

import (
	// Time zones come with the binary: muster's image has no zoneinfo.
	_ "time/tzdata"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
)

// Options configure muster's own event sources.
type Options struct {
	// Clock is where schedules and event timestamps take the time from;
	// nil is the process clock.
	Clock clock.Clock
}

// Register registers core_schedule and core_tool_changed as muster's own
// MCP event types (api.RegisterMCPEventSource).
func Register(opts Options) {
	if opts.Clock == nil {
		opts.Clock = clock.Process()
	}
	api.RegisterMCPEventSource(ScheduleEventName, scheduleSource{clock: opts.Clock})
	api.RegisterMCPEventSource(ToolChangedEventName, toolChangedSource{clock: opts.Clock, metrics: newMetrics()})
}
