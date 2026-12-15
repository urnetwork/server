package model

// What POST /sidecar/hint reads, counts and writes (D-PROTO-24, §6.8's Local stores; owner decision 816): a Community
// store's holder asks api to hint the subscribers whose lease is live and whose hints stream to it is closed, a phone
// whose app sleeps among them, with the content-free evs:<repo_id> hint hosted evs would send.
//
//	targets  each named sidecar's current client, the client of its newest binding generation, while its identity
//	         is active and of the caller's network and that client is one of the network's active clients
//	         (sidecar_identity_binding, sidecar_identity, network_client): one query a call, which reads no
//	         projection row (§8.10). A sidecar absent from the answer is no client of the caller's network
//	rate     the items a network's callers ask for, SidecarHintRateSettings.ItemsPerWindow (600) a Window (a
//	         minute), counted all or none by one script on {sq_<network_id>}rate:sidecar_hint_items, in api-13's
//	         family and its form, "<window index>:<used>", living KeyTtl (48 h) past its last write. A call past
//	         the limit counts nothing and learns how long its window still runs. Redis not answering is an error,
//	         never a pass: a hint is written to the same Redis, and a route that could not count asks for nothing
//	hint     §6.8's script on the target's {scp_<C>} and then §18.7's enqueue for the evs wake class, through api's
//	         one waking writer, as an owning service runs them: the topic, the version and EVS_HEAD_CHANGED, no hint
//	         bytes, so api holds no ref, chain or push id
//
// The window turns on the caller's clock, as the family's other rates do. Nothing here logs a sidecar, a client or a
// repo id (I-13).

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
)

// POST /sidecar/hint's rate, every limit a setting (QD-702).
type SidecarHintRateSettings struct {
	// 600: the items a network's callers may ask for in one Window (D-PROTO-24). Must be positive.
	ItemsPerWindow int64
	// 1 min: the rate's window, turning on the minute. Must be positive.
	Window time.Duration
	// 48 h: how long the counter lives past its last write, as every {sq_} key does (§2.8's api-13).
	KeyTtl time.Duration
	// 1 s: how long one count waits for Redis before it answers an error.
	RedisTimeout time.Duration
}

func DefaultSidecarHintRateSettings() *SidecarHintRateSettings {
	return &SidecarHintRateSettings{
		ItemsPerWindow: 600,
		Window:         1 * time.Minute,
		KeyTtl:         48 * time.Hour,
		RedisTimeout:   1 * time.Second,
	}
}

var (
	// A hint POST /sidecar/hint does not take: a topic that is no evs:<repo_id>, or version 0.
	ErrSidecarHintEvs = errors.New("sidecar hint: an evs:<repo_id> topic and a version above 0 only")
	// Settings or a count the rate cannot run with.
	ErrSidecarHintRate = errors.New("sidecar hint: the rate cannot count that")
)

// {sq_<network_id>}rate:sidecar_hint_items
func sidecarHintRateKey(networkId server.Id) string {
	return fmt.Sprintf("{sq_%s}rate:sidecar_hint_items", networkId)
}

// KEYS[1] is the network's counter; ARGV[1] the window's index, ARGV[2] the items to count, ARGV[3] the limit and
// ARGV[4] the key's ttl in ms. Counts all of the items or none. Returns {counted, the items used in the window
// after}. A past counter or one in no form this writes counts as none used. An out-of-order caller cannot roll a
// later window back.
var sidecarHintRateScript = redis.NewScript(`
local used = 0
local held = redis.call('GET', KEYS[1])
if held then
	local window, value = string.match(held, '^(%-?%d+):(%d+)$')
	if window then
		if tonumber(ARGV[1]) < tonumber(window) then
			return {0, tonumber(value)}
		end
		if window == ARGV[1] then
			used = tonumber(value)
		end
	end
end
local count = tonumber(ARGV[2])
if tonumber(ARGV[3]) < used + count then
	return {0, used}
end
redis.call('SET', KEYS[1], ARGV[1] .. ':' .. string.format('%d', used + count), 'PX', ARGV[4])
return {1, used + count}
`)

// Counts itemCount items of networkId's against its rate at now. retryAfterMs is 0 when they were counted; otherwise
// nothing was, and it says how long until the caller's next window, at least 1. An error is Redis not answering, or settings
// or a count the rate cannot run with: nothing is known to be counted then, and the caller asks for nothing.
func CountSidecarHintItems(ctx context.Context, networkId server.Id, itemCount int, now time.Time, settings *SidecarHintRateSettings) (retryAfterMs uint32, returnErr error) {
	if settings == nil {
		settings = DefaultSidecarHintRateSettings()
	}
	windowMs := settings.Window.Milliseconds()
	if networkId == (server.Id{}) || itemCount <= 0 || settings.ItemsPerWindow <= 0 || windowMs <= 0 || settings.KeyTtl < settings.Window || settings.RedisTimeout <= 0 {
		return 0, ErrSidecarHintRate
	}
	nowMs := now.UnixMilli()
	if nowMs < 0 {
		return 0, ErrSidecarHintRate
	}
	window := nowMs / windowMs
	boundedCtx, cancel := context.WithTimeout(ctx, settings.RedisTimeout)
	defer cancel()
	var values []int64
	err := server.RedisWithDeadline(boundedCtx, func(client server.RedisClient) error {
		var err error
		values, err = sidecarHintRateScript.Run(
			boundedCtx,
			client,
			[]string{sidecarHintRateKey(networkId)},
			window,
			itemCount,
			settings.ItemsPerWindow,
			settings.KeyTtl.Milliseconds(),
		).Int64Slice()
		return err
	}, server.OptRedisNoPreflight())
	if err != nil {
		return 0, fmt.Errorf("sidecar hint: the rate: %w", err)
	}
	if len(values) != 2 {
		return 0, fmt.Errorf("sidecar hint: the rate answered %d values", len(values))
	}
	if values[0] == 1 {
		return 0, nil
	}
	return uint32(max(1, (window+1)*windowMs-nowMs)), nil
}

// The items networkId's callers have asked for in now's window, for a test and an operator's read.
func GetSidecarHintItemCount(ctx context.Context, networkId server.Id, now time.Time, settings *SidecarHintRateSettings) (itemCount int64, returnErr error) {
	if settings == nil {
		settings = DefaultSidecarHintRateSettings()
	}
	windowMs := settings.Window.Milliseconds()
	if windowMs <= 0 || settings.RedisTimeout <= 0 {
		return 0, ErrSidecarHintRate
	}
	boundedCtx, cancel := context.WithTimeout(ctx, settings.RedisTimeout)
	defer cancel()
	var held string
	err := server.RedisWithDeadline(boundedCtx, func(client server.RedisClient) error {
		var err error
		held, err = client.Get(boundedCtx, sidecarHintRateKey(networkId)).Result()
		if errors.Is(err, redis.Nil) {
			held, err = "", nil
		}
		return err
	}, server.OptRedisNoPreflight())
	if err != nil {
		return 0, fmt.Errorf("sidecar hint: the rate: %w", err)
	}
	var window, used int64
	if _, err := fmt.Sscanf(held, "%d:%d", &window, &used); err != nil || window != now.UnixMilli()/windowMs {
		return 0, nil
	}
	return used, nil
}

// Each of sidecarIds' current client in networkId: the client of the sidecar's newest binding generation, while its
// identity is active and networkId's and that client is an active client of networkId. A sidecar of another network,
// a revoked one, one whose newest client was removed and one api never bound are absent alike, so a caller learns
// nothing of another network's sidecars. One query for the whole list, which the caller bounds (the route takes 64).
// ErrSidecarIdentityClientsUnlinked without MG1; any other error is the store's.
func GetSidecarHintTargetClients(ctx context.Context, networkId server.Id, sidecarIds []server.Id) (clientIds map[server.Id]server.Id, returnErr error) {
	clientIds = map[server.Id]server.Id{}
	if len(sidecarIds) == 0 {
		return clientIds, nil
	}
	if !server.SidecarMg1Linked() {
		return nil, ErrSidecarIdentityClientsUnlinked
	}
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT newest.sidecar_id, newest.client_id
					FROM (
						SELECT DISTINCT ON (sidecar_identity_binding.sidecar_id)
							sidecar_identity_binding.sidecar_id,
							sidecar_identity_binding.client_id
						FROM sidecar_identity_binding
						INNER JOIN sidecar_identity ON sidecar_identity.sidecar_id = sidecar_identity_binding.sidecar_id
						WHERE
							sidecar_identity_binding.sidecar_id = ANY($1) AND
							sidecar_identity.network_id = $2 AND
							sidecar_identity.status = $3
						ORDER BY sidecar_identity_binding.sidecar_id, sidecar_identity_binding.generation DESC
					) newest
					INNER JOIN network_client ON network_client.client_id = newest.client_id
					WHERE
						network_client.network_id = $2 AND
						network_client.active = true
				`,
				sidecarIds,
				networkId,
				SidecarIdentityStatusActive,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var sidecarId, clientId server.Id
					server.Raise(result.Scan(&sidecarId, &clientId))
					clientIds[sidecarId] = clientId
				}
			})
		})
	}, func(err error) {
		// the store's words, which name no id
		returnErr = fmt.Errorf("sidecar hint: the targets: %w", err)
	})
	if returnErr != nil {
		return nil, returnErr
	}
	return clientIds, nil
}

// Hints clientId of topic at version as an owning service would (the file header's hint): the script on its
// {scp_<C>}, then the wake queue's enqueue for the evs class while sidecar.yml's wake switch is on, which a token
// holder's push follows. ErrSidecarHintEvs for anything but an evs:<repo_id> topic in the form subscribers match and
// a version above 0. A lost hint is the subscriber's resync away, so an error is the caller's to answer, never to
// retry blindly: the script may have applied. Holds no PostgreSQL connection.
func SidecarHintEvs(ctx context.Context, clientId server.Id, topic string, version uint64) error {
	if !sidecar.ValidSidecarHintTopic(topic) || version == 0 {
		return ErrSidecarHintEvs
	}
	writer, err := sidecarHintWriter()
	if err != nil {
		return err
	}
	_, err = writer.HintClient(ctx, connect.Id(clientId), &sidecar.ClientHint{
		Topic:   topic,
		Version: version,
		Kind:    uint32(protocol.MessageType_EVS_HEAD_CHANGED),
	})
	return err
}
