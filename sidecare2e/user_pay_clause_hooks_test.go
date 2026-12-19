//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Install the private publication before mounting the compute API.
package sidecare2e

import (
	"github.com/urnetwork/sidecar/handler"
	computemodel "github.com/urnetwork/sidecar/model"
)

const userPayPublishedClause = true

func publishUserPaySearchTerms() func() {
	return handler.InstallComputeTermsPublicationForTest(nil, computemodel.ComputeTermsClauseText{
		Clause: computemodel.ComputeTermsClauseWebSearch, Version: 1, Text: "Private PAY fixture. Send the search to the simulated gateway.",
	})
}
