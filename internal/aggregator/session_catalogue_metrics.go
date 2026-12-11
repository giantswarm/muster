package aggregator

import (
	"context"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/giantswarm/muster/v5/pkg/logging"
	"github.com/giantswarm/muster/v5/pkg/observability"
)

// The results of a session catalogue lookup.
const (
	// catalogueHit is a listing served from the cache.
	catalogueHit = "hit"
	// catalogueMiss is a build that was cached.
	catalogueMiss = "miss"
	// catalogueUncacheable is a build that was served and not cached: an
	// incomplete or stale view, documents leaving the store, a session that
	// ended meanwhile.
	catalogueUncacheable = "uncacheable"
	// catalogueBypass is a listing the cache does not serve: an organization
	// principal, a store that cannot stamp a session, a core catalogue being
	// rebuilt, a store that could not be read.
	catalogueBypass = "bypass"
)

// catalogueLookups counts session catalogue lookups by result; exported as
// muster_session_catalogue_lookups_total.
var catalogueLookups = sync.OnceValue(func() metric.Int64Counter {
	counter, err := otel.Meter(observability.TracerName).Int64Counter("muster.session_catalogue.lookups",
		metric.WithDescription("Session catalogue lookups of the discovery meta-tools, by result (hit, miss, uncacheable, bypass)."),
		metric.WithUnit("{lookup}"),
	)
	if err != nil {
		logging.Warn("Aggregator", "create muster.session_catalogue.lookups counter: %v", err)
		return nil
	}
	return counter
})

func countCatalogueLookup(ctx context.Context, result string) {
	if counter := catalogueLookups(); counter != nil {
		counter.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
	}
}
