package imports

// slots.go — the share of the connection pool the background work of the
// imports takes: the passes of the executor (each one also ends its own
// pass in its slot) and the short statements on the leases (renewals and
// the hand-over of an execution that ends without a pass slot). The janitor
// takes no connection of the pool: it works on one of its own (janitor.go).

import "skein-api/internal/storage"

// RecommendedPoolConnections is the smallest pool on which the background
// work of the imports — one pass and one statement on a lease at a time —
// leaves ordinary requests at least two connections. A smaller pool still
// runs; the process warns about it at startup.
const RecommendedPoolConnections = 4

// PoolBelowRecommended tells whether a pool of maxConns connections is
// smaller than RecommendedPoolConnections.
func PoolBelowRecommended(maxConns int32) bool {
	return maxConns < RecommendedPoolConnections
}

// PassConnections is how many executions of a pool of maxConns connections
// work in the database at the same time (storage.ImportPassConnections,
// which the overflow of the counter locks is bounded by too).
func PassConnections(maxConns int32) int {
	return storage.ImportPassConnections(maxConns)
}

// PulseConnections is how many short statements on leases of a pool of
// maxConns connections run at the same time: an eighth, at least one. Each
// is one short statement.
func PulseConnections(maxConns int32) int {
	return max(1, int(maxConns)/8)
}
