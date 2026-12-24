//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

type userDay4QuotaRevision struct {
	path string
	body string
	ack  *sidecar.EvsWriteResult
}

func writeUserDay4QuotaRevision(ctx context.Context, repo *sidecar.EvsRepo, file userDay4QuotaRevision) (*sidecar.EvsWriteResult, error) {
	return repo.Write(ctx, &sidecar.EvsWriteArgs{
		Path: file.path, Content: strings.NewReader(file.body), Size: int64(len(file.body)),
		Versioning: sidecar.EvsVersioningOn, ForceCheckpoint: true,
	})
}

func userDay4StorageLimitRefused(err error, limit int64) bool {
	refused, ok := sidecar.EvsErrorOf(err)
	if !ok || refused.Status != http.StatusForbidden || refused.Code != protocol.EvsRefusalCode_EVS_REFUSAL_QUOTA_LIMIT ||
		refused.Quota == nil || refused.RetryAfter != 0 || refused.OutcomeUnknown {
		return false
	}
	quota := refused.Quota
	return quota.GetLimitKey() == "storage" && quota.GetLimit() == limit && quota.GetUsed() >= limit && !quota.GetUpgrade() && quota.GetRetryAfterMs() == 0
}

// The independent device opens the exact signed receipt through stock EVS.
func readUserDay4QuotaRevision(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, author *sidecar.SidecarIdentity,
	file userDay4QuotaRevision, head bool,
) *sidecar.EvsFileInfo {
	t.Helper()
	args := &sidecar.EvsReadArgs{Path: file.path, Fresh: true}
	var body bytes.Buffer
	var read *sidecar.EvsFileInfo
	var err error
	if head {
		read, err = repo.ReadHead(ctx, args, &body)
	} else {
		args.Version = file.ack.PathVersion
		read, err = repo.ReadVersion(ctx, args, &body)
	}
	if err != nil || read == nil || read.RefId == (sidecar.Id{}) || read.Path != file.path || read.SignerSidecarId != author.SidecarId || read.ClientId != author.ClientId ||
		read.PushId != file.ack.PushId || read.PushId == (sidecar.Id{}) || read.Version != file.ack.PathVersion || read.CommitVersion != file.ack.Version || body.String() != file.body {
		t.Fatalf("the independent device could not verify %s version %d under its original author and push: %v", file.path, file.ack.PathVersion, err)
	}
	return read
}
