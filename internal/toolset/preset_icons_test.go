package toolset

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><circle cx="16" cy="16" r="14" fill="#000"/></svg>`

func svgDataURI(svg string) string {
	return "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(svg))
}

func TestBuiltInIcons_ArtworkSurvivesSanitiser(t *testing.T) {
	for name, raw := range map[string]string{PresetReadOnly: presetReadOnlySVG, PresetNone: presetNoneSVG, PresetFull: presetFullSVG} {
		assert.Equal(t, svgDataURI(raw), builtInIcons[name], "%s artwork is stored byte-identical", name)
	}
}

// The formats and limits of an icon are servericon's to test.
func TestNewRegistry_PresetIcon(t *testing.T) {
	icon := func(uri string) PresetsConfig {
		return PresetsConfig{"x": {Icon: uri, Include: []Rule{{Pattern: "*"}}}}
	}
	r, err := NewRegistry(icon(svgDataURI(strings.Replace(testSVG, "<circle", `<script>alert(1)</script><circle onclick="x()"`, 1))))
	require.NoError(t, err)
	p, _ := r.Get("x")
	assert.Equal(t, svgDataURI(testSVG), p.Icon, "stored sanitised")

	_, err = NewRegistry(icon("https://example.com/icon.svg"))
	require.ErrorContains(t, err, `toolsetPresets: preset "x" icon is invalid: `)
	assert.ErrorContains(t, err, "not a data: URI")
}
