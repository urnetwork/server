package localclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// The two operations of a mint retried after a lost answer, through one of the
// authority's mint paths. The first operation's mint runs and its answer is
// dropped on its way back, an outcome the operation cannot know, so the
// operation (connect IdempotentOperation, as the sdk wraps a LocalApi) retries
// with its key and gets the first mint's answer; then the next operation, as a
// user who mints again starts it, carries a new key and mints again. Only
// exported api of connect is used, so the tests also build against an
// authority that ignores the key, where the retry mints a second client.
func authorityIdempotencyTestRetry(
	t testing.TB,
	ctx context.Context,
	owner *Authority,
	mint func(ctx context.Context, body []byte) ([]byte, error),
) {
	t.Helper()
	parent := connect.Id(owner.clientId)
	body, err := json.Marshal(&connect.AuthNetworkClientArgs{
		SourceClientId: &parent,
		Description:    "keyed-local-test",
		DeviceSpec:     "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	settings := connect.DefaultIdempotentOperationSettings()
	// the retry after the lost answer waits a millisecond, not a second
	settings.RetryInterval = time.Millisecond
	settings.RetryMaxInterval = time.Millisecond
	keys := []string{}
	var lostAnswer []byte
	lose := true
	lossy := func(ctx context.Context, requestUrl string, requestBody []byte, byJwt string) ([]byte, error) {
		key, _ := connect.IdempotencyKeyFromContext(ctx)
		keys = append(keys, key)
		answer, err := mint(ctx, requestBody)
		if lose {
			// the mint ran; its answer does not reach the operation
			lose = false
			lostAnswer = answer
			if err != nil {
				return nil, err
			}
			return nil, errors.New("synthetic lost answer")
		}
		return answer, err
	}
	requestUrl := owner.apiUrl + "/network/auth-client"

	retried, err := connect.NewIdempotentOperation(settings).HttpPostRaw(lossy)(ctx, requestUrl, body, owner.token())
	if lostAnswer == nil {
		t.Fatalf("the first mint failed: %v", err)
	}
	if err != nil {
		t.Fatalf("the operation whose first answer was lost failed: %v", err)
	}
	if len(keys) != 2 || keys[0] == "" || keys[1] != keys[0] {
		t.Fatalf("keys %q: want the operation's retry to repeat its key", keys)
	}
	if count := authorityMintChildCount(ctx, owner); count != 1 {
		t.Fatalf("the retry of a mint whose answer was lost left %d clients, want 1", count)
	}
	if !bytes.Equal(retried, lostAnswer) {
		t.Fatal("the retry was not answered with the first mint's client")
	}

	next, err := connect.NewIdempotentOperation(settings).HttpPostRaw(lossy)(ctx, requestUrl, body, owner.token())
	if err != nil {
		t.Fatalf("the next mint failed: %v", err)
	}
	if len(keys) != 3 || keys[2] == "" || keys[2] == keys[0] {
		t.Fatalf("keys %q: want the next operation to carry a new key", keys)
	}
	if bytes.Equal(next, lostAnswer) {
		t.Fatal("the next mint was answered with the earlier mint's client")
	}
	if count := authorityMintChildCount(ctx, owner); count != 2 {
		t.Fatalf("the next mint left %d clients, want 2", count)
	}
}

// DB-backed: a hosted device's api mints through the local api (Post), and the
// retry of a mint whose answer was lost is answered with the first mint's
// client instead of minting a second. Before the authority ran the route's
// record, the keyed retry minted again.
func TestAuthorityLocalMintRetriedWithItsKeyMintsOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		owner, _ := authorityTestOwner(t, ctx)
		authorityIdempotencyTestRetry(t, ctx, owner, func(ctx context.Context, body []byte) ([]byte, error) {
			return owner.Post(ctx, owner.apiUrl+"/network/auth-client", body, owner.token())
		})
	})
}

// DB-backed: a hosted device's windows mint through the authority's
// credentials (connect NetworkClientCredentials), the other path to the same
// mint, and its keyed retry is answered the same way.
func TestAuthorityCredentialsMintRetriedWithItsKeyMintsOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		owner, _ := authorityTestOwner(t, ctx)
		authorityIdempotencyTestRetry(t, ctx, owner, func(ctx context.Context, body []byte) ([]byte, error) {
			var args connect.AuthNetworkClientArgs
			if err := json.Unmarshal(body, &args); err != nil {
				return nil, err
			}
			result, err := owner.AuthNetworkClient(ctx, &args)
			if err != nil {
				return nil, err
			}
			return json.Marshal(result)
		})
	})
}

// The keyed requests the record of the api's auth-client route counted in this
// process, every result together (router's
// urnetwork_http_idempotency_requests_total).
func authorityMintRecordCount(t *testing.T) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	total := 0.0
	for _, family := range families {
		if family.GetName() != "urnetwork_http_idempotency_requests_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "route" && label.GetValue() == "POST ^/network/auth-client$" {
					total += metric.GetCounter().GetValue()
				}
			}
		}
	}
	return total
}

// A keyed mint past the registration bound is refused before the record of its
// key is read, as a mint without a key is refused before any credential or
// database read, so a burst of keyed window mints costs the record nothing
// past the bound. Admitted, the same mint reaches the record, which counts its
// credential (here none, which the preflight then refuses). Before the bound
// came first, the refused mint verified its credential for the record.
func TestAuthorityKeyedMintPastTheBoundReadsNoRecord(t *testing.T) {
	admission := instantMintAdmission(1)
	authority, args := mintAdmissionTestAuthority(admission)
	ctx := connect.WithIdempotencyKey(t.Context(), "synthetic-mint-key-0123456789")
	lane := holdSharedMintSlot(t, admission)
	counted := authorityMintRecordCount(t)
	_, err := authority.AuthNetworkClient(ctx, args)
	if mintAdmissionStatus(t, err) != http.StatusTooManyRequests {
		t.Fatalf("a full bound answered the keyed mint %v, want 429", err)
	}
	if read := authorityMintRecordCount(t) - counted; read != 0 {
		t.Fatalf("the keyed mint the bound refused reached the record (%v counts)", read)
	}
	admission.release(lane)

	_, err = authority.AuthNetworkClient(ctx, args)
	if mintAdmissionStatus(t, err) != http.StatusUnauthorized {
		t.Fatalf("the admitted keyed mint answered %v, want its preflight 401", err)
	}
	if read := authorityMintRecordCount(t) - counted; read != 1 {
		t.Fatalf("the admitted keyed mint counted %v at the record, want 1", read)
	}
	assertMintAdmissionIdle(t, admission)
}
