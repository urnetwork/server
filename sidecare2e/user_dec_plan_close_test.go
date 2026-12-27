//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The shared close (INTEGRATION.md 10.3) of the cases whose calls a person's own plan pays for: DEC-9, DEC-10 and DEC-11.
// A company outside URnetwork takes those calls and those sign-ins, so what landed is read where it landed.

package sidecare2e

import (
	"context"
	"fmt"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userDecPlanCall  = "call at a company"
	userDecPlanLogin = "login at a company"

	userDecPlanAsked    = "what a person asked"
	userDecPlanAnswered = "what a model answered"
)

// Leaves out the money of a case that spends none: every call is its person's own plan's, and the broker authorized none
// of them. The compute accounts are still held to their lots and charges, with everybody's.
func (self *caseClose) leaveOutPlanMoney() {
	self.leaveOut("every call is the person's own plan's, which URnetwork does not bill, and the case holds the broker to none of them", sidecartest.CaseCheckMoney)
}

// Plants what the case's people asked and their models answered, which only their own devices and the company may read. A
// case plants them once it has read a person's own record, which holds both. A device must have shown each answer
// (showedPlanAnswer).
func (self *caseClose) plantSaid(answered []string, asked ...string) {
	capture := self.currentCapture()
	for _, text := range answered {
		self.Plant(capture, userDecPlanAnswered, text)
	}
	for _, text := range asked {
		self.Plant(capture, userDecPlanAsked, text)
	}
	self.settings.Privacy.UnshownKindReasons[userDecPlanAsked] = "it stands in the session of the person who asked, which the case does not print, and each company received it"
}

// Keeps what device showed of a call's answer, which must say want, for the close of the case that runs, if it has one.
func showedPlanAnswer(device string, shown string, want string) {
	if closing := caseCloseRunning.Load(); closing != nil {
		closing.Screens().Showed(device, "an answer", shown)
		closing.Screens().Says(device, "an answer", want)
	}
}

// Holds the companies to the calls and the logins the case made there, each once: calls by plan, and a login for each of
// logins, which names a plan once for each device that signed in to it. The close reads them once the case is over, so a
// retry that came after its step counts too.
func (self *caseClose) expectPlans(t testing.TB, plans *userPlanWorld, calls map[string]int, logins ...string) {
	t.Helper()
	effects := self.Effects()
	numbered := func(what string, count int) []string {
		keys := []string{}
		for index := range count {
			keys = append(keys, fmt.Sprintf("%s %d", what, index+1))
		}
		return keys
	}
	for plan, count := range calls {
		for _, key := range numbered(plan, count) {
			effects.Did(userDecPlanCall, key)
		}
	}
	signedIn := map[string]int{}
	for _, plan := range logins {
		signedIn[plan]++
		effects.Did(userDecPlanLogin, fmt.Sprintf("%s %d", plan, signedIn[plan]))
	}
	companies := plans.companies
	effects.Read(userDecPlanCall, func(context.Context) ([]string, error) {
		return append(numbered(sidecar.PlanIdChatGpt, len(userPlanCalls(t, companies.chat))),
			numbered(sidecar.PlanIdGrok, len(userPlanCalls(t, companies.grok)))...), nil
	})
	effects.Read(userDecPlanLogin, func(context.Context) ([]string, error) {
		return append(numbered(sidecar.PlanIdChatGpt, len(companies.browser.Oauth().Grants())),
			numbered(sidecar.PlanIdGrok, len(companies.code.Oauth().Grants()))...), nil
	})
}
