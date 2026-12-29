//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

// The clusters as a worker's job takes them that runs on a case's clock, days ahead of evs, which keeps real time.
//
// Evacuation raises a ref's fence for a record of a push that never committed, and the head says when (DESIGN §11.8's
// fence row): a push that reached evs before then ends 503, its outcome unknown. The worker and evs share one clock on a
// site, so a push that comes after the fence passes. A fence said on a case's clock lies weeks after everything evs is
// sent, and so no device could write to that ref again: whether a case met it hung on which device's push had lost a race
// before the clock moved. These clusters say each fence at the time evs has as it is written.

import (
	"context"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
)

// store, whose metadata clusters say a head's fence at evs's time.
type worldFenceBlobs struct {
	sidecar.BlobStore
	// the time evs has, which is real time in every world
	clock sidecar.Clock
}

func newWorldFenceBlobs(store sidecar.BlobStore) *worldFenceBlobs {
	return &worldFenceBlobs{BlobStore: store, clock: sidecar.RealClock{}}
}

// See sidecar.BlobStore.
func (self *worldFenceBlobs) Cluster(clusterId string) (sidecar.BlobCluster, error) {
	return self.wrap(self.BlobStore.Cluster(clusterId))
}

// See sidecar.BlobStore.
func (self *worldFenceBlobs) FirstCluster() (sidecar.BlobCluster, error) {
	return self.wrap(self.BlobStore.FirstCluster())
}

// The cluster with its heads' fences at evs's time.
func (self *worldFenceBlobs) wrap(cluster sidecar.BlobCluster, err error) (sidecar.BlobCluster, error) {
	if err != nil {
		return nil, err
	}
	return &worldFenceCluster{BlobCluster: cluster, clock: self.clock}, nil
}

// One cluster of worldFenceBlobs.
type worldFenceCluster struct {
	sidecar.BlobCluster
	clock sidecar.Clock
}

// See sidecar.BlobCluster.
func (self *worldFenceCluster) PutIfNoneMatch(ctx context.Context, key string, body []byte, options *sidecar.BlobPutOptions) (string, error) {
	body, err := self.fencedAtEvsTime(key, body)
	if err != nil {
		return "", err
	}
	return self.BlobCluster.PutIfNoneMatch(ctx, key, body, options)
}

// See sidecar.BlobCluster.
func (self *worldFenceCluster) PutIfMatch(ctx context.Context, key string, etag string, body []byte, options *sidecar.BlobPutOptions) (string, error) {
	body, err := self.fencedAtEvsTime(key, body)
	if err != nil {
		return "", err
	}
	return self.BlobCluster.PutIfMatch(ctx, key, etag, body, options)
}

// body as it is, unless it is a head whose fence was raised at a time evs has yet to reach: then that head with the fence
// raised now.
func (self *worldFenceCluster) fencedAtEvsTime(key string, body []byte) ([]byte, error) {
	// the families' prefix as evs spells it: a head's key without its repo and ref
	headKeyPrefix, _, _ := strings.Cut(evsservice.HeadKey(sidecar.Id{}, sidecar.Id{}), "/")
	if !strings.HasPrefix(key, headKeyPrefix+"/") {
		return body, nil
	}
	head := &protocol.EvsHead{}
	if err := proto.Unmarshal(body, head); err != nil {
		return nil, err
	}
	now := self.clock.Now().UnixMilli()
	if head.GetFenceMs() <= now {
		return body, nil
	}
	head.FenceMs = now
	return proto.MarshalOptions{Deterministic: true}.Marshal(head)
}

var _ sidecar.BlobStore = (*worldFenceBlobs)(nil)
