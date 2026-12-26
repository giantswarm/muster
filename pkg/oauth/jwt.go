package oauth

import (
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// ErrTokenExpMissing is returned by Expiry when a token parses successfully
// but carries no exp claim. Callers can errors.Is against it to distinguish
// "couldn't decode" from "decoded fine, no exp" without parsing error text.
var ErrTokenExpMissing = errors.New("token missing exp claim")

// jwtParser allows padded base64url segments because some IdPs emit them.
// Signature verification is intentionally not configured: helpers in this
// file extract claims from tokens the caller already trusts (an authenticated
// session or a token-exchange response). Verification belongs to the OAuth
// library and downstream resource servers.
var jwtParser = jwt.NewParser(jwt.WithPaddingAllowed())

// tokenClaims is the parsing target shared by every accessor in this file.
// It embeds RegisteredClaims for sub/exp/iss and adds Email for OIDC ID
// tokens. Using one struct keeps the accessors symmetrical.
type tokenClaims struct {
	jwt.RegisteredClaims
	Email         string         `json:"email,omitempty"`
	EmailVerified bool           `json:"email_verified,omitempty"`
	Act           map[string]any `json:"act,omitempty"`
	Azp           string         `json:"azp,omitempty"`
}

func parseUnverified(token string) (tokenClaims, error) {
	var c tokenClaims
	_, _, err := jwtParser.ParseUnverified(token, &c)
	return c, err
}

// Subject returns the sub claim of a trusted JWT. Returns "" with a wrapped
// error on decode failure; returns ("", nil) when the token parses but has
// no sub claim.
func Subject(token string) (string, error) {
	c, err := parseUnverified(token)
	if err != nil {
		return "", fmt.Errorf("decode token: %w", err)
	}
	return c.Subject, nil
}

// Email returns the email claim of a trusted ID token. Returns "" with a
// wrapped error on decode failure; returns ("", nil) when the token parses
// but has no email claim. Intended for OIDC ID tokens; access tokens
// typically don't carry an email claim.
func Email(token string) (string, error) {
	c, err := parseUnverified(token)
	if err != nil {
		return "", fmt.Errorf("decode token: %w", err)
	}
	return c.Email, nil
}

// EmailVerified returns the email_verified claim of a trusted ID token. Returns
// false with a wrapped error on decode failure; returns (false, nil) when the
// token parses but has no email_verified claim.
func EmailVerified(token string) (bool, error) {
	c, err := parseUnverified(token)
	if err != nil {
		return false, fmt.Errorf("decode token: %w", err)
	}
	return c.EmailVerified, nil
}

// Expiry returns the exp claim of a trusted JWT. Returns ErrTokenExpMissing
// when the token parses but has no exp; wraps the underlying decode error
// otherwise.
func Expiry(token string) (time.Time, error) {
	c, err := parseUnverified(token)
	if err != nil {
		return time.Time{}, fmt.Errorf("decode token: %w", err)
	}
	if c.ExpiresAt == nil {
		return time.Time{}, ErrTokenExpMissing
	}
	return c.ExpiresAt.Time, nil
}

// IssuedAt returns the iat claim of a trusted JWT. Returns the zero time and
// nil when the token parses but carries no iat; returns a wrapped error on
// decode failure.
func IssuedAt(token string) (time.Time, error) {
	c, err := parseUnverified(token)
	if err != nil {
		return time.Time{}, fmt.Errorf("decode token: %w", err)
	}
	if c.IssuedAt == nil {
		return time.Time{}, nil
	}
	return c.IssuedAt.Time, nil
}

// Issuer returns the iss claim of a trusted JWT. Returns ("", nil) when the
// token parses but carries no iss; returns a wrapped error on decode failure.
func Issuer(token string) (string, error) {
	c, err := parseUnverified(token)
	if err != nil {
		return "", fmt.Errorf("decode token: %w", err)
	}
	return c.Issuer, nil
}

// AuthorizedParty returns the azp claim of a trusted JWT: the client an OIDC
// ID token was issued to when its aud names other clients too. Returns
// ("", nil) when the token parses but carries no azp; returns a wrapped error
// on decode failure.
func AuthorizedParty(token string) (string, error) {
	c, err := parseUnverified(token)
	if err != nil {
		return "", fmt.Errorf("decode token: %w", err)
	}
	return c.Azp, nil
}

// HasActor reports whether a trusted JWT carries an act claim (RFC 8693 §4.1),
// that is, whether it was issued to a party acting for its subject. Returns a
// wrapped error on decode failure.
func HasActor(token string) (bool, error) {
	c, err := parseUnverified(token)
	if err != nil {
		return false, fmt.Errorf("decode token: %w", err)
	}
	return c.Act != nil, nil
}

// Audience returns the aud claim of a trusted JWT as a list, whether the token
// carries it as a single string or as an array. Returns (nil, nil) when the
// token parses but carries no aud; returns a wrapped error on decode failure.
//
// Audiences are client identifiers, not secrets: a backend that rejects a
// forwarded token because none of its audiences is trusted is attributable
// from this list alone, so callers may put it in logs and status output.
func Audience(token string) ([]string, error) {
	c, err := parseUnverified(token)
	if err != nil {
		return nil, fmt.Errorf("decode token: %w", err)
	}
	if len(c.Audience) == 0 {
		return nil, nil
	}
	return []string(c.Audience), nil
}

// IsExpired reports whether a trusted JWT's exp claim is in the past or
// within DefaultExpiryMargin of now. Returns (true, nil) when the token
// parses and is actually past expiry; returns (true, err) when the token
// is unparseable or has no exp — callers should treat both as unusable but
// can use the error to distinguish them. Mirrors Token.IsExpired for
// raw-string JWTs.
func IsExpired(token string) (bool, error) {
	exp, err := Expiry(token)
	if err != nil {
		return true, err
	}
	return time.Now().Add(DefaultExpiryMargin).After(exp), nil
}
