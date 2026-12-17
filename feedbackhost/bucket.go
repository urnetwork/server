// The attachment bucket belongs to the feedback process alone. Production opens the service's own
// file cluster. With no configuration, message handling continues and uploads stay unavailable.
package main

import (
	"context"
	"crypto/sha256"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/feedback"
)

// A single bucket for support-1. The content type lives in the attachment row. No original file name,
// message text or other object metadata is sent with the bytes. Safe for concurrent use.
type hostBucket struct {
	cluster sidecar.BlobCluster
}

// Open only the dedicated service configuration. Operations supplies the bucket and owns its lifetime.
func openHostBucket(ctx context.Context) (feedback.FeedbackBlobs, func()) {
	clusters, err := server.LoadFileClusters(ctx, hostService, nil)
	if err != nil {
		return nil, nil
	}
	cluster, err := clusters.FirstCluster()
	if err != nil {
		clusters.Close()
		return nil, nil
	}
	return &hostBucket{cluster: cluster}, clusters.Close
}

// The service allocates a unique key for every attempt. A collision must never replace committed bytes.
func (self *hostBucket) Put(ctx context.Context, key string, data []byte, contentType string) error {
	checksum := sha256.Sum256(data)
	_, err := self.cluster.PutIfNoneMatch(ctx, key, data, &sidecar.BlobPutOptions{Sha256: checksum[:]})
	return err
}

// The cluster treats a missing key as success, including when the previous receipt was lost.
func (self *hostBucket) Delete(ctx context.Context, key string) error {
	return self.cluster.Delete(ctx, key)
}
