// Package metricsns is the single source of truth for the Prometheus
// namespace of every vaelor metric. Metric opts set Namespace: metricsns.Namespace
// and a bare Name; the exposed family is "<Namespace>_<Name>".
package metricsns

// Namespace is the Prometheus namespace of all vaelor metrics.
const Namespace = "vaelor"
