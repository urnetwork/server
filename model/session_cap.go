// The session cap (pro.yml max_sessions, enforce_session_cap), an Embed
// network's cap that follows its client allowance, the exemption it shares
// with the concurrent client limit, and what a client's removal frees
// (session1118 FIXPLAN R-cap, R-dark, R-free; owner decisions 2026-11-18 and
// 2026-12-08).
package model

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

func init() {
	session.SetSessionCapPolicySource(networkSessionCapPolicy)
	session.SetClientCapExemptUntilInTx(clientCapSessionExemptUntilInTx)
}

// SessionCapPolicy is the session cap pro.yml sets: max_sessions live
// sessions per network (zero or less, or no pro.yml, is no cap), refused only
// while enforce_session_cap is true. The retained marker cap is the server's
// (session.NetworkSessionSettings.RetainedLimit), under the same switch.
func (self *ProConfig) SessionCapPolicy() session.SessionCapPolicy {
	return session.SessionCapPolicy{
		Live:     max(0, self.MaxSessions),
		Retained: session.DefaultNetworkSessionSettings().RetainedLimit,
		Enforce:  self.EnforceSessionCap,
	}
}

// The session cap's settings on model's side: the exemption a top-level
// client's mint reads, the mirror that records it after an intent write, and
// the frees after a removal.
type SessionCapSettings struct {
	// How long a provider install's own session is exempt from its creation,
	// before it has intent state: as long as a connection's intent presence
	// lasts, after which its intent state decides. 6 min.
	ProviderInstallExemptTimeout time.Duration
	// How long a mirror entry is trusted; then the client's session is looked
	// up again. 30 min.
	MirrorEntryAge time.Duration
	// The most clients the mirror remembers per process; a full mirror starts
	// over. 65,536.
	MirrorLimit int
	// A presence refresh records the exemption again only when the recorded
	// end is this close: half an intent presence, 3 min.
	MirrorRenewMargin time.Duration
	// How many networks' frees run at once after one commit: an idle reap
	// batch marks up to 10,000 clients across as many networks, one script
	// each, inside the post's bounded time. 16; less than one reads as one.
	FreeConcurrency int
}

// The defaults, a fresh value each call.
func DefaultSessionCapSettings() *SessionCapSettings {
	return &SessionCapSettings{
		ProviderInstallExemptTimeout: 6 * time.Minute,
		MirrorEntryAge:               30 * time.Minute,
		MirrorLimit:                  65536,
		MirrorRenewMargin:            3 * time.Minute,
		FreeConcurrency:              16,
	}
}

var sessionCapSettings = DefaultSessionCapSettings()

// networkSessionCapPolicy is the session cap of one network
// (session.SetSessionCapPolicySource): pro.yml's, with the live cap of a
// network on an Embed plan raised to the plan's client allowance
// (sessionCapPolicyWithAllowance). The allowance is read as the concurrent
// client limit reads it, through the process cache (30 s); a miss reads the
// network's row on query, the mint's own transaction, or on a pooled
// connection when query is nil. With no cap nothing is read.
func networkSessionCapPolicy(ctx context.Context, query server.PgCanQuery, networkId server.Id) session.SessionCapPolicy {
	policy := Pro().SessionCapPolicy()
	if policy.Live <= 0 {
		return policy
	}
	var clientLimit int
	var override bool
	if query == nil {
		clientLimit, override = networkClientLimitOverride(ctx, networkId)
	} else if entry, ok := networkClientLimitLocal.Get(networkId, server.NowUtc()); ok {
		clientLimit, override = entry.limit, entry.override
	} else {
		// the mint writes no allowance, so its read is the committed one
		entry := readNetworkClientLimitLocalEntry(ctx, query, networkId)
		networkClientLimitLocal.Put(networkId, entry)
		clientLimit, override = entry.limit, entry.override
	}
	return sessionCapPolicyWithAllowance(policy, clientLimit, override)
}

// sessionCapPolicyWithAllowance is the session cap of a network whose Embed
// plan sets its client allowance to clientLimit (override: the network has
// one; network_client_limit_model.go). Owner decision 2026-12-08, "Cap follows
// the allowance": the live cap is the larger of pro.yml's max_sessions and
// the allowance, so each installation an API key creates, which mints a
// session of its own, has one up to the allowance, and an allowance below
// max_sessions (a pilot) keeps max_sessions. Every other network keeps
// max_sessions, and no cap stays no cap.
func sessionCapPolicyWithAllowance(policy session.SessionCapPolicy, clientLimit int, override bool) session.SessionCapPolicy {
	if override && 0 < policy.Live {
		policy.Live = max(policy.Live, clientLimit)
	}
	return policy
}

// Testing_SetEnforceSessionCap overrides enforce_session_cap on the process's
// parsed config, returning a function that restores it. Same caveats as
// Testing_SetEnforceConcurrentClients.
func Testing_SetEnforceSessionCap(enforce bool) func() {
	c := Pro()
	prev := c.EnforceSessionCap
	c.EnforceSessionCap = enforce
	return func() { c.EnforceSessionCap = prev }
}

// Testing_SetMaxSessions overrides max_sessions on the process's parsed
// config, returning a function that restores it.
func Testing_SetMaxSessions(maxSessions int) func() {
	c := Pro()
	prev := c.MaxSessions
	c.MaxSessions = maxSessions
	return func() { c.MaxSessions = prev }
}

// The session cap exempts exactly the clients the concurrent client limit
// exempts (owner decision 2026-11-18, ~23:50Z): a top-level client that
// declared provide intent, while its qualification (a registered Public
// provide key, a passing egress probe, the reliability floor) is pending or
// qualified, or it failed and is exempt in its address group, and its intent
// connection is live: ClientCapExemptUntil, the one predicate both apply. A
// client with only a Stream key (every connected app), a hosted proxy, and a
// network-only or friends-and-family provider count.
//
// A provider install, a top-level client created with provide intent, skips
// the creation gates of the client limits (AuthNetworkClientArgs.ProvideIntent)
// before it has any intent state; its own session is exempt from its creation
// for as long as a connection's intent presence lasts
// (SessionCapSettings.ProviderInstallExemptTimeout), after which its intent
// state decides.
//
// Where MG0 is linked the create cap also exempts a top-level client that
// declares no egress (§20.8, owner decision 4), and the cap does too (QD-1622)
// for a strict_exp one (QD-1699), for the client's life: both are marks set at
// the mint and never changed (clientMarks). A client that declared no egress
// before its mint required strict_exp counts. While it is connected such a
// client counts as a device all the same (owner decision 1515). The mint reads
// the marks from the client's owner row, one primary key read, and answers
// session.ClientCapExemptForLife, so each mint of the client's own session
// records the exemption until that session's horizon.
// The client's removal frees the session.

// The session mints' exemption (session.SetClientCapExemptUntilInTx): when the
// top-level client's exemption from the client caps ends, or the zero time.
func clientCapSessionExemptUntilInTx(ctx context.Context, tx server.PgTx, networkId server.Id, clientId server.Id) (time.Time, error) {
	// a mint can bind the client to another session: the next record looks
	// its session up again
	clientCapSessionMirror.stateLock.Lock()
	delete(clientCapSessionMirror.entries, clientId)
	clientCapSessionMirror.stateLock.Unlock()
	// a strict_exp client that declares no egress is exempt for its life, with
	// no Redis read
	exemptForLife, err := clientCapExemptForLifeInTx(ctx, tx, clientId)
	if err != nil {
		return time.Time{}, err
	}
	if exemptForLife {
		return session.ClientCapExemptForLife(), nil
	}
	now := server.NowUtc()
	// Within the mint budget, as the mint's registration: a Redis that does
	// not answer is a mint Redis does not register, which falls back to an
	// untagged or unextended token (owner decision 3) rather than holding the
	// mint's transaction for RedisAuth's two seconds and failing it. The
	// hosted proxy's own session mint sets a budget of its own
	// (session.MintHostedSession).
	redisCtx, cancelRedis := context.WithTimeout(ctx, session.SessionMintRedisBudgetFor(ctx))
	exemptUntil, err := ClientCapExemptUntil(redisCtx, networkId, clientId, now)
	cancelRedis()
	if err != nil {
		return time.Time{}, errors.Join(session.ErrAuthUnavailable, session.ErrSessionStoreUnavailable, err)
	}
	if !exemptUntil.IsZero() {
		return exemptUntil, nil
	}
	var createTime time.Time
	err = tx.QueryRow(ctx, `SELECT create_time FROM network_client_provider_intent WHERE client_id = $1`, clientId).Scan(&createTime)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	if end := createTime.Add(sessionCapSettings.ProviderInstallExemptTimeout); now.Before(end) {
		return end, nil
	}
	return time.Time{}, nil
}

// Whether the client's owner row declares no egress (§20.8) and is strict_exp
// (QD-1699): one primary key read. False for a client with no owner row, and in a binary that does not
// link MG0, which has no owner table.
func clientCapExemptForLifeInTx(ctx context.Context, tx server.PgTx, clientId server.Id) (bool, error) {
	if !server.SidecarMg0Linked() {
		return false, nil
	}
	var exemptForLife bool
	err := tx.QueryRow(ctx, `SELECT declares_no_egress AND strict_exp FROM network_client_owner WHERE client_id = $1`, clientId).Scan(&exemptForLife)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return exemptForLife, nil
}

// The own session of each top-level client whose intent state this process
// wrote, and the exemption end last recorded on it (the zero time: none), so
// an intent connection's presence refresh (every two minutes) records only
// what changes: a renewal before the recorded end lapses.
type clientCapSessionMirrorEntry struct {
	sessionId *server.Id
	// the client is strict_exp and declares no egress: exempt for its life,
	// whatever its intent
	exemptForLife bool
	end           time.Time
	at            time.Time
}

var clientCapSessionMirror = struct {
	stateLock sync.Mutex
	entries   map[server.Id]clientCapSessionMirrorEntry
}{entries: map[server.Id]clientCapSessionMirrorEntry{}}

// mirrorClientCapSessionExemption records a top-level client's exemption from
// the client caps on its own session (session.UpdateSessionCapExemption) after
// a write of its intent state: the same predicate, read after the write, so a
// strict_exp no-egress client stays exempt for its life whatever its intent
// state says. An observation (a presence refresh) records it only when the
// client's status is exempt and the recorded end is near. Best effort: a
// failure leaves the recorded end to lapse, and the client's next intent write
// or mint records it again.
func mirrorClientCapSessionExemption(ctx context.Context, networkId server.Id, clientId server.Id, observation bool, exemptStatus bool) {
	defer func() {
		if recovered := recover(); recovered != nil {
			glog.Infof("[session]client cap exemption of %s not recorded: %v\n", clientId, recovered)
		}
	}()
	settings := sessionCapSettings
	now := server.NowUtc()
	clientCapSessionMirror.stateLock.Lock()
	entry, cached := clientCapSessionMirror.entries[clientId]
	clientCapSessionMirror.stateLock.Unlock()
	if cached && now.Sub(entry.at) >= settings.MirrorEntryAge {
		cached = false
	}
	if observation && cached && (entry.sessionId == nil || !exemptStatus || settings.MirrorRenewMargin < entry.end.Sub(now)) {
		return
	}
	if !cached {
		entry = clientCapSessionMirrorEntry{at: now}
		// the owner row is MG0's: a binary without it reads no declaration
		exemptForLifeColumn, ownerJoin := "false", ""
		if server.SidecarMg0Linked() {
			exemptForLifeColumn = "COALESCE(network_client_owner.declares_no_egress AND network_client_owner.strict_exp, false)"
			ownerJoin = ` LEFT JOIN network_client_owner ON network_client_owner.client_id = network_client.client_id`
		}
		server.Db(ctx, func(conn server.PgConn) {
			err := conn.QueryRow(
				ctx,
				`
					SELECT network_client.session_id, `+exemptForLifeColumn+`
					FROM network_client`+ownerJoin+`
					WHERE
						network_client.client_id = $1 AND
						network_client.network_id = $2 AND
						network_client.active AND
						network_client.source_client_id IS NULL
				`,
				clientId,
				networkId,
			).Scan(&entry.sessionId, &entry.exemptForLife)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				server.Raise(err)
			}
		})
	}
	if entry.sessionId != nil {
		exemptUntil := session.ClientCapExemptForLife()
		if !entry.exemptForLife {
			var err error
			exemptUntil, err = ClientCapExemptUntil(ctx, networkId, clientId, now)
			server.Raise(err)
		}
		server.Raise(session.UpdateSessionCapExemption(ctx, networkId, *entry.sessionId, exemptUntil))
		entry.end = exemptUntil
	}
	clientCapSessionMirror.stateLock.Lock()
	defer clientCapSessionMirror.stateLock.Unlock()
	if settings.MirrorLimit <= len(clientCapSessionMirror.entries) {
		clear(clientCapSessionMirror.entries)
	}
	clientCapSessionMirror.entries[clientId] = entry
}

// recoverSessionRefusal, deferred by the model entry of a route that mints or
// registers a session, returns what its transaction raised as the route's
// error, where the router has an answer for it:
//   - a session refusal (a *session.SessionError, such as the cap's 409
//     session_limit_reached), with its status and code;
//   - a session store that did not answer, as session.ErrAuthUnavailable: 503
//     with a retry hint. The raise rolled the transaction back, so the same
//     request can be made again. The cause goes to the log.
//
// Raised, either escaped the route as a 500 (session1118 D F1). Any other
// panic continues.
func recoverSessionRefusal[R any](result *R, err *error) {
	recovered := recover()
	if recovered == nil {
		return
	}
	if recoveredErr, ok := recovered.(error); ok {
		var refusal *session.SessionError
		if errors.As(recoveredErr, &refusal) {
			var zero R
			*result = zero
			*err = recoveredErr
			return
		}
		if errors.Is(recoveredErr, session.ErrAuthUnavailable) || errors.Is(recoveredErr, session.ErrSessionStoreUnavailable) {
			glog.Infof("[auth]session mint unavailable: %s\n", recoveredErr)
			var zero R
			*result = zero
			*err = session.ErrAuthUnavailable
			return
		}
	}
	panic(recovered)
}

type sessionFreePathKey struct{}
type sessionFreeSkipKey struct{}
type sessionCleanupTargetsKey struct{}

// A deactivation under this context is a session revocation's cleanup of the
// target sessions' clients: its descendant cascade passes over a descendant
// bound to any other session, and that descendant's own descendants.
func withSessionCleanupTargets(ctx context.Context, targets []server.Id) context.Context {
	return context.WithValue(ctx, sessionCleanupTargetsKey{}, targets)
}

// The descendants the cascade deactivates: under a session cleanup, only those
// bound to a target session or to none.
func sessionCleanupDescendantsInTx(ctx context.Context, tx server.PgTx, clientIds []server.Id) ([]server.Id, error) {
	targets, ok := ctx.Value(sessionCleanupTargetsKey{}).([]server.Id)
	if !ok || len(clientIds) == 0 {
		return clientIds, nil
	}
	rows, err := tx.Query(
		ctx,
		`
			SELECT client_id
			FROM network_client
			WHERE
				client_id = ANY($1) AND
				(session_id IS NULL OR session_id = ANY($2))
			ORDER BY client_id
		`,
		clientIds,
		targets,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	kept := []server.Id{}
	for rows.Next() {
		var clientId server.Id
		if err := rows.Scan(&clientId); err != nil {
			return nil, err
		}
		kept = append(kept, clientId)
	}
	return kept, rows.Err()
}

// The removal path a deactivation under this context frees client sessions
// for (urnetwork_session_freed_on_removal_total{path}).
func withSessionFreePath(ctx context.Context, path string) context.Context {
	return context.WithValue(ctx, sessionFreePathKey{}, path)
}

// A deactivation under this context frees nothing: the session revocation
// cleanup deactivates the clients of sessions it has already revoked.
func withoutSessionFree(ctx context.Context) context.Context {
	return context.WithValue(ctx, sessionFreeSkipKey{}, true)
}

func sessionFreePath(ctx context.Context) string {
	if path, ok := ctx.Value(sessionFreePathKey{}).(string); ok {
		return path
	}
	return session.SessionFreePathOther
}

// After the transaction that deactivated or deleted clients commits, frees
// the client sessions they were bound to that no active client of the
// network carries any more (R-free: a client's removal frees its own session,
// with no marker; the client-active check refuses its every credential).
// session.FreeClientSessions frees only client-owned sessions that no network
// credential ever carried, so a sign-in or code session that other clients or
// a network credential share is never freed. Reads one index range
// (network_client_session_active) in the transaction and writes nothing to
// SQL; takes no lifecycle lock.
func queueClientSessionFreeInTx(ctx context.Context, tx server.PgTx, networkSessionIds map[server.Id][]server.Id) error {
	if skip, _ := ctx.Value(sessionFreeSkipKey{}).(bool); skip {
		return nil
	}
	networkIds := []server.Id{}
	sessionIds := []server.Id{}
	for networkId, sids := range networkSessionIds {
		seen := map[server.Id]bool{}
		for _, sid := range sids {
			if !seen[sid] {
				seen[sid] = true
				networkIds = append(networkIds, networkId)
				sessionIds = append(sessionIds, sid)
			}
		}
	}
	if len(sessionIds) == 0 {
		return nil
	}
	bound := map[[2]server.Id]bool{}
	rows, err := tx.Query(
		ctx,
		`
			SELECT DISTINCT network_client.network_id, network_client.session_id
			FROM unnest($1::uuid[], $2::uuid[]) AS candidate(network_id, session_id)
			INNER JOIN network_client ON
				network_client.network_id = candidate.network_id AND
				network_client.session_id = candidate.session_id
			WHERE
				network_client.active AND
				network_client.session_id IS NOT NULL
		`,
		networkIds,
		sessionIds,
	)
	if err != nil {
		return err
	}
	for rows.Next() {
		var networkId, sid server.Id
		if err := rows.Scan(&networkId, &sid); err != nil {
			rows.Close()
			return err
		}
		bound[[2]server.Id{networkId, sid}] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	free := map[server.Id][]server.Id{}
	for i, sid := range sessionIds {
		if !bound[[2]server.Id{networkIds[i], sid}] {
			free[networkIds[i]] = append(free[networkIds[i]], sid)
		}
	}
	if len(free) == 0 {
		return nil
	}
	path := sessionFreePath(ctx)
	server.AddTxPostCommit(tx, "session_free/"+server.NewId().String(), func() any {
		postCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), server.TxPostCommitTimeout)
		defer cancel()
		return freeClientSessions(postCtx, free, path)
	})
	return nil
}

// Frees each network's sessions (session.FreeClientSessions), at most
// SessionCapSettings.FreeConcurrency networks at once. A free that fails or
// runs out of time leaves its sessions listed until their horizon; the first
// error is returned.
func freeClientSessions(ctx context.Context, free map[server.Id][]server.Id, path string) error {
	type work struct {
		networkId  server.Id
		sessionIds []server.Id
	}
	works := make(chan work)
	errs := make(chan error, len(free))
	var wait sync.WaitGroup
	for range min(max(1, sessionCapSettings.FreeConcurrency), len(free)) {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for w := range works {
				server.HandleError(func() {
					if _, err := session.FreeClientSessions(ctx, w.networkId, w.sessionIds, path); err != nil {
						errs <- err
					}
				}, func(err error) { errs <- err })
			}
		}()
	}
	for networkId, sessionIds := range free {
		works <- work{networkId: networkId, sessionIds: sessionIds}
	}
	close(works)
	wait.Wait()
	close(errs)
	for err := range errs {
		return err
	}
	return nil
}
