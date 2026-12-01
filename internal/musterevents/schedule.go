package musterevents

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
	"github.com/giantswarm/muster/v5/internal/mcpevents"
)

// ScheduleEventName is the MCP event type of cron schedules: an event at
// each due time of a cron expression.
const ScheduleEventName = "core_schedule"

const (
	// maxMissedDueTimes is how many due times a poll catches up on; past
	// it, the poll is truncated and answers the latest due time only.
	maxMissedDueTimes = 1000
	// The bounds of the wait a schedule poll recommends: until its next due
	// time, at least a second and at most ten minutes.
	minScheduleWait = time.Second
	maxScheduleWait = 10 * time.Minute
)

// cronParser reads the standard five fields: minute, hour, day of month,
// month, day of week.
var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// scheduleSource serves core_schedule. It reads nothing, so every caller
// may subscribe; all times come from its clock.
type scheduleSource struct {
	clock clock.Clock
}

var _ api.MCPEventSource = scheduleSource{}

// scheduleArgs are a core_schedule subscription's arguments.
type scheduleArgs struct {
	Cron     string `json:"cron"`
	TimeZone string `json:"timeZone"`
}

// scheduleData is a due time's payload.
type scheduleData struct {
	Due      string `json:"due"`
	Cron     string `json:"cron"`
	TimeZone string `json:"timeZone"`
}

// schedule is a parsed subscription.
type schedule struct {
	args  scheduleArgs
	cron  cron.Schedule
	where *time.Location
}

// next is the first due time after t, zero when there is none.
func (s schedule) next(t time.Time) time.Time {
	return s.cron.Next(t.In(s.where))
}

// ListEventTypes implements api.MCPEventSource.
func (scheduleSource) ListEventTypes(context.Context) ([]api.MCPEventType, error) {
	return []api.MCPEventType{{
		Name: ScheduleEventName,
		Description: "Fires at each due time of a cron expression (minute hour day-of-month month day-of-week) in a time zone. " +
			"The cursor is the last due time delivered; null starts from now.",
		Delivery:      []string{api.MCPEventDeliveryPoll, api.MCPEventDeliveryPush},
		InputSchema:   json.RawMessage(scheduleInputSchema),
		PayloadSchema: json.RawMessage(schedulePayloadSchema),
	}}, nil
}

// PollEvents implements api.MCPEventSource: every due time in (cursor, now],
// in order. A null cursor starts from now, or with maxAgeMs that long ago.
func (s scheduleSource) PollEvents(_ context.Context, req api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
	now := s.clock.Now()
	sched, err := parseSchedule(req.Arguments, now)
	if err != nil {
		return nil, err
	}
	from := now
	if req.Cursor != nil {
		if from, err = time.Parse(time.RFC3339Nano, *req.Cursor); err != nil {
			return nil, mcpevents.InvalidParams("invalid cursor %q: pass a cursor a poll of %s returned, or null to start from now", *req.Cursor, ScheduleEventName)
		}
	}
	if since := mcpevents.ReplaySince(req, now); !since.IsZero() && (req.Cursor == nil || since.After(from)) {
		from = since
	}

	due, truncated := dueTimes(sched, from, now)
	maxEvents := mcpevents.MaxEvents(req)
	result := &api.MCPEventPollResult{Events: []api.MCPEventOccurrence{}, Truncated: truncated}
	if len(due) > maxEvents {
		due, result.HasMore = due[:maxEvents], true
	}
	for _, t := range due {
		result.Events = append(result.Events, scheduleOccurrence(sched, t))
	}
	cursor := now
	switch {
	case result.HasMore:
		cursor = due[len(due)-1]
	case from.After(now):
		// A clock that went back does not move the cursor back.
		cursor = from
	}
	c := cursor.UTC().Format(time.RFC3339Nano)
	result.Cursor = &c
	wait := maxScheduleWait
	if next := sched.next(now); !next.IsZero() {
		wait = min(max(next.Sub(now), minScheduleWait), maxScheduleWait)
	}
	result.NextPollMs = mcpevents.Millis(wait)
	return result, nil
}

// WatchEvents implements api.MCPEventSource: nothing wakes a schedule; its
// streams poll at the next due time.
func (scheduleSource) WatchEvents(context.Context, string, map[string]any) <-chan struct{} {
	return nil
}

// parseSchedule reads and checks a subscription's arguments at now.
func parseSchedule(args map[string]any, now time.Time) (schedule, error) {
	var s schedule
	if err := mcpevents.DecodeArguments(args, &s.args); err != nil {
		return s, err
	}
	expr := strings.TrimSpace(s.args.Cron)
	switch {
	case expr == "":
		return s, mcpevents.InvalidParams("cron is required: five fields, minute hour day-of-month month day-of-week, such as \"0 9 * * 1-5\"")
	case strings.HasPrefix(expr, "TZ=") || strings.HasPrefix(expr, "CRON_TZ="):
		return s, mcpevents.InvalidParams("cron: name the time zone in timeZone, not in the expression")
	}
	var err error
	if s.cron, err = cronParser.Parse(expr); err != nil {
		return s, mcpevents.InvalidParams("cron %q: %v; five fields, minute hour day-of-month month day-of-week", s.args.Cron, err)
	}
	if s.args.TimeZone == "" {
		s.args.TimeZone = "UTC"
	}
	if s.where, err = time.LoadLocation(s.args.TimeZone); err != nil {
		return s, mcpevents.InvalidParams("timeZone %q is not an IANA time zone, such as Europe/Berlin", s.args.TimeZone)
	}
	if s.next(now).IsZero() {
		return s, mcpevents.InvalidParams("cron %q never comes due", s.args.Cron)
	}
	return s, nil
}

// dueTimes returns the due times in (from, now], oldest first. More than
// maxMissedDueTimes of them are truncated to the latest one.
func dueTimes(s schedule, from, now time.Time) ([]time.Time, bool) {
	var due []time.Time
	for t := s.next(from); !t.IsZero() && !t.After(now); t = s.next(t) {
		if len(due) == maxMissedDueTimes {
			return []time.Time{latestDue(s, t, now)}, true
		}
		due = append(due, t)
	}
	return due, false
}

// latestDue is the last due time at or before now, given one at or after
// after and at or before now. It looks back from now over windows that
// double until one holds a due time, so it never walks every due time of a
// long gap.
func latestDue(s schedule, after, now time.Time) time.Time {
	start := after
	for window := time.Minute; now.Sub(after) > window; window *= 2 {
		if t := s.next(now.Add(-window)); !t.IsZero() && !t.After(now) {
			start = t
			break
		}
	}
	for t := s.next(start); !t.IsZero() && !t.After(now); t = s.next(t) {
		start = t
	}
	return start
}

// scheduleOccurrence is due time t as an event: its ID the instant in UTC,
// its cursor the instant itself.
func scheduleOccurrence(s schedule, t time.Time) api.MCPEventOccurrence {
	id := t.UTC().Format(time.RFC3339)
	cursor := t.UTC().Format(time.RFC3339Nano)
	data, _ := json.Marshal(scheduleData{Due: t.In(s.where).Format(time.RFC3339), Cron: s.args.Cron, TimeZone: s.args.TimeZone})
	return api.MCPEventOccurrence{EventID: id, Name: ScheduleEventName, Timestamp: id, Data: data, Cursor: &cursor}
}

const scheduleInputSchema = `{
	"type": "object",
	"additionalProperties": false,
	"required": ["cron"],
	"properties": {
		"cron": {"type": "string", "description": "Five fields: minute hour day-of-month month day-of-week, such as \"0 9 * * 1-5\""},
		"timeZone": {"type": "string", "description": "The IANA time zone the expression is read in, such as Europe/Berlin", "default": "UTC"}
	}
}`

const schedulePayloadSchema = `{
	"type": "object",
	"required": ["due", "cron", "timeZone"],
	"properties": {
		"due": {"type": "string", "format": "date-time", "description": "The due time, in the schedule's time zone"},
		"cron": {"type": "string"},
		"timeZone": {"type": "string"}
	}
}`
