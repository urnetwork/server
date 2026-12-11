package handlers

import (
	"net/http"

	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/router"
)

// ClientCrashReportsSend stores the crash and hang reports the user agreed to
// send (controller/crash_report_controller.go).
func ClientCrashReportsSend(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.ClientCrashReportsSend, w, r)
}
