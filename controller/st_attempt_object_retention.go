// The attempt objects the validators upload (startifact.AttemptObjectKey:
// metadata, records and proofs) are deleted about 30 days after their
// settlement's approval window (owner decision 51, 2026-12-12: "Sign-in,
// 30-day delete"), through the code-owned bucket lifecycle that
// ApplyBlobRetention sets.
package controller

import (
	"path"
	"time"

	"github.com/urnetwork/server"
)

// The production settlement epoch: 50,400 blocks of 12 seconds (sn
// deploy/mainnet/policy-v1.yml, production_cadence).
const stAttemptObjectEpochDuration = 7 * 24 * time.Hour

// How long an attempt object is kept after its upload. An epoch's root may be
// approved until the end of the next epoch (STSettlement2.approveDistribution
// refuses from epochEndBlock(epoch + 1)), and an epoch's objects are uploaded
// from its start, so 30 days past two epochs from the upload is at least 30
// days past the approval window: 44 days with 7-day epochs, and an object
// uploaded at its epoch's end goes 37 days after the window. The lifecycle
// counts from the first upload, which a repeated upload keeps (PutIfAbsent).
const stAttemptObjectRetention = 30*24*time.Hour + 2*stAttemptObjectEpochDuration

// The bucket is versioned, so the versions an expiry leaves behind go a day
// later, and the bytes are reclaimed.
const stAttemptObjectNoncurrentTtl = 24 * time.Hour

// The attempt objects' retention in the store they are uploaded to
// (server.LoadBlobStore), which ApplyBlobRetention applies with the store's
// other code-owned rules. Only a process with the st subsystem configured
// serves and stages them, so only it sets the rule, and only once st.yml
// attempt_object_expiry is on: until the validators' release stops re-reading
// every closed epoch's objects at each restart, deleting one stalls them.
func stAttemptObjectLifecycleRules(store server.BlobStore) []server.BlobLifecycleRule {
	cfg := stConfig()
	if store == nil || cfg == nil || !cfg.Enabled || !cfg.AttemptObjectsExpire {
		return nil
	}
	return []server.BlobLifecycleRule{{
		KeyPrefix:     path.Join(store.Prefix(), "st", "v2", "attempt") + "/",
		TTL:           stAttemptObjectRetention,
		NoncurrentTTL: stAttemptObjectNoncurrentTtl,
	}}
}
