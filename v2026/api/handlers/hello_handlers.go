package handlers

import (
	"net/http"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// A client with post quantum on asks for the extender directory signers'
// certificates in the query (connect PLATFORM-AUTH.md §12).
func Hello(w http.ResponseWriter, r *http.Request) {
	postQuantum, held := connect.ParsePlatformSignatureRequest(r.URL.Query())
	args := &controller.HelloArgs{
		PostQuantum:                 postQuantum,
		HeldCertificateHashPrefixes: held,
	}
	impl := func(clientSession *session.ClientSession) (*controller.HelloResult, error) {
		return controller.HelloWithArgs(args, clientSession)
	}
	router.WrapNoAuth(impl, w, r)
}
