package model

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The wake's wire format: the channel of the process a resident registration
// names, which is no other channel of that process, and the client id alone.
func TestClientCloseWakesNameTheResidentsProcess(t *testing.T) {
	clientId := server.NewId()
	resident := &NetworkClientResident{
		ClientId:        clientId,
		ResidentHost:    "synthetic-host",
		ResidentService: "connect",
		ResidentBlock:   "g3",
	}
	channel := ClientCloseWakeChannelForResident(resident)
	if channel != "client-close:v1:{synthetic-host.connect.g3}" {
		t.Fatalf("close wake channel %s", channel)
	}
	for _, otherChannel := range []string{
		ClientCloseWakeChannel("synthetic-host", "connect", "g4"),
		ClientRemovedProcessChannel("synthetic-host", "connect", "g3"),
		ExtenderWebRtcOfferChannelForResident(resident),
	} {
		if channel == otherChannel {
			t.Fatalf("the close wakes share the channel %s", otherChannel)
		}
	}
	if parsed, ok := ParseClientCloseWake(clientId.String()); !ok || parsed != clientId {
		t.Fatalf("wake parsed to %s %t", parsed, ok)
	}
	for _, payload := range []string{"", "not-an-id", clientCloseKey(clientId)} {
		if _, ok := ParseClientCloseWake(payload); ok {
			t.Fatalf("the wake %q parsed", payload)
		}
	}
}

// Redis for a sender in memory, which records the order of its calls.
type clientCloseSenderTestRedis struct {
	calls     []string
	residents map[server.Id]*NetworkClientResident
	// clients whose add raises, and whose publish fails
	failAdds      map[server.Id]bool
	failPublishes map[server.Id]bool
	afterAdd      func()
}

func (self *clientCloseSenderTestRedis) sender() *ClientCloseSender {
	return &ClientCloseSender{
		Add: func(_ context.Context, clientId server.Id, _ []server.Id, _ []server.Id) {
			self.calls = append(self.calls, "add "+clientId.String())
			if self.afterAdd != nil {
				self.afterAdd()
			}
			if self.failAdds[clientId] {
				panic(errors.New("synthetic add failure"))
			}
		},
		Resident: func(_ context.Context, clientId server.Id) *NetworkClientResident {
			self.calls = append(self.calls, "read "+clientId.String())
			return self.residents[clientId]
		},
		Publish: func(_ context.Context, channel string, clientId server.Id) error {
			self.calls = append(self.calls, "publish "+clientId.String()+" "+channel)
			if self.failPublishes[clientId] {
				return errors.New("synthetic publish failure")
			}
			return nil
		},
	}
}

// Every request is in its set before any resident record is read, and each
// record is read before its one publish: a resident that registers in between
// takes the set itself. A client without a record gets no message. An add that
// raises and a publish that fails stop no other client's.
func TestClientCloseSenderAddsBeforeItWakes(t *testing.T) {
	withResident, withoutResident, failedAdd, failedPublish := server.NewId(), server.NewId(), server.NewId(), server.NewId()
	resident := func(block string) *NetworkClientResident {
		return &NetworkClientResident{ResidentHost: "synthetic-host", ResidentService: "connect", ResidentBlock: block}
	}
	redis := &clientCloseSenderTestRedis{
		residents: map[server.Id]*NetworkClientResident{
			withResident:  resident("g1"),
			failedAdd:     resident("g2"),
			failedPublish: resident("g3"),
		},
		failAdds:      map[server.Id]bool{failedAdd: true},
		failPublishes: map[server.Id]bool{failedPublish: true},
	}
	eventCount := func(event string) float64 {
		return testutil.ToFloat64(clientCloseWakeCounter.WithLabelValues(event))
	}
	sentBefore, failedBefore, noResidentBefore := eventCount("sent"), eventCount("send_failed"), eventCount("no_resident")

	requests := []*ClientCloseRequest{}
	wantCalls := []string{}
	for _, clientId := range []server.Id{failedAdd, failedPublish, withoutResident, withResident} {
		requests = append(requests, &ClientCloseRequest{ClientId: clientId, ContractIds: []server.Id{server.NewId()}})
		wantCalls = append(wantCalls, "add "+clientId.String())
	}
	wantCalls = append(
		wantCalls,
		"read "+failedAdd.String(),
		"publish "+failedAdd.String()+" client-close:v1:{synthetic-host.connect.g2}",
		"read "+failedPublish.String(),
		"publish "+failedPublish.String()+" client-close:v1:{synthetic-host.connect.g3}",
		"read "+withoutResident.String(),
		"read "+withResident.String(),
		"publish "+withResident.String()+" client-close:v1:{synthetic-host.connect.g1}",
	)
	redis.sender().Send(t.Context(), requests...)
	if !slices.Equal(redis.calls, wantCalls) {
		t.Fatalf("the sender called\n%s\nwant\n%s", strings.Join(redis.calls, "\n"), strings.Join(wantCalls, "\n"))
	}
	if sent, failed, noResident := eventCount("sent")-sentBefore, eventCount("send_failed")-failedBefore, eventCount("no_resident")-noResidentBefore; sent < 2 || failed < 1 || noResident < 1 {
		// a removal's read that an earlier test left running may add to them
		t.Fatalf("counted %v wakes sent, %v failed and %v without a resident, want 2, 1 and 1", sent, failed, noResident)
	}
}

// A context that ends during the adds costs wakes, and no request.
func TestClientCloseSenderAddsEveryRequestPastItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	redis := &clientCloseSenderTestRedis{afterAdd: cancel}
	requests := []*ClientCloseRequest{}
	for range 4 {
		requests = append(requests, &ClientCloseRequest{ClientId: server.NewId()})
	}
	redis.sender().Send(ctx, requests...)
	if len(redis.calls) != len(requests) {
		t.Fatalf("the sender made %d calls, want one add for each of the %d requests alone", len(redis.calls), len(requests))
	}
	for i, call := range redis.calls {
		if call != "add "+requests[i].ClientId.String() {
			t.Fatalf("call %d is %s, want the request's add", i, call)
		}
	}
}

// Root cause: a close request told of itself only by the keyspace event of the
// client's set, which every connect process gets. Observable: a used sender's
// final close, and the removal of a client with an open contract, each publish
// the counterparty's id once on the channel of the process its resident record
// names, and the request is in the set by then. A counterparty with no resident
// is asked with no message.
func TestCloseRequestsWakeTheCounterpartysProcess(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f := newNetEscrowOrderingTestFixture(t, ctx)

		subscribed := make(chan struct{}, 16)
		payloads := make(chan string, 16)
		subscriptionDone := make(chan struct{})
		subscriptionCtx, subscriptionCancel := context.WithCancel(ctx)
		defer func() {
			subscriptionCancel()
			<-subscriptionDone
		}()
		go func() {
			defer close(subscriptionDone)
			server.HandleError(func() {
				server.RunRedisShardSubscription(
					subscriptionCtx,
					"client-close:v1:{synthetic-host.connect.g1}",
					server.DefaultRedisShardSubscriptionSettings(),
					nil,
					&server.RedisShardSubscriptionHandler{
						Subscribed: func(bool) {
							subscribed <- struct{}{}
						},
						Message: func(message server.RedisMessage) bool {
							payloads <- message.Payload
							return true
						},
					},
				)
			})
		}()
		select {
		case <-subscribed:
		case <-time.After(10 * time.Second):
			t.Fatal("the synthetic process has no subscription")
		}
		newContract := func() server.Id {
			escrow, posts := createNetEscrowOrderingTestContract(ctx, f, 40)
			server.RunPosts(ctx, posts...)
			return escrow.ContractId
		}
		senderFinal := func(contractId server.Id) {
			if _, err := CloseContractWithReport(ctx, ContractCloseReport{ReportId: server.NewId(), ContractId: contractId, ClientId: f.sourceId, AckedByteCount: 11}); err != nil {
				t.Fatal(err)
			}
		}
		requireWake := func(cause string) *ClientCloseRequests {
			t.Helper()
			select {
			case payload := <-payloads:
				if payload != f.destinationId.String() {
					t.Fatalf("%s woke the process for another client than the counterparty", cause)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s sent the counterparty's process no wake", cause)
			}
			return TakeClientCloseRequests(ctx, f.destinationId, 1024)
		}

		// without a resident the request waits in the set, with no message
		waiting := newContract()
		senderFinal(waiting)
		if requests := TakeClientCloseRequests(ctx, f.destinationId, 1024); !slices.Equal(requests.ContractIds, []server.Id{waiting}) {
			t.Fatalf("a counterparty without a resident was asked to close %d contracts, want the one", len(requests.ContractIds))
		}

		if !NominateResident(ctx, nil, &NetworkClientResident{
			ClientId:        f.destinationId,
			InstanceId:      server.NewId(),
			ResidentId:      server.NewId(),
			ResidentHost:    "synthetic-host",
			ResidentService: "connect",
			ResidentBlock:   "g1",
		}, time.Hour) {
			t.Fatal("the counterparty's resident was not registered")
		}
		finished := newContract()
		senderFinal(finished)
		if requests := requireWake("a sender's final"); !slices.Equal(requests.ContractIds, []server.Id{finished}) {
			t.Fatalf("at the wake of a sender's final the set held %d contracts, want the one", len(requests.ContractIds))
		}

		open := newContract()
		ownerSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: f.sourceNetworkId,
			UserId:    server.NewId(),
		})
		result, err := RemoveNetworkClient(&RemoveNetworkClientArgs{ClientId: f.sourceId}, ownerSession)
		if err != nil || result == nil || result.Error != nil {
			t.Fatalf("remove client: %v", err)
		}
		if requests := requireWake("a client's removal"); !slices.Contains(requests.ContractIds, open) || !slices.Equal(requests.PeerIds, []server.Id{f.sourceId}) {
			t.Fatalf("at the wake of a removal the set held %d contracts and %d peers, want the open contract and the removed client", len(requests.ContractIds), len(requests.PeerIds))
		}

		select {
		case <-payloads:
			t.Fatal("a request woke the process twice")
		case <-time.After(time.Second):
		}
	})
}
