package controller

import (
	"fmt"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// POST /client/crash-reports: the crash and hang reports an app sends when
// the user answers Send to its crash report prompt (sdk
// crash_report_view_controller.go; model/crash_report_model.go). The caller is
// a client; the reports are stored with nothing of it (no network, user or
// client id, no address). While crash report storage is off (no
// `feedback_log_bucket`), the reports are accepted and dropped, as feedback
// log bodies are, so an app does not send them again.

type ClientCrashReportsSendArgs struct {
	Reports []*model.CrashReport `json:"reports"`
}

type ClientCrashReportsSendResult struct {
	// the reports taken: stored, or dropped while storage is off
	Accepted int `json:"accepted"`
}

// the store and the rate limit, replaced by tests
var loadCrashReportStore = model.LoadCrashReportStore
var checkCrashReportsRateLimit = func(clientSession *session.ClientSession) error {
	return model.CheckOnboardingRateLimit(clientSession, model.CrashReportsRateLimit)
}

func ClientCrashReportsSend(
	args *ClientCrashReportsSendArgs,
	clientSession *session.ClientSession,
) (*ClientCrashReportsSendResult, error) {
	settings := model.DefaultCrashReportSettings()
	if len(args.Reports) == 0 {
		return &ClientCrashReportsSendResult{}, nil
	}
	if settings.MaxReportsPerRequest < len(args.Reports) {
		return nil, fmt.Errorf("400 At most %d reports per call.", settings.MaxReportsPerRequest)
	}
	if err := checkCrashReportsRateLimit(clientSession); err != nil {
		return nil, err
	}
	reports := []*model.CrashReport{}
	for _, report := range args.Reports {
		normal, err := model.NormalizeCrashReport(report, settings)
		if err != nil {
			// a report the server refuses is refused for good: the app
			// forgets it (sdk crashReportRefused)
			return nil, fmt.Errorf("400 Invalid crash report: %s.", err)
		}
		reports = append(reports, normal)
	}
	store, ok := loadCrashReportStore()
	if !ok {
		return &ClientCrashReportsSendResult{Accepted: len(reports)}, nil
	}
	now := server.NowUtc()
	for _, report := range reports {
		if _, err := model.StoreCrashReport(clientSession.Ctx, store, report, settings, now); err != nil {
			glog.Infof("[crash]crash report store err=%s\n", err)
			return nil, fmt.Errorf("%d Crash report storage is unavailable.", 503)
		}
	}
	return &ClientCrashReportsSendResult{Accepted: len(reports)}, nil
}
