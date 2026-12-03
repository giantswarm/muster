package musterevents

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/giantswarm/muster/v5/internal/api"
)

// t0 is a Monday morning in winter.
var t0 = time.Date(2026, 12, 7, 6, 30, 0, 0, time.UTC)

// pollSchedule polls core_schedule at the clock's time.
func pollSchedule(t *testing.T, clk *clocktesting.FakeClock, req api.MCPEventPollRequest) *api.MCPEventPollResult {
	t.Helper()
	req.Name = ScheduleEventName
	res, err := scheduleSource{clock: clk}.PollEvents(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, res.Cursor)
	return res
}

// dues are the due times of a poll's events, as their data names them.
func dues(t *testing.T, res *api.MCPEventPollResult) []string {
	t.Helper()
	out := []string{}
	for _, o := range res.Events {
		var d scheduleData
		require.NoError(t, json.Unmarshal(o.Data, &d))
		out = append(out, d.Due)
	}
	return out
}

func TestScheduleFiresAtEachDueTime(t *testing.T) {
	clk := clocktesting.NewFakeClock(t0)
	hourly := map[string]any{"cron": "0 * * * *"}
	start := pollSchedule(t, clk, api.MCPEventPollRequest{Arguments: hourly})
	assert.Empty(t, start.Events, "a null cursor starts from now")
	assert.Equal(t, "2026-12-07T06:30:00Z", *start.Cursor)
	assert.Equal(t, int64(10*time.Minute/time.Millisecond), *start.NextPollMs, "the next poll is at the next due time, at most ten minutes away")

	clk.Step(3 * time.Hour)
	caught := pollSchedule(t, clk, api.MCPEventPollRequest{Arguments: hourly, Cursor: start.Cursor})
	assert.Equal(t, []string{"2026-12-07T07:00:00Z", "2026-12-07T08:00:00Z", "2026-12-07T09:00:00Z"}, dues(t, caught), "a poll catches up on every due time")
	assert.Equal(t, "2026-12-07T07:00:00Z", caught.Events[0].EventID)
	assert.Equal(t, ScheduleEventName, caught.Events[0].Name)
	assert.Equal(t, "2026-12-07T08:00:00Z", *caught.Events[1].Cursor)
	assert.False(t, caught.HasMore)
	assert.False(t, caught.Truncated)
	assert.Equal(t, "2026-12-07T09:30:00Z", *caught.Cursor)

	two := 2
	paged := pollSchedule(t, clk, api.MCPEventPollRequest{Arguments: hourly, Cursor: start.Cursor, MaxEvents: &two})
	assert.Len(t, paged.Events, 2)
	assert.True(t, paged.HasMore)
	assert.Equal(t, "2026-12-07T08:00:00Z", *paged.Cursor, "with more to come the cursor is the last due time delivered")
	rest := pollSchedule(t, clk, api.MCPEventPollRequest{Arguments: hourly, Cursor: paged.Cursor})
	assert.Equal(t, []string{"2026-12-07T09:00:00Z"}, dues(t, rest))

	hour := int64(time.Hour / time.Millisecond)
	replay := pollSchedule(t, clk, api.MCPEventPollRequest{Arguments: hourly, MaxAgeMs: &hour})
	assert.Equal(t, []string{"2026-12-07T09:00:00Z"}, dues(t, replay), "maxAgeMs replays the due times since")
	limited := pollSchedule(t, clk, api.MCPEventPollRequest{Arguments: hourly, Cursor: start.Cursor, MaxAgeMs: &hour})
	assert.Len(t, limited.Events, 1, "and bounds a cursor's replay")

	clk.SetTime(t0)
	back := pollSchedule(t, clk, api.MCPEventPollRequest{Arguments: hourly, Cursor: caught.Cursor})
	assert.Empty(t, back.Events)
	assert.Equal(t, *caught.Cursor, *back.Cursor, "a clock that went back does not move the cursor back")
}

func TestScheduleReadsItsTimeZone(t *testing.T) {
	clk := clocktesting.NewFakeClock(t0)
	args := map[string]any{"cron": "0 9 * * 1-5", "timeZone": "Europe/Berlin"}
	start := pollSchedule(t, clk, api.MCPEventPollRequest{Arguments: args})
	clk.Step(24 * time.Hour)
	res := pollSchedule(t, clk, api.MCPEventPollRequest{Arguments: args, Cursor: start.Cursor})
	require.Len(t, res.Events, 1)
	assert.Equal(t, []string{"2026-12-07T09:00:00+01:00"}, dues(t, res), "the due time is in the schedule's time zone")
	assert.Equal(t, "2026-12-07T08:00:00Z", res.Events[0].EventID, "its ID in UTC")
	var data scheduleData
	require.NoError(t, json.Unmarshal(res.Events[0].Data, &data))
	assert.Equal(t, scheduleData{Due: "2026-12-07T09:00:00+01:00", Cron: "0 9 * * 1-5", TimeZone: "Europe/Berlin"}, data)
}

func TestScheduleTruncatesALongGap(t *testing.T) {
	clk := clocktesting.NewFakeClock(t0)
	minutely := map[string]any{"cron": "* * * * *"}
	start := pollSchedule(t, clk, api.MCPEventPollRequest{Arguments: minutely})
	clk.Step(48 * time.Hour)
	res := pollSchedule(t, clk, api.MCPEventPollRequest{Arguments: minutely, Cursor: start.Cursor})
	assert.True(t, res.Truncated, "more than 1000 missed due times are truncated")
	assert.Equal(t, []string{"2026-12-09T06:30:00Z"}, dues(t, res), "to the latest one")
	assert.Equal(t, int64(time.Minute/time.Millisecond), *res.NextPollMs)

	sparse, err := parseSchedule(map[string]any{"cron": "* * 1 * *"}, t0)
	require.NoError(t, err)
	now := time.Date(2027, 3, 15, 12, 0, 0, 0, time.UTC)
	got, truncated := dueTimes(sparse, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), now)
	assert.True(t, truncated)
	assert.Equal(t, []time.Time{time.Date(2027, 3, 1, 23, 59, 0, 0, time.UTC)}, got, "the latest due time across a long gap")
}

func TestScheduleRefusesWrongArguments(t *testing.T) {
	clk := clocktesting.NewFakeClock(t0)
	bad := "yesterday"
	for name, req := range map[string]api.MCPEventPollRequest{
		"no cron":          {Arguments: map[string]any{}},
		"bad cron":         {Arguments: map[string]any{"cron": "every hour"}},
		"six fields":       {Arguments: map[string]any{"cron": "0 0 * * * *"}},
		"descriptor":       {Arguments: map[string]any{"cron": "@hourly"}},
		"zone in cron":     {Arguments: map[string]any{"cron": "CRON_TZ=Europe/Berlin 0 9 * * *"}},
		"bad time zone":    {Arguments: map[string]any{"cron": "0 9 * * *", "timeZone": "Mars/Olympus"}},
		"never due":        {Arguments: map[string]any{"cron": "0 0 30 2 *"}},
		"unknown argument": {Arguments: map[string]any{"cron": "0 9 * * *", "tz": "UTC"}},
		"bad cursor":       {Arguments: map[string]any{"cron": "0 9 * * *"}, Cursor: &bad},
	} {
		_, err := scheduleSource{clock: clk}.PollEvents(context.Background(), req)
		e, ok := api.AsMCPEventError(err)
		require.True(t, ok, name)
		assert.Equal(t, mcp.INVALID_PARAMS, e.Code, name)
	}
}

func TestScheduleIsListed(t *testing.T) {
	types, err := scheduleSource{}.ListEventTypes(context.Background())
	require.NoError(t, err)
	require.Len(t, types, 1)
	assert.Equal(t, ScheduleEventName, types[0].Name)
	assert.True(t, json.Valid(types[0].InputSchema))
	assert.True(t, json.Valid(types[0].PayloadSchema))
	assert.Nil(t, scheduleSource{}.WatchEvents(context.Background(), ScheduleEventName, nil), "nothing wakes a schedule")
}
