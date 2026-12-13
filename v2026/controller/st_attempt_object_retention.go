// The attempt objects the validators upload (startifact.AttemptObjectKey:
// metadata, records and proofs) are deleted once their epoch's claim window
// has closed (owner decisions 51 and 55, 2026-12-12: "Sign-in, 30-day
// delete", then "Fix validators, 63-day delete"), through the code-owned
// bucket lifecycle that ApplyBlobRetention sets.
package controller

import (
	"path"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The production settlement epoch: 50,400 blocks of 12 seconds (sn
// deploy/mainnet/policy-v1.yml, production_cadence).
const stAttemptObjectEpochDuration = 7 * 24 * time.Hour

// An epoch's root finalizes 14,400 blocks, 48 hours, after the epoch ends
// (finalize_offset_blocks).
const stAttemptObjectFinalizeOffset = 48 * time.Hour

// Claims stay open 8 epochs plus 1 epoch of grace after the root finalizes
// (claim_ttl_epochs, claim_grace_epochs): the 63-day claim window that
// SIGNALS.md §22.8 asks the evidence's retention to cover.
const stAttemptObjectClaimEpochs = 8 + 1

// How long an attempt object is kept after its upload: through its epoch's
// claim window. An epoch's objects are uploaded from its start, so an
// object outlives the window when it is kept one epoch, the finalize offset
// and the claim window: 72 days with 7-day epochs. One uploaded at its
// epoch's end goes 7 days after the window, and every object goes well past
// its approval window, which closes at the end of the next epoch
// (STSettlement2.approveDistribution). The lifecycle counts from the first
// upload, which a repeated upload keeps (PutIfAbsent).
const stAttemptObjectRetention = stAttemptObjectEpochDuration + stAttemptObjectFinalizeOffset + stAttemptObjectClaimEpochs*stAttemptObjectEpochDuration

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
