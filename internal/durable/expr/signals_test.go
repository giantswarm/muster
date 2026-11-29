package expr

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSignals(t *testing.T) {
	env, err := NewEnv(Vars{"signals"})
	require.NoError(t, err)
	values := map[string]any{"signals": Signals{"approval": nil, "reply": map[string]any{"code": "ok"}}}
	for src, want := range map[string]any{"has(signals.approval)": true, "has(signals.missing)": false, "signals.reply.code": "ok", "signals.approval == null": true, "'missing' in signals": false, "size(signals)": int64(2), "signals": map[string]any{"approval": nil, "reply": map[string]any{"code": "ok"}}} {
		t.Run(src, func(t *testing.T) {
			v, err := env.Value(src)
			require.NoError(t, err)
			got, err := v.Render(values)
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
	v, err := env.Value("signals['absent'].value")
	require.NoError(t, err)
	_, err = v.Render(values)
	require.ErrorIs(t, err, ErrUnknown)
}
