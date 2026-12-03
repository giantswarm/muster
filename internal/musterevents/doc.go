// Package musterevents serves event types of muster's own that are not
// about one of its services' objects, through the seam for muster's own
// MCP events (api.MCPEventSource):
//
//   - core_schedule fires at each due time of a cron expression in a time
//     zone, read from internal/clock, so scenarios move it.
//   - core_tool_changed calls a read-only tool as the caller at an interval
//     and fires for each item of its answer whose key is new or whose
//     version changed. It bridges servers that offer no events of their own
//     until they do. The snapshot of what a subscription has seen travels in
//     its cursor, compressed and capped at 256 KiB: muster keeps no state.
//
// The run events of Workflows (core_workflow_run) are served by the
// workflow service, which owns the run store.
package musterevents
