package model

import (
	"context"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// the resident is a transport client that runs on the platform on behalf of a client
// there is at most one resident per client, which is self-nominated by any endpoint
// the nomination happens when the endpoint cannot communicate with the current resident

type NetworkClientResident struct {
	ClientId              server.Id `json:"client_id"`
	InstanceId            server.Id `json:"instance_id"`
	ResidentId            server.Id `json:"resident_id"`
	ResidentHost          string    `json:"resident_host"`
	ResidentService       string    `json:"resident_service"`
	ResidentBlock         string    `json:"resident_block"`
	ResidentInternalPorts []int     `json:"resident_internal_ports"`
}

// A `NetworkClientResident` record is gob, which is more compact than json, or
// the typed format (network_client_resident_codec.go). Readers read both.

// The text of the key without fmt: every resident lookup builds it, and fmt
// boxed the id and ran its printer for it (CPUOPT7.md §12).
func residentKey(clientId server.Id) string {
	return "ncr_" + clientId.String()
}

// The resident of a record in either format, nil for an empty one. A record
// that cannot be read is an error.
func loadResident(residentBytes []byte) (*NetworkClientResident, error) {
	if len(residentBytes) == 0 {
		return nil, nil
	}
	return decodeNetworkClientResident(residentBytes)
}

// Testing_ResidentRecord is a client's resident record as stored, in its
// format, for tests of the writers.
func Testing_ResidentRecord(ctx context.Context, clientId server.Id) []byte {
	var record []byte
	server.Redis(ctx, func(r server.RedisClient) {
		record, _ = r.Get(ctx, residentKey(clientId)).Bytes()
	})
	return record
}

// Puts back the expiry of a record that cannot be read, only while the key
// still holds the same bytes. ARGV[2] is the old expiry in Unix ms, or
// "persist" for none. A past expiry deletes the key, as it would have expired.
const residentRestoreExpiryScript = `
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
if ARGV[2] == 'persist' then return redis.call('PERSIST', KEYS[1]) end
return redis.call('PEXPIREAT', KEYS[1], ARGV[2])
`

// The resident record of a client. A positive ttl also renews a record that
// can be read, for the resident heartbeat (every `ExchangeResidentTtl / 4`).
//
// The renewal is one round trip: a MULTI of PEXPIRETIME and GETEX. It used to
// be a GET, then an EXPIRE of a record that could be read: two round trips
// (CPUOPT10 connect 7). GETEX renews any string it reads, so a record that is
// empty or cannot be read gets back its old expiry, read in the same MULTI.
// Every key is left as the GET then EXPIRE left it.
// GETEX needs Redis 6.2 and PEXPIRETIME Redis 7.0.
func GetResidentForClient(ctx context.Context, clientId server.Id, ttl time.Duration) (resident *NetworkClientResident) {
	server.Redis(ctx, func(r server.RedisClient) {
		key := residentKey(clientId)
		if ttl <= 0 {
			residentBytes, _ := r.Get(ctx, key).Bytes()
			resident, _ = loadResident(residentBytes)
			return
		}
		var expireTimeCmd *redis.Cmd
		var getCmd *redis.StringCmd
		r.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			expireTimeCmd = pipe.Do(ctx, "pexpiretime", key)
			getCmd = pipe.GetEx(ctx, key, residentRenewal(ttl))
			return nil
		})
		residentBytes, err := getCmd.Bytes()
		resident, _ = loadResident(residentBytes)
		if resident != nil || err != nil {
			return
		}
		// a string that is empty or cannot be read, which was never renewed
		expireTime, err := expireTimeCmd.Int64()
		var expireArg string
		switch {
		case err != nil || expireTime == -2:
			// not known; the MULTI read it with the value, so this is not expected
			if glog.V(1) {
				glog.Infof("[ncrm]resident expiry not restored err=%v expire_time=%d\n", err, expireTime)
			}
			return
		case expireTime == -1:
			expireArg = "persist"
		default:
			expireArg = strconv.FormatInt(expireTime, 10)
		}
		err = r.Eval(ctx, residentRestoreExpiryScript, []string{key}, residentBytes, expireArg).Err()
		if err != nil && glog.V(1) {
			glog.Infof("[ncrm]resident expiry not restored err=%v\n", err)
		}
	})
	return
}

// The renewal GETEX sends for ttl, the whole seconds that EXPIRE sent: go-redis
// sends a positive duration under a second as 1 s and truncates the rest.
// A whole number of seconds makes GetEx send EX, not PX.
func residentRenewal(ttl time.Duration) time.Duration {
	return max(time.Second, ttl.Truncate(time.Second))
}

func GetResidentForClientWithInstance(ctx context.Context, clientId server.Id, instanceId server.Id, ttl time.Duration) (resident *NetworkClientResident) {
	resident_ := GetResidentForClient(ctx, clientId, ttl)
	if resident_ != nil && resident_.InstanceId == instanceId {
		resident = resident_
	}
	return
}

// replace an existing resident with the given, or if there was already a replacement, return it.
// The nomination is written as gob, which every reader reads.
func NominateResident(
	ctx context.Context,
	residentIdToReplace *server.Id,
	nomination *NetworkClientResident,
	ttl time.Duration,
) (nominated bool) {
	return NominateResidentWithFormat(ctx, residentIdToReplace, nomination, ttl, NetworkClientResidentFormatGob)
}

// NominateResident with the nomination written in format. Connect chooses the
// format by its settings (connect/exchange_record_format.go). The record it
// replaces may be in either format: a replacement compares the exact bytes it
// read, so it replaces only the record it read, whatever its format.
func NominateResidentWithFormat(
	ctx context.Context,
	residentIdToReplace *server.Id,
	nomination *NetworkClientResident,
	ttl time.Duration,
	format NetworkClientResidentFormat,
) (nominated bool) {
	nominationBytes := encodeNetworkClientResident(format, nomination)

	server.Redis(ctx, func(r server.RedisClient) {
		key := residentKey(nomination.ClientId)
		cmd := r.Get(ctx, key)
		residentBytes, _ := cmd.Bytes()
		resident, _ := loadResident(residentBytes)
		var err error
		if resident == nil {
			if len(residentBytes) == 0 {
				cmd := r.SetNX(ctx, key, nominationBytes, ttl)
				nominated, err = cmd.Result()
			} else {
				// replacing a corrupt value
				cmd := server.RedisSetIfEqual(r, ctx, key, residentBytes, nominationBytes, ttl)
				nominated, err = cmd.Bool()
			}
		} else if residentIdToReplace == nil {
			if resident.InstanceId != nomination.InstanceId {
				cmd := server.RedisSetIfEqual(r, ctx, key, residentBytes, nominationBytes, ttl)
				nominated, err = cmd.Bool()
			}
		} else {
			if resident.InstanceId != nomination.InstanceId || resident.ResidentId == *residentIdToReplace {
				cmd := server.RedisSetIfEqual(r, ctx, key, residentBytes, nominationBytes, ttl)
				nominated, err = cmd.Bool()
			}
		}
		if err != nil {
			glog.V(1).Infof("[ncrm]nominated=%t err=%v\n", nominated, err)
		}
	})
	return
}

func RemoveResidentForClient(
	ctx context.Context,
	clientId server.Id,
	residentId server.Id,
) {
	server.Redis(ctx, func(r server.RedisClient) {
		key := residentKey(clientId)
		cmd := r.Get(ctx, key)
		residentBytes, _ := cmd.Bytes()
		resident, _ := loadResident(residentBytes)
		if resident != nil && resident.ResidentId == residentId {
			server.RedisRemoveIfEqual(r, ctx, key, residentBytes)
		}
	})
}

// RemoveResidentForClientWithDeadline retires an abandoned admission without
// keeping its constructor alive through ordinary Redis retries. The exact
// encoded-value comparison cannot delete a newer resident generation. Failure
// leaves the existing TTL to retire the optional registration.
func RemoveResidentForClientWithDeadline(
	ctx context.Context,
	clientId server.Id,
	residentId server.Id,
) error {
	return server.RedisWithDeadline(ctx, func(r server.RedisClient) error {
		key := residentKey(clientId)
		residentBytes, err := r.Get(ctx, key).Bytes()
		if err == server.RedisNil {
			return nil
		}
		if err != nil {
			return err
		}
		resident, err := loadResident(residentBytes)
		if err != nil {
			return err
		}
		if resident == nil || resident.ResidentId != residentId {
			return nil
		}
		// This conditional deletion declares exactly one Redis key.
		return server.RedisRemoveIfEqual(r, ctx, key, residentBytes).Err()
	})
}
