//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// What a relay may draw between the devices of a hosted network whose case says nothing of it (10.3's check 4): each
// device compares its log's head with its peers' at every start (DESIGN 6.4), over a relay where no direct path stands,
// and every relayed byte is debited (owner decision 10). A contract draws as it settles, which most still have not when
// a case ends, so which case sees such a line is chance. What two devices may draw follows from what the case did: one
// comparison for each start of either, one for each device or member removed, whose signer asks its peers for a round,
// and as much again for a repeat. Anything past that is no comparison: a file, a message or a loop that crossed the
// relay, whether or not its contract has settled.

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// One hosted network of several devices, and the ledger that lists what it drew.
type caseWitnessed struct {
	ledger  *sidecartest.CaseLedger
	network *caseNetwork
}

// Two clients of a network, the lower id first.
type caseClientPair [2]server.Id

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
// once the case has done all it does, and has it read by the pair as the world closes. A case that leaves money out
// says why, and a relay's bytes are money.
func (self *caseClose) stateWitnessed() {
	if self.LeftOut(sidecartest.CaseCheckMoney) {
		return
	}
	witnessed := func() []*caseWitnessed {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return slices.Clone(self.witnessed)
	}()
	for _, each := range witnessed {
		network := each.network.network
		cause := sidecar.QuotaMeterRelay + " " + network.Name
		if each.ledger.Says(cause) {
			continue
		}
		mostByteCounts := self.settings.witnessMost(self.clientStarts(network.NetworkId), each.network.revocationCount())
		most := int64(0)
		for _, mostByteCount := range mostByteCounts {
			most += mostByteCount
		}
		each.ledger.DrawsAtMost(cause, network.Name, most)
		var reading *sidecartest.CaseReading
		var err error
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.closedReads = append(self.closedReads, func(ctx context.Context) {
				var contracts []*ItBridgeRelayedContract
				contracts, err = itBridgeRelayedContracts(ctx, network.NetworkId)
				reading = caseWitnessReading(contracts, mostByteCounts)
			})
		}()
		self.ProbeAfter(sidecartest.CaseCheckMoney, "what a relay carried between two devices of "+network.Name, func(ctx context.Context) (*sidecartest.CaseReading, error) {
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
	for _, contract := range contracts {
		byteCounts[caseClientPairOf(contract.SourceId, contract.DestinationId)] += contract.SettledByteCount()
	}
	for pair, byteCount := range byteCounts {
		reading.Note(fmt.Sprintf("relayed between %s and %s", pair[0], pair[1]), fmt.Sprintf("%d of at most %d bytes", byteCount, mostByteCounts[pair]))
		if mostByteCounts[pair] < byteCount {
			reading.Findf("a relay carried %d bytes between %s and %s, whose starts account for %d at most", byteCount, pair[0], pair[1], mostByteCounts[pair])
		}
	}
	return reading
}

// Counts a client's connection to the exchange, by whom the token it sent names.
func (self *caseClose) countConnection(request *http.Request) {
	_, token, _ := strings.Cut(request.Header.Get("Authorization"), " ")
	byJwt, err := connect.ParseByJwtUnverified(token)
	if err != nil || byJwt.ClientId == (connect.Id{}) {
		return
	}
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

// Two devices of a hosted network draw what their comparisons do and no more: three megabytes that the laptop sends the
// phone over the relay, in a case that says nothing of them, are found between those two. The same case passes where
// nothing is sent (TestE2eUserStart4DevicesAgreeAtEachStart).
func TestE2eCaseCloseFindsWhatLeaksOverARelay(t *testing.T) {
	const leakCount, leakByteCount = 48, 64 << 10
	requireUserSdkFixture(t)
	recorder := &caseCloseRecorder{}
	pair := caseClientPair{}
	closing := newCaseCloseFor(t, recorder, "HARNESS-4", defaultCaseCloseSettings("HARNESS-4"))
	closing.leaveOut("the close runs within the test, whose fixture still stands; START-4's own close holds the same case to them", sidecartest.CaseCheckLeftovers)
	runUserStart4Agree(t, closing,
		func(ctx context.Context, t testing.TB, laptop *userSdkPhone, phone *userSdkPhone) {
			laptopId, phoneId := laptop.app.Core().Identity().ClientId, phone.app.Core().Identity().ClientId
			pair = caseClientPairOf(server.Id(laptopId), server.Id(phoneId))
			dispatcher := registerNet6RpcOn(t, ctx, laptop.app.Core(), nil)
			for range leakCount {
				// the phone reads it whole, and refuses what is no comparison
				if _, err := dispatcher.Call(ctx, phoneId, protocol.MessageType_HEAD_CHECK, bytes.Repeat([]byte{0xff}, leakByteCount), nil); err == nil {
					t.Fatal("the phone took the laptop's file for a comparison")
				} else if ctx.Err() != nil {
					t.Fatal(err)
				}
			}
		})
	findings := recorder.end()
	found := fmt.Sprintf("bytes between %s and %s, whose starts account for", pair[0], pair[1])
	if !slices.ContainsFunc(findings, func(finding string) bool { return strings.Contains(finding, found) }) {
		t.Errorf("the close found nothing of the %d bytes that crossed the relay", leakCount*leakByteCount)
	}
	for _, finding := range findings {
		if !strings.HasPrefix(finding, "HARNESS-4: "+string(sidecartest.CaseCheckMoney)+": ") || !strings.Contains(finding, "relay") {
			t.Errorf("the close found what nobody planted: %s", finding)
		}
	}
	t.Logf("every finding:\n%s", strings.Join(findings, "\n"))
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
			{SourceId: phoneId, DestinationId: tabletId, TransferByteCount: 1 << 30, CloseReports: map[string]int64{model.ContractPartySource: 3 * exchange, model.ContractPartyDestination: 3 * exchange}},
			{SourceId: tabletId, DestinationId: phoneId, TransferByteCount: 1 << 30, Open: true, CloseReports: map[string]int64{model.ContractPartyDestination: exchange + check.over}},
			// another pair's, which adds nothing to theirs
			{SourceId: laptopId, DestinationId: phoneId, TransferByteCount: 1 << 30, CloseReports: map[string]int64{model.ContractPartySource: 8 * exchange}},
		}
		if findings := caseWitnessReading(contracts, most).Findings(); len(findings) != check.finds {
			t.Errorf("%s: the close finds %q", check.name, findings)
		}
	}
	// a client that never started has nothing to compare
	if findings := caseWitnessReading([]*ItBridgeRelayedContract{{SourceId: phoneId, DestinationId: server.NewId(), TransferByteCount: 1 << 30,
		CloseReports: map[string]int64{model.ContractPartySource: 1}}}, most).Findings(); len(findings) != 1 {
		t.Errorf("a byte to a client that never started: %q", findings)
	}
}
