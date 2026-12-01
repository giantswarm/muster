package egress

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"sync"
	"sync/atomic"

	"golang.org/x/net/http/httpproxy"
)

// ProxyVerdict is the result of CheckProxy.
type ProxyVerdict string

const (
	// ProxyBlocks: the proxy refused (403) a tunnel to every internal
	// address it was asked for.
	ProxyBlocks ProxyVerdict = "blocks"
	// ProxyPermissive: the proxy opened a tunnel (a 2xx answer) to an
	// internal address.
	ProxyPermissive ProxyVerdict = "permissive"
	// ProxyUnverified: the proxy gave no clear answer for at least one
	// internal address (it could not be reached, asked for credentials,
	// timed out, or answered 5xx after it tried the address) and opened
	// none.
	ProxyUnverified ProxyVerdict = "unverified"
)

// metadataTarget is the cloud metadata address on the https port: a proxy
// that refuses internal destinations answers 403, and common proxies refuse a
// CONNECT to a port other than 443 whatever the address.
const metadataTarget = "169.254.169.254:443"

// ProxyCheck is what CheckProxy found.
type ProxyCheck struct {
	// Proxy is the proxy's URL with its password redacted.
	Proxy   string
	Verdict ProxyVerdict
	// Answers holds the proxy's answer for each internal address, such as
	// "169.254.169.254:443: 403 Forbidden".
	Answers []string
}

// CheckProxy asks the proxy of https requests (HTTPS_PROXY) for a CONNECT
// tunnel to internal addresses that it must refuse: the Kubernetes API
// Service (KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT, which listens
// in every cluster, so a permissive proxy in the cluster opens the tunnel) and
// the cloud metadata address. NO_PROXY does not apply: the guard never sends
// an internal address to the proxy, so only this check asks for one. It sends
// nothing through a tunnel. ok is false when no proxy is configured.
func CheckProxy(ctx context.Context) (check ProxyCheck, ok bool) {
	proxyURL := httpsProxy()
	if proxyURL == nil {
		return ProxyCheck{}, false
	}
	targets := []string{metadataTarget}
	if host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT"); host != "" && port != "" {
		targets = append([]string{net.JoinHostPort(host, port)}, targets...)
	}

	answers := make([]connectAnswer, len(targets))
	var wg sync.WaitGroup
	for i, target := range targets {
		wg.Go(func() { answers[i] = askConnect(ctx, proxyURL, target) })
	}
	wg.Wait()

	check = ProxyCheck{Proxy: proxyURL.Redacted(), Verdict: ProxyBlocks}
	for i, answer := range answers {
		check.Answers = append(check.Answers, fmt.Sprintf("%s: %s", targets[i], answer))
		switch {
		case answer.code >= 200 && answer.code < 300:
			check.Verdict = ProxyPermissive
		case answer.code != http.StatusForbidden && check.Verdict == ProxyBlocks:
			check.Verdict = ProxyUnverified
		}
	}
	return check, true
}

// httpsProxy is the proxy net/http and the guarded transport use for https
// requests, parsed as httpproxy parses it; nil when there is none.
func httpsProxy() *url.URL {
	raw := httpproxy.FromEnvironment().HTTPSProxy
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		if u, err = url.Parse("http://" + raw); err != nil {
			return nil
		}
	}
	return u
}

// connectAnswer is the proxy's status for a CONNECT, or the error that kept
// it from answering.
type connectAnswer struct {
	code   int
	status string
	err    error
}

func (a connectAnswer) String() string {
	if a.code != 0 {
		return a.status
	}
	return a.err.Error()
}

// errAnswered stops a probe once the proxy has answered its CONNECT, so no
// TLS handshake and no request go through an opened tunnel.
var errAnswered = errors.New("the proxy answered the CONNECT")

// askConnect asks proxyURL for a CONNECT tunnel to target with a transport of
// its own (http.Transport sends Proxy-Authorization from the URL's user
// information) and closes the connection as soon as the proxy answers.
func askConnect(ctx context.Context, proxyURL *url.URL, target string) connectAnswer {
	var answered atomic.Pointer[connectAnswer]
	transport := &http.Transport{
		Proxy:             http.ProxyURL(proxyURL),
		DisableKeepAlives: true,
		OnProxyConnectResponse: func(_ context.Context, _ *url.URL, _ *http.Request, res *http.Response) error {
			answered.Store(&connectAnswer{code: res.StatusCode, status: res.Status})
			return errAnswered
		},
	}
	defer transport.CloseIdleConnections()

	// The target is one of CheckProxy's internal addresses: asking the proxy
	// for it is the test, and no request goes through the tunnel.
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://"+target+"/", nil) //nolint:gosec // G704: see above
	if err != nil {
		return connectAnswer{err: err}
	}
	res, err := transport.RoundTrip(req)
	if res != nil {
		_ = res.Body.Close()
	}
	if answer := answered.Load(); answer != nil {
		return *answer
	}
	if err == nil {
		err = errors.New("no CONNECT was sent")
	}
	return connectAnswer{err: err}
}
