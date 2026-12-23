//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What a run's Coverage counts of its person's secrets and private inputs (DESIGN-COMPUTE 37.22), as HUMAN's and SCRUB's
// cases read it on another of their devices.
package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// Waits until the newest Coverage of runId counts want, as reader's copy of the vault holds it: a run writes it as it
// comes to rest, and again as its person answers for it later. Private inputs alone are want where no value was met. No
// Coverage entry of the run ever holds a text of private.
func awaitUserPrivateCounts(ctx context.Context, t testing.TB, writer *sidecar.SidecarRecord, reader *sidecar.RecordReader, vaultId, runId sidecar.Id, want *protocol.PrivateCounts, private ...string) {
	t.Helper()
	var newest *protocol.Coverage
	defer func() {
		if !proto.Equal(newest.GetPrivate(), want) {
			t.Logf("the run's Coverage counts %v, want %v", newest.GetPrivate(), want)
		}
	}()
	awaitPassiveVaultT3(t, ctx, "the counts of the run's Coverage", func(ctx context.Context) (bool, error) {
		userBot4Flush(ctx, t, writer)
		if err := reader.Sync(ctx, vaultId); err != nil {
			return false, err
		}
		if _, err := reader.FetchBodies(ctx, vaultId, nil); err != nil {
			return false, err
		}
		newestSeq := uint64(0)
		for _, entry := range reader.Entries(vaultId) {
			header := entry.Header.Header
			if entry.Kind() != sidecar.RecordKindCoverage || !slices.Equal(header.GetRunId(), runId.Bytes()) {
				continue
			}
			opened, body := entry.BodyBytes(), &protocol.Coverage{}
			if entry.State != sidecar.RecordEntryLive || entry.BodyInvalid || len(opened) == 0 || proto.Unmarshal(opened, body) != nil {
				return false, errors.New("a Coverage entry of the run's does not read")
			}
			for _, value := range private {
				if strings.Contains(string(opened), value) {
					return false, fmt.Errorf("a Coverage entry holds %q", value)
				}
			}
			if newestSeq < header.GetSeq() {
				newest, newestSeq = body, header.GetSeq()
			}
		}
		return proto.Equal(newest.GetPrivate(), want), nil
	})
}
