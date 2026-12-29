// Removal of old client-key registrations that no reader needs (owner
// 2026-12-08). Instead of moving a flat object to its sharded key, each
// source item's stored objects, at its flat and at its sharded key, are
// removed with no copy, through the same source, gates, pacing and checkpoint
// as the move.
//
// An object is removed only after it is read back and proves itself the
// item's evidence: exactly the object its HEAD reported, the exact canonical
// wrapper of a client-key registration (startifact.PrepareClientKeyEvidence:
// typed payload, domains), with a verified signature and content hash
// (startifact.VerifyEvidence) equal to the key's, created before the run's
// cutoff (Settings.RemoveCreatedBefore, at least Settings.RemoveMinimumAge
// old). An item with any object that fails a check keeps every object
// (refused), and an item with an object created at or after the cutoff keeps
// every object too (kept). The source names st_client_key_history's evidence
// only, so nothing but registrations is read for removal; the checks hold
// regardless.
//
// No reader depends on these objects. Validators receive a client's
// registrations inline from POST /sn/client-key/observation(s), read from
// PostgreSQL, and those routes create each missing object again before they
// answer (startifact.PublishClientKeyEvidence); an unchanged key's next
// registration does the same. GET /sn/evidence then serves it by hash again.
// A registration whose history PostgreSQL has deleted can no longer be named
// by any observation. RecreateRemoved checks the first path for a sample.
package evidencemove

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026/startifact"
)

// The layouts a removal records (Result.Removed).
const (
	removedLayoutFlat    = "flat"
	removedLayoutSharded = "sharded"
)

// One attempt at one item of a removal. Every stored object is read back and
// checked before any is removed. An object that vanishes between its HEAD and
// its read is a transient error, and the next attempt starts from fresh
// HEADs; layouts an earlier attempt removed stay recorded in state. A delete
// of a missing key succeeds, so a repeat is a no-op.
func (self *Mover) removeOne(ctx context.Context, item Item, state *attemptState) (Result, error) {
	keys, err := KeysFor(self.Prefix, item.Hash)
	if err != nil {
		// a malformed hash in the source can never be removed
		return Result{Hash: item.Hash, Outcome: OutcomeRefused, Reason: err.Error()}, nil
	}
	cursor := item.Cursor
	result := Result{Hash: keys.Hash, Cursor: &cursor}
	flat, sharded, err := self.statBoth(ctx, keys)
	if err != nil {
		return result, err
	}
	type storedObject struct {
		layout string
		info   ObjectInfo
	}
	storedObjects := []storedObject{}
	if flat != nil {
		storedObjects = append(storedObjects, storedObject{layout: removedLayoutFlat, info: *flat})
	}
	if sharded != nil {
		storedObjects = append(storedObjects, storedObject{layout: removedLayoutSharded, info: *sharded})
	}
	if len(storedObjects) == 0 {
		if 0 < len(state.removed) {
			// an earlier attempt removed every object before it failed
			result.Outcome = OutcomeRemoved
			result.Removed = slices.Clone(state.removed)
			return result, nil
		}
		result.Outcome = OutcomeAbsent
		return result, nil
	}
	result.Size, result.ETag = storedObjects[0].info.Size, storedObjects[0].info.ETag
	var createdAt time.Time
	for _, object := range storedObjects {
		refuse := func(format string, args ...any) (Result, error) {
			result.Outcome = OutcomeRefused
			result.Reason = "the " + object.layout + " object " + fmt.Sprintf(format, args...)
			return result, nil
		}
		if self.Settings.MaxObjectBytes < object.info.Size {
			return refuse("holds %d bytes, more than the bound of %d", object.info.Size, self.Settings.MaxObjectBytes)
		}
		if 0 < item.Size && object.info.Size != item.Size {
			return refuse("holds %d bytes and the source's evidence %d", object.info.Size, item.Size)
		}
		var data []byte
		var read ObjectInfo
		if err := self.timed(ctx, "read", func(ctx context.Context) (err error) {
			data, read, err = self.Store.Read(ctx, object.info.Key, object.info.Size)
			return
		}); err != nil {
			return result, err
		}
		created, reason := checkRemovableRegistration(keys.Hash, object.info, read, data)
		if reason != "" {
			return refuse("%s", reason)
		}
		if !created.Before(self.Settings.RemoveCreatedBefore) {
			result.Outcome = OutcomeKept
			result.CreatedAt = created.UTC().Format(time.RFC3339Nano)
			result.Reason = fmt.Sprintf("created at or after %s", self.Settings.RemoveCreatedBefore.UTC().Format(time.RFC3339))
			return result, nil
		}
		createdAt = created
	}
	result.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	if self.Settings.DryRun {
		result.Outcome = OutcomeWouldRemove
		for _, object := range storedObjects {
			result.Removed = append(result.Removed, object.layout)
		}
		return result, nil
	}
	for _, object := range storedObjects {
		if err := self.timed(ctx, "remove", func(ctx context.Context) error {
			return self.Store.Remove(ctx, object.info.Key)
		}); err != nil {
			return result, err
		}
		if !slices.Contains(state.removed, object.layout) {
			state.removed = append(state.removed, object.layout)
		}
	}
	result.Outcome = OutcomeRemoved
	result.Removed = slices.Clone(state.removed)
	return result, nil
}

// The creation time of data, read at a key of hash, or why it is not a
// registration a removal may take: exactly the object its HEAD reported
// (size, ETag and, for a single-part ETag, the bytes' MD5), a client-key
// registration's exact canonical wrapper whose signature and recomputed
// content hash verify, with the key's content hash and a parseable creation
// time.
func checkRemovableRegistration(hash string, headed ObjectInfo, read ObjectInfo, data []byte) (time.Time, string) {
	if int64(len(data)) != headed.Size || read.Size != headed.Size {
		return time.Time{}, fmt.Sprintf("holds %d bytes (%d read), and its HEAD reported %d", read.Size, len(data), headed.Size)
	}
	if !strings.EqualFold(read.ETag, headed.ETag) {
		return time.Time{}, fmt.Sprintf("changed its ETag from %q to %q", headed.ETag, read.ETag)
	}
	if plainMD5(headed.ETag) {
		sum := md5.Sum(data)
		if !strings.EqualFold(hex.EncodeToString(sum[:]), headed.ETag) {
			return time.Time{}, fmt.Sprintf("reads bytes whose MD5 %x is not its ETag %q", sum, headed.ETag)
		}
	}
	var envelope startifact.EvidenceEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return time.Time{}, fmt.Sprintf("is not an evidence envelope: %v", err)
	}
	// a registration of either schema (registration v2 has its own kind)
	if envelope.Kind != startifact.ClientKeyRegistrationEvidenceKind && envelope.Kind != startifact.ClientKeyRegistrationV2EvidenceKind {
		return time.Time{}, fmt.Sprintf("is %q evidence, not a client-key registration", envelope.Kind)
	}
	if !strings.EqualFold(envelope.ContentHash, "sha256:"+hash) {
		return time.Time{}, fmt.Sprintf("names content hash %s, not the key's sha256:%s", envelope.ContentHash, hash)
	}
	if err := startifact.VerifyEvidence(&envelope); err != nil {
		return time.Time{}, fmt.Sprintf("does not verify: %v", err)
	}
	if _, err := startifact.PrepareClientKeyEvidence(data, envelope.ContentHash); err != nil {
		return time.Time{}, fmt.Sprintf("is not a canonical client-key registration wrapper: %v", err)
	}
	createdAt, err := time.Parse(time.RFC3339Nano, envelope.CreatedAt)
	if err != nil {
		return time.Time{}, fmt.Sprintf("has a creation time %q that does not parse", envelope.CreatedAt)
	}
	return createdAt, ""
}
