// The DNS phase of a URL request passes on the request's context from the
// provider tunnel's resolver, which makes it (providertunnel), to the probe
// that made the request, which keeps it in the load's evidence
// (egresshealth). Neither package imports the other, so the record they share
// lives here. It names resolver servers by their own public addresses alone:
// never the looked up name, an answer, or anything of the provider.
package qualityprobe

import (
	"context"
	"slices"
	"sync"
	"time"
)

// How a DNS phase ended.
const (
	// a resolver returned an address of the request's family
	UrlDnsOutcomeAnswer = "answer"
	// the resolvers said, authoritatively, that the name has no address of
	// the family
	UrlDnsOutcomeAuthoritativeEmpty = "authoritative_empty"
	// its deadline ended it unanswered
	UrlDnsOutcomeTimeout = "timeout"
	// its resolvers gave up before the deadline: every server failed
	UrlDnsOutcomeUnanswered = "unanswered"
	// the request was canceled
	UrlDnsOutcomeCanceled = "canceled"
)

// How one resolver server a phase tried ended.
const (
	// it delivered the answer the phase used
	UrlDnsAttemptAnswer = "answer"
	// it replied, and the name has no address of the family
	UrlDnsAttemptEmpty = "empty"
	// the wave that asked it reached its deadline unanswered
	UrlDnsAttemptTimeout = "timeout"
	// another resolver answered the wave that asked it first
	UrlDnsAttemptBeaten = "beaten"
	// its connection was reset before it sent a byte: by the server, or by
	// the provider or a policy on the way to it
	UrlDnsAttemptReset = "reset"
	// the tunnel took none of the packets to it
	UrlDnsAttemptUnsent = "unsent"
	// the wave that asked it gave up on it before its deadline
	UrlDnsAttemptError = "error"
	// the request was canceled
	UrlDnsAttemptCanceled = "canceled"
)

// What a resolver server had still to do when its attempt ended without an
// answer of its own.
const (
	// answer the TCP handshake
	UrlDnsStageConnect = "connect"
	// send its first byte: the reply to the TLS or plain DNS query
	UrlDnsStageResponse = "response"
	// deliver an answer: it had sent bytes
	UrlDnsStageAnswer = "answer"
)

// How the tls connection that delivered a DNS over HTTPS answer was made
// (connect DohRoute): under the server's name, the name its operator serves
// DoH under, or without a name and verified against its address, the retry
// connect makes when the named handshake ended before the server's hello.
const (
	UrlDnsTlsName    = "name"
	UrlDnsTlsAddress = "address"
)

// What a phase's answer is attributed to when no resolver server can be named.
const (
	// none was seen delivering it: the tunnel's resolver held the answer
	// already, from an earlier lookup of the name
	UrlDnsResolverUnattributed = "unattributed"
	// a server outside the tunnel's resolver settings delivered it
	UrlDnsResolverOther = "other"
)

// One resolver server a DNS phase tried, as the tunnel's own packets show it.
type UrlDnsAttempt struct {
	// the server's address
	Server string
	// it was asked over plain DNS, not DNS over HTTPS
	Plain bool
	// the wave that asked it, from 0
	Wave int
	// UrlDnsAttempt*
	Outcome string
	// UrlDnsStage*; empty for an answer, an empty reply and an unsent attempt
	Stage string
	// For the answer the phase used, when it came over DNS over HTTPS on a
	// tls connection the resolver reported: UrlDnsTls*. Empty for every
	// other attempt.
	Tls string
	// When its first packet was made, since the phase began: after the waves
	// before it and its own wave's wait for a route to the provider.
	Start time.Duration
	// From Start to its answer or its reset, or else to the end of the wave
	// that asked it.
	Elapsed time.Duration
}

// One DNS phase of a URL request: one host resolved for one connection.
type UrlDnsPhase struct {
	// UrlDnsOutcome*
	Outcome string
	// The server whose answer the phase used, by address, or a
	// UrlDnsResolver* value. Empty when nothing answered.
	Resolver string
	// How many resolver waves it made. One that ended waiting for a route to
	// the provider asked no server.
	Waves int
	// Every resolver server it tried, in the order it tried them.
	Attempts []UrlDnsAttempt
}

// Holds the DNS phase of the requests made with a context that carries it
// (WithUrlDnsRecorder). Safe for concurrent use.
type UrlDnsRecorder struct {
	stateLock sync.Mutex
	phase     *UrlDnsPhase
}

type urlDnsRecorderKey struct{}

// ctx, carrying recorder to the resolver of the requests made with it.
func WithUrlDnsRecorder(ctx context.Context, recorder *UrlDnsRecorder) context.Context {
	return context.WithValue(ctx, urlDnsRecorderKey{}, recorder)
}

// The recorder ctx carries, nil for none.
func UrlDnsRecorderOf(ctx context.Context) *UrlDnsRecorder {
	recorder, _ := ctx.Value(urlDnsRecorderKey{}).(*UrlDnsRecorder)
	return recorder
}

// Keeps phase in place of any earlier one: a request's last DNS phase is the
// one whose answer its connection used. A nil recorder keeps nothing.
func (self *UrlDnsRecorder) Record(phase UrlDnsPhase) {
	if self == nil {
		return
	}
	phase.Attempts = slices.Clone(phase.Attempts)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.phase = &phase
}

// A copy of the phase recorded, nil for none.
func (self *UrlDnsRecorder) Phase() *UrlDnsPhase {
	if self == nil {
		return nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.phase == nil {
		return nil
	}
	phase := *self.phase
	phase.Attempts = slices.Clone(self.phase.Attempts)
	return &phase
}
