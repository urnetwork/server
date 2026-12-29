//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The one rule of every case's close (10.3's check 7) for the ordinary end of a peer that went away: an app that closed,
// a computer that was switched off, an enclave that stopped, a tab or a window's exit that was dropped. A device that
// still had something to send it waits for a contract, or for its handshake, until connect gives up and logs an error.
// connect cannot tell such a peer from one that stands and does not answer, which is a fault, so it logs both. The close
// can: it has each client's connections to the exchange, and what each asked evs and gkm. The line is ordinary where the
// peer had been connected before, had no connection while the device waited, and asked for nothing meanwhile. Every
// other one is a finding: a peer that stood, one that came back, one that asked its services with no connection to the
// exchange, one that never connected, and a daemon's own line, which has no time.

package sidecare2e

import (
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// What connect logs as it gives up on a peer: the contract it never got, and the handshake the peer never finished. The
// peer is the first group, and the handshake's wait the second.
const caseClientIdPattern = `[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}`

var (
	caseNoContractLine  = regexp.MustCompile(`\[s\]` + caseClientIdPattern + `->\[\]\.\.\.(` + caseClientIdPattern + `) s\([0-9a-f-]+\) exit could not create contract\.$`)
	caseNoHandshakeLine = regexp.MustCompile(`\[tls\]` + caseClientIdPattern + ` (?:client|server) c=(?:true|false) (` + caseClientIdPattern +
		`) completeHandshake failed: tls handshake timeout after ([0-9a-z.]+)$`)
	// a request that evs or gkm answered, by its client
	caseServiceRequestLine = regexp.MustCompile(`\] \[(?:evs-7|gkm-9)\] .* client=([0-9a-f]{32}) `)
)

// How long after a device began to wait its peer may still have gone: it had the peer's address from while the peer
// stood, and the exchange notices an end a moment later. A third of the wait at most.
const caseGoneNotice = 10 * time.Second

// One connection to the exchange, by the client it signed in. The zero end is one that still stands.
type caseConnection struct {
	startTime time.Time
	endTime   time.Time
}

// What the close keeps of each client to know when it was there. Safe for concurrent use.
type casePresence struct {
	stateLock sync.Mutex
	// in the order they began
	clientIdConnections map[server.Id][]*caseConnection
	// when evs and gkm answered each, by its id as they write it, from the services' log
	clientKeyRequestTimes map[string][]time.Time
}

// A connection of byJwt's client begins. end is called once it has ended.
func (self *casePresence) start(byJwt *connect.ByJwt, now time.Time) *caseConnection {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.clientIdConnections == nil {
		self.clientIdConnections = map[server.Id][]*caseConnection{}
	}
	connection := &caseConnection{startTime: now}
	clientId := server.Id(byJwt.ClientId)
	self.clientIdConnections[clientId] = append(self.clientIdConnections[clientId], connection)
	return connection
}

func (self *casePresence) end(connection *caseConnection, now time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	connection.endTime = now
}

// Takes one line of the services' log: a request's client was there as it was answered.
func (self *casePresence) serviceLine(line string, at time.Time) {
	if at.IsZero() || !strings.Contains(line, "] [evs-7] ") && !strings.Contains(line, "] [gkm-9] ") {
		return
	}
	match := caseServiceRequestLine.FindStringSubmatch(line)
	if match == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.clientKeyRequestTimes == nil {
		self.clientKeyRequestTimes = map[string][]time.Time{}
	}
	self.clientKeyRequestTimes[match[1]] = append(self.clientKeyRequestTimes[match[1]], at)
}

// Whether the client had been connected and was gone all the while from startTime to endTime.
func (self *casePresence) gone(clientId server.Id, startTime time.Time, endTime time.Time) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	connected := false
	for _, connection := range self.clientIdConnections[clientId] {
		if endTime.Before(connection.startTime) {
			continue
		}
		if connection.endTime.IsZero() || startTime.Before(connection.endTime) {
			return false
		}
		connected = true
	}
	return connected && !slices.ContainsFunc(self.clientKeyRequestTimes[strings.ReplaceAll(clientId.String(), "-", "")], func(at time.Time) bool {
		return startTime.Before(at) && !endTime.Before(at)
	})
}

// The reason an error line said at that time is a peer's ordinary end, "" for every other line (CaseSurprises.Explain).
func (self *casePresence) explain(line string, at time.Time) string {
	reason, wait := "", time.Duration(0)
	match := caseNoContractLine.FindStringSubmatch(line)
	if match != nil {
		reason, wait = "a device still had something to send a peer that had gone, and got no contract for it", connect.DefaultSendBufferSettings().CreateContractTimeout
	} else if match = caseNoHandshakeLine.FindStringSubmatch(line); match != nil {
		handshakeWait, err := time.ParseDuration(match[2])
		if err != nil {
			return ""
		}
		reason, wait = "a device waited for its handshake with a peer that had gone", handshakeWait
	} else {
		return ""
	}
	clientId, err := server.ParseId(match[1])
	if err != nil || !self.gone(clientId, at.Add(min(caseGoneNotice, wait/3)-wait), at) {
		return ""
	}
	return reason
}

// The rule takes the line about a peer that went away and no other: the same line about a peer that stood, that came
// back, that asked its services without a connection, or that nobody had seen stays a finding.
func TestE2eCaseCloseKnowsAPeerThatWentAway(t *testing.T) {
	senderId, peerId, otherId := server.NewId(), server.NewId(), server.NewId()
	noContract := "[s]" + senderId.String() + "->[]..." + peerId.String() + " s(" + server.Id{}.String() + ") exit could not create contract."
	noHandshake := "[tls]" + senderId.String() + " client c=false " + peerId.String() + " completeHandshake failed: tls handshake timeout after 1m0s"
	said := time.Date(2026, 12, 29, 2, 30, 0, 0, time.Local)
	before := func(wait time.Duration) time.Time { return said.Add(-wait) }
	byJwt := func(clientId server.Id) *connect.ByJwt { return &connect.ByJwt{ClientId: connect.Id(clientId)} }
	connected := func(presence *casePresence, clientId server.Id, startTime time.Time, endTime time.Time) {
		connection := presence.start(byJwt(clientId), startTime)
		if !endTime.IsZero() {
			presence.end(connection, endTime)
		}
	}
	asked := func(presence *casePresence, at time.Time) {
		clientKey := strings.ReplaceAll(peerId.String(), "-", "")
		presence.serviceLine("I1229 02:29:50.000000 1 run.go:1] [gkm-9] 1 GET /gkm/repos/{repo_id}/forms client="+clientKey+" group=- in=0 out=0", at)
	}
	for _, check := range []struct {
		name string
		line string
		run  func(presence *casePresence)
		gone bool
	}{
		{"it went before the wait for a contract", noContract, func(presence *casePresence) {
			connected(presence, peerId, before(time.Hour), before(35*time.Second))
			asked(presence, before(36*time.Second))
		}, true},
		{"it went before the wait for a handshake, and the line came from the services' log", "E1229 02:30:00.000000      19 transfer_encrypt.go:2645] " + noHandshake,
			func(presence *casePresence) { connected(presence, peerId, before(time.Hour), before(61*time.Second)) }, true},
		{"it went a moment after the wait began", noContract, func(presence *casePresence) {
			connected(presence, peerId, before(time.Hour), before(25*time.Second))
		}, true},
		{"it came back later", noContract, func(presence *casePresence) {
			connected(presence, peerId, before(time.Hour), before(35*time.Second))
			connected(presence, peerId, said.Add(time.Second), time.Time{})
		}, true},
		{"it stands", noContract, func(presence *casePresence) { connected(presence, peerId, before(time.Hour), time.Time{}) }, false},
		{"it stood for most of the handshake", noHandshake, func(presence *casePresence) {
			connected(presence, peerId, before(time.Hour), before(20*time.Second))
		}, false},
		{"it had come back", noContract, func(presence *casePresence) {
			connected(presence, peerId, before(time.Hour), before(35*time.Second))
			connected(presence, peerId, before(5*time.Second), before(time.Second))
		}, false},
		{"it asked its services with no connection", noContract, func(presence *casePresence) {
			connected(presence, peerId, before(time.Hour), before(35*time.Second))
			asked(presence, before(5*time.Second))
		}, false},
		{"nobody ever saw it", noContract, func(presence *casePresence) { connected(presence, otherId, before(time.Hour), before(35*time.Second)) }, false},
		{"another failure", strings.Replace(noHandshake, "tls handshake timeout after 1m0s", "local error: tls: bad record MAC", 1), func(presence *casePresence) {
			connected(presence, peerId, before(time.Hour), before(time.Minute))
		}, false},
	} {
		presence := &casePresence{}
		check.run(presence)
		if reason := presence.explain(check.line, said); (reason != "") != check.gone {
			t.Errorf("%s: the close says %q", check.name, reason)
		}
	}
}
