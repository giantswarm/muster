package musterevents

import (
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/mcpevents"
)

// MaxToolChangedCursorBytes caps a core_tool_changed cursor: the snapshot
// of what a subscription has seen travels in it, and muster keeps none.
const MaxToolChangedCursorBytes = 256 * 1024

// cursorFormat marks the encoding of a cursor, so a later one can tell.
const cursorFormat = 1

// snapshot is what a subscription has delivered: each item's version by
// its key, and the subscription it belongs to.
type snapshot struct {
	Format int `json:"v"`
	// Subscription fingerprints the arguments that decide items, keys and
	// versions, so a cursor is not read against another subscription.
	Subscription string            `json:"s"`
	Versions     map[string]string `json:"k"`
}

// encodeCursor returns snap as an opaque cursor: compressed JSON, Base64.
// A cursor larger than MaxToolChangedCursorBytes is refused with
// ResourceExhausted.
func encodeCursor(snap snapshot) (string, error) {
	snap.Format = cursorFormat
	raw, err := json.Marshal(snap)
	if err != nil {
		return "", fmt.Errorf("failed to encode the snapshot: %w", err)
	}
	var buf bytes.Buffer
	w, _ := flate.NewWriter(&buf, flate.BestCompression)
	_, _ = w.Write(raw)
	if err := w.Close(); err != nil {
		return "", fmt.Errorf("failed to compress the snapshot: %w", err)
	}
	cursor := base64.RawURLEncoding.EncodeToString(buf.Bytes())
	if len(cursor) > MaxToolChangedCursorBytes {
		return "", api.NewMCPEventError(api.MCPEventsResourceExhausted,
			fmt.Sprintf("the snapshot of %d items takes %d bytes, more than the %d (256 KiB) a %s cursor may carry: select fewer items or shorter keys and versions",
				len(snap.Versions), len(cursor), MaxToolChangedCursorBytes, ToolChangedEventName),
			map[string]any{"limit": MaxToolChangedCursorBytes, "size": len(cursor)})
	}
	return cursor, nil
}

// decodeCursor reads a cursor encodeCursor returned for the subscription
// fingerprinted subscription.
func decodeCursor(cursor, subscription string) (map[string]string, error) {
	invalid := func(reason string) error {
		return mcpevents.InvalidParams("invalid cursor: %s; pass a cursor a poll of this subscription returned, or null", reason)
	}
	if len(cursor) > MaxToolChangedCursorBytes {
		return nil, invalid("it is larger than any cursor muster returns")
	}
	compressed, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return nil, invalid("not one muster returned")
	}
	// A cursor of at most 256 KiB inflates to far less than this; the
	// bound keeps a crafted one from inflating without end.
	raw, err := io.ReadAll(io.LimitReader(flate.NewReader(bytes.NewReader(compressed)), 64<<20))
	if err != nil {
		return nil, invalid("not one muster returned")
	}
	var snap snapshot
	if err := json.Unmarshal(raw, &snap); err != nil || snap.Format != cursorFormat {
		return nil, invalid("not one muster returned")
	}
	if snap.Subscription != subscription {
		return nil, invalid("it belongs to a subscription with other tool, arguments, items, key or version")
	}
	if snap.Versions == nil {
		snap.Versions = map[string]string{}
	}
	return snap.Versions, nil
}

// shortHash is the first 16 hex digits of the SHA-256 of parts, each
// ended by a NUL so that no two lists of parts collide.
func shortHash(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = io.WriteString(h, p)
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}
