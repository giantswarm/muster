package store

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"

	"github.com/valkey-io/valkey-go"
)

// CapabilityStamper is a capability store that can tell, in one read, whether
// a session's entries changed: Stamp returns a digest of the session's whole
// hash -- each server's entry, which names its document by content and
// carries the time it was listed -- so any write to the session's entries,
// by this process or another replica, changes it.
type CapabilityStamper interface {
	Stamp(ctx context.Context, sessionID string) ([sha256.Size]byte, error)
}

// Stamp implements CapabilityStamper with one HGETALL of the session's hash.
// A session without entries has the stamp of an empty hash.
func (s *ValkeyCapabilityStore) Stamp(ctx context.Context, sessionID string) ([sha256.Size]byte, error) {
	var stamp [sha256.Size]byte
	result := s.client.Do(ctx, s.client.B().Hgetall().Key(s.key(sessionID)).Build())
	if err := result.Error(); err != nil && !valkey.IsValkeyNil(err) {
		return stamp, fmt.Errorf("valkey HGETALL: %w", err)
	}
	fields, err := result.AsStrMap()
	if err != nil && !valkey.IsValkeyNil(err) {
		return stamp, fmt.Errorf("valkey HGETALL decode: %w", err)
	}
	return stampFields(fields), nil
}

// stampFields digests a session's hash, in field order.
func stampFields(fields map[string]string) [sha256.Size]byte {
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	slices.Sort(names)
	h := sha256.New()
	for _, name := range names {
		_, _ = fmt.Fprintf(h, "%d:%s%d:%s", len(name), name, len(fields[name]), fields[name])
	}
	var stamp [sha256.Size]byte
	h.Sum(stamp[:0])
	return stamp
}
