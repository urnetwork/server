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
)

// Leaves out the money of a case that spends none: every call is its person's own plan's, and the broker authorized none
// of them. The compute accounts are still held to their lots and charges, with everybody's.
func (self *caseClose) leaveOutPlanMoney() {
	self.leaveOut("every call is the person's own plan's, which URnetwork does not bill, and the case holds the broker to none of them", sidecartest.CaseCheckMoney)
}

// Holds the companies to the calls and the logins the case made there, each once: calls by plan, and a login for each of
// logins. The close reads them once the case is over, so a retry that came after its step counts too.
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
	for _, plan := range logins {
		effects.Did(userDecPlanLogin, plan+" 1")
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
