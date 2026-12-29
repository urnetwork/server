//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

// The web search terms of a compute world whose devices search. A device sends no search before api says, beside the
// terms, that its network's searches are open (DESIGN-COMPUTE §21.9), and api has that from the brokers, over Redis. In a
// compute world no broker answers it there, since api's clock stands still (computeLedgerRedis.Get). So the world says
// itself that they are open. Its own broker still admits or refuses each search by all of its checks.

import (
	"github.com/urnetwork/sidecar/handler"
	computemodel "github.com/urnetwork/sidecar/model"
)

// Publishes a web search clause of text, version 1, by settings, nil for the ledger's defaults, in a world whose searches
// are open. The answer takes it away again.
func installWorldSearchTerms(settings *computemodel.ComputeLedgerSettings, text string) func() {
	return handler.InstallComputeTermsSearchOpenForTest(settings, computemodel.ComputeTermsClauseText{
		Clause: computemodel.ComputeTermsClauseWebSearch, Version: 1, Text: text,
	}, func() bool { return true })
}
