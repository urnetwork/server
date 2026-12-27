package model

import (
	"context"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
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

// The client's record expiry in Unix milliseconds as Redis holds it: -1 for a
// record without one, -2 for no record.
func Testing_ResidentRecordExpireTimeMillis(ctx context.Context, clientId server.Id) int64 {
	var expireTimeMillis int64
	server.Redis(ctx, func(r server.RedisClient) {
		var err error
		expireTimeMillis, err = r.Do(ctx, "pexpiretime", residentKey(clientId)).Int64()
		server.Raise(err)
	})
	return expireTimeMillis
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

// Whether Redis answered that the client has no resident record. False when it
// has one, one that cannot be read included, and when Redis did not answer,
// which GetResidentForClient reports as no resident too.
func ResidentRecordAbsent(ctx context.Context, clientId server.Id) (absent bool) {
	server.Redis(ctx, func(r server.RedisClient) {
		count, err := r.Exists(ctx, residentKey(clientId)).Result()
		absent = err == nil && count == 0
	})
	return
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
	nominated, _, _ = nominateResident(ctx, residentIdToReplace, nomination, ttl, format, false)
	return
}

// A record a nomination replaced, as it was: its exact bytes and its expiry.
// A nomination abandoned after its replacement puts it back
// (RestoreResidentForClientWithDeadline).
type ReplacedNetworkClientResident struct {
	ResidentBytes []byte
	// the record's expiry in Unix milliseconds, -1 for a record without one
	ExpireTimeMillis int64
}

// NominateResidentWithFormat that also returns the readable record it
// replaced, nil when it set an absent key, replaced an unreadable one or
// nominated nothing. The replaced record's expiry costs one more round trip
// before the replacement, so only a caller that may have to undo the
// replacement asks for it: a move arrival, whose replaced record is a resident
// that still serves.
//
// held is another nomination keeping this one out: the record read named a
// generation of the nomination's instance other than the one to replace, or
// the record changed before the compare-and-set. A store error holds nothing.
// A sibling transport's arrival holds the record this way until it publishes
// its resident or, abandoned, puts the replaced record back.
func NominateResidentWithFormatReplacing(
	ctx context.Context,
	residentIdToReplace *server.Id,
	nomination *NetworkClientResident,
	ttl time.Duration,
	format NetworkClientResidentFormat,
) (nominated bool, replaced *ReplacedNetworkClientResident, held bool) {
	return nominateResident(ctx, residentIdToReplace, nomination, ttl, format, true)
}

func nominateResident(
	ctx context.Context,
	residentIdToReplace *server.Id,
	nomination *NetworkClientResident,
	ttl time.Duration,
	format NetworkClientResidentFormat,
	captureReplaced bool,
) (nominated bool, replaced *ReplacedNetworkClientResident, held bool) {
	nominationBytes := encodeNetworkClientResident(format, nomination)

	server.Redis(ctx, func(r server.RedisClient) {
		key := residentKey(nomination.ClientId)
		cmd := r.Get(ctx, key)
		residentBytes, readErr := cmd.Bytes()
		if readErr == server.RedisNil {
			readErr = nil
		}
		resident, _ := loadResident(residentBytes)
		// The readable record's expiry, read before the replacement compares
		// the same bytes: a renewal between the two reads only makes this
		// earlier than the record's own, never later. -2 is unknown.
		replacedExpireTimeMillis := int64(-2)
		if captureReplaced && resident != nil {
			if expireTimeMillis, err := r.Do(ctx, "pexpiretime", key).Int64(); err == nil {
				replacedExpireTimeMillis = expireTimeMillis
			}
		}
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
		held = !nominated && readErr == nil && err == nil
		if nominated && resident != nil && replacedExpireTimeMillis != -2 {
			replaced = &ReplacedNetworkClientResident{
				ResidentBytes:    residentBytes,
				ExpireTimeMillis: replacedExpireTimeMillis,
			}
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

// Puts back the record an abandoned nomination replaced, only while the key
// still holds the abandoned generation's exact bytes: ARGV[1] those bytes,
// ARGV[2] the replaced record, ARGV[3] its expiry in Unix ms, or "persist" for
// none. A past expiry deletes the key, as the replaced record would have
// expired by now.
const residentRestoreReplacedScript = `
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
redis.call('SET', KEYS[1], ARGV[2])
if ARGV[3] == 'persist' then return 1 end
redis.call('PEXPIREAT', KEYS[1], ARGV[3])
return 1
`

// RestoreResidentForClientWithDeadline undoes an abandoned nomination that
// replaced a record: while the record is still residentId's generation, the
// replaced record is put back with its own expiry, so it never outlives what
// it would have lived unreplaced. A record a later nomination wrote is left
// alone, and an absent one is not revived, as
// RemoveResidentForClientWithDeadline leaves them. Failure leaves the
// abandoned record to its TTL.
func RestoreResidentForClientWithDeadline(
	ctx context.Context,
	clientId server.Id,
	residentId server.Id,
	replaced *ReplacedNetworkClientResident,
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
		expireArg := "persist"
		if replaced.ExpireTimeMillis != -1 {
			expireArg = strconv.FormatInt(replaced.ExpireTimeMillis, 10)
		}
		// This conditional replacement declares exactly one Redis key.
		return r.Eval(ctx, residentRestoreReplacedScript, []string{key}, residentBytes, replaced.ResidentBytes, expireArg).Err()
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
