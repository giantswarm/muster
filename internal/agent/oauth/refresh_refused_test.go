package oauth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	"golang.org/x/oauth2"
)

// A refresh token the server refused (invalid_grant) is sent once. Every
// later request asks for a sign-in without reaching the server, and the
// stored token keeps everything but its refresh token.
func TestRefresh_InvalidGrantStopsRefreshing(t *testing.T) {
	server := newRotatingServer(t, "refresh-0")
	dir := t.TempDir()
	storeSession(t, server, dir, "access-dead", "refresh-dead", time.Now().Add(-time.Minute))

	m := newMuster(t, server, dir)
	for attempt := range 10 {
		if _, err := m.handler.GetAuthorizationHeader(context.Background()); !errors.Is(err, transport.ErrOAuthAuthorizationRequired) {
			t.Fatalf("attempt %d: %v, want ErrOAuthAuthorizationRequired", attempt, err)
		}
	}
	if refreshes, _ := server.counts(); refreshes != 1 {
		t.Errorf("server saw %d refreshes, want 1", refreshes)
	}

	files := newFileStore(t, dir)
	stored := files.GetTokenIncludingExpiring(server.URL)
	if stored == nil || stored.RefreshToken != "" || stored.AccessToken != "access-dead" || stored.IDToken != "id-0" {
		t.Errorf("file holds %+v, want the token without its refresh token", stored)
	}
	if files.HasCredentials(server.URL) {
		t.Error("HasCredentials: true, want false for a token without a refresh token")
	}
}

// The other processes sharing the token file stop too: one that cached the
// refused refresh token finds it dropped from the file and does not send it.
func TestRefresh_InvalidGrantStopsEveryProcess(t *testing.T) {
	server := newRotatingServer(t, "refresh-0")
	dir := t.TempDir()
	storeSession(t, server, dir, "access-dead", "refresh-dead", time.Now().Add(-time.Minute))

	first, second := newMuster(t, server, dir), newMuster(t, server, dir)
	if _, err := second.store.GetToken(context.Background()); err != nil {
		t.Fatalf("GetToken: %v", err)
	}

	for _, m := range []*muster{first, second, second, first} {
		if _, err := m.handler.GetAuthorizationHeader(context.Background()); !errors.Is(err, transport.ErrOAuthAuthorizationRequired) {
			t.Fatalf("GetAuthorizationHeader: %v, want ErrOAuthAuthorizationRequired", err)
		}
	}
	if refreshes, _ := server.counts(); refreshes != 1 {
		t.Errorf("server saw %d refreshes, want 1", refreshes)
	}
}

// A sign-in in another process after the refusal is picked up: the process
// that stopped refreshing reads the new token from the file.
func TestRefresh_SignInAfterInvalidGrantIsPickedUp(t *testing.T) {
	server := newRotatingServer(t, "refresh-0")
	dir := t.TempDir()
	storeSession(t, server, dir, "access-dead", "refresh-dead", time.Now().Add(-time.Minute))

	m := newMuster(t, server, dir)
	if _, err := m.handler.GetAuthorizationHeader(context.Background()); !errors.Is(err, transport.ErrOAuthAuthorizationRequired) {
		t.Fatalf("GetAuthorizationHeader: %v, want ErrOAuthAuthorizationRequired", err)
	}

	// `muster auth login` elsewhere stores a session whose access token has
	// expired by the time this process uses it.
	storeSession(t, server, dir, "access-0", "refresh-0", time.Now().Add(-time.Minute))
	if got := m.header(t); got != "Bearer access-1" {
		t.Fatalf("after the sign-in: %q, want Bearer access-1", got)
	}
	if refreshes, _ := server.counts(); refreshes != 2 {
		t.Errorf("server saw %d refreshes, want 2", refreshes)
	}
}

// A sign-in that lands while the refused refresh request is out is kept: the
// refused refresh token is dropped only from a file that still holds it.
func TestRefresh_InvalidGrantKeepsATokenStoredSince(t *testing.T) {
	server := newRotatingServer(t, "refresh-0")
	dir := t.TempDir()
	storeSession(t, server, dir, "access-dead", "refresh-dead", time.Now().Add(-time.Minute))
	server.onRefresh = func() {
		storeSession(t, server, dir, "access-login", "refresh-login", time.Now().Add(time.Hour))
	}

	m := newMuster(t, server, dir)
	if _, err := m.handler.GetAuthorizationHeader(context.Background()); !errors.Is(err, transport.ErrOAuthAuthorizationRequired) {
		t.Fatalf("GetAuthorizationHeader: %v, want ErrOAuthAuthorizationRequired", err)
	}
	if got := newFileStore(t, dir).GetToken(server.URL); got == nil || got.RefreshToken != "refresh-login" {
		t.Fatalf("file holds %+v, want the signed-in token", got)
	}

	server.onRefresh = nil
	if got := m.header(t); got != "Bearer access-login" {
		t.Fatalf("after the sign-in: %q, want Bearer access-login", got)
	}
	if refreshes, _ := server.counts(); refreshes != 1 {
		t.Errorf("server saw %d refreshes, want 1", refreshes)
	}
}

func TestTokenStore_DropRefreshToken(t *testing.T) {
	const serverURL = "https://muster.example/mcp"
	token := func(refreshToken string) *oauth2.Token {
		return &oauth2.Token{AccessToken: "at", RefreshToken: refreshToken, TokenType: "Bearer", Expiry: time.Now().Add(-time.Minute)}
	}

	t.Run("file holds another refresh token", func(t *testing.T) {
		dir := t.TempDir()
		store := newFileStore(t, dir)
		if err := store.StoreToken(serverURL, testDexURL, DefaultAgentClientID, token("a")); err != nil {
			t.Fatalf("StoreToken: %v", err)
		}
		if err := newFileStore(t, dir).StoreToken(serverURL, testDexURL, DefaultAgentClientID, token("b")); err != nil {
			t.Fatalf("StoreToken: %v", err)
		}
		if dropped, err := store.DropRefreshToken(serverURL, "a"); err != nil || dropped {
			t.Fatalf("DropRefreshToken(a) = %v, %v; want false", dropped, err)
		}
		if got := newFileStore(t, dir).GetTokenIncludingExpiring(serverURL); got.RefreshToken != "b" {
			t.Fatalf("file holds refresh token %q, want b", got.RefreshToken)
		}
		if dropped, err := store.DropRefreshToken(serverURL, "b"); err != nil || !dropped {
			t.Fatalf("DropRefreshToken(b) = %v, %v; want true", dropped, err)
		}
		if got := newFileStore(t, dir).GetTokenIncludingExpiring(serverURL); got.RefreshToken != "" || got.AccessToken != "at" || got.IssuerURL != testDexURL {
			t.Fatalf("file holds %+v, want the token without its refresh token", got)
		}
	})

	t.Run("file removed", func(t *testing.T) {
		dir := t.TempDir()
		store := newFileStore(t, dir)
		if err := store.StoreToken(serverURL, testDexURL, DefaultAgentClientID, token("a")); err != nil {
			t.Fatalf("StoreToken: %v", err)
		}
		if err := newFileStore(t, dir).DeleteToken(serverURL); err != nil {
			t.Fatalf("DeleteToken: %v", err)
		}
		if dropped, err := store.DropRefreshToken(serverURL, "a"); err != nil || !dropped {
			t.Fatalf("DropRefreshToken = %v, %v; want true", dropped, err)
		}
		if got := newFileStore(t, dir).GetTokenIncludingExpiring(serverURL); got != nil {
			t.Fatalf("file holds %+v, want none: a removed file is not written again", got)
		}
		if got := store.GetTokenIncludingExpiring(serverURL); got == nil || got.RefreshToken != "" {
			t.Fatalf("cache holds %+v, want the token without its refresh token", got)
		}
	})

	t.Run("memory store", func(t *testing.T) {
		store, err := NewTokenStore(TokenStoreConfig{})
		if err != nil {
			t.Fatalf("NewTokenStore: %v", err)
		}
		if dropped, err := store.DropRefreshToken(serverURL, "a"); err != nil || dropped {
			t.Fatalf("DropRefreshToken without a token = %v, %v; want false", dropped, err)
		}
		if err := store.StoreToken(serverURL, testDexURL, DefaultAgentClientID, token("a")); err != nil {
			t.Fatalf("StoreToken: %v", err)
		}
		if dropped, err := store.DropRefreshToken(serverURL, ""); err != nil || dropped {
			t.Fatalf("DropRefreshToken(\"\") = %v, %v; want false", dropped, err)
		}
		if dropped, err := store.DropRefreshToken(serverURL, "a"); err != nil || !dropped {
			t.Fatalf("DropRefreshToken(a) = %v, %v; want true", dropped, err)
		}
		if got := store.GetTokenIncludingExpiring(serverURL); got == nil || got.RefreshToken != "" {
			t.Fatalf("store holds %+v, want the token without its refresh token", got)
		}
	})
}
