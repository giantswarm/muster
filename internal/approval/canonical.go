package approval

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	jcs "github.com/cyberphone/json-canonicalization/go/src/webpki.org/jsoncanonicalizer"
)

// MaxArgumentsSize caps the canonical arguments of a call that asks: a larger
// call is refused rather than stored and shown.
const MaxArgumentsSize = 64 << 10

// Canonical returns the RFC 8785 (JSON Canonicalization Scheme) form of the
// decoded arguments muster dispatches, and its SHA-256 in hex. What is bound,
// shown and hashed is this one string. Objects are sorted by the UTF-16 code
// units of their keys, numbers are written as ECMAScript does, strings with
// the minimal escaping; NaN and infinities are refused. The arguments are
// written with encoding/json and canonicalised by the RFC 8785 reference
// implementation (cyberphone/json-canonicalization).
func Canonical(args map[string]any) (canonical, hash string, err error) {
	if args == nil {
		args = map[string]any{}
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return "", "", fmt.Errorf("arguments cannot be written as JSON: %w", err)
	}
	out, err := jcs.Transform(raw)
	if err != nil {
		return "", "", fmt.Errorf("canonicalise arguments: %w", err)
	}
	canonical = string(out)
	if len(canonical) > MaxArgumentsSize {
		return "", "", fmt.Errorf("the arguments are %d bytes, more than the %d an approval can show", len(canonical), MaxArgumentsSize)
	}
	return canonical, Hash(canonical), nil
}

// Hash returns the SHA-256 of a canonical form, in hex.
func Hash(canonical string) string {
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

// DecodeCanonical decodes stored canonical arguments into the values muster
// dispatches: numbers become float64, as a client's arguments do.
func DecodeCanonical(canonical string) (map[string]any, error) {
	var args map[string]any
	if err := json.Unmarshal([]byte(canonical), &args); err != nil {
		return nil, fmt.Errorf("decode canonical arguments: %w", err)
	}
	if args == nil {
		args = map[string]any{}
	}
	return args, nil
}
