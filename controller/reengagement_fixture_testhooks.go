//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Lets a private integration child run the campaign engine on its own clock,
// against its own mail fixture and its own admin token.

package controller

import (
	"errors"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/urnetwork/server/session"
)

// Sends every Brevo call of the process to a loopback fixture with the given
// synthetic key, and forgets the complaint counts read before. The caller
// restores the origin once its last mail task has ended.
func Testing_UseLoopbackBrevo(origin string, apiKey string) (func(), error) {
	parsed, err := url.Parse(origin)
	if err != nil {
		return nil, errors.New("the Brevo fixture must have a valid loopback origin")
	}
	addr, err := netip.ParseAddrPort(parsed.Host)
	if err != nil || !addr.Addr().IsLoopback() || addr.Port() == 0 || parsed.Scheme != "http" || parsed.User != nil ||
		parsed.Path != "" || parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" || !strings.HasPrefix(apiKey, "synthetic-") {
		return nil, errors.New("the Brevo fixture requires an HTTP loopback address and port, and a synthetic key")
	}
	previousBaseUrl, previousApiKey := brevoApiBaseUrl, brevoApiKey
	brevoApiBaseUrl = origin + "/v3"
	brevoApiKey = func() string { return apiKey }
	outboundComplaints.clear()
	return func() {
		brevoApiBaseUrl, brevoApiKey = previousBaseUrl, previousApiKey
		outboundComplaints.clear()
	}, nil
}

// Opens the admin results endpoints to one synthetic bearer in place of the
// vault's, until the returned function restores them.
func Testing_UseOnboardingAdminBearer(bearer string) (func(), error) {
	if !strings.HasPrefix(bearer, "synthetic-") {
		return nil, errors.New("the admin fixture requires a synthetic bearer")
	}
	previous := onboardingAdminBearers
	onboardingAdminBearers = func() []string { return []string{bearer} }
	return func() { onboardingAdminBearers = previous }, nil
}

// The nightly scan, at now.
func Testing_ReengagementScanAt(args *ReengagementScanArgs, clientSession *session.ClientSession, now time.Time) (*ReengagementScanResult, error) {
	return reengagementScanAt(args, clientSession, now)
}

// One step of a network's episode, at now.
func Testing_ReengagementStepAt(args *ReengagementStepArgs, clientSession *session.ClientSession, now time.Time) (*ReengagementStepResult, error) {
	return reengagementStepAt(args, clientSession, now)
}

// The email of a call yes, at now.
func Testing_OutboundCallEmailAt(args *OutboundCallEmailArgs, clientSession *session.ClientSession, now time.Time) (*OutboundCallEmailResult, error) {
	return outboundCallEmailAt(args, clientSession, now)
}
