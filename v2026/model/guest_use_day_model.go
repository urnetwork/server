package model

// Which accounts have a day of last use on record (session/guest_use_day.go). The day
// lets a person whose phone is lost restore a store plan from the guest account it was
// bought on (unreachable_guest_model.go), so an account has one while such a restore is
// possible: it was made as a guest, it has a running App Store or Google Play plan, and
// nothing signs in to it.

import (
	"context"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The stores that let a person restore a purchase on another account.
var guestUseDayMarkets = []string{SubscriptionMarketApple, SubscriptionMarketGoogle}

// $1 is now and $2 the markets.
var guestUseDayAccountsSql = `
	SELECT DISTINCT network.network_id, network.create_time
	FROM subscription_renewal
	INNER JOIN network ON network.network_id = subscription_renewal.network_id
	INNER JOIN network_user ON network_user.user_id = network.admin_user_id
	WHERE
		subscription_renewal.subscription_type = 'supporter' AND
		subscription_renewal.start_time <= $1 AND
		$1 < subscription_renewal.end_time AND
		subscription_renewal.market = ANY($2) AND
		network_user.auth_type = 'guest' AND
		network_user.user_auth IS NULL AND
		network_user.password_hash IS NULL AND
		network_user.auth_jwt IS NULL AND
		network_user.wallet_address IS NULL AND
		NOT ` + hasSignInSql("network_user.user_id")

// $1 is now, $2 the markets, $3 the network and $4 the day. The account may have changed
// since it was read, so the insert checks it again.
var insertGuestUseDaySql = `
	INSERT INTO guest_use_day (network_id, use_day)
	SELECT account.network_id, $4::date
	FROM (` + guestUseDayAccountsSql + `) account
	WHERE account.network_id = $3
	ON CONFLICT (network_id) DO NOTHING
`

type keepGuestUseDaysSettings struct {
	// the live sessions of an account, from the session store
	liveNetworkSessions func(ctx context.Context, networkId server.Id, now time.Time) ([]session.LiveNetworkSession, error)
	// a run reads no more sessions after this many failed reads, and the next run goes
	// on. 3: one account's failure holds up no other, and a store that is away costs the
	// run three of its time limits. Non-positive stops at the first.
	maxSessionReadFailures int
}

func defaultKeepGuestUseDaysSettings() *keepGuestUseDaysSettings {
	return &keepGuestUseDaysSettings{
		liveNetworkSessions:    session.LiveNetworkSessions,
		maxSessionReadFailures: 3,
	}
}

// KeepGuestUseDays gives each of these accounts a day and removes the day of every
// other one: its plan ended or moved, it got a sign-in, or it was deleted. A new row
// starts with the last use that other records show, or with today when something is
// still signed in to the account, which then counts as used today. An account with an
// open connection is in use, so its day moves to today.
//
// The session store is read between the transactions, so that a slow one holds no
// connection. An account whose sessions can't be read gets its day in a later run, and
// until then a restore refuses it while something is signed in to it.
func KeepGuestUseDays(ctx context.Context, now time.Time) {
	keepGuestUseDays(ctx, now, defaultKeepGuestUseDaysSettings())
}

func keepGuestUseDays(ctx context.Context, now time.Time, settings *keepGuestUseDaysSettings) {
	createTimes := removeAndMoveGuestUseDays(ctx, now)

	liveSessions := map[server.Id]bool{}
	failures := 0
	for networkId := range createTimes {
		sessions, err := settings.liveNetworkSessions(ctx, networkId, now)
		if err == nil {
			liveSessions[networkId] = 0 < len(sessions)
			continue
		}
		failures += 1
		if settings.maxSessionReadFailures <= failures {
			break
		}
	}
	if 0 < failures {
		glog.Errorf(
			"[guest]%d of %d new accounts wait for their day of last use: %d reads of their sessions failed\n",
			len(createTimes)-len(liveSessions),
			len(createTimes),
			failures,
		)
	}
	if len(liveSessions) == 0 {
		return
	}

	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		for networkId, liveSession := range liveSessions {
			use := readGuestUseRecordsInTx(ctx, tx, networkId, createTimes[networkId])
			use.liveSession = liveSession
			server.RaisePgResult(tx.Exec(
				ctx,
				insertGuestUseDaySql,
				now.UTC(),
				guestUseDayMarkets,
				networkId,
				use.firstDay(now),
			))
		}
	}, server.TxReadCommitted)
}

// removeAndMoveGuestUseDays leaves only the days of accounts that have one, moves the
// connected ones to today, and returns the accounts without a day with their create
// times.
func removeAndMoveGuestUseDays(ctx context.Context, now time.Time) (createTimes map[server.Id]time.Time) {
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		networkIds := []server.Id{}
		createTimes = map[server.Id]time.Time{}
		result, err := tx.Query(ctx, guestUseDayAccountsSql, now.UTC(), guestUseDayMarkets)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				var createTime time.Time
				server.Raise(result.Scan(&networkId, &createTime))
				networkIds = append(networkIds, networkId)
				createTimes[networkId] = createTime
			}
		})

		server.RaisePgResult(tx.Exec(
			ctx,
			`DELETE FROM guest_use_day WHERE NOT (network_id = ANY($1))`,
			networkIds,
		))
		result, err = tx.Query(ctx, `SELECT network_id FROM guest_use_day`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				delete(createTimes, networkId)
			}
		})
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE guest_use_day SET use_day = $1::date
				WHERE use_day < $1::date AND EXISTS (
					SELECT 1 FROM network_client
					INNER JOIN network_client_connection ON
						network_client_connection.client_id = network_client.client_id AND
						network_client_connection.connected = true
					WHERE network_client.network_id = guest_use_day.network_id
				)
			`,
			now.UTC(),
		))
	}, server.TxReadCommitted)
	return createTimes
}

// What is on record of a guest account's use. $1 is the network.
const guestUseSql = `
	SELECT
		EXISTS (
			SELECT 1 FROM network_client
			WHERE network_id = $1 AND active = true
		),
		EXISTS (
			SELECT 1 FROM network_client
			INNER JOIN network_client_connection ON
				network_client_connection.client_id = network_client.client_id AND
				network_client_connection.connected = true
			WHERE network_client.network_id = $1
		),
		(SELECT max(auth_time) FROM network_client WHERE network_id = $1),
		(SELECT use_day FROM guest_use_day WHERE network_id = $1)
`

// guestUse is what is on record of a guest account's use.
type guestUse struct {
	createTime   time.Time
	deviceActive bool
	connected    bool
	liveSession  bool
	authTime     *time.Time
	// the day in guest_use_day, nil when it has none
	useDay *time.Time
}

// readGuestUseRecordsInTx reads all but the live sessions, which are not in the database.
func readGuestUseRecordsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, createTime time.Time) *guestUse {
	use := &guestUse{createTime: createTime}
	server.Raise(tx.QueryRow(ctx, guestUseSql, networkId).Scan(
		&use.deviceActive,
		&use.connected,
		&use.authTime,
		&use.useDay,
	))
	return use
}

// readGuestUseInTx returns the session store's error when that cannot be read.
func readGuestUseInTx(ctx context.Context, tx server.PgTx, networkId server.Id, createTime time.Time, now time.Time) (*guestUse, error) {
	use := readGuestUseRecordsInTx(ctx, tx, networkId, createTime)
	sessions, err := session.LiveNetworkSessions(ctx, networkId, now)
	if err != nil {
		return nil, err
	}
	use.liveSession = 0 < len(sessions)
	return use, nil
}

func (self *guestUse) firstDay(now time.Time) time.Time {
	lastUse := self.createTime
	if self.authTime != nil && lastUse.Before(*self.authTime) {
		lastUse = *self.authTime
	}
	if self.deviceActive || self.connected || self.liveSession {
		lastUse = now
	}
	return lastUse.UTC().Truncate(24 * time.Hour)
}

// reach judges the use at now, for an account with no other way in.
func (self *guestUse) reach(now time.Time) GuestReach {
	if (self.deviceActive || self.liveSession) && self.useDay == nil {
		// nothing tells when it was last used
		if self.deviceActive {
			return GuestReach{Reason: "a device is signed in to it"}
		}
		return GuestReach{Reason: "it has a live session"}
	}
	lastUse := self.createTime
	reason := "it is new"
	usedAt := func(useTime time.Time, useReason string) {
		if lastUse.Before(useTime) {
			lastUse = useTime
			reason = useReason
		}
	}
	if self.authTime != nil {
		usedAt(*self.authTime, "it was used lately")
	}
	if self.useDay != nil {
		// a use on a day was before the day's end
		usedAt(self.useDay.UTC().Truncate(24*time.Hour).AddDate(0, 0, 1), "it was used lately")
	}
	if self.connected {
		usedAt(now, "a device is connected")
	}
	freeTime := lastUse.Add(UnreachableGuestIdleTime)
	if !now.Before(freeTime) {
		return GuestReach{}
	}
	freeDay := firstDayEverywhere(freeTime)
	return GuestReach{Reason: reason, FreeDay: &freeDay}
}

// firstDayEverywhere is the first day that begins at or after t in every time zone.
// Its midnight comes first at UTC+14.
func firstDayEverywhere(t time.Time) time.Time {
	first := t.UTC().Add(14 * time.Hour)
	day := first.Truncate(24 * time.Hour)
	if day.Before(first) {
		day = day.AddDate(0, 0, 1)
	}
	return day
}
