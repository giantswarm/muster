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
	// ExpiresIn is how long the documents the read served stay in the store
	// at least (the shortest remaining TTL among them), NoDocumentExpiry when
	// it served none. An entry whose document is gone is not served.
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
// documents it named (one pipelined PTTL each, in one round trip). An entry
// whose document is gone from Valkey is left out, as on another replica,
// even when this process still holds the document decoded.
func (s *ValkeyCapabilityStore) GetAllStamped(ctx context.Context, sessionID string) (StampedCapabilities, error) {
	fields, err := s.sessionFields(ctx, sessionID)
	if err != nil {
		return StampedCapabilities{}, err
	}
	read := StampedCapabilities{Stamp: stampFields(fields), ExpiresIn: NoDocumentExpiry}
	if len(fields) == 0 {
		return read, nil
	}
	live, expiresIn, err := s.liveDocuments(ctx, fields)
	if err != nil {
		return StampedCapabilities{}, err
	}
	read.ExpiresIn = expiresIn
	read.Capabilities, err = s.capabilitiesOf(ctx, sessionID, live)
	if err != nil {
		return StampedCapabilities{}, err
	}
	return read, nil
}

// liveDocuments returns the fields without those whose document is gone from
// Valkey, and the shortest remaining TTL of the documents the rest reference
// (NoDocumentExpiry when they reference none). A document read after this
// may still be gone by then; it is left out on decoding.
func (s *ValkeyCapabilityStore) liveDocuments(ctx context.Context, fields map[string]string) (map[string]string, time.Duration, error) {
	var (
		refs []string
		cmds valkey.Commands
	)
	seen := map[string]struct{}{}
	for _, field := range fields {
		if !isCapabilityRef(field) {
			continue
		}
		ref := fieldRef(field)
		if _, dup := seen[ref]; dup {
			continue
		}
		seen[ref] = struct{}{}
		refs = append(refs, ref)
		cmds = append(cmds, s.client.B().Pttl().Key(s.blobKey(strings.TrimPrefix(ref, capabilityRefPrefix))).Build())
	}
	if len(cmds) == 0 {
		return fields, NoDocumentExpiry, nil
	}
	shortest := NoDocumentExpiry
	gone := map[string]bool{}
	for i, resp := range s.client.DoMulti(ctx, cmds...) {
		ms, err := resp.AsInt64()
		if err != nil {
			return nil, 0, fmt.Errorf("valkey PTTL capability document: %w", err)
		}
		switch {
		case ms == -2:
			gone[refs[i]] = true
		case ms >= 0:
			shortest = min(shortest, time.Duration(ms)*time.Millisecond)
		}
		// -1, no TTL, which a document is never written with, bounds nothing.
	}
	if len(gone) == 0 {
		return fields, shortest, nil
	}
	live := make(map[string]string, len(fields))
	for name, field := range fields {
		if !isCapabilityRef(field) || !gone[fieldRef(field)] {
			live[name] = field
		}
	}
	return live, shortest, nil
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
