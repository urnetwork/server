package sidecare2e

// The second Redis of a world's compute block, which every deployment's block has beside the platform's: it holds the
// admissions of web searches and keeps nothing on disk (DESIGN-COMPUTE 14.4's {cmpa}). A block without one serves
// everything but searches and logs that at each start as an error, which the close of a case reports.

import (
	"github.com/urnetwork/server/computehost"
	"github.com/urnetwork/server/sidecarhost"
)

// Answers deps with the case's own Redis as that instance: it asks the Redis what it keeps, as the block asks the one of
// its vault file. A case about searches leases a database of its own instead (compute_world_search_test.go).
func worldComputeAdmissions(deps *computehost.HostDeps) *computehost.HostDeps {
	deps.AdmissionsRedis = sidecarhost.NewRedis(nil)
	deps.AdmissionsPersistence = userToolSearchPersistence
	return deps
}
