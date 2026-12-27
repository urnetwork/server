package model_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Record each requested hash while preserving the selected tier's storage behavior.
type holdSourceHashReader struct {
	sidecar.Redis
	keys []string
}

func (self *holdSourceHashReader) HashGetAll(ctx context.Context, key string) (map[string][]byte, error) {
	self.keys = append(self.keys, key)
	return self.Redis.HashGetAll(ctx, key)
}

func TestLegalHoldSourceReadsOnlyPlacementLeaseHashes(t *testing.T) {
	at := time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)
	host := sidecartest.NewFakeHost(t.Context(), sidecartest.NewFakeClock(at), nil, nil, nil)
	t.Cleanup(host.Redis.Close)
	checkHoldPlacementSoftState(t, host.ServiceHost(), at)
}

func checkHoldPlacementSoftState(t testing.TB, host *sidecar.ServiceHost, at time.Time) {
	t.Helper()
	ctx := t.Context()
	repo, otherRepo := sidecar.NewId(), sidecar.NewId()
	lease := strconv.FormatInt(at.Add(evsservice.DefaultEvsSettings().LeaseLife).UnixMilli(), 10)
	for _, id := range []sidecar.Id{repo, otherRepo} {
		if err := host.Redis.HashSet(ctx, evsservice.LeaseKey(id), map[string][]byte{"synthetic-lease": []byte(lease)}); err != nil {
			t.Fatal(err)
		}
	}
	reader := &holdSourceHashReader{Redis: host.Redis}
	sourceHost := *host
	sourceHost.Redis = reader
	source := model.NewAbuseHoldSoftStateSource(&sourceHost, nil)
	leaseKey := evsservice.LeaseKey(repo)
	keys, err := source.RepoSoftState(ctx, server.Id(repo), at)
	if err != nil || len(keys) != 1 || keys[0].Key != leaseKey || len(keys[0].Fields) != 1 || keys[0].Fields["synthetic-lease"] != lease {
		t.Fatalf("scoped placement fields: %+v, %v", keys, err)
	}
	if !slices.Equal(reader.keys, []string{leaseKey}) {
		t.Fatalf("placement read Redis hashes %v", reader.keys)
	}
	if keys, err := source.RepoSoftState(ctx, server.Id(sidecar.NewId()), at); err != nil || len(keys) != 0 {
		t.Fatalf("a repo with no lease: %+v, %v", keys, err)
	}
	if _, err := source.RepoSoftState(ctx, server.Id(repo), at.Add(-time.Millisecond)); !errors.Is(err, model.ErrHoldPlacementSnapshotUnavailable) {
		t.Fatalf("later fields reached an earlier placement: %v", err)
	}
	if err := host.Redis.HashSet(ctx, leaseKey, map[string][]byte{"no-time": []byte("a lease")}); err != nil {
		t.Fatal(err)
	}
	if _, err := source.RepoSoftState(ctx, server.Id(repo), at); !errors.Is(err, model.ErrHoldPlacementSnapshotUnavailable) {
		t.Fatalf("a field that tells no time: %v", err)
	}
}
