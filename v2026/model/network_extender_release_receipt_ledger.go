package model

// The gated release's ledger with receipts (owner, 2026-12-12; connect
// net_extender_directory_release_receipt.go): no row of the database names a
// device beside a record, a country or a time.
//
//   - A device's requests in the request window, and its vantage's, are Redis
//     counters for the window, and its disclosures in the epoch a Redis counter
//     for the epoch, each named by an HMAC of the device or the vantage under
//     the epoch's key (extender_release_epoch_key.go). They hold numbers.
//   - A country's count of a record is a row of network_extender_release_country
//     (record, country, day) under a random id, written in a transaction under
//     the country's lock that writes nothing else.
//   - The budget is reserved before the country's transaction and what it does
//     not use is given back after, by scripts sent once each, never retried:
//     a reservation whose answer is lost stays spent, and a lost give-back
//     keeps what it would have given, both of which err toward the count.
//
// The rows a device's releases kept before receipts are read once more when it
// first asks with receipts, made into receipts for it, and deleted once the
// release is answered (GetNetworkExtenderReleaseLink,
// RemoveNetworkExtenderReleaseLink). The hourly sweep deletes every row of an
// epoch before the current one, which only that move needed.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

type NetworkExtenderReleaseReceiptLedger struct {
	ctx           context.Context
	extenderIds   map[string]server.Id
	requestWindow time.Duration
	epochTimeout  time.Duration
}

// A ledger with receipts over the gated fleet `extenderIds`, under the
// policy's request window and epoch.
func NewNetworkExtenderReleaseReceiptLedger(
	ctx context.Context,
	extenderIds map[string]server.Id,
	settings *connect.ExtenderReleaseSettings,
) *NetworkExtenderReleaseReceiptLedger {
	if settings == nil {
		settings = connect.DefaultExtenderReleaseSettings()
	}
	return &NetworkExtenderReleaseReceiptLedger{
		ctx:           ctx,
		extenderIds:   extenderIds,
		requestWindow: settings.RequestWindow,
		epochTimeout:  settings.EpochTimeout,
	}
}

// The name of a device's or a vantage's count in Redis: an HMAC of it under
// the epoch's key, cut to 16 bytes, with the label of what is counted.
func extenderReleaseCountName(epochKey []byte, label string, value []byte) string {
	mac := hmac.New(sha256.New, epochKey)
	mac.Write([]byte(label))
	mac.Write([]byte{0})
	mac.Write(value)
	return "{extender_release_" + hex.EncodeToString(mac.Sum(nil)[:16]) + "}" + label
}

// Runs `f`, and returns what it raised as an error, the refusal a ledger fault
// answers with (connect.ExtenderReleaseOutcomeUnavailable).
func catchNetworkExtenderReleaseLedgerError(f func()) (returnErr error) {
	defer func() {
		if r := recover(); r != nil {
			if err, ok := r.(error); ok {
				returnErr = err
			} else {
				returnErr = fmt.Errorf("%v", r)
			}
		}
	}()
	f()
	return
}

func (self *NetworkExtenderReleaseReceiptLedger) CountRequest(identity []byte, vantage string, now time.Time) (identityCount int, vantageCount int, returnErr error) {
	returnErr = catchNetworkExtenderReleaseLedgerError(func() {
		epochKey := ExtenderReleaseEpochKey(self.ctx, connect.ExtenderEpoch(now, self.epochTimeout), self.epochTimeout)
		if epochKey == nil {
			panic(errors.New("the release epoch has no key"))
		}
		count, err := server.IncrementRateLimitWindowToEnd(self.ctx, extenderReleaseCountName(epochKey, "requests", identity), self.requestWindow)
		if err != nil {
			panic(err)
		}
		identityCount = int(count)
		count, err = server.IncrementRateLimitWindowToEnd(self.ctx, extenderReleaseCountName(epochKey, "vantage_requests", []byte(vantage)), self.requestWindow)
		if err != nil {
			panic(err)
		}
		vantageCount = int(count)
	})
	return
}

// Raises the count to the floor, reserves up to `want` without passing
// `count`, and keeps the count to the epoch's end. Returns the count before
// the reservation and the reservation.
const extenderReleaseReserveScript = `
local disclosed = tonumber(redis.call('GET', KEYS[1]) or '0')
local floor = tonumber(ARGV[1])
local want = tonumber(ARGV[2])
local count = tonumber(ARGV[3])
if disclosed < floor then disclosed = floor end
local reserved = count - disclosed
if want < reserved then reserved = want end
if reserved < 0 then reserved = 0 end
redis.call('SET', KEYS[1], disclosed + reserved, 'PXAT', ARGV[4])
return {disclosed, reserved}
`

// Gives back unused disclosures of a count that still exists.
const extenderReleaseReturnScript = `
if redis.call('EXISTS', KEYS[1]) == 0 then return 0 end
local disclosed = tonumber(redis.call('GET', KEYS[1])) - tonumber(ARGV[1])
if disclosed < 0 then disclosed = 0 end
redis.call('SET', KEYS[1], disclosed, 'KEEPTTL')
return disclosed
`

func (self *NetworkExtenderReleaseReceiptLedger) disclosureName(identity []byte, epoch uint64) string {
	epochKey := ExtenderReleaseEpochKey(self.ctx, epoch, self.epochTimeout)
	if epochKey == nil {
		panic(errors.New("the release epoch has no key"))
	}
	return extenderReleaseCountName(epochKey, "disclosures", identity)
}

func (self *NetworkExtenderReleaseReceiptLedger) ReserveDisclosures(identity []byte, epoch uint64, floor int, want int, count int, now time.Time) (disclosed int, reserved int, returnErr error) {
	returnErr = catchNetworkExtenderReleaseLedgerError(func() {
		name := self.disclosureName(identity, epoch)
		epochEnd := time.UnixMilli(int64(epoch+1) * self.epochTimeout.Milliseconds())
		var values []int64
		var err error
		server.RedisDoOnce(self.ctx, func(r server.RedisClient) {
			values, err = r.Eval(self.ctx, extenderReleaseReserveScript, []string{name}, floor, want, count, epochEnd.UnixMilli()).Int64Slice()
		})
		if err != nil {
			panic(err)
		}
		if len(values) != 2 {
			panic(fmt.Errorf("the disclosure reservation answered %v", values))
		}
		disclosed = int(values[0])
		reserved = int(values[1])
	})
	return
}

func (self *NetworkExtenderReleaseReceiptLedger) ReturnDisclosures(identity []byte, epoch uint64, unused int, now time.Time) {
	if unused <= 0 {
		return
	}
	// a give-back that fails keeps the disclosures spent, which errs toward
	// the count, and does not fail the release, which is decided
	catchNetworkExtenderReleaseLedgerError(func() {
		name := self.disclosureName(identity, epoch)
		server.RedisDoOnce(self.ctx, func(r server.RedisClient) {
			r.Eval(self.ctx, extenderReleaseReturnScript, []string{name}, unused)
		})
	})
}

// The country's lock is the one the ledger before receipts took for the
// country (NetworkExtenderReleaseLedger.Transact), so the two serialize while
// both run.
func (self *NetworkExtenderReleaseReceiptLedger) TransactCountry(countryCode string, _ []string, apply func(connect.ExtenderReleaseCountryTx)) error {
	sum := sha256.Sum256([]byte("extender-release\x00country\x00" + countryCode))
	lockId := int64(binary.BigEndian.Uint64(sum[:8]))
	return catchNetworkExtenderReleaseLedgerError(func() {
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, "SELECT pg_advisory_xact_lock($1)", lockId))
			apply(&networkExtenderReleaseCountryTx{ledger: self, tx: tx})
		}, server.TxReadCommitted)
	})
}

// A country admission's view of the counts: rows of the record, the country
// and the day, and nothing else.
type networkExtenderReleaseCountryTx struct {
	ledger *NetworkExtenderReleaseReceiptLedger
	tx     server.PgTx
}

func (self *networkExtenderReleaseCountryTx) extenderId(keyHex string) server.Id {
	extenderId, ok := self.ledger.extenderIds[strings.ToLower(keyHex)]
	if !ok {
		panic("release ledger is missing an extender key")
	}
	return extenderId
}

// The devices counted for the record in the country from the day of `since`,
// and the identities the release before the split kept with the country.
func (self *networkExtenderReleaseCountryTx) CountryCount(keyHex string, countryCode string, since time.Time) int {
	count := 0
	server.Raise(self.tx.QueryRow(
		self.ledger.ctx,
		`
			SELECT
				(
					SELECT COUNT(*)
					FROM network_extender_release_country
					WHERE
						extender_id = $1 AND
						country_code = $2 AND
						date_trunc('day', $3::timestamp) <= release_day
				) + (
					SELECT COUNT(DISTINCT identity)
					FROM network_extender_release
					WHERE
						extender_id = $1 AND
						country_code = $2 AND
						country_code != '' AND
						$3 <= release_time
				)
		`,
		self.extenderId(keyHex),
		countryCode,
		since.UTC(),
	).Scan(&count))
	return count
}

func (self *networkExtenderReleaseCountryTx) RecordCount(keyHex string, countryCode string, now time.Time) {
	server.RaisePgResult(self.tx.Exec(
		self.ledger.ctx,
		`
			INSERT INTO network_extender_release_country (count_id, extender_id, country_code, release_day)
			VALUES (gen_random_uuid(), $1, $2, date_trunc('day', $3::timestamp))
		`,
		self.extenderId(keyHex),
		countryCode,
		now.UTC(),
	))
}

// The receipts a device's rows from before receipts make (owner, 2026-12-12):
// for each record still in the fleet that it was released in the client
// window, the latest epoch it was released in, and the day of the latest
// release there that counted it, or no day, 0, when none did. Read in a
// transaction that writes nothing; the rows are deleted once a release with
// them is answered (RemoveNetworkExtenderReleaseLink).
func GetNetworkExtenderReleaseLink(ctx context.Context, identity []byte, now time.Time) []*connect.ExtenderReleaseReceipt {
	since := now.Add(-NetworkExtenderReleaseClientWindow)
	receipts := []*connect.ExtenderReleaseReceipt{}
	server.Tx(ctx, func(tx server.PgTx) {
		receipts = []*connect.ExtenderReleaseReceipt{}
		byKeyHex := map[string]*connect.ExtenderReleaseReceipt{}
		result, err := tx.Query(
			ctx,
			`
				SELECT
					network_extender.public_key,
					network_extender_release.epoch,
					network_extender_release.release_time,
					(network_extender_release.counted OR network_extender_release.country_code != '')
				FROM network_extender_release
				INNER JOIN network_extender ON network_extender.extender_id = network_extender_release.extender_id
				WHERE
					network_extender_release.identity = $1 AND
					date_trunc('day', $2::timestamp) <= network_extender_release.release_time
			`,
			identity,
			since.UTC(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var publicKey []byte
				var epoch int64
				var releaseTime time.Time
				var counted bool
				server.Raise(result.Scan(&publicKey, &epoch, &releaseTime, &counted))
				keyHex := hex.EncodeToString(publicKey)
				receipt, ok := byKeyHex[keyHex]
				if !ok {
					receipt = &connect.ExtenderReleaseReceipt{KeyHex: keyHex}
					byKeyHex[keyHex] = receipt
					receipts = append(receipts, receipt)
				}
				if receipt.Epoch < uint64(epoch) {
					receipt.Epoch = uint64(epoch)
				}
				if counted {
					if day := connect.ExtenderReleaseReceiptDay(releaseTime); receipt.CountedDay < day {
						receipt.CountedDay = day
					}
				}
			}
		})
	}, server.TxReadCommitted)
	return receipts
}

// Deletes a device's rows from before receipts: its releases and its requests.
func RemoveNetworkExtenderReleaseLink(ctx context.Context, identity []byte) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_extender_release WHERE identity = $1`, identity))
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_extender_release_request WHERE identity = $1`, identity))
	})
}

// Deletes the release rows of every epoch before the one that holds `now`, a
// batch at a time within the run's budget. Since receipts nothing writes them,
// and they serve only to move a device onto receipts within the epoch they
// count (GetNetworkExtenderReleaseLink). Returns how many it deleted.
func removeNetworkExtenderReleasesBeforeTheEpoch(ctx context.Context, now time.Time, epochTimeout time.Duration) (removedCount int64) {
	epochStart := time.UnixMilli(int64(connect.ExtenderEpoch(now, epochTimeout)) * epochTimeout.Milliseconds())
	deadline := time.Now().Add(retentionRunBudget)
	for time.Now().Before(deadline) {
		var batchCount int64
		server.Tx(ctx, func(tx server.PgTx) {
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				`
					DELETE FROM network_extender_release
					WHERE release_id IN (
						SELECT release_id
						FROM network_extender_release
						WHERE release_time < $1
						LIMIT $2
					)
				`,
				epochStart.UTC(),
				retentionBatchSize,
			))
			batchCount = tag.RowsAffected()
		})
		removedCount += batchCount
		if batchCount == 0 {
			break
		}
	}
	return
}
