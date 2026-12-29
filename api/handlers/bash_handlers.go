package handlers

import (
	"net/http"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/router"
)

// POST /bash/missing-commands: the names of the commands that `ur bash` didn't have, once a day from each device whose
// person turned it on (controller/missing_command_controller.go). It reads no credential. Answered 503, before the body
// is read, by a binary without the table.
func BashMissingCommands(w http.ResponseWriter, r *http.Request) {
	if !server.MissingCommandLinked() {
		server.WriteGateClosed(w, 0)
		return
	}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, controller.DefaultMissingCommandsSettings().MaxBodyByteCount)
	}
	router.WrapWithInputNoAuth(router.PrivateErrorsWithInput(controller.ReportMissingCommands), w, r)
}
