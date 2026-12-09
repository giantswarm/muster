package servericon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/giantswarm/mcp-oauth/outbound"
)

const (
	fetchTimeout = 5 * time.Second
	maxRedirects = 3
	// maxFetchBytes is the largest body whose data: URI can fit MaxEncodedLen.
	maxFetchBytes = MaxEncodedLen / 4 * 3
)

// fetcher downloads https icons. A backend chooses its icon URL, so in
// production the fetch goes through egress.Organization: internal addresses
// are refused after name resolution, except the private hosts listed for
// every namespace (an icon has no namespace), and the proxy is used.
type fetcher struct {
	client *http.Client
}

func newFetcher(rt http.RoundTripper) *fetcher {
	return &fetcher{client: &http.Client{
		Transport: rt,
		Timeout:   fetchTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("%w: more than %d redirects", errInvalid, maxRedirects)
			}
			if req.URL.Scheme != "https" {
				return fmt.Errorf("%w: redirect to %s", errInvalid, req.URL.Scheme)
			}
			return outbound.CheckRedirect(req, via)
		},
	}}
}

// fetch downloads an https icon and returns it as a data: URI.
func (f *fetcher) fetch(ctx context.Context, src string) (string, error) {
	u, err := url.Parse(src)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return "", fmt.Errorf("%w: only https icons are fetched", errInvalid)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", fmt.Errorf("%w: %v", errInvalid, err)
	}
	req.Header.Set("Accept", "image/svg+xml, image/png, image/jpeg, image/webp")
	resp, err := f.client.Do(req)
	if err != nil {
		return "", unwrapInvalid(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("icon answered %d", resp.StatusCode)
	}
	contentType := resp.Header.Get("Content-Type")
	if !allowedMIME(normalizeMIME(contentType)) {
		return "", fmt.Errorf("%w: content type %q not allowed", errInvalid, contentType)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxFetchBytes+1))
	if err != nil {
		return "", fmt.Errorf("read icon: %w", err)
	}
	if len(data) > maxFetchBytes {
		return "", fmt.Errorf("%w: over %d bytes", errInvalid, maxFetchBytes)
	}
	return encode(contentType, data)
}

// unwrapInvalid keeps errInvalid visible through url.Error, so a refused
// address or redirect counts as invalid rather than transient.
func unwrapInvalid(err error) error {
	if errors.Is(err, errInvalid) || errors.Is(err, outbound.ErrRefusedDestination) {
		return fmt.Errorf("%w: %v", errInvalid, err)
	}
	return err
}
