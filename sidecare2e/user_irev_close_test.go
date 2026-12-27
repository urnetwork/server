//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The shared close (README.md) of the delivery-review cases whose runs send:
// each message is one effect on Dana's list, each of her devices says what
// happened, and nothing of a release is readable in what a service holds.
package sidecare2e

import (
	"context"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// an effect of a case, by its message's subject
	irevMessage = "message on the list"

	// the devices, and the surfaces they showed a release on
	irevDesktop  = "desktop"
	irevPhone    = "phone"
	irevLaptop   = "laptop"
	irevRuns     = "the app's view of the runs"
	irevCards    = "the review's cards"
	irevProgram  = "the program"
	irevNeedsYou = "Needs you"
	irevApprove  = "ur approve"
	irevInbox    = "the message on the list"
	irevSheets   = "the reviewer's sheets"
	irevSwitch   = "ur harness reviewer"
)

// The close of a case that sends, made after its qualification and before its
// world and its folders.
func closeUserReviewSends(t *testing.T, name string) *caseClose {
	t.Helper()
	closing := newCaseClose(t, name, nil)
	closing.leaveOut("every model runs on Dana's own devices, and the case holds each card, sheet and meter to $0.00", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads each decision in the signed record in the step that makes it, with the device that signed it", sidecartest.CaseCheckRecord)
	return closing
}

// Keeps what one of Dana's devices showed for the close of the case that is
// running, which holds it to each of parts. A case with no close keeps nothing.
func sayUserReview(device, surface, text string, parts ...string) {
	closing := caseCloseRunning.Load()
	if closing == nil {
		return
	}
	closing.Screens().Showed(device, surface, text)
	closing.Screens().Says(device, surface, parts...)
}

// What became of the message with this subject, for the close: it is on the
// list once, or it never is.
func (self *userReviewMailbox) settle(subject string, sent bool) {
	closing := caseCloseRunning.Load()
	if closing == nil {
		return
	}
	if sent {
		closing.Effects().Did(irevMessage, subject)
	} else {
		closing.Effects().Refused(irevMessage, subject)
	}
}

// The case's last step, while Dana's devices are open. The list is read once
// more, so a message that left late or twice is found. private is the text of
// the case by its kind, which her devices showed and no service may hold.
func (self *userReviewMailbox) finish(ctx context.Context, t testing.TB, closing *caseClose, private map[string][]string) {
	t.Helper()
	closing.Effects().Read(irevMessage, self.subjects)
	for kind, texts := range private {
		for _, text := range texts {
			closing.Plant(closing.currentCapture(), kind, text)
		}
	}
	closing.finish(ctx, t)
}

// What is private of releases, by its kind, and why no device shows the kinds
// that stay in the run.
func userReviewReleasePrivate(closing *caseClose, releases ...*userReviewRelease) map[string][]string {
	const task, earlier = "a program's instructions", "a draft that failed its first review"
	private := map[string][]string{"a program's goal": {irevProgramGoal}, task: {irevProgramTask}}
	closing.settings.Privacy.UnshownKindReasons[task] = "a program's page shows its goal and each agent's role and model, and the instructions stand in its signed definition"
	for _, release := range releases {
		private["a program's name"] = append(private["a program's name"], release.name)
		for number := range release.count {
			private["a subject"] = append(private["a subject"], release.subject(number))
			for attempt := range release.attempts {
				kind := "a message"
				if attempt < len(release.attempts)-1 {
					kind = earlier
					closing.settings.Privacy.UnshownKindReasons[kind] = "the run drafts again by itself, so nobody is asked about it"
				}
				private[kind] = append(private[kind], release.text(attempt, number))
			}
		}
		if 1 < len(release.attempts) {
			private["a reviewer's reason"] = []string{irevFinding}
		}
	}
	return private
}
