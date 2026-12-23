package model

// The source admission of a sign-up (networkCreateSourceAdmission): a free
// sign-up is under the per-source limit; a paid agent sign-up's paid admission
// runs in place of the limit only for a sku of at least the minimum (owner
// 2026-12-20: "Minimum $3 to skip limit"). A cheaper paid sign-up is under
// its paid admission and then the limit, as a free sign-up is. Pure: the paid
// admission and the limit are stand-ins that count their calls.

import (
	"context"
	"errors"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/session"
)

// What the stand-ins saw, in order.
type sourceAdmissionTestCalls struct {
	calls []string
}

func (self *sourceAdmissionTestCalls) admission(err error) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		self.calls = append(self.calls, "paid admission")
		return err
	}
}

func (self *sourceAdmissionTestCalls) sourceLimit(err error) func(ctx context.Context, clientSession *session.ClientSession) error {
	return func(ctx context.Context, clientSession *session.ClientSession) error {
		self.calls = append(self.calls, "source limit")
		return err
	}
}

var errSourceAdmissionTestLimited = errors.New("429 synthetic source limit")

func sourceAdmissionTestSession() *session.ClientSession {
	return session.NewLocalClientSession(context.Background(), "192.0.2.17:4500", nil)
}

// A paid agent sign-up for a sku under the minimum is under the per-source
// limit once its payment verified: the limit's refusal is the sign-up's.
// Before, its paid admission ran in place of the limit whatever the sku cost,
// so a $0.75 data pack made a network past the limit.
func TestNetworkCreateSourceAdmissionPaidUnderTheMinimumIsUnderTheLimit(t *testing.T) {
	seen := &sourceAdmissionTestCalls{}
	networkCreate := &NetworkCreateArgs{Agent: true}
	networkCreate.SetAgentPaidAdmission(seen.admission(nil), false)

	err := networkCreateSourceAdmission(networkCreate, sourceAdmissionTestSession(), seen.sourceLimit(errSourceAdmissionTestLimited))
	connect.AssertEqual(t, err, errSourceAdmissionTestLimited)
	connect.AssertEqual(t, seen.calls, []string{"paid admission", "source limit"})

	// with room in the limit, the sign-up goes ahead
	seen = &sourceAdmissionTestCalls{}
	networkCreate.SetAgentPaidAdmission(seen.admission(nil), false)
	err = networkCreateSourceAdmission(networkCreate, sourceAdmissionTestSession(), seen.sourceLimit(nil))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, seen.calls, []string{"paid admission", "source limit"})
}

// A paid agent sign-up for a sku of at least the minimum skips the per-source
// limit: its paid admission runs in its place (Q-AG-3).
func TestNetworkCreateSourceAdmissionPaidAtTheMinimumSkipsTheLimit(t *testing.T) {
	seen := &sourceAdmissionTestCalls{}
	networkCreate := &NetworkCreateArgs{Agent: true}
	networkCreate.SetAgentPaidAdmission(seen.admission(nil), true)

	err := networkCreateSourceAdmission(networkCreate, sourceAdmissionTestSession(), seen.sourceLimit(errSourceAdmissionTestLimited))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, seen.calls, []string{"paid admission"})
}

// A paid sign-up whose paid admission refuses it (its budget, or a payment
// that does not verify) spends no source budget, whatever its sku costs.
func TestNetworkCreateSourceAdmissionRefusedPaymentSpendsNoSourceBudget(t *testing.T) {
	refused := errors.New("402 synthetic payment refused")
	for _, skipsSourceLimit := range []bool{false, true} {
		seen := &sourceAdmissionTestCalls{}
		networkCreate := &NetworkCreateArgs{Agent: true}
		networkCreate.SetAgentPaidAdmission(seen.admission(refused), skipsSourceLimit)

		err := networkCreateSourceAdmission(networkCreate, sourceAdmissionTestSession(), seen.sourceLimit(nil))
		connect.AssertEqual(t, err, refused)
		connect.AssertEqual(t, seen.calls, []string{"paid admission"})
	}
}

// A free sign-up, an agent's or a person's, is under the per-source limit.
func TestNetworkCreateSourceAdmissionFreeSignupIsUnderTheLimit(t *testing.T) {
	for _, agent := range []bool{false, true} {
		seen := &sourceAdmissionTestCalls{}
		networkCreate := &NetworkCreateArgs{Agent: agent}

		err := networkCreateSourceAdmission(networkCreate, sourceAdmissionTestSession(), seen.sourceLimit(errSourceAdmissionTestLimited))
		connect.AssertEqual(t, err, errSourceAdmissionTestLimited)
		connect.AssertEqual(t, seen.calls, []string{"source limit"})
	}
}
