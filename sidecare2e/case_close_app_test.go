//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What an app raises while its case runs, heard for the shared close (case_close_test.go).

package sidecare2e

import (
	"fmt"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// Hears what app raises from here on, as listen hears the world's own sidecars, for the close of the case that is
// running; a case that makes none hears nothing. An app raises each change of its state, so one that gave the close
// nothing was not heard, and that is a finding, unless nothing of it changed since it was listened to. An enrolled app
// that opens again may stay so: it unlocks as it opens, and can be Offline already when the listener is added.
func hearCaseApp(t testing.TB, app *sdk.Sidecar) {
	t.Helper()
	closing := caseCloseRunning.Load()
	if closing == nil {
		return
	}
	if _, heard := closing.heardApps.LoadOrStore(app, true); heard {
		return
	}
	name := fmt.Sprintf("app %d", closing.appCount.Add(1))
	surprises := closing.Surprises()
	surprises.Listen(name, false)
	subscription := app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
		surprises.Listen(name, true)
		closing.followAppLog(app)
		if closing.alarms(sidecar.SidecarEventKind(event.Kind)) {
			repoId, peerId := "", ""
			if event.RepoId != nil {
				repoId = event.RepoId.String()
			}
			if event.SidecarId != nil {
				peerId = event.SidecarId.String()
			}
			surprises.Alarm(name, event.Kind, caseAlarmWords(caseAlarmSaid(event.Reason, event.HeadAlarm, event.RecordAlarm,
				event.SearchAlarm, event.EvsAlarm, event.BridgeAlarm, event.DnsAlarm, event.CtAlarm, event.MailReceiverAlarm), repoId, peerId, [2][]byte{event.FirstEvidence, event.SecondEvidence}))
		}
	}))
	// read once the listener is there, so whatever changes after this read is raised to it
	start := caseAppStandingOf(app)
	closing.followAppLog(app)
	t.Cleanup(func() { surprises.Listen(name, caseAppStandingOf(app) == start) })
	t.Cleanup(subscription.Close)
}

// Hears the log of app's network (followLog) once its core stands in one. An app of a daemon has no core of its own.
func (self *caseClose) followAppLog(app *sdk.Sidecar) {
	core := app.Core()
	if core == nil {
		return
	}
	if follower := core.ConfigFollower(); follower != nil {
		if client := follower.Client(); client != nil {
			self.followLog(client)
		}
	}
}

// Where an app stands, as its person sees it: enrolled or not, and its state with the reason.
type caseAppStanding struct {
	enrolled bool
	state    string
	reason   string
}

func caseAppStandingOf(app *sdk.Sidecar) caseAppStanding {
	return caseAppStanding{enrolled: app.GetSidecarId() != nil, state: app.GetState(), reason: app.GetStateReason()}
}
