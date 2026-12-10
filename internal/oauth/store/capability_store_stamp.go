package store

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/valkey-io/valkey-go"
)

// CapabilityStamp is a digest of a session's whole capability hash -- each
// server's entry, which names its document by content and carries the time it
// was listed -- so any write to the session's entries, by this process or
// another replica, changes it.
type CapabilityStamp [sha256.Size]byte

// StampedCapabilities is one read of a session's entries with the stamp of
// exactly what was read.
type StampedCapabilities struct {
	Capabilities map[string]*Capabilities
	Stamp        CapabilityStamp
	// ExpiresIn is how long the documents the read named stay in the store
	// at least (the shortest remaining TTL among them); zero when one of them
	// is gone or holds no TTL left to rely on, and NoDocumentExpiry when the
	// read named none.
	ExpiresIn time.Duration
}

// NoDocumentExpiry is StampedCapabilities.ExpiresIn of a read that named no
// document.
const NoDocumentExpiry = time.Duration(1<<63 - 1)

// CapabilityStamper is a capability store that can tell, in one read, whether
// a session's entries changed (Stamp), and read them together with the stamp
// of what it read (GetAllStamped).
type CapabilityStamper interface {
	Stamp(ctx context.Context, sessionID string) (CapabilityStamp, error)
	GetAllStamped(ctx context.Context, sessionID string) (StampedCapabilities, error)
}

// Stamp implements CapabilityStamper with one HGETALL of the session's hash.
// A session without entries has the stamp of an empty hash.
func (s *ValkeyCapabilityStore) Stamp(ctx context.Context, sessionID string) (CapabilityStamp, error) {
	fields, err := s.sessionFields(ctx, sessionID)
	if err != nil {
		return CapabilityStamp{}, err
	}
	return stampFields(fields), nil
}

// GetAllStamped implements CapabilityStamper: GetAll and the stamp of the
// hash it decoded, from the same HGETALL, and the remaining TTL of the
// documents it named (one pipelined PTTL each, in one round trip).
func (s *ValkeyCapabilityStore) GetAllStamped(ctx context.Context, sessionID string) (StampedCapabilities, error) {
	fields, err := s.sessionFields(ctx, sessionID)
	if err != nil {
		return StampedCapabilities{}, err
	}
	read := StampedCapabilities{Stamp: stampFields(fields), ExpiresIn: NoDocumentExpiry}
	if len(fields) == 0 {
		return read, nil
	}
	read.Capabilities, err = s.capabilitiesOf(ctx, sessionID, fields)
	if err != nil {
		return StampedCapabilities{}, err
	}
	read.ExpiresIn, err = s.documentsExpireIn(ctx, fields)
	if err != nil {
		return StampedCapabilities{}, err
	}
	return read, nil
}

// documentsExpireIn returns the shortest remaining TTL of the documents the
// fields reference: zero when one is gone or holds no TTL, NoDocumentExpiry
// when they reference none.
func (s *ValkeyCapabilityStore) documentsExpireIn(ctx context.Context, fields map[string]string) (time.Duration, error) {
	seen := map[string]struct{}{}
	var cmds valkey.Commands
	for _, field := range fields {
		if !isCapabilityRef(field) {
			continue
		}
		ref := fieldRef(field)
		if _, dup := seen[ref]; dup {
			continue
		}
		seen[ref] = struct{}{}
		cmds = append(cmds, s.client.B().Pttl().Key(s.blobKey(strings.TrimPrefix(ref, capabilityRefPrefix))).Build())
	}
	if len(cmds) == 0 {
		return NoDocumentExpiry, nil
	}
	shortest := NoDocumentExpiry
	for _, resp := range s.client.DoMulti(ctx, cmds...) {
		ms, err := resp.AsInt64()
		if err != nil {
			return 0, fmt.Errorf("valkey PTTL capability document: %w", err)
		}
		if ms < 0 {
			// -2: gone; -1: no TTL, which a document never has.
			return 0, nil
		}
		shortest = min(shortest, time.Duration(ms)*time.Millisecond)
	}
	return shortest, nil
}

// stampFields digests a session's hash, in field order.
func stampFields(fields map[string]string) CapabilityStamp {
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	slices.Sort(names)
	h := sha256.New()
	for _, name := range names {
		_, _ = fmt.Fprintf(h, "%d:%s%d:%s", len(name), name, len(fields[name]), fields[name])
	}
	var stamp CapabilityStamp
	h.Sum(stamp[:0])
	return stamp
}
