// Connection authority is short lived. Stream grants bind immutable endpoint
// generations and never borrow a later login's authority for an old stream,
// and no grant runs past an endpoint credential's horizon.
package session

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
)

type ConnectionAuthority struct {
	ClientId     server.Id  `json:"client_id"`
	Generation   server.Id  `json:"generation"`
	NetworkId    server.Id  `json:"network_id"`
	SessionId    *server.Id `json:"session_id"`
	LeaseVersion uint32     `json:"lease_version"`
	Deadline     int64      `json:"deadline"`
	// The connection credential's horizon in unix milliseconds, where its
	// lease stops renewing the authority and retires it; 0 for a credential
	// without one. Every publication carries it, and no stream grant that
	// depends on the authority runs past it (CapGrantDeadline).
	Horizon int64 `json:"horizon,omitempty"`
}

// The latest a grant minted under this authority may run, given the deadline
// it would otherwise have: never past the credential's horizon. A deadline
// that ends with the authority's renewal instead would lapse healthy streams:
// the authority renews every AuthorizationRecheckInterval to
// AuthorizationLeaseDuration ahead, while a grant is republished every 30 s
// and its receiver ends it a clock margin of 30 s early.
func (self *ConnectionAuthority) CapGrantDeadline(deadlineMillis int64) int64 {
	if 0 < self.Horizon && self.Horizon < deadlineMillis {
		return self.Horizon
	}
	return deadlineMillis
}

// The authorities by deadline (z) and each authority by generation (h).
func connectionAuthorityKeys(clientId server.Id) []string {
	prefix := fmt.Sprintf("{ca_%s}", clientId)
	return []string{prefix + "z", prefix + "h"}
}

// With the generations retired within connectionAuthorityRetiredHold (r),
// which the publication and the retirement also use.
func connectionAuthorityWriteKeys(clientId server.Id) []string {
	prefix := fmt.Sprintf("{ca_%s}", clientId)
	return []string{prefix + "z", prefix + "h", prefix + "r"}
}

// A retired generation is never published again. A publication its lease
// computed before the retirement can still reach Redis after it (a renewal on
// its way when the transport ended); it carries a deadline at most
// AuthorizationLeaseDuration past the retirement, and the retirement is kept
// that long, with a minute for the clocks of different hosts.
const connectionAuthorityRetiredHold = AuthorizationLeaseDuration + time.Minute

var connectionAuthorityPublishScript = server.NewRedisScript("connection_authority_publish", `
local now=tonumber(ARGV[1]);local deadline=tonumber(ARGV[3])
if redis.call('ZSCORE',KEYS[3],ARGV[2]) then return 0 end
local old=redis.call('ZRANGEBYSCORE',KEYS[1],'-inf',now)
for _,id in ipairs(old) do redis.call('HDEL',KEYS[2],id) end
redis.call('ZREMRANGEBYSCORE',KEYS[1],'-inf',now)
if deadline<=now then return 0 end
redis.call('ZADD',KEYS[1],deadline,ARGV[2]);redis.call('HSET',KEYS[2],ARGV[2],ARGV[4])
local top=redis.call('ZREVRANGE',KEYS[1],0,0,'WITHSCORES');for i=1,2 do redis.call('PEXPIREAT',KEYS[i],tonumber(top[2])+300000) end
return 1
`)

// horizon is the credential's horizon (ConnectionAuthority.Horizon), zero for
// none; deadline is never past it.
func PublishConnectionAuthority(ctx context.Context, credential *ByJwt, generation server.Id, version uint32, deadline time.Time, horizon time.Time) error {
	if credential.ClientId == nil {
		return sessionError("invalid_request")
	}
	value := ConnectionAuthority{ClientId: *credential.ClientId, Generation: generation, NetworkId: credential.NetworkId, SessionId: credential.SessionId, LeaseVersion: version, Deadline: deadline.UnixMilli()}
	if !horizon.IsZero() {
		value.Horizon = horizon.UnixMilli()
	}
	encoded, _ := json.Marshal(value)
	return server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
		return publishConnectionAuthority(ctx, r, value, encoded, server.NowUtc())
	})
}

// Sends the publication through r by the script's digest (EVALSHA), and the
// text only when r's node does not hold the script yet (server.RedisScript).
func publishConnectionAuthority(ctx context.Context, r redis.Scripter, value ConnectionAuthority, encoded []byte, now time.Time) error {
	return connectionAuthorityPublishScript.Run(ctx, r, connectionAuthorityWriteKeys(value.ClientId), now.UnixMilli(), value.Generation.String(), value.Deadline, string(encoded)).Err()
}

var connectionAuthorityRetireScript = server.NewRedisScript("connection_authority_retire", `
local now=tonumber(ARGV[2])
redis.call('ZREM',KEYS[1],ARGV[1]);redis.call('HDEL',KEYS[2],ARGV[1])
redis.call('ZREMRANGEBYSCORE',KEYS[3],'-inf',now)
redis.call('ZADD',KEYS[3],tonumber(ARGV[3]),ARGV[1])
local top=redis.call('ZREVRANGE',KEYS[3],0,0,'WITHSCORES');redis.call('PEXPIREAT',KEYS[3],tonumber(top[2]))
return 1
`)

// Retires the generation for good: a later publication of it publishes
// nothing (connectionAuthorityRetiredHold). An admitted connection's lease
// retires its authority when it closes (StartConnectionAuthorizationLease).
func RetireConnectionAuthority(ctx context.Context, clientId, generation server.Id) error {
	now := server.NowUtc()
	return server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
		return retireConnectionAuthority(ctx, r, clientId, generation, now)
	})
}

// Sends the retirement through r by the script's digest, as
// publishConnectionAuthority.
func retireConnectionAuthority(ctx context.Context, r redis.Scripter, clientId server.Id, generation server.Id, now time.Time) error {
	return connectionAuthorityRetireScript.Run(ctx, r, connectionAuthorityWriteKeys(clientId), generation.String(), now.UnixMilli(), now.Add(connectionAuthorityRetiredHold).UnixMilli()).Err()
}

// The authority of the generation (ARGV[1]), or with no generation (an empty
// ARGV[1]) the client's latest unexpired one at ARGV[2]; empty when none.
var connectionAuthorityReadScript = server.NewRedisScript("connection_authority_read", `local id=ARGV[1];if id=='' then local top=redis.call('ZREVRANGEBYSCORE',KEYS[1],'+inf','('..ARGV[2],'LIMIT',0,1);id=top[1] or '' end;return redis.call('HGET',KEYS[2],id) or ''`)

// With a generation, only that original endpoint may renew an existing grant.
func ReadConnectionAuthority(ctx context.Context, clientId server.Id, generation *server.Id, now time.Time) (*ConnectionAuthority, error) {
	var raw string
	err := server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
		var err error
		raw, err = readConnectionAuthority(ctx, r, clientId, generation, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return parseConnectionAuthority(raw, clientId, now)
}

// Reads the raw authority through r by the script's digest, as
// publishConnectionAuthority: empty when there is none.
func readConnectionAuthority(ctx context.Context, r redis.Scripter, clientId server.Id, generation *server.Id, now time.Time) (string, error) {
	gen := ""
	if generation != nil {
		gen = generation.String()
	}
	return connectionAuthorityReadScript.Run(ctx, r, connectionAuthorityKeys(clientId), gen, now.UnixMilli()).Text()
}

// The authority raw holds for clientId at now, or nil when it holds none, it
// names another client, or it ended.
func parseConnectionAuthority(raw string, clientId server.Id, now time.Time) (*ConnectionAuthority, error) {
	if raw == "" {
		return nil, nil
	}
	var value ConnectionAuthority
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return nil, err
	}
	if value.ClientId != clientId || value.Deadline <= now.UnixMilli() {
		return nil, nil
	}
	if 0 < value.Horizon && value.Horizon <= now.UnixMilli() {
		// past the credential's horizon there is no authority
		return nil, nil
	}
	return &value, nil
}
