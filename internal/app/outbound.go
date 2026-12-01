package app

import (
	"fmt"
	"os"

	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/egress"
	"github.com/giantswarm/muster/v5/pkg/logging"
	"github.com/giantswarm/muster/v5/pkg/tlsutil"
)

// registerOutbound builds and registers the transports of muster's outbound
// calls (egress). The guarded transport of organizations' destinations
// verifies against the system pool plus --extra-ca-file, and trusts a
// TLS-intercepting proxy only when its CA is configured. A file that cannot
// be read stops muster: a guard built without what the operator asked for
// would fail every organization's call, or trust less than asked.
func registerOutbound(extraCAFile, musterNamespace string, cfg config.OutboundConfig) error {
	opts := egress.Options{
		MusterNamespace: musterNamespace,
		PrivateHosts:    cfg.PrivateHosts,
	}
	if extraCAFile != "" {
		pool, err := tlsutil.LoadCAPool(extraCAFile)
		if err != nil {
			return fmt.Errorf("outbound: %w", err)
		}
		opts.RootCAs = pool
	}
	if cfg.InterceptingProxyCAFile != "" {
		pem, err := os.ReadFile(cfg.InterceptingProxyCAFile)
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
	if len(cfg.PrivateHosts) > 0 {
		logging.Info("Bootstrap", "Organization destinations may resolve to private addresses for the hosts %v", cfg.PrivateHosts)
	}
	return nil
}
