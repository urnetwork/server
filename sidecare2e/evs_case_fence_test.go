//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// Evs's evacuation in a case that steps the clock of the worker's jobs alone, days ahead of the evs that serves its devices.

package sidecare2e

import (
	"context"
	"fmt"
	"strings"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
)

// Raises again, at evs's own time, each fence that a run on a case's clock left ahead of it. A run fences the ref of a
// record it can't tell the end of, such as a push that lost its ref to another device's and was then refused. A fence
// ends every push that came before it (DESIGN 11.8), and by evs's clock that is each one until the case's day: the ref
// would take none for the rest of the case. A fleet has one time, where the next try of a push comes after the fence.
// The pushes that the run judged came before now too, so the fence raised here ends them as the first did.
func (self *evsConcurrencyWorker) fenceNow(ctx context.Context, result *evsservice.EvacuationResult) error {
	if result == nil || result.FenceCount == 0 {
		return nil
	}
	cluster, err := self.host.Blobs.Cluster(result.ClusterId)
	if err != nil {
		return err
	}
	settings := evsservice.DefaultEvsSettings()
	settings.InstanceFormat = sidecar.EvsRepoFormat2
	clock := self.host.ClockOrReal()
	heads := evsservice.NewHeadStore(clock, self.host.ClockCheck, nil, settings, sidecar.NewNoopLogger())
	const prefix = "head/"
	for after := ""; ; {
		objects, more, err := cluster.List(ctx, prefix, after, 1000)
		if err != nil {
			return err
		}
		for _, object := range objects {
			repoText, refText, _ := strings.Cut(strings.TrimPrefix(object.Key, prefix), "/")
			repoId, repoErr := sidecar.ParseId(repoText)
			refId, refErr := sidecar.ParseId(refText)
			if repoErr != nil || refErr != nil {
				// a key of the prefix that names no ref's head
				continue
			}
			head, err := heads.ReadCluster(ctx, cluster, repoId, refId)
			if err != nil {
				return err
			}
			if head.Head.GetFenceMs() <= clock.Now().UnixMilli() {
				continue
			}
			if _, err := heads.RaiseFence(ctx, cluster, repoId, refId); err != nil {
				return fmt.Errorf("the fence of a run on the case's clock: %w", err)
			}
		}
		if !more || len(objects) == 0 {
			return nil
		}
		after = objects[len(objects)-1].Key
	}
}
