package engine

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func TestSignalCheckpoint(t *testing.T) {
	run := Run{UID: "uid"}
	st, err := Signal(run, "approval", strings.Repeat("x", MaxSignalBytes-2), t0)
	require.NoError(t, err)
	require.Nil(t, run.Status.Signals)
	require.Equal(t, int64(1), st.HistorySeq)
	run.Status = st
	rev := compile(t, 1, "start: A\nstates:\n  A: {steps: [{id: a, waitUntil: \"signals.approval != ''\", deadline: 1h, atDeadline: pass}], transitions: [{end: done}]}")
	st = Start(rev, run, t0)
	require.Equal(t, "done", st.Outcome)
	require.Equal(t, "signalled", st.PendingHistory[0].Kind)
	require.Greater(t, st.HistorySeq, int64(1))
	for _, tc := range []struct {
		name    string
		value   any
		message string
	}{
		{"approval", strings.Repeat("x", MaxSignalBytes-1), "4096"},
		{"not.a.name", true, "identifier"}, {"approval", make(chan int), "signal value"},
	} {
		_, err := Signal(run, tc.name, tc.value, t0)
		require.ErrorContains(t, err, tc.message)
	}
	run.Status.PendingHistory = make([]v1.ProcedureRunHistoryEntry, 64)
	_, err = Signal(run, "approval", nil, t0)
	require.ErrorContains(t, err, "flush")
	run.Status = st
	_, err = Signal(run, "approval", "go", t0)
	require.ErrorContains(t, err, "ended")
}

func TestSignalsPreserveNumbersAndBoundStoredValues(t *testing.T) {
	r := Run{}
	s, err := Signal(r, "large", int64(9007199254740993), t0)
	require.NoError(t, err)
	r.Status = s
	s, err = Signal(r, "second", true, t0)
	require.NoError(t, err)
	require.Contains(t, string(s.Signals.Raw), "9007199254740993")
	r.Status = s
	for i := range 16 {
		s, err = Signal(r, fmt.Sprintf("s%d", i), strings.Repeat("x", MaxSignalBytes-2), t0)
		if i == 15 {
			require.ErrorContains(t, err, "64 KiB")
			break
		}
		require.NoError(t, err)
		r.Status = s
	}
}
