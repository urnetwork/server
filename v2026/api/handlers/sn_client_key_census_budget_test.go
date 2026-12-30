// A bound-client census against the hourly upload budget, through the real
// handler, authentication and Redis counters. Each client of a POST is charged
// its largest response before any other work, so a POST is admitted only if the
// account's budget holds a charge for every client. A POST that does not fit is
// charged nothing, and a client's charge covers the read's one further attempt.
package handlers

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// One client's charge for one POST.
const snClientKeyCensusChargeBytes = uint64(protocol.MaxClientKeyHistoryResponseBytes)

// An account budget of 32 charges an hour: one POST of 17 clients fits, and two
// in one hour don't.
var snClientKeyCensusSmallBudget = model.StAttemptUploadBudget{RequestsPerHour: 4096, BytesPerHour: 1024 * 1024 * 1024, AccountRequestsPerHour: 1024, AccountBytesPerHour: 32 * snClientKeyCensusChargeBytes}

// The raised budget: 2 GiB for an account, 256 charges an hour, and 4 GiB for
// the deployment.
var snClientKeyCensusRaisedBudget = model.StAttemptUploadBudget{RequestsPerHour: 4096, BytesPerHour: 4 * 1024 * 1024 * 1024, AccountRequestsPerHour: 1024, AccountBytesPerHour: 2 * 1024 * 1024 * 1024}

// What a run of POSTs in one budget hour was answered, and how many of the
// account's charges were left after it.
type snClientKeyCensusOutcome struct {
	statuses    []int
	retryAfters []int
	remaining   int
}

// The counters' own clock, whose hour the budget follows.
func snClientKeyCensusHour(tb testing.TB) int64 {
	tb.Helper()
	var now time.Time
	server.Redis(tb.Context(), func(client server.RedisClient) {
		var err error
		now, err = client.Time(tb.Context()).Result()
		if err != nil {
			tb.Fatal(err)
		}
	})
	return now.Unix() / 3600
}

// One POST of a read: the clients from first to end, with the read's nonce.
type snClientKeyCensusPost struct {
	read  byte
	first int
	end   int
}

// Posts batches for a new account of a new deployment, whose counters are
// empty. No release operator is configured, so an admitted batch is answered
// 503 after its charges. A run during which the budget's hour turned is run
// again, so the outcome never depends on the wall clock.
func snClientKeyCensusPosts(tb testing.TB, budget model.StAttemptUploadBudget, posts ...snClientKeyCensusPost) snClientKeyCensusOutcome {
	tb.Helper()
	tb.Cleanup(func() { controller.SetStConfig(nil) })
	post := func(identity *session.ByJwt, batch snClientKeyCensusPost) (status int, retryAfter int) {
		request := snAttemptUploadTestRequest(tb, identity.Testing_Sign(), "metadata", snClientKeyBatchTestBodyOf(tb, batch.read, batch.first, batch.end))
		request.URL.Path = "/sn/client-key/observations"
		response := &snClientKeyBatchTestRecorder{snAttemptUploadRecorder: snAttemptUploadTestRecorder()}
		SnClientKeyObservations(response, request)
		if header := response.Header().Get("Retry-After"); header != "" {
			seconds, err := strconv.Atoi(header)
			if err != nil {
				tb.Fatal(err)
			}
			retryAfter = seconds
		}
		return response.Code, retryAfter
	}
	for range 3 {
		_, identity := snAttemptUploadTestIdentity(tb)
		cfg := &controller.StConfig{Enabled: true, ChainId: 945, AttemptUploadBudget: budget}
		deployment := server.NewId()
		copy(cfg.ContractAddress[:], deployment[:])
		binary.BigEndian.PutUint32(cfg.ContractAddress[16:], 1)
		controller.SetStConfig(cfg)
		hour := snClientKeyCensusHour(tb)
		var outcome snClientKeyCensusOutcome
		for _, batch := range posts {
			status, retryAfter := post(identity, batch)
			outcome.statuses = append(outcome.statuses, status)
			outcome.retryAfters = append(outcome.retryAfters, retryAfter)
		}
		for controller.StReserveAttemptUpload(tb.Context(), identity.UserId, snClientKeyCensusChargeBytes) == nil {
			outcome.remaining += 1
		}
		if snClientKeyCensusHour(tb) == hour {
			return outcome
		}
	}
	tb.Fatal("the budget's hour turned during every run")
	return snClientKeyCensusOutcome{}
}

// 38 clients never pass a budget of 32 charges: the batch is refused until the
// hour ends. It once spent every charge before its refusal, so nothing else fit
// that hour either; now it spends none, and a batch of six still fits.
func TestSnClientKeyCensusOf38IsRefusedByA32ChargeHour(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		outcome := snClientKeyCensusPosts(tb, snClientKeyCensusSmallBudget, snClientKeyCensusPost{read: 1, end: 38}, snClientKeyCensusPost{read: 2, end: 38}, snClientKeyCensusPost{read: 3, end: 6})
		for index, status := range outcome.statuses[:2] {
			if status != http.StatusTooManyRequests || outcome.retryAfters[index] < 1 || 3600 < outcome.retryAfters[index] {
				tb.Fatalf("POST %d of %v was answered %d with Retry-After %d, want 429 until the hour ends", index, outcome.statuses, status, outcome.retryAfters[index])
			}
		}
		if outcome.statuses[2] != http.StatusServiceUnavailable || outcome.remaining != 32-6 {
			tb.Fatalf("after two refused batches, six clients were answered %d with %d charges left, want them admitted and %d left", outcome.statuses[2], outcome.remaining, 32-6)
		}
	})
}

// The budget's former shape: one census of 17 an hour, never two.
func TestSnClientKeyCensusOf17FitsA32ChargeHourOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		outcome := snClientKeyCensusPosts(tb, snClientKeyCensusSmallBudget, snClientKeyCensusPost{read: 1, end: 17}, snClientKeyCensusPost{read: 2, end: 17})
		if outcome.statuses[0] != http.StatusServiceUnavailable || outcome.statuses[1] != http.StatusTooManyRequests {
			tb.Fatalf("two censuses of 17 were answered %v, want an admitted one and a 429", outcome.statuses)
		}
	})
}

// The POSTs of one read whose RPC work is refused after its charges: the whole
// census, then envelopes of ClientKeyObservationFallbackBatchClients.
func snClientKeyCensusFallback(read byte, clients int) []snClientKeyCensusPost {
	posts := []snClientKeyCensusPost{{read: read, end: clients}}
	for first := 0; first < clients; first += protocol.ClientKeyObservationFallbackBatchClients {
		posts = append(posts, snClientKeyCensusPost{read: read, first: first, end: min(first+protocol.ClientKeyObservationFallbackBatchClients, clients)})
	}
	return posts
}

// The raised budget admits 38 clients through all four POSTs, twice in one
// hour. Each client is charged once per read, for the refused POST; it was once
// charged again for its envelope.
func TestSnClientKeyCensusOf38ChargesEachClientOncePerRead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		outcome := snClientKeyCensusPosts(tb, snClientKeyCensusRaisedBudget, append(snClientKeyCensusFallback(1, 38), snClientKeyCensusFallback(2, 38)...)...)
		if len(outcome.statuses) != 8 {
			tb.Fatalf("%d POSTs, want 8", len(outcome.statuses))
		}
		for index, status := range outcome.statuses {
			if status != http.StatusServiceUnavailable {
				tb.Fatalf("POST %d of two reads was answered %d, want it admitted: %v", index, status, outcome.statuses)
			}
		}
		if want := 256 - 2*38; outcome.remaining != want {
			tb.Fatalf("two reads left %d charges, want %d", outcome.remaining, want)
		}
	})
}

// 2026-12-21: every read of a census of 96 clients failed with 503, and the
// reader's one retry of each was charged 96 more. Two failed reads spent 384 of
// the hour's 256 charges, so the third and every later read was refused with
// 429. Each client is now charged once for a read and its retry: the failed
// reads still pay, and two of them leave room in the hour.
func TestSnClientKeyFailedCensusIsChargedOncePerRead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		read := func(nonce byte) []snClientKeyCensusPost {
			whole := snClientKeyCensusPost{read: nonce, end: 96}
			return []snClientKeyCensusPost{whole, whole}
		}
		outcome := snClientKeyCensusPosts(tb, snClientKeyCensusRaisedBudget, append(read(1), read(2)...)...)
		for index, status := range outcome.statuses {
			if status != http.StatusServiceUnavailable {
				tb.Fatalf("POST %d of two failed reads was answered %d, want the failure itself: %v", index, status, outcome.statuses)
			}
		}
		if want := 256 - 2*96; outcome.remaining != want {
			tb.Fatalf("two failed reads left %d charges, want %d", outcome.remaining, want)
		}
	})
}

// A failure gives nothing back and covers one further attempt only: sending the
// same failing batch over and over spends the hour like any other work.
func TestSnClientKeyFailedCensusReplayedSpendsTheHour(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		posts := []snClientKeyCensusPost{}
		for range 6 {
			posts = append(posts, snClientKeyCensusPost{read: 1, end: 96})
		}
		outcome := snClientKeyCensusPosts(tb, snClientKeyCensusRaisedBudget, posts...)
		want := []int{http.StatusServiceUnavailable, http.StatusServiceUnavailable, http.StatusServiceUnavailable, http.StatusServiceUnavailable, http.StatusTooManyRequests, http.StatusTooManyRequests}
		if !slices.Equal(outcome.statuses, want) || outcome.remaining != 256-2*96 {
			tb.Fatalf("six sends of one failing batch were answered %v with %d charges left, want %v and %d", outcome.statuses, outcome.remaining, want, 256-2*96)
		}
	})
}

// The largest batch the protocol admits is one reservation.
func TestSnClientKeyLargestBatchIsOneReservation(t *testing.T) {
	t.Parallel()
	if protocol.MaxClientKeyObservationBatchClients > model.StAttemptUploadMaximumMembers {
		t.Fatalf("a batch of %d clients exceeds the reservation's %d members", protocol.MaxClientKeyObservationBatchClients, model.StAttemptUploadMaximumMembers)
	}
}

// The real handler charges a census of 38 clients registered in 34 blocks and
// then refuses its RPC work, 413 with the header the validator's envelopes wait
// for. The refusal precedes every dial, and its charges stay spent.
func TestSnClientKeyCensusOf38IsChargedBeforeItsWorkRefusal(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		useImplicitLocalBlobStore(tb)
		_, identity := snAttemptUploadTestIdentity(tb)
		root, err := crypto.HexToECDSA(strings.Repeat("12", 32))
		if err != nil {
			tb.Fatal(err)
		}
		artifact, err := crypto.HexToECDSA(strings.Repeat("13", 32))
		if err != nil {
			tb.Fatal(err)
		}
		deployment := server.NewId()
		domain := protocol.ClientKeyHistoryDomain{ChainID: 945, GenesisHash: [32]byte{1}, Netuid: 521, SettlementVault: common.Address{3}, DeploymentIDHash: sha256.Sum256([]byte("client-key-census")), PolicyHash: [32]byte{4}, NoID: 1}
		copy(domain.Coordinator[:], deployment[:])
		// never dialed: the plan refuses first
		cfg := &controller.StConfig{Enabled: true, ChainId: domain.ChainID, GenesisHash: domain.GenesisHash, Netuid: uint64(domain.Netuid), ContractAddress: domain.Coordinator, SettlementVault: domain.SettlementVault, DeploymentId: "client-key-census", PolicyHash: domain.PolicyHash, NoId: domain.NoID, RootKey: root, ArtifactKey: artifact, RpcUrls: []string{"http://rpc.example"}, AttemptUploadBudget: snClientKeyCensusRaisedBudget}
		controller.SetStConfig(cfg)
		tb.Cleanup(func() { controller.SetStConfig(nil) })
		tb.Cleanup(controller.Testing_SetCoreStClient(cfg))
		batch := protocol.ClientKeyObservationBatchRequest{MaximumResponseBytes: protocol.MaxClientKeyObservationBatchResponseBytes}
		for index := range 38 {
			clientId := server.NewId()
			model.Testing_CreateDevice(tb.Context(), identity.NetworkId, server.NewId(), clientId, "client-key-census", "test")
			// the first five clients registered in one block
			block := uint64(max(index, 4) + 1)
			boundary := protocol.ClientKeyEffectiveBoundary{Epoch: 4, Block: block}
			binary.BigEndian.PutUint64(boundary.Hash[24:], block)
			if _, err := model.StoreStClientKeyRegistration(tb.Context(), model.StClientKeyRegistrationInput{Domain: domain, DeploymentID: cfg.DeploymentId, ClientID: clientId, PublicKey: bytes.Repeat([]byte{9}, 32), Boundary: boundary, RootKey: root, ArtifactKey: artifact, CreatedAt: server.NowUtc()}); err != nil {
				tb.Fatal(err)
			}
			batch.Requests = append(batch.Requests, protocol.ClientKeyObservationRequest{ClientID: [16]byte(clientId), ValidatorHotkey: [32]byte{1}, NativeBlock: 1001, NativeHash: [32]byte{2}, NativeEpoch: 3, DecisionBoundary: protocol.ClientKeyEffectiveBoundary{Epoch: 4, Block: 1000, Hash: [32]byte{5}}, Nonce: [32]byte{6}})
		}
		slices.SortFunc(batch.Requests, func(a protocol.ClientKeyObservationRequest, b protocol.ClientKeyObservationRequest) int {
			return bytes.Compare(a.ClientID[:], b.ClientID[:])
		})
		body, err := json.Marshal(batch)
		if err != nil {
			tb.Fatal(err)
		}
		request := snAttemptUploadTestRequest(tb, identity.Testing_Sign(), "metadata", body)
		request.URL.Path = "/sn/client-key/observations"
		response := &snClientKeyBatchTestRecorder{snAttemptUploadRecorder: snAttemptUploadTestRecorder()}
		hour := snClientKeyCensusHour(tb)
		SnClientKeyObservations(response, request)
		if response.Code != http.StatusRequestEntityTooLarge || response.Header().Get("X-Ur-Client-Key-Batch-Admission") != "work" {
			tb.Fatalf("the census was answered %d with admission %q: %s", response.Code, response.Header().Get("X-Ur-Client-Key-Batch-Admission"), response.Body.String())
		}
		remaining := 0
		for controller.StReserveAttemptUpload(tb.Context(), identity.UserId, snClientKeyCensusChargeBytes) == nil {
			remaining += 1
		}
		if snClientKeyCensusHour(tb) == hour && remaining != 256-38 {
			tb.Fatalf("the refused census left %d charges, want %d", remaining, 256-38)
		}
	})
}
