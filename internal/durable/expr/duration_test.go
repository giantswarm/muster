package expr

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseDuration(t *testing.T) {
	tests := []struct {
		in      string
		want    time.Duration
		wantErr string
	}{
		{in: "1d", want: 24 * time.Hour},
		{in: "1d12h", want: 36 * time.Hour},
		{in: "1.5d", want: 36 * time.Hour},
		{in: "2d30m", want: 48*time.Hour + 30*time.Minute},
		{in: "1d1d", want: 48 * time.Hour},
		{in: "30m", want: 30 * time.Minute},
		{in: "1h", want: time.Hour},
		{in: "1.5h", want: 90 * time.Minute},
		{in: "2h30m15s", want: 2*time.Hour + 30*time.Minute + 15*time.Second},
		{in: "500ms", want: 500 * time.Millisecond},
		{in: "0d1h", want: time.Hour},

		{in: "", wantErr: `duration "": empty`},
		{in: "-1h", wantErr: `duration "-1h": negative`},
		{in: "-1d", wantErr: `duration "-1d": negative`},
		{in: "0s", wantErr: `duration "0s": must be longer than zero`},
		{in: "0d", wantErr: `duration "0d": must be longer than zero`},
		{in: "1", wantErr: `duration "1": want numbers with units`},
		{in: "h", wantErr: `duration "h": want numbers with units`},
		{in: "1h30", wantErr: `duration "1h30": want numbers with units`},
		{in: "+1h", wantErr: `duration "+1h": want numbers with units`},
		{in: "1 h", wantErr: `duration "1 h": `},
		{in: "1x", wantErr: `duration "1x": time: unknown unit "x"`},
		{in: "1.5.5h", wantErr: `duration "1.5.5h": `},
		{in: "3000000h", wantErr: `duration "3000000h": `},
		{in: "106752d", wantErr: `duration "106752d": 106752d is too long`},
		{in: "106751d106751d", wantErr: `duration "106751d106751d": too long`},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseDuration(tt.in)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Zero(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
