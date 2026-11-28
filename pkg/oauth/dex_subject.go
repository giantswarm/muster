package oauth

import (
	"encoding/base64"

	"google.golang.org/protobuf/encoding/protowire"
)

// Dex encodes an ID token's sub as the base64url (unpadded) protobuf
// message IDTokenSubject{user_id = 1, conn_id = 2}. Its client_credentials
// grant issues a client's own token with user_id = the client ID and no
// connector: Dex refuses a connector with an empty ID, so an empty conn_id
// marks a client's own token and no person's.
const (
	dexSubjectUserIDField = 1
	dexSubjectConnIDField = 2
)

// DexClientSubject is the sub of a Dex client's own ID token
// (client_credentials): the client ID as user ID, no connector.
func DexClientSubject(clientID string) string {
	b := protowire.AppendTag(nil, dexSubjectUserIDField, protowire.BytesType)
	b = protowire.AppendString(b, clientID)
	return base64.RawURLEncoding.EncodeToString(b)
}

// DexClientOf returns the client a Dex sub names as its own token's subject,
// and false for a person's sub (one with a connector) or one that is not a
// Dex subject at all.
func DexClientOf(sub string) (string, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(sub)
	if err != nil || len(raw) == 0 {
		return "", false
	}
	var userID, connID string
	for len(raw) > 0 {
		num, typ, n := protowire.ConsumeTag(raw)
		if n < 0 || typ != protowire.BytesType {
			return "", false
		}
		raw = raw[n:]
		value, n := protowire.ConsumeString(raw)
		if n < 0 {
			return "", false
		}
		raw = raw[n:]
		switch num {
		case dexSubjectUserIDField:
			userID = value
		case dexSubjectConnIDField:
			connID = value
		default:
			return "", false
		}
	}
	if userID == "" || connID != "" {
		return "", false
	}
	return userID, true
}
