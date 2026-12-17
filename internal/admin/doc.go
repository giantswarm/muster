// Package admin provides a web UI for inspecting and managing muster
// sessions. It runs on a dedicated HTTP listener (configured via
// AggregatorConfig.Admin), bound to a loopback address by default and reached
// via kubectl port-forward or localhost. Every request carries a shared admin
// token and names an allowed host (see guard).
//
// The package is intentionally minimal: plain HTML templates, a sprinkle of
// CSS, no JavaScript framework, no persistent state of its own. All data is
// fetched through the Deps callbacks supplied by the aggregator.
package admin
