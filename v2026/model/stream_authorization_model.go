package model

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
	"time"
)

// The text is built without fmt: every stream authorization builds it, and
// fmt boxed the id and ran its printer for it (CPUOPT7.md §12).
func streamAuthorityKey(streamId server.Id, suffix string) string {
	return "{sa_" + streamId.String() + "}" + suffix
}

type streamEndpointAuthorization struct {
	ClientId   server.Id `json:"client_id"`
	Generation server.Id `json:"generation"`
}
type streamAuthorizationBinding struct {
	Generation server.Id                     `json:"generation"`
	Endpoints  []streamEndpointAuthorization `json:"endpoints"`
	Legacy     bool                          `json:"legacy"`
}
type StreamAuthorization struct {
	Generation         server.Id
	LeaseMillis        uint32
	DeadlineUnixMillis int64
	Allowed            bool
	Legacy             bool
	HasIntermediaries  bool
	Outcome            StreamAuthorizationOutcome
}

// What one read of a stream's permission found. The read looks at three Redis
// records: the participants (p), the binding of their connections (b) and the
// fence (r), which closes the binding for good.
type StreamAuthorizationOutcome uint8

const (
	// The read failed, so it says nothing about the stream.
	StreamAuthorizationOutcomeError StreamAuthorizationOutcome = iota
	// None of the three records is stored.
	StreamAuthorizationOutcomeMissing
	// Participants, but no binding and no fence: they cannot be bound now.
	StreamAuthorizationOutcomeNotBound
	// The fence is set: this read found it or set it. The answer is final while
	// the stream keeps its id:
	//   - A fenced stream is never bound again (the bind script).
	//   - No code deletes a fence.
	//   - A fence ends no earlier than the records it closes. The withdrawal
	//     gives it the longest of their lifetimes, and at least 8 hours
	//     (retireStreamAuthorization). The stream's own end gives it 8 hours
	//     and deletes the participants (removeFromStreams). A publication that
	//     lengthens the others lengthens it too (storeStreamParticipantsUntil).
	// So when the fence is gone, nothing of the stream is left.
	//
	// Only a fence that Redis loses early changes that. A later read may then
	// allow the stream again, and a reader that remembers this answer keeps
	// refusing it. That is the safer answer: a lost authority ends the
	// permission for good.
	StreamAuthorizationOutcomeWithdrawn
	// The binding holds and the stream is allowed.
	StreamAuthorizationOutcomeLive
)

// The stream's stable participant set is published before any StreamOpen. All
// resident owners read the same immutable binding through migrations.
func storeStreamParticipants(ctx context.Context, streamId server.Id, key streamKey) error {
	return storeStreamParticipantsUntil(ctx, streamId, key, server.NowUtc().Add(8*time.Hour).UnixMilli())
}

// A repair carries the membership's absolute Redis horizon across pool/slot
// boundaries. Expired work cannot publish authority, and older repairs cannot
// shorten a newer contract's already-published participant lifetime.
func storeStreamParticipantsUntil(ctx context.Context, streamId server.Id, key streamKey, deadlineMillis int64) error {
	ids := []server.Id{}
	for id := range key.Edges() {
		ids = append(ids, id)
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	return server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
		published, err := r.Eval(ctx, `
			local clock = redis.call('TIME')
			local now = clock[1] * 1000 + math.floor(clock[2] / 1000)
			local deadline = tonumber(ARGV[2])
			if deadline <= now then return 0 end
			local remaining = redis.call('PTTL', KEYS[1])
			if remaining > 0 then deadline = math.max(deadline, now + remaining) end
			redis.call('SET', KEYS[1], ARGV[1])
			redis.call('PEXPIREAT', KEYS[1], deadline)
			-- Membership, its original binding and an existing retirement fence share one slot.
			for i = 2, 3 do
				local ttl = redis.call('PTTL', KEYS[i])
				if ttl >= 0 and now + ttl < deadline then
					redis.call('PEXPIREAT', KEYS[i], deadline)
				end
			end
			return 1
		`, []string{streamAuthorityKey(streamId, "p"), streamAuthorityKey(streamId, "b"), streamAuthorityKey(streamId, "r")}, encoded, deadlineMillis).Int()
		if err != nil {
			return err
		}
		if published != 1 {
			return errors.New("stream membership expired before participant publication")
		}
		return nil
	})
}

// Grants arrive only on platform control. Losing either endpoint authority
// retires this binding permanently; a newer login cannot renew the old stream.
// A grant runs session.AuthorizationLeaseDuration from now, and never past an
// endpoint credential's horizon (session.ConnectionAuthority.CapGrantDeadline).
func AuthorizeStream(ctx context.Context, streamId server.Id, now time.Time) (result StreamAuthorization, err error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	defer func() {
		if err != nil {
			result.Outcome = StreamAuthorizationOutcomeError
		}
	}()
	var raw, participants string
	var retired bool
	err = server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
		values, err := r.MGet(ctx, streamAuthorityKey(streamId, "b"), streamAuthorityKey(streamId, "p"), streamAuthorityKey(streamId, "r")).Result()
		if err != nil {
			return err
		}
		if values[0] != nil {
			raw = values[0].(string)
		}
		if values[1] != nil {
			participants = values[1].(string)
		}
		retired = values[2] != nil
		return nil
	})
	if err != nil {
		return
	}
	// what a refusal found, unless a step below finds more
	switch {
	case retired:
		result.Outcome = StreamAuthorizationOutcomeWithdrawn
	case raw == "" && participants == "":
		result.Outcome = StreamAuthorizationOutcomeMissing
	default:
		result.Outcome = StreamAuthorizationOutcomeNotBound
	}
	if raw == "" && participants == "" {
		return
	}
	binding := streamAuthorizationBinding{}
	if raw != "" {
		if err = json.Unmarshal([]byte(raw), &binding); err != nil {
			return
		}
		result.Generation = binding.Generation
		if retired {
			return
		}
	}
	if raw == "" {
		var ids []server.Id
		if err = json.Unmarshal([]byte(participants), &ids); err != nil {
			return
		}
		if len(ids) < 2 || len(ids) > 64 {
			return
		}
		binding.Generation = server.NewId()
		legacy := false
		tagged := false
		for _, id := range ids {
			authority, readErr := session.ReadConnectionAuthority(ctx, id, nil, now)
			if readErr != nil {
				return result, readErr
			}
			if authority == nil {
				return
			}
			legacy = legacy || authority.LeaseVersion < 1
			tagged = tagged || authority.SessionId != nil
			binding.Endpoints = append(binding.Endpoints, streamEndpointAuthorization{id, authority.Generation})
		}
		if legacy && tagged {
			return
		}
		binding.Legacy = legacy
		encoded, _ := json.Marshal(binding)
		err = server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
			var err error
			raw, err = r.Eval(ctx, `
				if redis.call('EXISTS', KEYS[3]) == 1 then return '' end
				local ttl = redis.call('PTTL', KEYS[2])
				if ttl < 0 then return '' end
				redis.call('SET', KEYS[1], ARGV[1], 'NX', 'PX', math.max(28800000, ttl))
				return redis.call('GET', KEYS[1])
			`, []string{streamAuthorityKey(streamId, "b"), streamAuthorityKey(streamId, "p"), streamAuthorityKey(streamId, "r")}, string(encoded)).Text()
			return err
		})
		if err != nil || raw == "" {
			return
		}
		if err = json.Unmarshal([]byte(raw), &binding); err != nil {
			return
		}
	}
	result.Generation = binding.Generation
	result.Legacy = binding.Legacy
	if participants == "" {
		return retireStreamAuthorization(ctx, streamId, result)
	}
	deadlineMillis := now.Add(session.AuthorizationLeaseDuration).UnixMilli()
	for _, endpoint := range binding.Endpoints {
		authority, readErr := session.ReadConnectionAuthority(ctx, endpoint.ClientId, &endpoint.Generation, now)
		if readErr != nil {
			return result, readErr
		}
		if authority == nil {
			return retireStreamAuthorization(ctx, streamId, result)
		}
		if !binding.Legacy && authority.LeaseVersion < 1 {
			return retireStreamAuthorization(ctx, streamId, result)
		}
		deadlineMillis = authority.CapGrantDeadline(deadlineMillis)
	}
	result.Allowed = true
	result.Outcome = StreamAuthorizationOutcomeLive
	result.HasIntermediaries = len(binding.Endpoints) > 2
	if !binding.Legacy {
		// at least a millisecond: a read answers only before every horizon
		result.LeaseMillis = uint32(deadlineMillis - now.UnixMilli())
		result.DeadlineUnixMillis = deadlineMillis
	}
	return
}
func retireStreamAuthorization(ctx context.Context, streamId server.Id, result StreamAuthorization) (StreamAuthorization, error) {
	result.Allowed = false
	result.Outcome = StreamAuthorizationOutcomeWithdrawn
	err := server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
		return r.Eval(ctx, `
			local ttl = math.max(28800000, redis.call('PTTL', KEYS[1]), redis.call('PTTL', KEYS[2]), redis.call('PTTL', KEYS[3]))
			return redis.call('SET', KEYS[3], 1, 'PX', ttl)
		`, []string{streamAuthorityKey(streamId, "b"), streamAuthorityKey(streamId, "p"), streamAuthorityKey(streamId, "r")}).Err()
	})
	return result, err
}
