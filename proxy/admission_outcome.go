package proxy

// One admission outcome for each request the proxy takes (P90SPEED.md §8's
// urnetwork_proxy_ingress_admissions_total), with a bounded reason.
//
// The proxy library owns each request's dial attempts: an HTTP CONNECT is
// retried within its budget (hostedProxyConnectBudget), and every attempt calls
// the dial callbacks in server.go. The callbacks used to count each failed attempt as
// dial_failed, so one CONNECT that waited out its budget counted up to six,
// and the client's own departure counted as a failure too: 4.65M dial_failed
// an hour against 4.39M clients gone (2026-12-06). Now each callback returns
// a proxyDialError naming the stage that failed, and the library reports the
// request's end once (proxy DialOutcome), which records the outcome from how
// the request ended and the reason from its last attempt.
//
// The outcomes:
//   - admitted: a dial returned the connection the request went on with
//   - unauthorized: the request was refused for its credential, its caller or
//     its plan, at a SOCKS sign-in or a dial
//   - refused: any other refusal answered at once, such as a device whose
//     window is known to hold no exit, a proxy whose last devices relayed
//     nothing (unused_reopen) or a destination name that does not exist
//   - client_gone: the client left, or the proxy shut down, while the request
//     was dialing
//   - timeout: the request's dial budget ran out, or its dial got no answer
//     within the tunnel's own limit. The two were the same 30 s and either
//     could end first, so a SOCKS dial that got no answer counted as a timeout
//     or as dial_failed by chance (2026-12-23). Both count as a timeout
//   - dial_failed: a dial failed and the request is not dialed again (a SOCKS
//     dial is made once)

import (
	"errors"
	"net"

	proxylib "github.com/urnetwork/proxy"
)

// The values of the admissions' `reason` label: the stage of the request's
// last attempt.
const (
	// admitted
	proxyDialReasonNone = "none"
	// no proxy credential the proxy accepts
	proxyDialReasonCredential = "credential"
	// the caller's address does not parse
	proxyDialReasonCallerAddress = "caller_address"
	// the credential names no proxy (unknown, removed or expired)
	proxyDialReasonUnknownProxy = "unknown_proxy"
	// the caller is outside the proxy's ip lock
	proxyDialReasonForbidden = "forbidden"
	// the caller check could not be made
	proxyDialReasonCallerCheck = "caller_check"
	// the protocol is not in the proxy's plan
	proxyDialReasonNotInPlan = "not_in_plan"
	// the plan check could not be made
	proxyDialReasonPlanCheck = "plan_check"
	// the device did not open
	proxyDialReasonDeviceOpen = "device_open"
	// the device was not opened: the proxy's last devices closed having
	// relayed nothing, and this open was not a retry or a probe
	// (proxy_device_unused_reopen.go)
	proxyDialReasonUnusedReopen = "unused_reopen"
	// the one provider the proxy is pinned to is offline
	// (proxy_device_pinned_exit.go)
	proxyDialReasonPinnedExitOffline = "pinned_exit_offline"
	// the device's window is known to hold no exit (proxy_device_unroutable.go)
	proxyDialReasonDeviceUnroutable = "device_unroutable"
	// the device's window held no exit while the request waited for one
	proxyDialReasonNoRoute = "no_route"
	// a strict unique-exit proxy's exit is not confirmed
	proxyDialReasonExitUnconfirmed = "exit_unconfirmed"
	// every attempt of the tun dial was reset
	proxyDialReasonDialReset = "dial_reset"
	// the destination name does not exist
	proxyDialReasonNoSuchHost = "no_such_host"
	// the tun dial ended otherwise while the destination's name was looked up,
	// before a first tcp attempt
	proxyDialReasonLookup = "lookup"
	// the tun dial ended otherwise while it connected to the destination
	proxyDialReasonConnect = "connect"
	// a failure the dial callbacks did not name
	proxyDialReasonOther = "other"
)

// The reasons a request is unauthorized for, whatever its protocol answered.
var proxyUnauthorizedReasons = map[string]bool{
	proxyDialReasonCredential:    true,
	proxyDialReasonCallerAddress: true,
	proxyDialReasonUnknownProxy:  true,
	proxyDialReasonForbidden:     true,
	proxyDialReasonNotInPlan:     true,
}

// A dial callback's failure with the stage it failed at. It wraps its cause,
// so a refusal, a context error or ENETUNREACH inside still reads through it,
// and its text is the cause's.
type proxyDialError struct {
	reason string
	err    error
}

func newProxyDialError(reason string, err error) error {
	return &proxyDialError{reason: reason, err: err}
}

func (self *proxyDialError) Error() string {
	return self.err.Error()
}

func (self *proxyDialError) Unwrap() error {
	return self.err
}

// The stage a dial error names, or other.
func proxyDialReason(err error) string {
	var dialErr *proxyDialError
	if errors.As(err, &dialErr) {
		return dialErr.reason
	}
	return proxyDialReasonOther
}

// The stage a caller check's failure names: the credential's proxy unknown,
// the caller outside its ip lock, or a check that could not be made.
func proxyCallerCheckReason(err error) string {
	switch {
	case errors.Is(err, errProxyDeviceNotFound):
		return proxyDialReasonUnknownProxy
	case errors.Is(err, errCallerNotAuthorized):
		return proxyDialReasonForbidden
	default:
		return proxyDialReasonCallerCheck
	}
}

// The stage a device open's failure names. A proxy found gone while its device
// opened is unknown, as one the caller check does not find.
func proxyDeviceOpenReason(err error) string {
	if proxyDeviceGone(err) {
		return proxyDialReasonUnknownProxy
	}
	var unusedReopen *proxyDeviceUnusedReopenRefusal
	if errors.As(err, &unusedReopen) {
		return proxyDialReasonUnusedReopen
	}
	if proxyPinnedExitOffline(err) {
		return proxyDialReasonPinnedExitOffline
	}
	return proxyDialReasonDeviceOpen
}

// The stage a failed tun dial names: a name that does not exist or a dial
// whose every attempt was reset (the refusals connectDialRefusal makes), a
// strict unique-exit proxy whose exit is not confirmed, or, for any other
// failure, the name lookup or the connect. connecting is whether the dial had
// begun its first tcp attempt.
func proxyTunDialReason(err error, connecting bool) string {
	var dnsErr *net.DNSError
	switch {
	case errors.As(err, &dnsErr) && dnsErr.IsNotFound:
		return proxyDialReasonNoSuchHost
	case dialReset(err):
		return proxyDialReasonDialReset
	case errors.Is(err, errUniqueExitGateClosed):
		return proxyDialReasonExitUnconfirmed
	case connecting:
		return proxyDialReasonConnect
	default:
		return proxyDialReasonLookup
	}
}

// Whether a request's dial got no answer: its last attempt ended in the
// tunnel, on a deadline, whoever set it. A check's own timeout on the way to
// the dial is a failure of the check.
func proxyDialUnanswered(reason string, err error) bool {
	if reason != proxyDialReasonLookup && reason != proxyDialReasonConnect {
		return false
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// The outcome label of a request that ended so, for reason, with err its last
// attempt's failure.
func proxyAdmissionOutcome(end proxylib.DialEnd, reason string, err error) string {
	switch end {
	case proxylib.DialEndDialed:
		return "admitted"
	case proxylib.DialEndClientGone:
		return "client_gone"
	case proxylib.DialEndTimeout:
		return "timeout"
	}
	if proxyUnauthorizedReasons[reason] {
		return "unauthorized"
	}
	if end == proxylib.DialEndRefused {
		return "refused"
	}
	if proxyDialUnanswered(reason, err) {
		return "timeout"
	}
	return "dial_failed"
}

// Records the one outcome of a request the library reported, and returns its
// label.
func recordProxyDialOutcome(protocol string, outcome proxylib.DialOutcome) string {
	reason := proxyDialReasonNone
	if outcome.End != proxylib.DialEndDialed {
		reason = proxyDialReason(outcome.Err)
	}
	admissionOutcome := proxyAdmissionOutcome(outcome.End, reason, outcome.Err)
	recordProxyAdmission(protocol, admissionOutcome, reason)
	return admissionOutcome
}

// Records one admission outcome.
func recordProxyAdmission(protocol string, outcome string, reason string) {
	defaultProxyTrafficMetrics.recordAdmission(boundedProxyProtocol(protocol), outcome, reason)
}
