package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/egress"
	"github.com/giantswarm/muster/v5/pkg/logging"
	"github.com/giantswarm/muster/v5/pkg/observability"
	"github.com/giantswarm/muster/v5/pkg/tlsutil"
)

// registerOutbound builds and registers the transports of muster's outbound
// calls (egress) from cfg's outbound section and its principal audiences
// (principalAudienceHosts). The guarded transport of organizations'
// destinations verifies against the system pool plus --extra-ca-file, and
// trusts a TLS-intercepting proxy only when its CA is configured. A file that
// cannot be read stops muster: a guard built without what the operator asked
// for would fail every organization's call, or trust less than asked. So does
// a private host entry that does not validate.
func registerOutbound(extraCAFile string, cfg config.MusterConfig) error {
	out := cfg.Outbound
	if err := out.Validate(); err != nil {
		return err
	}
	plain, byNamespace := out.PlainPrivateHosts(), out.NamespacePrivateHosts()
	services := principalAudienceHosts(cfg.Aggregator.OAuth.Server)
	opts := egress.Options{PrivateHosts: plain, NamespacePrivateHosts: mergeHosts(byNamespace, services)}
	if extraCAFile != "" {
		pool, err := tlsutil.LoadCAPool(extraCAFile)
		if err != nil {
			return fmt.Errorf("outbound: %w", err)
		}
		opts.RootCAs = pool
	}
	if out.InterceptingProxyCAFile != "" {
		pem, err := os.ReadFile(out.InterceptingProxyCAFile)
		if err != nil {
			return fmt.Errorf("outbound.interceptingProxyCAFile: %w", err)
		}
		opts.InterceptingProxyCA = pem
		logging.Warn("Bootstrap", "outbound.interceptingProxyCAFile is set: the TLS-intercepting proxy decrypts organizations' outbound calls and sees every credential muster sends through it")
	}
	transports, err := egress.New(opts)
	if err != nil {
		return err
	}
	egress.Register(transports)
	if len(plain) > 0 {
		logging.Info("Bootstrap", "Organization destinations may resolve to private addresses for the hosts %v", plain)
	}
	for _, namespace := range slices.Sorted(maps.Keys(byNamespace)) {
		logging.Info("Bootstrap", "The servers of namespace %s may also reach the private hosts %v", namespace, byNamespace[namespace])
	}
	for _, namespace := range slices.Sorted(maps.Keys(services)) {
		logging.Info("Bootstrap", "The servers of namespace %s may also reach the principal audiences' Services %v over plain http", namespace, services[namespace])
	}
	return nil
}

// principalAudienceHosts maps the namespace of each organization principal
// to the hosts of the Services that principalAudiences lists over plain http
// (config.PrincipalAudienceServiceHosts). Validation accepts such a URL
// without an outbound.privateHosts entry, so the guard lets the principal
// reach it: the platform wrote the URL, as it writes outbound.privateHosts,
// and a principal reaches the servers of its own namespace only. The servers
// of other namespaces, and icons, do not get the hosts. A principal without a
// namespace is skipped: ValidateOrganizationPrincipals stops muster for it.
func principalAudienceHosts(server config.OAuthServerConfig) map[string][]string {
	hosts := config.PrincipalAudienceServiceHosts(server.PrincipalAudiences)
	if len(hosts) == 0 {
		return nil
	}
	byNamespace := make(map[string][]string, len(server.OrganizationPrincipals))
	for _, p := range server.OrganizationPrincipals {
		if p.Namespace != "" {
			byNamespace[p.Namespace] = hosts
		}
	}
	return byNamespace
}

// mergeHosts returns, by namespace, the hosts of both maps in new slices.
func mergeHosts(a, b map[string][]string) map[string][]string {
	merged := make(map[string][]string, len(a)+len(b))
	for _, m := range []map[string][]string{a, b} {
		for namespace, hosts := range m {
			merged[namespace] = append(merged[namespace], hosts...)
		}
	}
	return merged
}

// proxyCheckTimeout bounds the proxy self-test: a proxy that has not answered
// by then is reported as unverified.
const proxyCheckTimeout = 15 * time.Second

// checkOutboundProxy runs the proxy self-test (egress.CheckProxy) and reports
// its verdict in the log and as muster.outbound.proxy_check{result}: 1 for
// the verdict, 0 for the others. A permissive or unverified proxy does not
// stop muster from serving: the guard refuses internal addresses itself, and
// the proxy is the second line. Without a proxy it reports nothing.
func checkOutboundProxy(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, proxyCheckTimeout)
	defer cancel()
	check, ok := egress.CheckProxy(ctx)
	if !ok {
		return
	}
	recordProxyCheck(ctx, check.Verdict)
	answers := strings.Join(check.Answers, "; ")
	proxies := strings.Join(check.Proxies, ", ")
	switch check.Verdict {
	case egress.ProxyBlocks:
		logging.Info("Outbound", "Proxy self-test of %s: every internal destination was refused (%s)", proxies, answers)
	case egress.ProxyPermissive:
		logging.Error("Outbound", errors.New("permissive proxy"), "Proxy self-test of %s: a tunnel to an internal destination opened (%s). The proxy must refuse internal destinations; muster's guard is now the only one. See docs/operations/outbound.md", proxies, answers)
	default:
		logging.Warn("Outbound", "Proxy self-test of %s: could not verify that internal destinations are refused (%s). A refusal is a 403 answer. See docs/operations/outbound.md", proxies, answers)
	}
}

func recordProxyCheck(ctx context.Context, verdict egress.ProxyVerdict) {
	gauge, err := otel.Meter(observability.TracerName).Int64Gauge("muster.outbound.proxy_check",
		metric.WithDescription("Verdict of the start-up self-test of the outbound proxy: 1 for the verdict (blocks, permissive, unverified), 0 for the others."),
	)
	if err != nil {
		logging.Warn("Outbound", "create muster.outbound.proxy_check gauge: %v", err)
		return
	}
	for _, candidate := range []egress.ProxyVerdict{egress.ProxyBlocks, egress.ProxyPermissive, egress.ProxyUnverified} {
		var value int64
		if candidate == verdict {
			value = 1
		}
		gauge.Record(ctx, value, metric.WithAttributes(attribute.String("result", string(candidate))))
	}
}
