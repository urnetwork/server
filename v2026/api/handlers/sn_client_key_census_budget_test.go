// A bound-client census against the hourly upload budget, through the real
// handler, authentication and Redis counters. Each client of a POST is charged
// its largest response before any other work, so a POST is admitted only if the
// account's budget holds a charge for every client, and a refused POST keeps
// the charges made before its refusal.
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

// Posts batches of the given sizes for a new account of a new deployment, whose
// counters are empty. No release operator is configured, so an admitted batch
// is answered 503 after its charges. A run during which the budget's hour
// turned is run again, so the outcome never depends on the wall clock.
func snClientKeyCensusPosts(tb testing.TB, budget model.StAttemptUploadBudget, sizes ...int) snClientKeyCensusOutcome {
	tb.Helper()
	tb.Cleanup(func() { controller.SetStConfig(nil) })
	post := func(identity *session.ByJwt, size int) (status int, retryAfter int) {
		request := snAttemptUploadTestRequest(tb, identity.Testing_Sign(), "metadata", snClientKeyBatchTestBody(tb, size))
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
		for _, size := range sizes {
			status, retryAfter := post(identity, size)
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
// hour ends, and every charge made before the refusal is spent, so nothing else
// fits that hour either.
func TestSnClientKeyCensusOf38IsRefusedByA32ChargeHour(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		outcome := snClientKeyCensusPosts(tb, snClientKeyCensusSmallBudget, 38, 38, 6)
		for index, status := range outcome.statuses {
			if status != http.StatusTooManyRequests || outcome.retryAfters[index] < 1 || 3600 < outcome.retryAfters[index] {
				tb.Fatalf("POST %d of %v was answered %d with Retry-After %d, want 429 until the hour ends", index, outcome.statuses, status, outcome.retryAfters[index])
			}
		}
		if outcome.remaining != 0 {
			tb.Fatalf("the refused batch left %d charges", outcome.remaining)
		}
	})
}

// The budget's present shape: one census of 17 an hour, never two.
func TestSnClientKeyCensusOf17FitsA32ChargeHourOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		outcome := snClientKeyCensusPosts(tb, snClientKeyCensusSmallBudget, 17, 17)
		if outcome.statuses[0] != http.StatusServiceUnavailable || outcome.statuses[1] != http.StatusTooManyRequests {
			tb.Fatalf("two censuses of 17 were answered %v, want an admitted one and a 429", outcome.statuses)
		}
	})
}

// A census whose RPC work is refused after its charges is posted again in
// envelopes of ClientKeyObservationFallbackBatchClients. The raised budget
// admits 38 clients through all four POSTs, twice in one hour, with room left.
func TestSnClientKeyCensusOf38FitsTheRaisedBudgetTwiceInOneHour(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		pass := []int{38, protocol.ClientKeyObservationFallbackBatchClients, protocol.ClientKeyObservationFallbackBatchClients, 38 - 2*protocol.ClientKeyObservationFallbackBatchClients}
		outcome := snClientKeyCensusPosts(tb, snClientKeyCensusRaisedBudget, append(append([]int{}, pass...), pass...)...)
		for index, status := range outcome.statuses {
			if status != http.StatusServiceUnavailable {
				tb.Fatalf("POST %d of two passes was answered %d, want it admitted: %v", index, status, outcome.statuses)
			}
		}
		if want := 256 - 4*38; outcome.remaining != want {
			tb.Fatalf("two passes left %d charges, want %d", outcome.remaining, want)
		}
	})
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
