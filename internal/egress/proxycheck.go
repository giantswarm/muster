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
	// Proxies are the checked proxies' URLs with their passwords redacted.
	Proxies []string
	Verdict ProxyVerdict
	// Answers holds each proxy's answer for each internal address, such as
	// "169.254.169.254:443 via http://proxy:3128: 403 Forbidden".
	Answers []string
}

// CheckProxy asks each proxy of the environment (HTTPS_PROXY and HTTP_PROXY)
// for CONNECT tunnels to internal addresses that it must refuse:
//
//   - the Kubernetes API Service (KUBERNETES_SERVICE_HOST and
//     KUBERNETES_SERVICE_PORT), which listens in every cluster, so a
//     permissive proxy in the cluster opens the tunnel;
//   - loopback on the proxy's own port, where the proxy itself listens, so a
//     permissive proxy anywhere opens the tunnel;
//   - the cloud metadata address.
//
// NO_PROXY does not apply: the test is of the proxy. The verdict is
// permissive when one tunnel opened, blocks when every answer is 403, and
// unverified otherwise. It sends nothing through a tunnel. ok is false when
// no proxy is configured.
func CheckProxy(ctx context.Context) (check ProxyCheck, ok bool) {
	proxies := environmentProxies()
	if len(proxies) == 0 {
		return ProxyCheck{}, false
	}
	type probe struct {
		proxy  *url.URL
		target string
	}
	var probes []probe
	for _, proxyURL := range proxies {
		check.Proxies = append(check.Proxies, proxyURL.Redacted())
		for _, target := range internalTargets(proxyURL) {
			probes = append(probes, probe{proxy: proxyURL, target: target})
		}
	}

	answers := make([]connectAnswer, len(probes))
	var wg sync.WaitGroup
	for i, p := range probes {
		wg.Go(func() { answers[i] = askConnect(ctx, p.proxy, p.target) })
	}
	wg.Wait()

	check.Verdict = ProxyBlocks
	for i, answer := range answers {
		check.Answers = append(check.Answers, fmt.Sprintf("%s via %s: %s", probes[i].target, probes[i].proxy.Redacted(), answer))
		switch {
		case answer.code >= 200 && answer.code < 300:
			check.Verdict = ProxyPermissive
		case answer.code != http.StatusForbidden && check.Verdict == ProxyBlocks:
			check.Verdict = ProxyUnverified
		}
	}
	return check, true
}

// internalTargets are the addresses CheckProxy asks proxyURL for.
func internalTargets(proxyURL *url.URL) []string {
	var targets []string
	if host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT"); host != "" && port != "" {
		targets = append(targets, net.JoinHostPort(host, port))
	}
	port := proxyURL.Port()
	if port == "" {
		port = "80"
		if proxyURL.Scheme == "https" {
			port = "443"
		}
	}
	return append(targets, net.JoinHostPort("127.0.0.1", port), metadataTarget)
}

// environmentProxies are the distinct proxies of https and http requests,
// parsed as httpproxy parses them.
func environmentProxies() []*url.URL {
	env := httpproxy.FromEnvironment()
	var proxies []*url.URL
	seen := map[string]bool{}
	for _, raw := range []string{env.HTTPSProxy, env.HTTPProxy} {
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme == "" || u.Host == "" {
			if u, err = url.Parse("http://" + raw); err != nil {
				continue
			}
		}
		if !seen[u.String()] {
			seen[u.String()] = true
			proxies = append(proxies, u)
		}
	}
	return proxies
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

// askConnect asks proxyURL for a CONNECT tunnel to target with a copy of the
// process transport, so an https proxy is verified with the process's trust
// (--extra-ca-file included); http.Transport sends Proxy-Authorization from
// the URL's user information. It closes the connection as soon as the proxy
// answers.
func askConnect(ctx context.Context, proxyURL *url.URL, target string) connectAnswer {
	var answered atomic.Pointer[connectAnswer]
	transport := &http.Transport{}
	if process, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = process.Clone()
	}
	transport.Proxy = http.ProxyURL(proxyURL)
	transport.DisableKeepAlives = true
	transport.OnProxyConnectResponse = func(_ context.Context, _ *url.URL, _ *http.Request, res *http.Response) error {
		answered.Store(&connectAnswer{code: res.StatusCode, status: res.Status})
		return errAnswered
	}
	defer transport.CloseIdleConnections()

	// The target is one of internalTargets: asking the proxy for it is the
	// test, and no request goes through the tunnel.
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
