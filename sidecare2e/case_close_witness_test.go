//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// What a relay may draw between the devices of a hosted network whose case says nothing of it (10.3's check 4): each
// device compares its log's head with its peers' at every start (DESIGN 6.4), over a relay where no direct path stands,
// and every relayed byte is debited (owner decision 10). A contract draws as it settles, which most still have not when
// a case ends, so which case sees such a line is chance. What two devices may draw follows from what the case did: one
// exchange for each start of either, one for each device or member removed, whose signer asks its peers for a round,
// and as much again for a repeat: a device that was behind compares once more, and one whose first round had no witness
// starts it again. WitnessExchangeByteCount says what an exchange is made of. Nothing in it goes on for as long as the
// devices run: a proof is not sent again to a peer that has it, and tries at a direct path pause longer each time.
// Anything past that is no exchange: a file, a message or a loop that crossed the relay, whether or not its contract
// has settled.

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

// One network a transfer ledger lists. The close rules from what the case says of it (caseClose.expect) whether its
// devices compare heads over a relay. Of one whose ledger a case states by itself the close asks where it keeps its log
// once the case is done: a hosted network's devices compare, a Community one's island is its own affair.
type caseWitnessed struct {
	ledger  *sidecartest.CaseLedger
	network *sidecart3.T3Network
	// whether the case's words settle it, and how
	ruled    bool
	compares bool
	// how many devices and members it removed
	revocationCount int
}

// Rules whether a relay may have carried the comparisons of the network's devices, on the ledger that lists it. A
// network named more than once, for each store its devices keep, compares where any of them does.
func (self *caseClose) witnesses(ledger *sidecartest.CaseLedger, network *sidecart3.T3Network, compares bool, revocationCount int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, each := range self.witnessed {
		if each.ledger == ledger && each.network == network {
			each.ruled = true
			each.compares = each.compares || compares
			each.revocationCount += revocationCount
		}
	}
}

// Whether a relay may have carried what the network's devices compare.
func (self *caseWitnessed) relays(ctx context.Context) (bool, error) {
	if self.ruled {
		return self.compares, nil
	}
	head, err := model.GetNetworkAclHead(ctx, self.network.NetworkId)
	return head != nil, err
}

// Two clients of a network, the lower id first.
type caseClientPair [2]server.Id

// Both orders of two clients give the same pair.
func caseClientPairOf(a server.Id, b server.Id) caseClientPair {
	if 0 < bytes.Compare(a[:], b[:]) {
		a, b = b, a
	}
	return caseClientPair{a, b}
}

// How many rounds each device of the network has asked for by removing a device or a member (HeadStopState.TrackRevocation).
func (self *caseNetwork) revocationCount() int {
	count := 0
	for _, statement := range self.statements {
		kind, _, _ := strings.Cut(statement, " ")
		if kind == "sidecar_revoke" || kind == "member_remove" {
			count += 1
		}
	}
	return count
}

// States what a relay may have carried between the devices of each hosted network of which the case said nothing itself,
// once the case has done all it does, and has it read by the pair as the world closes. A case that leaves money out has
// no ledger to state it on.
func (self *caseClose) stateWitnessed(ctx context.Context, t testing.TB) {
	t.Helper()
	if self.LeftOut(sidecartest.CaseCheckMoney) {
		return
	}
	witnessed := func() []*caseWitnessed {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return slices.Clone(self.witnessed)
	}()
	for _, each := range witnessed {
		network := each.network
		cause := sidecar.QuotaMeterRelay + " " + network.Name
		if each.ledger.Says(cause) {
			continue
		}
		relays, err := each.relays(ctx)
		if err != nil {
			t.Fatal(err)
		}
		mostByteCounts := self.settings.witnessMost(self.clientStarts(network.NetworkId), each.revocationCount)
		if !relays || len(mostByteCounts) == 0 {
			continue
		}
		most := int64(0)
		for _, mostByteCount := range mostByteCounts {
			most += mostByteCount
		}
		each.ledger.DrawsAtMost(cause, network.Name, most)
		var reading *sidecartest.CaseReading
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.closedReads = append(self.closedReads, func(ctx context.Context) {
				var contracts []*ItBridgeRelayedContract
				contracts, err = itBridgeDeviceContracts(ctx, network.NetworkId)
				reading = caseWitnessReading(contracts, mostByteCounts)
			})
		}()
		self.ProbeAfter(sidecartest.CaseCheckMoney, "what went between two devices of "+network.Name, func(ctx context.Context) (*sidecartest.CaseReading, error) {
			if err == nil && reading == nil {
				err = fmt.Errorf("the world of %s has not closed", network.Name)
			}
			return reading, err
		})
	}
}

// The most a relay may count between every two of the clients, by how often each has started.
func (self *caseCloseSettings) witnessMost(startCounts map[server.Id]int, revocationCount int) map[caseClientPair]int64 {
	mostByteCounts := map[caseClientPair]int64{}
	for a, aCount := range startCounts {
		for b, bCount := range startCounts {
			if a != b {
				comparisonCount := int64(aCount + bCount + revocationCount)
				mostByteCounts[caseClientPairOf(a, b)] = min(self.WitnessMostByteCount, 2*comparisonCount*self.WitnessExchangeByteCount)
			}
		}
	}
	return mostByteCounts
}

// Holds what the contracts between every two clients reported, settled or still open, to the pair's most.
func caseWitnessReading(contracts []*ItBridgeRelayedContract, mostByteCounts map[caseClientPair]int64) *sidecartest.CaseReading {
	reading := sidecartest.NewCaseReading()
	reading.Looked("device pairs", len(mostByteCounts))
	byteCounts := map[caseClientPair]int64{}
	// each contract of the pair with its bytes, so that a reader sees how many exchanges there were and which way they went
	carried := map[caseClientPair][]string{}
	for _, contract := range contracts {
		pair, way := caseClientPairOf(contract.SourceId, contract.DestinationId), "relayed"
		if contract.StreamBound {
			way = "stream"
		}
		byteCounts[pair] += contract.CarriedByteCount()
		carried[pair] = append(carried[pair], fmt.Sprintf("%s %s %d", contract.CreateTime.UTC().Format("15:04:05"), way, contract.CarriedByteCount()))
	}
	for pair, byteCount := range byteCounts {
		reading.Note(fmt.Sprintf("moved between %s and %s", pair[0], pair[1]), fmt.Sprintf("%d of at most %d bytes", byteCount, mostByteCounts[pair]))
		if mostByteCounts[pair] < byteCount {
			reading.Findf("a relay or a direct way carried %d bytes between %s and %s, whose starts account for %d at most: %s", byteCount, pair[0], pair[1], mostByteCounts[pair], strings.Join(carried[pair], ", "))
		}
	}
	return reading
}

// Counts a client's connection to the exchange, by whom the token its request sent names. A page can send none there: its
// first message signs it in, and the case's capture tells signedIn. end is called as the exchange is done with it.
func (self *caseClose) countConnection(request *http.Request) (signedIn func(byJwt *connect.ByJwt), end func()) {
	var connection atomic.Pointer[caseConnection]
	signedIn = func(byJwt *connect.ByJwt) {
		self.countStart(byJwt)
		connection.Store(self.presence.start(byJwt, time.Now()))
	}
	end = func() {
		if ended := connection.Load(); ended != nil {
			self.presence.end(ended, time.Now())
		}
	}
	_, token, _ := strings.Cut(request.Header.Get("Authorization"), " ")
	if byJwt, err := connect.ParseByJwtUnverified(token); err == nil && byJwt.ClientId != (connect.Id{}) {
		signedIn(byJwt)
	}
	return signedIn, end
}

// Counts a connection to the platform by its network and client, before anything can relay for it.
func (self *caseClose) countStart(byJwt *connect.ByJwt) {
	networkId, clientId := server.Id(byJwt.NetworkId), server.Id(byJwt.ClientId)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.networkIdClientIdConnectionCounts == nil {
		self.networkIdClientIdConnectionCounts = map[server.Id]map[server.Id]int{}
	}
	if self.networkIdClientIdConnectionCounts[networkId] == nil {
		self.networkIdClientIdConnectionCounts[networkId] = map[server.Id]int{}
	}
	self.networkIdClientIdConnectionCounts[networkId][clientId] += 1
}

// How often each client of the network has started. One that lost its connection and made another counts as a start too.
func (self *caseClose) clientStarts(networkId server.Id) map[server.Id]int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return maps.Clone(self.networkIdClientIdConnectionCounts[networkId])
}

// A pair's most follows from its own starts and the network's removals, never from another pair's, and has a ceiling; a
// byte past it is a finding, whether or not the contract that carried it has settled.
func TestE2eCaseCloseWitnessMostIsThePairs(t *testing.T) {
	settings := defaultCaseCloseSettings("HARNESS-4")
	laptopId, phoneId, tabletId, idleId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
	startCounts := map[server.Id]int{laptopId: 3, phoneId: 1, tabletId: 1, idleId: 1000}
	exchange := settings.WitnessExchangeByteCount
	most := settings.witnessMost(startCounts, 0)
	for _, check := range []struct {
		pair caseClientPair
		most int64
	}{
		{pair: caseClientPairOf(laptopId, phoneId), most: 8 * exchange},
		{pair: caseClientPairOf(phoneId, laptopId), most: 8 * exchange},
		{pair: caseClientPairOf(phoneId, tabletId), most: 4 * exchange},
		{pair: caseClientPairOf(idleId, tabletId), most: settings.WitnessMostByteCount},
	} {
		if most[check.pair] != check.most {
			t.Errorf("a pair may draw %d bytes, not %d", most[check.pair], check.most)
		}
	}
	if removed := settings.witnessMost(startCounts, 2)[caseClientPairOf(phoneId, tabletId)]; removed != 8*exchange {
		t.Errorf("with two removals a pair may draw %d bytes, not %d", removed, 8*exchange)
	}
	for _, check := range []struct {
		name  string
		over  int64
		finds int
	}{{name: "its most", over: 0, finds: 0}, {name: "a byte more", over: 1, finds: 1}} {
		contracts := []*ItBridgeRelayedContract{
			{SourceId: phoneId, DestinationId: tabletId, TransferByteCount: 1024 * 1024 * 1024, CloseReports: map[string]int64{model.ContractPartySource: 3 * exchange, model.ContractPartyDestination: 3 * exchange}},
			{SourceId: tabletId, DestinationId: phoneId, TransferByteCount: 1024 * 1024 * 1024, Open: true, CloseReports: map[string]int64{model.ContractPartyDestination: exchange + check.over}},
			// another pair's, which adds nothing to theirs
			{SourceId: laptopId, DestinationId: phoneId, TransferByteCount: 1024 * 1024 * 1024, CloseReports: map[string]int64{model.ContractPartySource: 8 * exchange}},
		}
		if findings := caseWitnessReading(contracts, most).Findings(); len(findings) != check.finds {
			t.Errorf("%s: the close finds %q", check.name, findings)
		}
	}
	// a client that never started has nothing to compare
	if findings := caseWitnessReading([]*ItBridgeRelayedContract{{SourceId: phoneId, DestinationId: server.NewId(), TransferByteCount: 1024 * 1024 * 1024,
		CloseReports: map[string]int64{model.ContractPartySource: 1}}}, most).Findings(); len(findings) != 1 {
		t.Errorf("a byte to a client that never started: %q", findings)
	}
}
