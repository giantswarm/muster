package aggregator

import (
	"runtime"
	"testing"

	"github.com/giantswarm/muster/v5/internal/metatools"
)

// BenchmarkSessionCatalogueHeapPerEntry reports the heap one cached session
// catalogue holds over the scale fixture: the live heap with the catalogues
// of many sessions cached, less the live heap with the cache emptied, per
// session. The documents themselves are shared with the store's decoded
// document cache and are not counted.
func BenchmarkSessionCatalogueHeapPerEntry(b *testing.B) {
	t := &testing.T{}
	rig := newScaleRig(t)
	rig.agg.sessionCatalogue.max = 1 << 20
	const sessions = 50
	heap := func() uint64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	for i := 0; i < b.N; i++ {
		// One session warms the shared state (core catalogue, documents).
		rig.callMetaTool(t, rig.sessionContext(sessions), metatools.ToolListTools, nil)
		rig.agg.sessionCatalogue.mu.Lock()
		clear(rig.agg.sessionCatalogue.entries)
		rig.agg.sessionCatalogue.mu.Unlock()
		empty := heap()
		for s := 0; s < sessions; s++ {
			rig.callMetaTool(t, rig.sessionContext(s), metatools.ToolListTools, nil)
		}
		full := heap()
		rig.agg.sessionCatalogue.mu.Lock()
		held := len(rig.agg.sessionCatalogue.entries)
		clear(rig.agg.sessionCatalogue.entries)
		rig.agg.sessionCatalogue.mu.Unlock()
		if held != sessions {
			b.Fatalf("cached %d catalogues, want %d", held, sessions)
		}
		b.ReportMetric(float64(full-empty)/sessions, "B/entry")
	}
}
