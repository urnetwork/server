package model

// §13.7's charge grants at api (owner decisions 812 and 813; §7.8's charge row; §2.8 tls-5; tls-signin-charge-api): one
// network_tls_charge_grant row a grant, a visitor's consent to pay for its own data at one published endpoint. The
// grant itself is the signed TlsChargeGrant (sidecar/tls_charge_grant.go, server/oauth/charge_grant.go); the row is
// what Account › Connected apps lists and revokes.
//
//	row      the visitor's user, network and signing-in client, the endpoint's network, host and port, its
//	         visitor_pays at the last sign-in, and the grant's issue, renewal, expiry and revocation. Never an address:
//	         the visitor's /64 or /32 rides only the signed grant (I-13)
//	issued   by the redemption of an accept-charge code. A visitor holds at most one active grant per endpoint.
//	         Later sign-ins renew an active grant under its id. Expired and revoked ids are retired. expire_time
//	         is the latest exp of any token this grant has authorized
//	revoked  by its visitor, by grant id or by origin (RevokeTlsChargeGrants): the row first, then {tcr_<grant_id>} with
//	         the row's expiry, which tlsedge reads at each bind and watches for the bound (§13.7). A revoke is answered
//	         only once its mark is set. One whose mark could not be set answers an error, and a second call finishes it,
//	         as SetTlsSuspension's does. A revoke by grant id also clears the remembered sign-in's accept_charge, so the
//	         next sign-in there asks again (tls-signin-front-charge-revoked-grant-renewal, QD-1719); one by origin
//	         forgets the sign-in whole
//	ended    by the endpoint's own network at a BR5 visitors-pay Off cutover (EndTlsEndpointChargeGrants; the owner's
//	         answer to tls-signin-br5-off-cutover-authority, QD-1868): every unexpired grant of that network's host and
//	         port, whoever's, the rows first and then each mark, as a visitor's revoke does, answered once every mark
//	         is set. It leaves each visitor's remembered sign-in and its accept_charge alone: the consent stays the
//	         visitor's (QD-1719), and the endpoint asks no charge while it is off, so no sign-in renews one there
//	left     by the end of the visitor's membership of the network that pays, however it ends
//	         (endNetworkMemberChargeGrantsInTx): what a member let a team pay for ends in the transaction that ends the
//	         membership, the remembered sign-ins ask again, and codes that carry a consent answer nothing. A sign-in
//	         that writes a grant first writes its payer's membership row (HoldTlsChargePayerInTx), so it commits
//	         before the end and is ended by it, or waits and is refused. The marks follow the commit. tlsedge reads
//	         neither a role nor a membership (I-12), so until its mark is set a grant still pays
//	off      by a team that stops paying at other networks' sites (network_team_charges_model.go;
//	         endNetworkTeamChargeGrantsInTx): every member's grants there end in the transaction that writes the
//	         setting, as at the end of a membership. A sign-in that writes a grant holds the team's row
//	         (HoldTlsChargePayerInTx), so it is ended by the change or sees it. The team's own sites are left alone
//	marks    soft state, rebuilt from the rows (§19.7: every Redis key is): RemarkRevokedTlsChargeGrants sets each mark
//	         that is gone, so a mark Redis lost, or a revoke never retried, comes back with the next pass
//	bytes    month_byte_count is what the grant paid for in the month month_start begins (tls-signin-plan-month-bytes,
//	         QD-1505). The roll-up that retires an hour of tls_connection_record adds its bound bytes in the same
//	         transaction (rollUpTlsConnectionHourInTx), and the listing adds the hours not yet retired, so every byte
//	         counts once. Months are UTC's
//	removed  30 days past the expiry or the revocation, whichever was first, and never before the expiry, which the
//	         mark lives to; a network a live §21.9 hold names, the visitor's or the endpoint's, keeps its rows
//
// The retention and the marks run in tls-3's roll-up chain (RemoveExpiredTlsConnectionDays). Nothing here logs a grant,
// an origin or an address (I-7, I-13). Nothing here reads or writes unless the binary links MG5
// (server.SidecarMg5Linked).

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// Tunables of the grants' rows (QD-702). The grant's own lifetime is the issuer's (oauth.EdgeLoginSettings).
type TlsChargeGrantSettings struct {
	// How long a row is kept past its grant's expiry or revocation: tls-5's 30 days (the plan's
	// ChargeGrantRowRetention). Positive.
	Retention time.Duration
	// Rows one retention transaction deletes, and how long one retention run lasts before it leaves the rest to its
	// next run, as tls-3's daily counts are swept.
	RetentionBatchSize int
	RetentionRunBudget time.Duration
	// Marks one write of the rebuild sets, and how long one run of it lasts before it leaves the rest to its next.
	RemarkBatchSize int
	RemarkRunBudget time.Duration
}

// tls-5's lifetime and the passes' batches. A fresh value each call.
func DefaultTlsChargeGrantSettings() *TlsChargeGrantSettings {
	return &TlsChargeGrantSettings{
		Retention:          30 * 24 * time.Hour,
		RetentionBatchSize: 10000,
		RetentionRunBudget: 30 * time.Second,
		RemarkBatchSize:    1000,
		RemarkRunBudget:    30 * time.Second,
	}
}

var (
	// The binary does not link MG5, so the table is not there.
	ErrTlsChargeGrantUnavailable = errors.New("tls charge grants are not linked in this binary")
	// The caller holds no grant of that id.
	ErrTlsChargeGrantUnknown = errors.New("no such charge grant")
	// The revoked grant's mark could not be set, so tlsedge may not have it yet.
	ErrTlsChargeGrantUnmarked = errors.New("the charge grant's revocation mark could not be set")
)

// The value of a {tcr_<grant_id>} mark, of which a reader reads only that it is there.
const tlsChargeRevokedMarkValue = "1"

// One charge grant's row.
type TlsChargeGrant struct {
	GrantId server.Id
	// the visitor: its user, the network that pays and the client that signed in, nil for none
	VisitorUserId    server.Id
	VisitorNetworkId server.Id
	VisitorClientId  *server.Id
	// the endpoint: its network, its host as the SNI names it, and its port
	EndpointNetworkId server.Id
	Host              string
	Port              int
	// the endpoint's mode at the last sign-in: sidecar.TlsChargeVisitorPaysAsk or TlsChargeVisitorPaysRequired
	VisitorPays string
	IssueTime   time.Time
	RenewTime   time.Time
	// the latest exp of any token of the grant
	ExpireTime time.Time
	// nil for a grant never revoked
	RevokeTime *time.Time
	// the month the listing counts, its first day, and the bytes the grant paid for in it
	MonthStart     time.Time
	MonthByteCount int64
}

// Whether the grant is neither revoked nor past its expiry at now.
func (self *TlsChargeGrant) Active(now time.Time) bool {
	return self.RevokeTime == nil && now.Before(self.ExpireTime)
}

// The first day of now's month, in UTC.
func tlsChargeGrantMonthStart(now time.Time) time.Time {
	now = now.UTC()
	return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// The id of the visitor's active grant at the endpoint, which its next sign-in there renews. The caller holds the
// visitor's site lock through the read and code creation.
func GetStandingTlsChargeGrantIdInTx(ctx context.Context, tx server.PgTx, visitorUserId server.Id, visitorNetworkId server.Id, endpointNetworkId server.Id, host string, port int, now time.Time) (grantId server.Id, found bool) {
	if !server.SidecarMg5Linked() {
		return server.Id{}, false
	}
	result, err := tx.Query(
		ctx,
		`
				SELECT grant_id
				FROM network_tls_charge_grant
				WHERE
					visitor_user_id = $1 AND
					visitor_network_id = $2 AND
					endpoint_network_id = $3 AND
					host = $4 AND
					port = $5 AND
					revoke_time IS NULL AND $6 < expire_time
				ORDER BY expire_time DESC, grant_id DESC
				LIMIT 1
			`,
		visitorUserId,
		visitorNetworkId,
		endpointNetworkId,
		host,
		port,
		now.UTC(),
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&grantId))
			found = true
		}
	})
	return
}

// Records a grant the visitor consented to at consentTime, in the transaction that remembers the sign-in. The
// caller holds the visitor's site lock. The existing grant is renewed if another sign-in wrote its row first.
// A newer revocation leaves the row untouched and returns issued=false.
func IssueTlsChargeGrantInTx(ctx context.Context, tx server.PgTx, grant *TlsChargeGrant, consentTime time.Time) (grantId server.Id, issued bool) {
	if !server.SidecarMg5Linked() {
		return server.Id{}, false
	}
	revoked := false
	candidateExpired := false
	var activeGrantId server.Id
	result, err := tx.Query(
		ctx,
		`
				SELECT grant_id, revoke_time, expire_time
				FROM network_tls_charge_grant
				WHERE
					visitor_user_id = $1 AND
					visitor_network_id = $2 AND
					endpoint_network_id = $3 AND
					host = $4 AND
					port = $5 AND
					(grant_id = $6 OR $7 < expire_time OR $8 <= revoke_time)
				ORDER BY expire_time DESC, grant_id DESC
				FOR UPDATE
			`,
		grant.VisitorUserId,
		grant.VisitorNetworkId,
		grant.EndpointNetworkId,
		grant.Host,
		grant.Port,
		grant.GrantId,
		grant.RenewTime.UTC(),
		consentTime.UTC(),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var rowGrantId server.Id
			var revokeTime *time.Time
			var expireTime time.Time
			server.Raise(result.Scan(&rowGrantId, &revokeTime, &expireTime))
			if revokeTime != nil {
				revoked = revoked || rowGrantId == grant.GrantId || !revokeTime.UTC().Before(consentTime.UTC())
			} else if grant.RenewTime.Before(expireTime) {
				if activeGrantId == (server.Id{}) {
					activeGrantId = rowGrantId
				}
			} else if rowGrantId == grant.GrantId {
				candidateExpired = true
			}
		}
	})
	if revoked {
		return server.Id{}, false
	}
	grantId = grant.GrantId
	if activeGrantId != (server.Id{}) {
		grantId = activeGrantId
	} else if candidateExpired {
		grantId = server.NewId()
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
				INSERT INTO network_tls_charge_grant (
					grant_id,
					visitor_user_id,
					visitor_network_id,
					visitor_client_id,
					endpoint_network_id,
					host,
					port,
					visitor_pays,
					issue_time,
					renew_time,
					expire_time
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9, $10)
				ON CONFLICT (grant_id)
				DO UPDATE SET
					visitor_client_id = EXCLUDED.visitor_client_id,
					visitor_pays = EXCLUDED.visitor_pays,
					renew_time = GREATEST(network_tls_charge_grant.renew_time, EXCLUDED.renew_time),
					expire_time = GREATEST(network_tls_charge_grant.expire_time, EXCLUDED.expire_time)
			`,
		grantId,
		grant.VisitorUserId,
		grant.VisitorNetworkId,
		grant.VisitorClientId,
		grant.EndpointNetworkId,
		grant.Host,
		grant.Port,
		grant.VisitorPays,
		grant.RenewTime.UTC(),
		grant.ExpireTime.UTC(),
	))
	return grantId, true
}

// Whether a network is charged for a visitor at a site, as HoldTlsChargePayerInTx finds it.
type TlsChargePayer int

const (
	// the user left the network that would pay
	TlsChargePayerLeft TlsChargePayer = iota
	// the user's team doesn't pay at other networks' sites, or stopped it after the consent
	TlsChargePayerOff
	TlsChargePayerStands
)

// Whether the network may still be charged for the user at a site of endpointNetworkId's, under a consent given at
// consentTime, held to the end of the caller's transaction, which writes a grant after it: in a team, for as long as the
// user is a member, whatever its role, and the team's setting allows it (network_team_charges_model.go), and elsewhere
// while the network is the user's own.
//
// The membership's row is written, not only locked. An end that waited for a lock alone would go on under the snapshot
// it took before (repeatable read, server.Tx's default) and never see the grant. One that waited for a write fails as a
// serialization failure, and server.Tx runs it again. The write changes nothing, and not the role, which only a landed
// entry's effects write. An end that got here first has deleted the row. The team's row
// comes after it, and a lock is enough there: a change of the setting reads committed.
func HoldTlsChargePayerInTx(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id, endpointNetworkId server.Id, consentTime time.Time) TlsChargePayer {
	if server.SidecarMg6Linked() {
		team := false
		server.Raise(tx.QueryRow(
			ctx,
			`SELECT EXISTS (SELECT 1 FROM network_team WHERE network_id = $1)`,
			networkId,
		).Scan(&team))
		if team {
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_member SET pending = pending WHERE network_id = $1 AND user_id = $2 AND NOT pending`,
				networkId,
				userId,
			))
			if tag.RowsAffected() == 0 {
				return TlsChargePayerLeft
			}
			pays, endTime := HoldNetworkTeamChargesInTx(ctx, tx, networkId, endpointNetworkId)
			if !pays || endTime != nil && !endTime.Before(consentTime) {
				return TlsChargePayerOff
			}
			return TlsChargePayerStands
		}
	}
	own := false
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM network WHERE network_id = $1 AND admin_user_id = $2)`,
		networkId,
		userId,
	).Scan(&own))
	if !own {
		return TlsChargePayerLeft
	}
	return TlsChargePayerStands
}

// Ends every charge the user consented to on the network's balance, in the transaction that ends its membership
// memberId there (the file header's left). What the user pays with its own network or another team stands. Answers how
// many grants it ended.
//
// The marks are set once the transaction has committed, before the act that ended the membership answers. One that Redis
// did not take waits for the pass that sets missing marks (RemarkRevokedTlsChargeGrants), and until then the person can
// still spend: a connection bound before goes on being paid for, and a new one is bound as soon as Redis answers tlsedge
// again. A run of the pass starts 5 minutes after the last one ended (taskworker/work's TlsConnectionRollup), so that is
// about 5 minutes, and about 10 where two runs use their whole budgets; longer only while Redis or the taskworker is
// down, or while more revoked grants are unexpired than one run looks at.
func endNetworkMemberChargeGrantsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id, memberId server.Id) int64 {
	if !server.SidecarMg5Linked() {
		return 0
	}
	// by the database's clock, which a code's consent time is of too (LockTlsSignInInTx)
	result, err := tx.Query(
		ctx,
		`
			UPDATE network_tls_charge_grant
			SET revoke_time = clock_timestamp() AT TIME ZONE 'UTC'
			WHERE
				visitor_user_id = $1 AND
				visitor_network_id = $2 AND
				revoke_time IS NULL AND
				clock_timestamp() AT TIME ZONE 'UTC' < expire_time
			RETURNING grant_id, expire_time
		`,
		userId,
		networkId,
	)
	ended := scanEndedTlsChargeGrants(result, err)
	// a person who joins again is asked again
	server.RaisePgResult(tx.Exec(
		ctx,
		`UPDATE network_tls_sign_in SET accept_charge = false WHERE user_id = $1 AND network_id = $2 AND accept_charge`,
		userId,
		networkId,
	))
	// a sign-in's code, redeemed or not: under members it names the membership, and otherwise the user. A site's client
	// id is the resource it asks too, which no application's is
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE oauth_authorization_code
			SET expire_time = create_time, charge_grant_seal = NULL
			WHERE
				user_id IN ($1, $2) AND
				network_id = $3 AND
				client_id = resource AND
				clock_timestamp() AT TIME ZONE 'UTC' < expire_time
		`,
		userId,
		memberId,
		networkId,
	))
	markEndedTlsChargeGrantsAfterCommit(ctx, tx, "tls_charge_end/"+networkId.String()+"/"+userId.String(), ended)
	return int64(len(ended))
}

// Ends every charge a member of the team let it pay for at another network's site, in the transaction that turns the
// team's setting off (network_team_charges_model.go), which holds the team's row. The marks follow as in
// endNetworkMemberChargeGrantsInTx. A code that carries a consent needs nothing here: it is as old as the turning off or
// older, so it writes no grant (HoldTlsChargePayerInTx), and signs its visitor in as a site's own visitor where the site
// only asks. Answers how many grants it ended.
func endNetworkTeamChargeGrantsInTx(ctx context.Context, tx server.PgTx, networkId server.Id) int64 {
	if !server.SidecarMg5Linked() {
		return 0
	}
	result, err := tx.Query(
		ctx,
		`
			UPDATE network_tls_charge_grant
			SET revoke_time = clock_timestamp() AT TIME ZONE 'UTC'
			WHERE
				visitor_user_id IN (SELECT user_id FROM network_member WHERE network_id = $1) AND
				visitor_network_id = $1 AND
				endpoint_network_id <> $1 AND
				revoke_time IS NULL AND
				clock_timestamp() AT TIME ZONE 'UTC' < expire_time
			RETURNING grant_id, expire_time
		`,
		networkId,
	)
	ended := scanEndedTlsChargeGrants(result, err)
	// each site asks again, one whose grant has expired too, since its sign-in would take a new one unasked. A sign-in
	// names no endpoint network, so the team's own sites are those a grant names; one it doesn't is asked once more
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_tls_sign_in
			SET accept_charge = false
			WHERE
				user_id IN (SELECT user_id FROM network_member WHERE network_id = $1) AND
				network_id = $1 AND
				accept_charge AND
				NOT EXISTS (
					SELECT 1
					FROM network_tls_charge_grant charge_grant
					WHERE
						charge_grant.visitor_user_id = network_tls_sign_in.user_id AND
						charge_grant.visitor_network_id = $1 AND
						charge_grant.endpoint_network_id = $1 AND
						network_tls_sign_in.origin =
							'https://' || charge_grant.host || CASE charge_grant.port WHEN 443 THEN '' ELSE ':' || charge_grant.port END
				)
		`,
		networkId,
	))
	markEndedTlsChargeGrantsAfterCommit(ctx, tx, "tls_charge_off/"+networkId.String(), ended)
	return int64(len(ended))
}

func scanEndedTlsChargeGrants(result server.PgResult, err error) []tlsChargeRevocationKey {
	ended := []tlsChargeRevocationKey{}
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var grant tlsChargeRevocationKey
			server.Raise(result.Scan(&grant.GrantId, &grant.ExpireTime))
			ended = append(ended, grant)
		}
	})
	return ended
}

// Sets the marks of the grants the transaction ended once it has committed, a batch at a time. What Redis does not take
// in TxPostCommitTimeout is left to the pass that sets missing marks.
func markEndedTlsChargeGrantsAfterCommit(ctx context.Context, tx server.PgTx, key string, ended []tlsChargeRevocationKey) {
	if len(ended) == 0 {
		return
	}
	server.AddTxPostCommit(tx, key, func() any {
		markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), server.TxPostCommitTimeout)
		defer cancel()
		settings := DefaultTlsChargeGrantSettings()
		for i := 0; i < len(ended); i += settings.RemarkBatchSize {
			batch := ended[i:min(i+settings.RemarkBatchSize, len(ended))]
			var markErr error
			server.HandleError(func() {
				server.Redis(markCtx, func(r server.RedisClient) {
					_, err := r.Pipelined(markCtx, func(pipe redis.Pipeliner) error {
						for _, grant := range batch {
							pipe.SetArgs(markCtx, sidecar.TlsChargeRevokedKey(sidecar.Id(grant.GrantId)), tlsChargeRevokedMarkValue,
								redis.SetArgs{ExpireAt: tlsChargeRevokedMarkExpiry(grant.ExpireTime)})
						}
						return nil
					})
					server.Raise(err)
				})
			}, func(err error) { markErr = err })
			if markErr != nil {
				glog.Warningf("[tlscharge]%d of %d ended grants' marks wait for the next pass\n", len(ended)-i, len(ended))
				return nil
			}
		}
		return nil
	})
}

// The visitor's grants in one network, the active first and then the newest renewal, each with the bytes it paid for
// in now's month: its row's, where the row counts that month, and those of the hours not yet rolled up. One
// statement, so an hour that retires meanwhile is read on one side alone. Empty in a binary that does not link MG5.
func ListTlsChargeGrants(ctx context.Context, visitorUserId server.Id, visitorNetworkId server.Id, now time.Time) []*TlsChargeGrant {
	grants := []*TlsChargeGrant{}
	if !server.SidecarMg5Linked() {
		return grants
	}
	monthStart := tlsChargeGrantMonthStart(now)
	server.Db(ctx, func(conn server.PgConn) {
		grants = []*TlsChargeGrant{}
		result, err := conn.Query(
			ctx,
			`
				SELECT
					charge_grant.grant_id,
					charge_grant.visitor_client_id,
					charge_grant.endpoint_network_id,
					charge_grant.host,
					charge_grant.port,
					charge_grant.visitor_pays,
					charge_grant.issue_time,
					charge_grant.renew_time,
					charge_grant.expire_time,
					charge_grant.revoke_time,
					CASE WHEN charge_grant.month_start = $3::date THEN charge_grant.month_byte_count ELSE 0 END +
					COALESCE((
						SELECT sum(record.bound_byte_count)::bigint
						FROM tls_connection_record record
						WHERE record.grant_id = charge_grant.grant_id AND $3 <= record.end_time AND record.end_time < $5
					), 0)
				FROM network_tls_charge_grant charge_grant
				WHERE charge_grant.visitor_user_id = $1 AND charge_grant.visitor_network_id = $2
				ORDER BY
					(charge_grant.revoke_time IS NULL AND $4 < charge_grant.expire_time) DESC,
					charge_grant.renew_time DESC,
					charge_grant.grant_id DESC
			`,
			visitorUserId,
			visitorNetworkId,
			monthStart,
			now.UTC(),
			monthStart.AddDate(0, 1, 0),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				grant := &TlsChargeGrant{
					VisitorUserId:    visitorUserId,
					VisitorNetworkId: visitorNetworkId,
					MonthStart:       monthStart,
				}
				server.Raise(result.Scan(
					&grant.GrantId,
					&grant.VisitorClientId,
					&grant.EndpointNetworkId,
					&grant.Host,
					&grant.Port,
					&grant.VisitorPays,
					&grant.IssueTime,
					&grant.RenewTime,
					&grant.ExpireTime,
					&grant.RevokeTime,
					&grant.MonthByteCount,
				))
				grants = append(grants, grant)
			}
		})
	})
	return grants
}

// What a visitor revokes: one grant, or with GrantId nil whatever it holds at Host and Port.
type RevokeTlsChargeGrantsArgs struct {
	// the caller: only its own grants and remembered sign-in
	VisitorUserId    server.Id
	VisitorNetworkId server.Id
	GrantId          *server.Id
	// the endpoint as a grant's row names it, and the origin the remembered sign-in is keyed by: read only by origin
	Host        string
	Port        int
	Origin      string
	RedirectUri string
}

// What a revoke did.
type RevokeTlsChargeGrantsResult struct {
	// the grants revoked by now and not past their expiry, each with its mark set
	GrantIds []server.Id
	// by origin: whether a remembered sign-in was forgotten
	Forgotten bool
}

// Revokes the visitor's grants at now, the rows first and then each one's mark, answering only once every mark is set
// (see the file header). A revoke by grant id also clears the remembered sign-in's accept_charge at the grant's origin,
// and answers ErrTlsChargeGrantUnknown where the caller holds no grant of the id. A revoke by origin also forgets the
// remembered sign-in, and one that finds nothing has nothing to do. Both do again what an earlier call left undone: a
// grant already revoked keeps its time and takes its mark again.
func RevokeTlsChargeGrants(ctx context.Context, args *RevokeTlsChargeGrantsArgs) (*RevokeTlsChargeGrantsResult, error) {
	if !server.SidecarMg5Linked() {
		return nil, ErrTlsChargeGrantUnavailable
	}
	type revokedGrant struct {
		grantId    server.Id
		expireTime time.Time
		first      bool
	}
	result := &RevokeTlsChargeGrantsResult{GrantIds: []server.Id{}}
	var revoked []*revokedGrant
	server.Tx(ctx, func(tx server.PgTx) {
		revoked = []*revokedGrant{}
		result.Forgotten = false
		origin := args.Origin
		if args.GrantId != nil {
			var host string
			var port int
			err := tx.QueryRow(ctx,
				`SELECT host, port FROM network_tls_charge_grant
				WHERE grant_id = $1 AND visitor_user_id = $2 AND visitor_network_id = $3`,
				*args.GrantId, args.VisitorUserId, args.VisitorNetworkId,
			).Scan(&host, &port)
			if errors.Is(err, pgx.ErrNoRows) {
				return
			}
			server.Raise(err)
			origin = TlsChargeGrantOrigin(host, port)
		}
		revokeTime := LockTlsSignInInTx(ctx, tx, args.VisitorUserId, origin)
		var rows server.PgResult
		var err error
		if args.GrantId != nil {
			rows, err = tx.Query(
				ctx,
				`
					WITH owned AS (
						SELECT grant_id, revoke_time IS NULL AS first_revoke
						FROM network_tls_charge_grant
						WHERE grant_id = $1 AND visitor_user_id = $2 AND visitor_network_id = $3
					)
					UPDATE network_tls_charge_grant AS charge_grant
					SET revoke_time = COALESCE(charge_grant.revoke_time, $4)
					FROM owned
					WHERE charge_grant.grant_id = owned.grant_id
					RETURNING charge_grant.grant_id, charge_grant.expire_time, owned.first_revoke
				`,
				*args.GrantId,
				args.VisitorUserId,
				args.VisitorNetworkId,
				revokeTime,
			)
		} else {
			rows, err = tx.Query(
				ctx,
				`
					UPDATE network_tls_charge_grant
					SET revoke_time = COALESCE(revoke_time, $5)
					WHERE
						visitor_user_id = $1 AND
						visitor_network_id = $2 AND
						host = $3 AND
						port = $4 AND
						(revoke_time IS NULL OR $5 < expire_time)
					RETURNING grant_id, expire_time, false
				`,
				args.VisitorUserId,
				args.VisitorNetworkId,
				args.Host,
				args.Port,
				revokeTime,
			)
		}
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				grant := &revokedGrant{}
				server.Raise(rows.Scan(&grant.grantId, &grant.expireTime, &grant.first))
				revoked = append(revoked, grant)
			}
		})
		if args.GrantId != nil {
			for _, grant := range revoked {
				// A replay restores the mark. Any consent granted since the first revoke stands.
				if !grant.first {
					continue
				}
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						UPDATE network_tls_sign_in
						SET accept_charge = false
						WHERE user_id = $1 AND network_id = $2 AND origin = $3
					`,
					args.VisitorUserId,
					args.VisitorNetworkId,
					origin,
				))
			}
			return
		}
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				DELETE FROM network_tls_sign_in
				WHERE user_id = $1 AND network_id = $2 AND origin = $3
			`,
			args.VisitorUserId,
			args.VisitorNetworkId,
			args.Origin,
		))
		result.Forgotten = 0 < tag.RowsAffected()
		// A forget also withdraws existing edge-login codes for this visitor and site, including a code redeemed
		// before the forget whose sign-in transaction has yet to run. The expiration sweep removes these rows.
		codeMatchesUser := "code.user_id = $1"
		if server.SidecarMg6Linked() {
			codeMatchesUser += ` OR EXISTS (
				SELECT 1 FROM network_member member
				WHERE member.member_id = code.user_id AND member.user_id = $1 AND member.network_id = $2
			)`
		}
		server.RaisePgResult(tx.Exec(ctx,
			`UPDATE oauth_authorization_code code
			SET expire_time = code.create_time, charge_grant_seal = NULL
			WHERE (`+codeMatchesUser+`) AND code.network_id = $2 AND code.client_id = $3 AND code.resource = $3
				AND code.redirect_uri = $4 AND $5 < code.expire_time`,
			args.VisitorUserId, args.VisitorNetworkId, origin, args.RedirectUri, revokeTime,
		))
	}, server.TxReadCommitted)
	if args.GrantId != nil && len(revoked) == 0 {
		return nil, ErrTlsChargeGrantUnknown
	}
	for _, grant := range revoked {
		if !server.NowUtc().Before(grant.expireTime.UTC()) {
			// past its expiry: no token of it is live, so there is nothing to mark
			continue
		}
		if err := setTlsChargeRevokedMark(ctx, grant.grantId, grant.expireTime); err != nil {
			return nil, err
		}
		result.GrantIds = append(result.GrantIds, grant.grantId)
	}
	return result, nil
}

// What an endpoint's network ends at a visitors-pay Off cutover: every grant at one of its endpoints.
type EndTlsEndpointChargeGrantsArgs struct {
	// the caller's own network, which published the endpoint
	EndpointNetworkId server.Id
	// the endpoint as a grant's row names it: the host its visitors' SNI names, and the port
	Host string
	Port int
}

// What an end did.
type EndTlsEndpointChargeGrantsResult struct {
	// the endpoint's grants not past their expiry, each revoked by now with its mark set, the ones revoked before
	// included
	GrantIds []server.Id
}

// Ends every visitor charge at the endpoint at now (the file header's ended): each grant of the endpoint not past its
// expiry is revoked, the rows first, a grant revoked already keeping its time, and then each one's mark is set,
// answering only once every mark is set. One whose mark could not be set answers ErrTlsChargeGrantUnmarked, and the
// same call again finishes it; a call that finds nothing has nothing to do. Remembered sign-ins are left alone.
func EndTlsEndpointChargeGrants(ctx context.Context, args *EndTlsEndpointChargeGrantsArgs) (*EndTlsEndpointChargeGrantsResult, error) {
	if !server.SidecarMg5Linked() {
		return nil, ErrTlsChargeGrantUnavailable
	}
	type endedGrant struct {
		grantId    server.Id
		expireTime time.Time
	}
	var ended []*endedGrant
	server.Tx(ctx, func(tx server.PgTx) {
		ended = []*endedGrant{}
		now := server.NowUtc()
		result, err := tx.Query(
			ctx,
			`
				UPDATE network_tls_charge_grant
				SET revoke_time = COALESCE(revoke_time, $4)
				WHERE
					endpoint_network_id = $1 AND
					host = $2 AND
					port = $3 AND
					$4 < expire_time
				RETURNING grant_id, expire_time
			`,
			args.EndpointNetworkId,
			args.Host,
			args.Port,
			now,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				grant := &endedGrant{}
				server.Raise(result.Scan(&grant.grantId, &grant.expireTime))
				ended = append(ended, grant)
			}
		})
	}, server.TxReadCommitted)
	endResult := &EndTlsEndpointChargeGrantsResult{GrantIds: []server.Id{}}
	for _, grant := range ended {
		if !server.NowUtc().Before(grant.expireTime.UTC()) {
			// past its expiry since: no token of it is live, so there is nothing to mark
			continue
		}
		if err := setTlsChargeRevokedMark(ctx, grant.grantId, grant.expireTime); err != nil {
			return nil, err
		}
		endResult.GrantIds = append(endResult.GrantIds, grant.grantId)
	}
	return endResult, nil
}

// The origin of an endpoint as its client_id writes it, 443 bare (QD-723).
func TlsChargeGrantOrigin(host string, port int) string {
	if port == 443 {
		return "https://" + host
	}
	return fmt.Sprintf("https://%s:%d", host, port)
}

// Redis receives an absolute expiration so time spent waiting or retrying cannot extend the mark's life.
func tlsChargeRevokedMarkExpiry(expireTime time.Time) time.Time {
	millisecond := expireTime.Truncate(time.Millisecond)
	if millisecond.Before(expireTime) {
		return millisecond.Add(time.Millisecond)
	}
	return millisecond
}

// Sets the mark through the grant's expiry. The SET produces the key event tlsedge watches.
func setTlsChargeRevokedMark(ctx context.Context, grantId server.Id, expireTime time.Time) (returnErr error) {
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.SetArgs(ctx, sidecar.TlsChargeRevokedKey(sidecar.Id(grantId)), tlsChargeRevokedMarkValue,
				redis.SetArgs{ExpireAt: tlsChargeRevokedMarkExpiry(expireTime)}).Err())
		})
	}, func(err error) {
		returnErr = fmt.Errorf("%w: %w", ErrTlsChargeGrantUnmarked, err)
	})
	return
}

// Sets each revoked, unexpired grant's mark that Redis does not hold (see the file header), a page of rows at a time by
// expiry. A mark that stands is left alone, so a page of them raises no key event. Returns how many it set, and more
// where it ran out of time or Redis did not answer.
func RemarkRevokedTlsChargeGrants(ctx context.Context, now time.Time) (remarkedCount int64, more bool) {
	return RemarkRevokedTlsChargeGrantsWithSettings(ctx, now, DefaultTlsChargeGrantSettings())
}

// RemarkRevokedTlsChargeGrants under settings.
func RemarkRevokedTlsChargeGrantsWithSettings(ctx context.Context, now time.Time, settings *TlsChargeGrantSettings) (remarkedCount int64, more bool) {
	remarkedCount, _, more = remarkRevokedTlsChargeGrantsFrom(ctx, now, nil, settings)
	return
}

// A position in the database's order for revocation recovery.
type tlsChargeRevocationKey struct {
	ExpireTime time.Time `json:"expire_time"`
	GrantId    server.Id `json:"grant_id"`
}

// The last completed page and the upper key fixed at the start of the sweep. A fresh sweep has no cursor.
type TlsChargeRevocationCursor struct {
	After     tlsChargeRevocationKey `json:"after"`
	Through   tlsChargeRevocationKey `json:"through"`
	SweepTime time.Time              `json:"sweep_time"`
}

// Captures the newest eligible revocation and the database's time, so incoming revocations cannot extend a sweep.
func newTlsChargeRevocationCursor(ctx context.Context, now time.Time) (cursor *TlsChargeRevocationCursor) {
	server.Db(ctx, func(conn server.PgConn) {
		start := &TlsChargeRevocationCursor{After: tlsChargeRevocationKey{ExpireTime: now}}
		err := conn.QueryRow(ctx, `
			SELECT expire_time, grant_id, statement_timestamp() AT TIME ZONE 'UTC'
			FROM network_tls_charge_grant
			WHERE revoke_time <= statement_timestamp() AT TIME ZONE 'UTC' AND $1 < expire_time
			ORDER BY expire_time DESC, grant_id DESC
			LIMIT 1`, now).Scan(&start.Through.ExpireTime, &start.Through.GrantId, &start.SweepTime)
		if errors.Is(err, pgx.ErrNoRows) {
			return
		}
		server.Raise(err)
		cursor = start
	})
	return
}

// Resumes a bounded pass, returning nil when it reaches the end. A Redis failure retries its page from the last
// successful cursor because an interrupted pipeline may have written only some of the marks.
func remarkRevokedTlsChargeGrantsFrom(ctx context.Context, now time.Time, cursor *TlsChargeRevocationCursor, settings *TlsChargeGrantSettings) (remarkedCount int64, next *TlsChargeRevocationCursor, more bool) {
	if !server.SidecarMg5Linked() {
		return 0, nil, false
	}
	now = now.UTC()
	deadline := time.Now().Add(settings.RemarkRunBudget)
	if cursor == nil {
		cursor = newTlsChargeRevocationCursor(ctx, now)
		if cursor == nil {
			return 0, nil, false
		}
	}
	position := *cursor
	for {
		page := []tlsChargeRevocationKey{}
		server.Db(ctx, func(conn server.PgConn) {
			page = page[:0]
			result, err := conn.Query(
				ctx,
				`
					SELECT grant_id, expire_time
					FROM network_tls_charge_grant
					WHERE
						($1, $2::uuid) < (expire_time, grant_id) AND
						(expire_time, grant_id) <= ($3, $4::uuid) AND
						$5 < expire_time AND revoke_time <= $6
					ORDER BY expire_time, grant_id
					LIMIT $7
				`,
				position.After.ExpireTime.UTC(),
				position.After.GrantId,
				position.Through.ExpireTime.UTC(),
				position.Through.GrantId,
				now,
				position.SweepTime.UTC(),
				settings.RemarkBatchSize,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var grant tlsChargeRevocationKey
					server.Raise(result.Scan(&grant.GrantId, &grant.ExpireTime))
					page = append(page, grant)
				}
			})
		})
		if len(page) == 0 {
			return remarkedCount, nil, false
		}
		var pageCount int64
		var markErr error
		server.HandleError(func() {
			server.Redis(ctx, func(r server.RedisClient) {
				pageCount = 0
				set := []*redis.StatusCmd{}
				_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
					currentTime := server.NowUtc()
					for _, grant := range page {
						if !currentTime.Before(grant.ExpireTime) {
							continue
						}
						set = append(set, pipe.SetArgs(
							ctx,
							sidecar.TlsChargeRevokedKey(sidecar.Id(grant.GrantId)),
							tlsChargeRevokedMarkValue,
							redis.SetArgs{Mode: "NX", ExpireAt: tlsChargeRevokedMarkExpiry(grant.ExpireTime)},
						))
					}
					return nil
				})
				if !errors.Is(err, redis.Nil) {
					server.Raise(err)
				}
				for _, command := range set {
					if errors.Is(command.Err(), redis.Nil) {
						continue
					}
					server.Raise(command.Err())
					pageCount += 1
				}
			})
		}, func(err error) {
			markErr = err
		})
		if markErr != nil {
			return remarkedCount, &position, true
		}
		remarkedCount += pageCount
		position.After = page[len(page)-1]
		if len(page) < settings.RemarkBatchSize ||
			(position.After.GrantId == position.Through.GrantId && position.After.ExpireTime.Equal(position.Through.ExpireTime)) {
			return remarkedCount, nil, false
		}
		if !time.Now().Before(deadline) || ctx.Err() != nil {
			return remarkedCount, &position, true
		}
	}
}

// The retention's batch: rows whose grant expired or was revoked before $1 and expired before $2, the oldest expiry
// first, skipping a visitor's or an endpoint's network that holds a live §21.9 hold.
const removeExpiredTlsChargeGrantsSql = `
	DELETE FROM network_tls_charge_grant
	WHERE grant_id IN (
		SELECT charge_grant.grant_id
		FROM network_tls_charge_grant charge_grant
		WHERE
			(
				charge_grant.expire_time < $1 OR
				(charge_grant.revoke_time < $1 AND charge_grant.expire_time < $2)
			) AND
			NOT EXISTS (
				SELECT 1
				FROM abuse_legal_hold hold
				WHERE
					hold.network_id IN (charge_grant.visitor_network_id, charge_grant.endpoint_network_id) AND
					hold.part = 0 AND
					(hold.expire_time IS NULL OR $2 < hold.expire_time)
			)
		ORDER BY charge_grant.expire_time
		LIMIT $3
		FOR UPDATE SKIP LOCKED
	)
`

// Deletes the rows Retention past their grant's expiry or revocation, oldest first, in batches. Returns how many went
// and whether the run left some for the next.
func RemoveExpiredTlsChargeGrants(ctx context.Context, now time.Time) (removedCount int64, more bool) {
	return RemoveExpiredTlsChargeGrantsWithSettings(ctx, now, DefaultTlsChargeGrantSettings())
}

// RemoveExpiredTlsChargeGrants under settings.
func RemoveExpiredTlsChargeGrantsWithSettings(ctx context.Context, now time.Time, settings *TlsChargeGrantSettings) (removedCount int64, more bool) {
	if !server.SidecarMg5Linked() {
		return 0, false
	}
	cutoff := now.UTC().Add(-settings.Retention)
	return removeRetentionBatches(
		ctx,
		RetentionTableTlsChargeGrant,
		settings.RetentionBatchSize,
		time.Now().Add(settings.RetentionRunBudget),
		func(tx server.PgTx) int64 {
			tag := server.RaisePgResult(tx.Exec(ctx, removeExpiredTlsChargeGrantsSql, cutoff, now.UTC(), settings.RetentionBatchSize))
			return tag.RowsAffected()
		},
	)
}

// The rest of tls-3's retention pass (RemoveExpiredTlsConnectionDays): the marks Redis lost, the grants past their
// retention and the remembered sign-ins past theirs. Whether any left work behind.
func runTlsChargeGrantPass(ctx context.Context, now time.Time) (more bool) {
	_, more = runTlsChargeGrantPassFrom(ctx, now, nil, DefaultTlsChargeGrantSettings())
	return
}

// Runs the day, charge-grant and sign-in retention passes, resuming revocation mark recovery from cursor.
func RunTlsConnectionRetention(ctx context.Context, now time.Time, cursor *TlsChargeRevocationCursor, settings *TlsChargeGrantSettings) (removedDayCount int64, next *TlsChargeRevocationCursor, more bool) {
	if !server.SidecarMg5Linked() {
		return 0, nil, false
	}
	removedDayCount, moreDays := removeExpiredTlsConnectionDayRows(ctx, now)
	next, moreGrants := runTlsChargeGrantPassFrom(ctx, now, cursor, settings)
	return removedDayCount, next, moreDays || moreGrants
}

// Runs TLS-5's part of retention, which includes the resumable revocation mark repair.
func runTlsChargeGrantPassFrom(ctx context.Context, now time.Time, cursor *TlsChargeRevocationCursor, settings *TlsChargeGrantSettings) (next *TlsChargeRevocationCursor, more bool) {
	remarkedCount, next, moreMarks := remarkRevokedTlsChargeGrantsFrom(ctx, now, cursor, settings)
	if 0 < remarkedCount {
		glog.Infof("[tlscharge]set %d revocation marks Redis did not hold\n", remarkedCount)
	}
	_, moreGrants := RemoveExpiredTlsChargeGrantsWithSettings(ctx, now, settings)
	_, moreSignIns := RemoveExpiredTlsSignIns(ctx, now)
	return next, moreMarks || moreGrants || moreSignIns
}
