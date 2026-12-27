package model

// Network names as identity (sidecar DESIGN-NAMES.md; the tables are
// server/db_migrations_network_names.go's): what ties a name to its network, the history of a name, how long a name that
// was let go is held, names nobody can have, and what holds a name still or hides it.
//
//   - Binding: a name with no row is tied by nothing. "x" ties it to the X account that claimed it, by the X user id,
//     never by the handle's text (S1). "decision" ties it to a person's decision, which no X claim takes (S5). A
//     network that lets a name go lets its binding go.
//   - History: a row each time a name leaves a network or comes to one, kept 13 months. It says how long a name was held,
//     whether it changed hands in the last 90 days (S10), and whether a displaced network's next rename is free (S7).
//   - Hold: a name that was held 30 days or more is held 90 days once let go, any other 24 hours, and a network's
//     deletion writes the same hold. The network that let it go may take it back meanwhile (Q-NAME-30).
//   - Mail: network_name_mail names the network that first received mail at a name's address. No other network's mail is
//     ever taken there (S6).
//
// The claim by X is network_name_claim_model.go, the move network_name_move_model.go, cases network_name_case_model.go.
// Nothing here touches the group's tables unless the binary links it (server.NetworkNamesLinked).

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
)

// Tunables of the names.
type NetworkNamesSettings struct {
	// the time a holder has before an X claim moves the name (Q-NAME-1)
	NoticeWindow time.Duration
	// the youngest X account that displaces a holder without a person (S2)
	XAccountMinAge time.Duration
	// one displacing claim per X account and per network in this window (S12)
	ClaimWindow time.Duration
	// so many refused claims within RefusedWindow end claims for it
	RefusedLimit  int
	RefusedWindow time.Duration
	// how often a waiting claim's handle is read again at X, how soon after a failed read, and how long X may stay
	// silent before the claim ends
	CheckInterval time.Duration
	UnreadRetry   time.Duration
	UnreadWindow  time.Duration
	// how long before the move the holder is reminded
	RemindBefore time.Duration

	// a name held for HeldLong or longer is held LongHold once let go, any other the rename's own ReclaimCooldown
	HeldLong time.Duration
	LongHold time.Duration
	// how long a name says that it changed hands (S10)
	ChangedHandsWindow time.Duration
	// history, and a claim after its end
	HistoryRetention time.Duration

	// a case (section 3): the holder's answer and its one extension, what a claimant has to complete a claim, the
	// decision in business days, the move after it, the appeal, and a claimant without a network
	AnswerWindow     time.Duration
	AnswerExtension  time.Duration
	IncompleteWindow time.Duration
	NoticeDays       int
	DecideDays       int
	MoveWindow       time.Duration
	AppealWindow     time.Duration
	TakeWindow       time.Duration
	// a report's decision that asks for another name
	RenameWindow time.Duration
	// what the agent set alone ends then, unless a person kept it (section 4)
	InterimWindow time.Duration
	// a case after it closed
	CaseRetention time.Duration
	// the reports and rights claims one address sends in a day, and about one name
	ReportsPerAddress int
	ReportsPerName    int
	RightsPerClaimant int

	// the most rows one step of a pass takes
	PassBatchCount int
	// how often a generated name is drawn before the move waits for the next pass
	NameDrawCount int
}

func DefaultNetworkNamesSettings() *NetworkNamesSettings {
	day := 24 * time.Hour
	return &NetworkNamesSettings{
		NoticeWindow:       7 * day,
		XAccountMinAge:     90 * day,
		ClaimWindow:        30 * day,
		RefusedLimit:       3,
		RefusedWindow:      90 * day,
		CheckInterval:      day,
		UnreadRetry:        time.Hour,
		UnreadWindow:       3 * day,
		RemindBefore:       2 * day,
		HeldLong:           30 * day,
		LongHold:           90 * day,
		ChangedHandsWindow: 90 * day,
		HistoryRetention:   395 * day,
		AnswerWindow:       20 * day,
		AnswerExtension:    7 * day,
		IncompleteWindow:   14 * day,
		NoticeDays:         1,
		DecideDays:         5,
		MoveWindow:         7 * day,
		AppealWindow:       183 * day,
		TakeWindow:         30 * day,
		RenameWindow:       7 * day,
		InterimWindow:      day,
		CaseRetention:      395 * day,
		ReportsPerAddress:  20,
		ReportsPerName:     200,
		RightsPerClaimant:  5,
		PassBatchCount:     100,
		NameDrawCount:      16,
	}
}

// What ties a name to its network.
const (
	NetworkNameBindingX        = "x"
	NetworkNameBindingDecision = "decision"
)

// Why a name left a network or came to one.
const (
	NetworkNameCauseRename = "rename"
	NetworkNameCauseDelete = "delete"
	// an X claim: of a free name, after the notice, and handed over by its holder
	NetworkNameCauseXFree   = "x_free"
	NetworkNameCauseXTime   = "x_time"
	NetworkNameCauseXHanded = "x_handed"
	// a person's decision, and its reversal on appeal
	NetworkNameCauseDecision = "decision"
	NetworkNameCauseReversal = "reversal"
	// the network took another name because its own went
	NetworkNameCauseDisplaced = "displaced"
	// the address made from the name became its new network's, which the name's own move didn't do
	NetworkNameCauseAddress = "address"
)

// The causes by which a name went to another network against or with its holder's word, not by a rename of its own.
var networkNameMoveCauses = []string{
	NetworkNameCauseXTime,
	NetworkNameCauseXHanded,
	NetworkNameCauseDecision,
	NetworkNameCauseReversal,
}

// What holds a name still, and what keeps it out of public lists.
const (
	NetworkNameRestrictionFreeze = "freeze"
	NetworkNameRestrictionHide   = "hide"
)

// The admin events of a name (§7.11). No name is said (I-13): the network is the target.
const (
	AdminEventActionNetworkNameClaim       = "network.name_claim"
	AdminEventActionNetworkNameClaimCancel = "network.name_claim_cancel"
	AdminEventActionNetworkNameObject      = "network.name_claim_object"
	AdminEventActionNetworkNameMove        = "network.name_move"
	AdminEventActionNetworkNameAnswer      = "network.name_case_answer"
	AdminEventActionNetworkNameAppeal      = "network.name_case_appeal"
)

// Why something about a name was refused, as the routes answer it: the sdk's SidecarNameError* values.
type NetworkNameError struct {
	Code string
	// when to ask again
	RetryAt *time.Time
}

func (self *NetworkNameError) Error() string {
	return "network name: " + self.Code
}

const (
	NetworkNameErrorFailed      = "failed"
	NetworkNameErrorChanged     = "changed"
	NetworkNameErrorNotAllowed  = "not_allowed"
	NetworkNameErrorXOff        = "x_off"
	NetworkNameErrorXCancelled  = "x_cancelled"
	NetworkNameErrorXFailed     = "x_failed"
	NetworkNameErrorNotStarted  = "not_started_here"
	NetworkNameErrorExpired     = "expired"
	NetworkNameErrorNameInvalid = "name_invalid"
	NetworkNameErrorNameTaken   = "name_taken"
	NetworkNameErrorNameSame    = "name_same"
	NetworkNameErrorSettled     = "settled"
	NetworkNameErrorLimit       = "limit"
	NetworkNameErrorNoCase      = "no_case"
	NetworkNameErrorLink        = "link"
	NetworkNameErrorEmail       = "email"
	NetworkNameErrorMissing     = "missing"
	NetworkNameErrorLong        = "long"
	NetworkNameErrorTooSoon     = "too_soon"
	NetworkNameErrorUnavailable = "unavailable"
	// the claimant's own claim on the name is still open
	NetworkNameErrorClaimOpen = "claim_open"
)

func networkNameRefusal(code string) *NetworkNameError {
	return &NetworkNameError{Code: code}
}

// The refusal of an error, nil for another error.
func NetworkNameErrorOf(err error) *NetworkNameError {
	var refusal *NetworkNameError
	if errors.As(err, &refusal) {
		return refusal
	}
	return nil
}

// Raised to roll a transaction back with a refusal.
type networkNameAbort struct {
	err error
}

// Runs one names transaction: callback's error rolls it back and is returned. taken is a unique name that another
// network committed first. The transaction is read committed and takes its locks itself, since a move writes the DNS
// zones, whose writers must read what others committed under their locks.
func networkNamesTx(ctx context.Context, callback func(tx server.PgTx) error) (returnErr error) {
	defer func() {
		if r := recover(); r != nil {
			if abort, ok := r.(networkNameAbort); ok {
				returnErr = abort.err
				return
			}
			if err, ok := r.(error); ok && errors.Is(err, errNetworkNameTaken) {
				returnErr = networkNameRefusal(NetworkNameErrorNameTaken)
				return
			}
			panic(r)
		}
	}()
	return dnsCatchRefusal(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			if err := callback(tx); err != nil {
				panic(networkNameAbort{err: err})
			}
		}, server.TxReadCommitted)
	})
}

// Serializes everything that decides who has the name, to the transaction's end. Callers that take two names take them
// in order.
func lockNetworkNamesInTx(ctx context.Context, tx server.PgTx, names ...string) {
	names = slices.Clone(names)
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		if name == "" {
			continue
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`SELECT pg_advisory_xact_lock(hashtextextended('network_name:' || $1::text, 0))`,
			name,
		))
	}
}

// What ties a name.
type NetworkNameBinding struct {
	NetworkName string
	// nil while a decided name waits for its claimant to make a network
	NetworkId    *server.Id
	Kind         string
	XUserId      string
	XHandle      string
	XAccountTime *time.Time
	CaseId       *server.Id
	ShowHandle   bool
	HoldTime     *time.Time
	CreateTime   time.Time
}

const networkNameBindingColumns = `
	network_name, network_id, kind, COALESCE(x_user_id, ''), COALESCE(x_handle, ''), x_account_time, case_id, show_handle,
	hold_time, create_time
`

func scanNetworkNameBinding(result server.PgResult) *NetworkNameBinding {
	binding := &NetworkNameBinding{}
	server.Raise(result.Scan(
		&binding.NetworkName, &binding.NetworkId, &binding.Kind, &binding.XUserId, &binding.XHandle, &binding.XAccountTime,
		&binding.CaseId, &binding.ShowHandle, &binding.HoldTime, &binding.CreateTime,
	))
	return binding
}

// The name's binding at now, nil for none. A decided name whose wait for a network ended ties nothing.
func getNetworkNameBindingInTx(ctx context.Context, query server.PgCanQuery, name string, now time.Time) *NetworkNameBinding {
	if !server.NetworkNamesLinked() {
		return nil
	}
	var binding *NetworkNameBinding
	result, err := query.Query(
		ctx,
		`
			SELECT `+networkNameBindingColumns+` FROM network_name_binding
			WHERE network_name = $1 AND (network_id IS NOT NULL OR $2 < hold_time)
		`,
		name,
		now.UTC(),
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			binding = scanNetworkNameBinding(result)
		}
	})
	return binding
}

func deleteNetworkNameBindingInTx(ctx context.Context, tx server.PgTx, name string) {
	if !server.NetworkNamesLinked() {
		return
	}
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_name_binding WHERE network_name = $1`, name))
}

func setNetworkNameBindingInTx(ctx context.Context, tx server.PgTx, binding *NetworkNameBinding, now time.Time) {
	deleteNetworkNameBindingInTx(ctx, tx, binding.NetworkName)
	text := func(value string) *string {
		if value == "" {
			return nil
		}
		return &value
	}
	var checkTime *time.Time
	if binding.Kind == NetworkNameBindingX {
		checkTime = &now
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_name_binding (
				network_name, network_id, kind, x_user_id, x_handle, x_account_time, x_check_time, case_id, show_handle,
				hold_time, create_time
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		`,
		binding.NetworkName,
		binding.NetworkId,
		binding.Kind,
		text(binding.XUserId),
		text(binding.XHandle),
		binding.XAccountTime,
		checkTime,
		binding.CaseId,
		binding.ShowHandle,
		binding.HoldTime,
		now.UTC(),
	))
}

// One line of a name's history.
type networkNameHistoryRow struct {
	name          string
	fromNetworkId *server.Id
	toNetworkId   *server.Id
	cause         string
	claimId       *server.Id
	caseId        *server.Id
}

func addNetworkNameHistoryInTx(ctx context.Context, tx server.PgTx, row *networkNameHistoryRow, now time.Time) {
	if !server.NetworkNamesLinked() || row.name == "" {
		return
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_name_history (
				history_id, network_name, from_network_id, to_network_id, cause, claim_id, case_id, create_time
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		`,
		server.NewId(),
		row.name,
		row.fromNetworkId,
		row.toNetworkId,
		row.cause,
		row.claimId,
		row.caseId,
		now.UTC(),
	))
}

// Since when the network has had the name: the day it came by the history, else the day the network was made, which is
// what a name older than the history was held for at most.
func networkNameHeldSinceInTx(ctx context.Context, query server.PgCanQuery, networkId server.Id, name string) (since time.Time) {
	if server.NetworkNamesLinked() {
		found := false
		result, err := query.Query(
			ctx,
			`
				SELECT create_time FROM network_name_history
				WHERE network_name = $1 AND to_network_id = $2 AND cause <> $3
				ORDER BY create_time DESC
				LIMIT 1
			`,
			name,
			networkId,
			NetworkNameCauseAddress,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&since))
				found = true
			}
		})
		if found {
			return since
		}
	}
	result, err := query.Query(ctx, `SELECT create_time FROM network WHERE network_id = $1`, networkId)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&since))
		}
	})
	return since
}

// The network lets the name go (Q-NAME-30): it is held for nobody but this network, its binding goes, and the history
// says why. cooldown is the hold of a name that was held for a short time.
func letNetworkNameGoInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	name string,
	cause string,
	cooldown time.Duration,
	now time.Time,
) {
	if !server.NetworkNamesLinked() {
		releaseNetworkNameInTx(ctx, tx, name, now.Add(cooldown))
		return
	}
	settings := DefaultNetworkNamesSettings()
	if since := networkNameHeldSinceInTx(ctx, tx, networkId, name); !now.Before(since.Add(settings.HeldLong)) {
		cooldown = max(cooldown, settings.LongHold)
	}
	releaseNetworkNameInTx(ctx, tx, name, now.Add(cooldown))
	server.RaisePgResult(tx.Exec(
		ctx,
		`UPDATE network_name_reclaim SET network_id = $2 WHERE old_name = $1`,
		name,
		networkId,
	))
	deleteNetworkNameBindingInTx(ctx, tx, name)
	addNetworkNameHistoryInTx(ctx, tx, &networkNameHistoryRow{name: name, fromNetworkId: &networkId, cause: cause}, now)
	// a claim that waits for this name need not wait for its day: the next pass reads the handle and finishes it
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_name_claim SET next_check_time = $3
			WHERE network_name = $1 AND holder_network_id = $2 AND end_time IS NULL AND state = $4
		`,
		name,
		networkId,
		now.UTC(),
		NetworkNameClaimWaiting,
	))
}

// The network took a name by itself: nothing holds it for the network any more, and the history says since when it has it.
func takeNetworkNameInTx(ctx context.Context, tx server.PgTx, networkId server.Id, name string, cause string, now time.Time) {
	if !server.NetworkNamesLinked() {
		return
	}
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_name_reclaim WHERE old_name = $1 AND network_id = $2`, name, networkId))
	addNetworkNameHistoryInTx(ctx, tx, &networkNameHistoryRow{name: name, toNetworkId: &networkId, cause: cause}, now)
}

// The hold on a name at now: until when, and for which network it is none. held is false where nobody let it go lately.
func networkNameHoldInTx(ctx context.Context, query server.PgCanQuery, name string, now time.Time) (until time.Time, releaser *server.Id, held bool) {
	releaserColumn := `NULL::uuid`
	if server.NetworkNamesLinked() {
		releaserColumn = `network_id`
	}
	result, err := query.Query(
		ctx,
		`SELECT cool_down_until, `+releaserColumn+` FROM network_name_reclaim WHERE old_name = $1 AND $2 < cool_down_until`,
		name,
		now.UTC(),
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&until, &releaser))
			held = true
		}
	})
	return
}

// Whether a name is held for somebody else by the names' own tables at now, for a network that wants it by a rename or
// by being made: reserved by a decision, kept for a claimant who has no network yet, claimed by another network whose
// claim a person or the time decides, or decided away from the network that has or had it.
func networkNameKeptInTx(ctx context.Context, query server.PgCanQuery, networkId *server.Id, name string, now time.Time) bool {
	if !server.NetworkNamesLinked() {
		return false
	}
	return networkNameExistsInTx(
		ctx,
		query,
		`
			SELECT
				EXISTS (SELECT 1 FROM network_name_reserved WHERE network_name = $1) OR
				EXISTS (
					SELECT 1 FROM network_name_binding
					WHERE network_name = $1 AND network_id IS NULL AND $2 < hold_time
				) OR
				EXISTS (
					SELECT 1 FROM network_name_claim
					WHERE network_name = $1 AND end_time IS NULL AND claimant_network_id IS DISTINCT FROM $3
				) OR
				EXISTS (
					SELECT 1 FROM network_name_case
					WHERE network_name = $1 AND close_time IS NULL AND decision IN ('upheld', 'rename')
				)
		`,
		name,
		now.UTC(),
		networkId,
	)
}

// The one bool a statement answers.
func networkNameExistsInTx(ctx context.Context, query server.PgCanQuery, sql string, args ...any) (exists bool) {
	result, err := query.Query(ctx, sql, args...)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&exists))
		}
	})
	return
}

// Whether a person decides about the name now: a case about it is open, or a person's or the agent's word holds it. A
// claim by rights that isn't checked, and reports nobody has looked at, hold nothing: anybody can send one.
func networkNameCaseOpenInTx(ctx context.Context, query server.PgCanQuery, name string, exceptCaseId *server.Id, now time.Time) bool {
	return networkNameExistsInTx(
		ctx,
		query,
		`
			SELECT
				EXISTS (
					SELECT 1 FROM network_name_case
					WHERE network_name = $1 AND close_time IS NULL AND case_id IS DISTINCT FROM $3
						AND state NOT IN ('checking', 'incomplete')
				) OR
				EXISTS (
					SELECT 1 FROM network_name_restriction
					WHERE network_name = $1 AND kind = $4 AND case_id IS DISTINCT FROM $3
						AND (expire_time IS NULL OR $2 < expire_time)
				)
		`,
		name,
		now.UTC(),
		exceptCaseId,
		NetworkNameRestrictionFreeze,
	)
}

// Whether the network's name is kept out of public lists. A name's own network always sees it.
const networkNameHiddenSql = `
	EXISTS (
		SELECT 1 FROM network_name_restriction
		WHERE network_name_restriction.network_name = network.network_name AND network_name_restriction.kind = 'hide'
			AND (network_name_restriction.expire_time IS NULL OR now() AT TIME ZONE 'utc' < network_name_restriction.expire_time)
	)
`

// Ends a condition for a name that is shown to others: nothing where the tables aren't linked.
func networkNameShownSql() string {
	if !server.NetworkNamesLinked() {
		return ""
	}
	return " AND NOT " + networkNameHiddenSql
}

// The names among these that are kept out of public lists.
func HiddenNetworkNames(ctx context.Context, names []string) map[string]bool {
	hidden := map[string]bool{}
	if !server.NetworkNamesLinked() || len(names) == 0 {
		return hidden
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT network_name FROM network WHERE network_name = ANY($1) AND `+networkNameHiddenSql,
			names,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var name string
				server.Raise(result.Scan(&name))
				hidden[name] = true
			}
		})
	})
	return hidden
}

// When the name went to another network within the last 90 days, zero for no (S10): what a name follows as text is said
// to the person who types it. A rename and a network's own new name are no change of hands.
func NetworkNameChangedTime(ctx context.Context, name string) (changedTime time.Time) {
	if !server.NetworkNamesLinked() || name == "" {
		return
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT create_time FROM network_name_history
				WHERE network_name = $1 AND cause = ANY($2) AND from_network_id IS NOT NULL AND $3 <= create_time
				ORDER BY create_time DESC
				LIMIT 1
			`,
			strings.ToLower(strings.TrimSpace(name)),
			networkNameMoveCauses,
			server.NowUtc().Add(-DefaultNetworkNamesSettings().ChangedHandsWindow),
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&changedTime))
			}
		})
	})
	return
}

// NetworkNameChangedTime in unix milliseconds, 0 for none: the name_changed_ms of the routes.
func NetworkNameChangedMs(ctx context.Context, name string) int64 {
	if changedTime := NetworkNameChangedTime(ctx, name); !changedTime.IsZero() {
		return changedTime.UnixMilli()
	}
	return 0
}

// A name of the network that went to another one: the last one, and whether the rename after it is still to come, which
// is outside the day's limit (S7).
type networkNameMoved struct {
	name       string
	moveTime   time.Time
	freeRename bool
}

func getNetworkNameMovedInTx(ctx context.Context, query server.PgCanQuery, networkId server.Id, now time.Time) *networkNameMoved {
	if !server.NetworkNamesLinked() {
		return nil
	}
	var moved *networkNameMoved
	result, err := query.Query(
		ctx,
		`
			SELECT
				moved.network_name,
				moved.create_time,
				NOT EXISTS (
					SELECT 1 FROM network_name_history later
					WHERE later.from_network_id = $1 AND moved.create_time < later.create_time
				)
			FROM network_name_history moved
			WHERE moved.from_network_id = $1 AND moved.cause = ANY($2) AND $3 <= moved.create_time
			ORDER BY moved.create_time DESC
			LIMIT 1
		`,
		networkId,
		networkNameMoveCauses,
		now.Add(-DefaultNetworkNamesSettings().ChangedHandsWindow).UTC(),
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			moved = &networkNameMoved{}
			server.Raise(result.Scan(&moved.name, &moved.moveTime, &moved.freeRename))
		}
	})
	return moved
}

// Whether the session may change the network's name: the personal network's owner, or a Team's Owner or Admin, by their
// own sign-in. A device's token is never one: a network gives those to devices, agents and an Embed app's users.
func networkNameActs(ctx context.Context, clientSession *session.ClientSession) bool {
	if clientSession == nil || clientSession.ByJwt == nil || clientSession.ByJwt.ClientId != nil {
		return false
	}
	owns := false
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT EXISTS (SELECT 1 FROM network WHERE network_id = $1 AND admin_user_id = $2)`,
			clientSession.ByJwt.NetworkId,
			clientSession.ByJwt.UserId,
		).Scan(&owns))
	})
	return owns || memberRenamesNetwork(ctx, clientSession)
}

// The network name an X handle stands for (Q-NAME-10): lowercase, with "_" as "-". A handle that makes no name says why.
func NetworkNameOfXHandle(handle string) (name string, reason string) {
	name = strings.ReplaceAll(strings.ToLower(strings.TrimPrefix(strings.TrimSpace(handle), "@")), "_", "-")
	if len(name) < 5 {
		return "", NetworkNameReasonShort
	}
	if validated, err := ValidateNetworkName(name); err != nil || validated != name {
		return "", NetworkNameReasonShape
	}
	switch err := sidecar.ValidateDnsName(name); {
	case errors.Is(err, sidecar.ErrDnsNameReserved):
		return name, NetworkNameReasonReserved
	case errors.Is(err, sidecar.ErrDnsNameBrandConfusable):
		return name, NetworkNameReasonBrand
	case err != nil:
		return "", NetworkNameReasonShape
	}
	if reservedNetworkName(name) {
		return name, NetworkNameReasonReserved
	}
	return name, ""
}

// The day so many business days after now, Saturday and Sunday being none.
func afterBusinessDays(now time.Time, days int) time.Time {
	for 0 < days {
		now = now.AddDate(0, 0, 1)
		if weekday := now.Weekday(); weekday != time.Saturday && weekday != time.Sunday {
			days -= 1
		}
	}
	return now
}
