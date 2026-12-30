// The waiting list of a program that isn't open to everybody yet
// (network_early_access, early_access_schema.go). The beta of Burner and Bot is
// the program "sidecar".
//
// A network asks once and keeps its place, whatever it sends again. It may leave
// while it waits, which deletes its row, and asking again joins at the end. One
// that is in can't leave here: its devices, mail and files are set up by then
// (the owner, 2026-12-29).
//
// The list has a read of its own, which only a page about the program asks. It
// is no part of the plan answer: every app reads that one all the time, and
// nothing about a list may slow it down or break it.
//
// The place in line is real: the rows ahead and the rows in all, counted in one
// snapshot, never rounded or estimated. It only goes down. A new row's time is
// after every waiting row's, whatever the api hosts' clocks say, since the
// requests of one program take turns, and rows ahead only leave.
//
// Nothing here reads or stores an address, an email, a device or a platform.
package model

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Where a network stands. The table has the last two.
const (
	// it may ask
	EarlyAccessStateOut = "out"
	// it has to create an account first: nobody can sign in to it again, so its
	// place would be lost
	EarlyAccessStateGuest      = "guest"
	EarlyAccessStateWaitlisted = "waitlisted"
	EarlyAccessStateAdmitted   = "admitted"
)

// The codes of a refusal. The apps read them, never the message.
const (
	EarlyAccessErrorNotSignInToken = "not_sign_in_token"
	EarlyAccessErrorClosed         = "closed"
	EarlyAccessErrorRateLimited    = "rate_limited"
	// asking, of an account in EarlyAccessStateGuest
	EarlyAccessErrorGuest = "guest"
	// leaving, of a network that is in
	EarlyAccessErrorAdmitted = "admitted"
)

// The bodies never name a network: a call acts on the signed-in one.
type EarlyAccessArgs struct {
	Program string `json:"program"`
}

type EarlyAccessError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Either a refusal or where the network stands, which every call answers, so a
// page never asks a second time.
type EarlyAccessResult struct {
	Error *EarlyAccessError `json:"error,omitempty"`
	// out, guest, waitlisted or admitted
	State string `json:"state,omitempty"`
	// when it asked; absent for one that didn't
	RequestTime *time.Time `json:"request_time,omitempty"`
	// while it waits: 1 for the front, and how many wait in all
	Position int64 `json:"position,omitempty"`
	Waiting  int64 `json:"waiting,omitempty"`
}

// How often a network may ask and leave. The two are counted apart, so that
// asking too often never keeps anybody on the list.
type EarlyAccessActionSettings struct {
	AttemptLimit int
	Window       time.Duration
}

func DefaultEarlyAccessActionSettings() *EarlyAccessActionSettings {
	return &EarlyAccessActionSettings{AttemptLimit: 10, Window: time.Hour}
}

// Where the caller's network stands.
func GetEarlyAccess(args *EarlyAccessArgs, clientSession *session.ClientSession) (*EarlyAccessResult, error) {
	if refusal := refuseEarlyAccessCall(args, clientSession); refusal != nil {
		return refusal, nil
	}
	return standEarlyAccess(args, clientSession), nil
}

// Puts the caller's network on the program's list.
func RequestEarlyAccess(args *EarlyAccessArgs, clientSession *session.ClientSession) (*EarlyAccessResult, error) {
	return requestEarlyAccess(args, clientSession, DefaultEarlyAccessActionSettings())
}

func requestEarlyAccess(args *EarlyAccessArgs, clientSession *session.ClientSession, settings *EarlyAccessActionSettings) (*EarlyAccessResult, error) {
	if refusal := spendEarlyAccessAttempt(args, clientSession, "early_access_request", settings); refusal != nil {
		return refusal, nil
	}
	if isEarlyAccessGuest(clientSession) {
		return refuseEarlyAccess(EarlyAccessErrorGuest, "Create an account to join the beta."), nil
	}
	joinEarlyAccess(clientSession.Ctx, clientSession.ByJwt.NetworkId, args.Program, server.NowUtc())
	return standEarlyAccess(args, clientSession), nil
}

// Takes the caller's network off the program's list.
func LeaveEarlyAccess(args *EarlyAccessArgs, clientSession *session.ClientSession) (*EarlyAccessResult, error) {
	return leaveEarlyAccess(args, clientSession, DefaultEarlyAccessActionSettings())
}

func leaveEarlyAccess(args *EarlyAccessArgs, clientSession *session.ClientSession, settings *EarlyAccessActionSettings) (*EarlyAccessResult, error) {
	if refusal := spendEarlyAccessAttempt(args, clientSession, "early_access_leave", settings); refusal != nil {
		return refusal, nil
	}
	if !leaveEarlyAccessWaitlist(clientSession.Ctx, clientSession.ByJwt.NetworkId, args.Program) {
		return refuseEarlyAccess(EarlyAccessErrorAdmitted, "You're in the beta. Only the waitlist can be left."), nil
	}
	return standEarlyAccess(args, clientSession), nil
}

// Read from the account, since a renewed sign-in no longer says guest.
func isEarlyAccessGuest(clientSession *session.ClientSession) bool {
	return clientSession.ByJwt.LagGuest || !HasAnyAuthMethod(clientSession.Ctx, clientSession.ByJwt.UserId)
}

func standEarlyAccess(args *EarlyAccessArgs, clientSession *session.ClientSession) *EarlyAccessResult {
	if access := getNetworkEarlyAccess(clientSession.Ctx, clientSession.ByJwt.NetworkId, args.Program); access != nil {
		return access
	}
	if isEarlyAccessGuest(clientSession) {
		return &EarlyAccessResult{State: EarlyAccessStateGuest}
	}
	return &EarlyAccessResult{State: EarlyAccessStateOut}
}

func refuseEarlyAccess(code string, message string) *EarlyAccessResult {
	return &EarlyAccessResult{Error: &EarlyAccessError{Code: code, Message: message}}
}

// What every call asks first: a person's own sign-in, and a program that takes
// requests. Nil once it may go on.
func refuseEarlyAccessCall(args *EarlyAccessArgs, clientSession *session.ClientSession) *EarlyAccessResult {
	if !networkEmbedUserSession(clientSession) {
		return refuseEarlyAccess(EarlyAccessErrorNotSignInToken, "Sign in to join the beta.")
	}
	if !EarlyAccess().Open(args.Program) {
		return refuseEarlyAccess(EarlyAccessErrorClosed, "This beta takes no requests.")
	}
	return nil
}

// A call that changes the list spends an attempt of the network's hour too.
func spendEarlyAccessAttempt(args *EarlyAccessArgs, clientSession *session.ClientSession, action string, settings *EarlyAccessActionSettings) *EarlyAccessResult {
	if refusal := refuseEarlyAccessCall(args, clientSession); refusal != nil {
		return refusal
	}
	if err := CheckAndRecordAccountActionRateLimit(clientSession.Ctx, clientSession.ByJwt.NetworkId, action, settings.AttemptLimit, settings.Window); err != nil {
		return refuseEarlyAccess(EarlyAccessErrorRateLimited, "Please try again later.")
	}
	return nil
}

// Puts the network at the end of the program's list at now. One that waits or is
// in already stays as it is. Asks nothing of the config or the account.
func joinEarlyAccess(ctx context.Context, networkId server.Id, program string, now time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		// One request of the program at a time until its commit, so that the
		// newest time below stays the newest. The insert's snapshot is taken
		// after the wait, which read committed gives it.
		server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('early_access_request:' || $1, 0))`, program))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_early_access (network_id, program, state, request_time)
				SELECT $1, $2::varchar, 'waitlisted', greatest($3, max(request_time) + interval '1 microsecond')
				FROM network_early_access
				WHERE program = $2 AND state = 'waitlisted'
				ON CONFLICT (network_id, program) DO NOTHING
			`,
			networkId,
			program,
			now.UTC(),
		))
	}, server.TxReadCommitted)
}

// Takes a waiting network off the program's list, and says whether it is off:
// false for one that is in, which keeps its row.
func leaveEarlyAccessWaitlist(ctx context.Context, networkId server.Id, program string) (off bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`DELETE FROM network_early_access WHERE network_id = $1 AND program = $2 AND state = 'waitlisted'`,
			networkId,
			program,
		))
		server.Raise(tx.QueryRow(
			ctx,
			`SELECT NOT EXISTS (SELECT 1 FROM network_early_access WHERE network_id = $1 AND program = $2)`,
			networkId,
			program,
		).Scan(&off))
	})
	return
}

// The network's row, nil for one that never asked or has left. The line is
// counted only for a network that waits.
func getNetworkEarlyAccess(ctx context.Context, networkId server.Id, program string) (access *EarlyAccessResult) {
	server.Db(ctx, func(conn server.PgConn) {
		read := &EarlyAccessResult{}
		err := conn.QueryRow(
			ctx,
			`
				SELECT mine.state, mine.request_time, line.position, line.waiting
				FROM network_early_access mine
				CROSS JOIN LATERAL (
					SELECT
						count(*) FILTER (WHERE (one.request_time, one.network_id) <= (mine.request_time, mine.network_id)) AS position,
						count(*) AS waiting
					FROM network_early_access one
					WHERE mine.state = 'waitlisted' AND one.program = mine.program AND one.state = 'waitlisted'
				) line
				WHERE mine.network_id = $1 AND mine.program = $2
			`,
			networkId,
			program,
		).Scan(&read.State, &read.RequestTime, &read.Position, &read.Waiting)
		if errors.Is(err, pgx.ErrNoRows) {
			return
		}
		server.Raise(err)
		access = read
	})
	return
}
