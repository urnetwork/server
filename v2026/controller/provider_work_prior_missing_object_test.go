package controller

// provider_work_prior_missing_object_test.go — a recorded payout artifact read
// through an object store that reports a missing key at the first read, as
// MinIO's GetObject does. Every key and endpoint is synthetic.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/minio/minio-go/v7"

	"github.com/urfoundation/sn/v2026/payoutartifact"
	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A recorded artifact whose object the store does not hold is work that is not
// available (the provider-work API's 404), whether the store reports the missing
// key at the open or at the first read, through the actual MinIO client too. A
// first read that fails otherwise stays that error, so the caller retries it.
func TestProviderWorkPriorOriginalMissingBehindLazyNotFound(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		domain := protocol.ClientKeyHistoryDomain{ChainID: 964, Coordinator: common.Address{7}, NoID: 1}
		deployment := model.StDeploymentKey(fmt.Sprintf("%d:%s", domain.ChainID, strings.ToLower(domain.Coordinator.Hex())))
		const epoch = 3
		model.AddStPayoutArtifact(ctx, deployment, &model.StPayoutArtifact{
			Epoch: epoch, NoId: domain.NoID, ContentHash: "sha256:" + strings.Repeat("ab", 32),
			ContentKey: "synthetic-content", HistoryKey: "synthetic-history", PayoutRoot: [32]byte{1}, CreateTime: server.NowUtc(),
		})
		read := func(store server.BlobStore) error {
			server.UseBlobStoreForTest(t, store)
			result, err := readProviderWorkPriorOriginal(ctx, domain, epoch, payoutartifact.WholeWorkExpectation{})
			if err == nil || result.Artifact != nil || result.Inventory != nil {
				t.Fatalf("an artifact that is not stored read as %+v: %v", result, err)
			}
			return err
		}
		for _, c := range []struct {
			name  string
			store server.BlobStore
		}{
			{"missing at the open", server.NewLocalBlobStore(t.TempDir(), "test")},
			{"missing at the first read", &lazyReadBlobStore{BlobStore: server.NewLocalBlobStore(t.TempDir(), "test")}},
			{"the actual MinIO client", newStClientKeyEvidenceS3Test(t, 0, 0).store(t)},
		} {
			if err := read(c.store); !errors.Is(err, payoutartifact.ErrClosedWorkUnavailable) {
				t.Errorf("%s: a missing artifact read as %v", c.name, err)
			}
		}
		refused := minio.ErrorResponse{StatusCode: http.StatusForbidden, Code: "AccessDenied", Message: "synthetic refusal"}
		if err := read(&lazyReadBlobStore{BlobStore: server.NewLocalBlobStore(t.TempDir(), "test"), readErr: refused}); errors.Is(err, payoutartifact.ErrClosedWorkUnavailable) || minio.ToErrorResponse(err).Code != "" && minio.ToErrorResponse(err).Code != "AccessDenied" || !strings.Contains(err.Error(), "synthetic refusal") {
			t.Errorf("a refused first read: %v", err)
		}
	})
}
