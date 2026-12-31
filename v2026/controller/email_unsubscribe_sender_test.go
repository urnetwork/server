package controller

// The sender the one-click unsubscribe tests send through: the local SES
// stand-in, a fixed signing key, and a gate the test decides, so no test of the
// send needs the vault or a database.

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A synthetic signing key; the production keys are derived from the vault's
// JWT signing keys.
var emailUnsubscribeTestKey = []byte("synthetic-email-unsubscribe-key-0123456789")

// The domain the tests' links are made under.
const emailUnsubscribeTestDomain = "synthetic.example"

// A gate that lets every stream go, or none.
type emailUnsubscribeTestGate struct {
	allow bool
	// the checks the gate answered
	checks []emailUnsubscribeTestCheck
}

type emailUnsubscribeTestCheck struct {
	stream    EmailUnsubscribeStream
	networkId server.Id
	userAuth  string
}

func (self *emailUnsubscribeTestGate) allowed(ctx context.Context, stream EmailUnsubscribeStream, networkId server.Id, userAuth string) (bool, error) {
	self.checks = append(self.checks, emailUnsubscribeTestCheck{stream: stream, networkId: networkId, userAuth: userAuth})
	return self.allow, nil
}

// A sender pointed at the endpoint, signing with the synthetic key and asking
// the gate.
func emailUnsubscribeTestSender(endpoint *awsEndpointFixture, gate emailUnsubscribeGate) *AWSMessageSender {
	sender := endpoint.sender(5 * time.Second)
	sender.unsubscribeSigningKey = func() ([]byte, error) {
		return emailUnsubscribeTestKey, nil
	}
	sender.unsubscribeGate = gate
	return sender
}
