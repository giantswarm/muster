package oauth

import (
	"encoding/base64"
	"testing"
)

// dexSubject encodes a Dex IDTokenSubject by hand, byte by byte, as Dex's
// protobuf marshalling does for strings shorter than 128 bytes: field 1
// (tag 0x0a) then field 2 (tag 0x12), each length-prefixed; an empty
// conn_id is omitted.
func dexSubject(userID, connID string) string {
	b := append([]byte{0x0a, byte(len(userID))}, userID...)
	if connID != "" {
		b = append(b, 0x12, byte(len(connID)))
		b = append(b, connID...)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func TestDexClientSubject(t *testing.T) {
	if got, want := DexClientSubject("bumblebee-principal"), dexSubject("bumblebee-principal", ""); got != want {
		t.Fatalf("DexClientSubject = %q, want %q", got, want)
	}
}

func TestDexClientOf(t *testing.T) {
	tests := map[string]struct {
		sub    string
		client string
		own    bool
	}{
		"a client's own token":   {sub: dexSubject("bumblebee-principal", ""), client: "bumblebee-principal", own: true},
		"round trip":             {sub: DexClientSubject("org-x"), client: "org-x", own: true},
		"a person's token":       {sub: dexSubject("1234567", "github")},
		"no user ID":             {sub: dexSubject("", "github")},
		"not base64":             {sub: "test-user@example.com"},
		"empty":                  {sub: ""},
		"not protobuf":           {sub: base64.RawURLEncoding.EncodeToString([]byte("plain text"))},
		"an unknown field":       {sub: base64.RawURLEncoding.EncodeToString([]byte{0x0a, 0x01, 'a', 0x1a, 0x01, 'b'})},
		"a truncated value":      {sub: base64.RawURLEncoding.EncodeToString([]byte{0x0a, 0x05, 'a'})},
		"a varint, not a string": {sub: base64.RawURLEncoding.EncodeToString([]byte{0x08, 0x01})},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			client, own := DexClientOf(tt.sub)
			if own != tt.own || client != tt.client {
				t.Fatalf("DexClientOf(%q) = %q, %t; want %q, %t", tt.sub, client, own, tt.client, tt.own)
			}
		})
	}
}
