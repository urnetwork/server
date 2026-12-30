// Authorization leases of admitted transports. Only a definitive answer from
// the authorization store, or the credential's own acceptance horizon, retires
// an admitted transport. A check that produces no answer (the store is
// unavailable, a deadline or cancellation, an unexpected error) keeps the
// transport and its lease, and rechecks on a backoff until the store answers.
// This is the owner decision of 2026-10-11 (REVOKE-FINAL.md): during the
// 2026-10-10 database saturation, retiring on unavailability disconnected
// about 3 million healthy provider transports.
//
// Admission needs a check that answers, except that a revocation check Redis
// does not answer accepts the credential (decision 3, 2026-11-18,
// revocation_check.go). A transport admitted that way starts unverified: its
// lease rechecks on the unavailable backoff, not a minute later, and a recheck
// Redis does not answer holds the lease, as any unanswered recheck does,
// rather than renewing it. Once the credential's revocation checks have gone
// unanswered for RevocationUncheckedCap, a recheck answers
// ErrRevocationCheckStale, which closes the transport with
// AuthorizationUnavailableCloseCode (revocation_unchecked_cap.go); an
// unanswered recheck for any other reason still holds it.
package session

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/internal/timersweep"
)

const AuthorizationLeaseDuration = 90 * time.Second
const AuthorizationRecheckInterval = 60 * time.Second

// A recheck that produces no answer is retried after this delay, doubling per
// consecutive unanswered recheck up to AuthorizationUnavailableRetryMaxInterval,
// the normal recheck cadence, so an outage does not add load beyond the usual
// rechecks while a recovered store is found within one cadence. While retries
// are pending they replace the scheduled ticks; session events still recheck
// at once. Each unanswered recheck keeps the lease alive for another
// AuthorizationLeaseDuration, capped by the credential's horizon.
const AuthorizationUnavailableRetryInterval = 5 * time.Second
const AuthorizationUnavailableRetryMaxInterval = AuthorizationRecheckInterval

// Each retry delay is stretched by up to half, by a fraction fixed per
// credential, so leases that failed together, such as every lease of a
// network rechecked by one session event, do not all retry in one instant.
// The fraction comes from the random tail of the credential's id.
func authorizationRetryJitter(credential *ByJwt) float64 {
	id := credential.NetworkId
	if credential.ClientId != nil {
		id = *credential.ClientId
	}
	return float64(id[len(id)-1]) / 256
}

// An unavailable store keeps admitted transports. A lease closes with this
// only when its credential's revocation checks have gone unanswered for
// RevocationUncheckedCap (revocation_unchecked_cap.go).
const AuthorizationUnavailableCloseCode = 4002
const AuthorizationRevokedCloseCode = 4003
const AuthorizationExpiredCloseCode = 4004
const AuthorizationRejectedCloseCode = 4005

// The deadline is the published connection authority's deadline. It no longer
// retires the transport by itself; only closed does.
type authorizationLeaseState struct {
	deadline   time.Time
	closed     bool
	generation uint64
}

// A successful authoritative check started at start. A late result can never
// renew a closed or replaced generation; a credential past its horizon closes.
func (self *authorizationLeaseState) renew(start, now, terminal time.Time, generation uint64) bool {
	if self.closed || generation != self.generation {
		return false
	}
	if !terminal.IsZero() && !now.Before(terminal) {
		self.closed = true
		return false
	}
	self.extend(start.Add(AuthorizationLeaseDuration), terminal)
	return true
}

// A check that produced no answer at now keeps the lease alive without
// verifying it. A credential past its horizon is left to the horizon timer.
func (self *authorizationLeaseState) hold(now, terminal time.Time, generation uint64) bool {
	if self.closed || generation != self.generation {
		return false
	}
	if !terminal.IsZero() && !now.Before(terminal) {
		return false
	}
	self.extend(now.Add(AuthorizationLeaseDuration), terminal)
	return true
}

// Never shortens the deadline, except to the credential's horizon.
func (self *authorizationLeaseState) extend(deadline, terminal time.Time) {
	if self.deadline.Before(deadline) {
		self.deadline = deadline
	}
	if !terminal.IsZero() && terminal.Before(self.deadline) {
		self.deadline = terminal
	}
}

// Only the credential's acceptance horizon is a timed retirement.
func (self *authorizationLeaseState) expire(now, terminal time.Time) bool {
	if self.closed || terminal.IsZero() || now.Before(terminal) {
		return false
	}
	self.closed = true
	return true
}

// A definitive refusal: the store answered and the answer is no. Anything else,
// an unavailable store, a deadline, a cancellation, a recovered panic or an
// unexpected error, is not an answer and never retires an admitted transport.
func authorizationRejectionDefinitive(err error) bool {
	var rejection *byJwtRejection
	return errors.Is(err, ErrSessionRevoked) || errors.Is(err, ErrByJwtInactive) || errors.As(err, &rejection)
}

// Process-wide summary of unanswered rechecks, logged at most once per
// interval so an outage does not log one line per lease.
const authorizationUnansweredLogInterval = 30 * time.Second

var authorizationUnansweredLog struct {
	lastUnixNano          atomic.Int64
	count                 atomic.Int64
	maxUnverifiedUnixNano atomic.Int64
}

func noteAuthorizationUnanswered(credential *ByJwt, unverified time.Duration, err error) {
	sessionLeaseUnavailableRechecks.Inc()
	sessionLeaseUnverifiedSeconds.Observe(unverified.Seconds())
	if glog.V(1) {
		glog.Infof("[session]lease recheck unanswered network=%s unverified=%s err=%v\n", credential.NetworkId, unverified, err)
	}
	authorizationUnansweredLog.count.Add(1)
	for {
		longest := authorizationUnansweredLog.maxUnverifiedUnixNano.Load()
		if int64(unverified) <= longest || authorizationUnansweredLog.maxUnverifiedUnixNano.CompareAndSwap(longest, int64(unverified)) {
			break
		}
	}
	now := time.Now().UnixNano()
	last := authorizationUnansweredLog.lastUnixNano.Load()
	if now-last < int64(authorizationUnansweredLogInterval) || !authorizationUnansweredLog.lastUnixNano.CompareAndSwap(last, now) {
		return
	}
	count := authorizationUnansweredLog.count.Swap(0)
	longest := time.Duration(authorizationUnansweredLog.maxUnverifiedUnixNano.Swap(0))
	glog.Warningf("[session]%d lease rechecks unanswered since the last report, longest unverified %s; admitted transports are kept until a definitive answer\n", count, longest)
}

type AuthorizationLease struct {
	ctx            context.Context
	cancel         context.CancelFunc
	stateLock      sync.Mutex
	state          authorizationLeaseState
	wake           chan struct{}
	terminal       time.Time
	credential     *ByJwt
	closeTransport func(int)
	once           sync.Once
	publish        func(context.Context, time.Time) error
	// retires the published connection authority, once, after the lease
	// stopped renewing it (retireAuthority)
	retire     func(context.Context) error
	retireOnce sync.Once
	// the authoritative credential check, checkLeaseCredential outside tests;
	// read under stateLock, since Testing_InterposeRecheck replaces it
	check func(context.Context, *ByJwt) error
	// start of the admission check, the first verification
	started time.Time
	// admitted without a verified check, or without its published connection
	// authority: the first recheck runs on the unavailable backoff
	admittedUnverified bool
	// the horizon timer and the recheck ticker wait on it, outside the
	// runtime's timer heaps; nil gives each a sweep of its own
	timerSweep *timersweep.Sweep
	// under stateLock; it ends with ctx, however that ends
	oldToken oldTokenConnection
}

// A recheck whose revocation check Redis did not answer: the credential was
// accepted unchecked, which holds the lease and verifies nothing.
var errAuthorizationRecheckUnchecked = errors.New("revocation check unanswered; credential accepted unchecked")

// The authoritative check with the caller's revocation check report.
func runAuthorizationCheck(ctx context.Context, check func(context.Context, *ByJwt) error, credential *ByJwt) (unchecked bool, err error) {
	ctx, report := withRevocationCheckReport(ctx)
	err = check(ctx, credential)
	return err == nil && report.Unchecked(), err
}

// The delay before a retry after an unanswered check, stretched by the
// credential's fixed jitter.
func (self *AuthorizationLease) retryDelay(interval time.Duration) time.Duration {
	return interval + time.Duration(float64(interval)*authorizationRetryJitter(self.credential)/2)
}

// Registration into the owning connection map must happen before calling this.
// The final check closes the earlier-auth/registration race before admission.
func StartAuthorizationLease(ctx context.Context, credential *ByJwt, closeTransport func(int)) (*AuthorizationLease, error) {
	return startAuthorizationLeaseWithAuthority(ctx, credential, closeTransport, nil, nil, checkLeaseCredential, nil)
}

// The lease's horizon timer and recheck ticker wait on timerSweep, the
// process's sweep (LBALTOPT2.md §8.1): the horizon retires the transport at
// the credential's horizon or at most one sweep tick after it, and each
// recheck comes at most a tick after its place in the 60 second cadence.
//
// The lease publishes the connection's authority under generation and owns
// it to the end: its Close, and its own retirement of the transport, stop the
// renewals and then retire the authority (retireAuthority), so no caller
// retires it while the lease can still renew it. An admission refused after
// the publication retires it too.
//
// Every publication carries the credential's horizon, the lease's own, where
// it stops renewing the authority and retires it: no stream grant that
// depends on the authority runs past it (ConnectionAuthority.Horizon).
func StartConnectionAuthorizationLease(ctx context.Context, credential *ByJwt, generation server.Id, version uint32, timerSweep *timersweep.Sweep, closeTransport func(int)) (*AuthorizationLease, error) {
	return startConnectionAuthorizationLease(ctx, credential, generation, version, timerSweep, checkLeaseCredential, closeTransport)
}

func startConnectionAuthorizationLease(ctx context.Context, credential *ByJwt, generation server.Id, version uint32, timerSweep *timersweep.Sweep, check func(context.Context, *ByJwt) error, closeTransport func(int)) (*AuthorizationLease, error) {
	horizon := authorizationLeaseHorizon(credential)
	publish := func(ctx context.Context, deadline time.Time) error {
		return PublishConnectionAuthority(ctx, credential, generation, version, deadline, horizon)
	}
	var retire func(context.Context) error
	if credential.ClientId != nil {
		clientId := *credential.ClientId
		retire = func(ctx context.Context) error {
			return RetireConnectionAuthority(ctx, clientId, generation)
		}
	}
	return startAuthorizationLeaseUntil(ctx, credential, horizon, closeTransport, publish, retire, check, timerSweep)
}

// The check performs every authoritative credential read: the final check
// before admission and each recheck that can renew the lease.
func startAuthorizationLeaseWithCheck(ctx context.Context, credential *ByJwt, closeTransport func(int), publish func(context.Context, time.Time) error, check func(context.Context, *ByJwt) error) (*AuthorizationLease, error) {
	return startAuthorizationLeaseWithSweep(ctx, credential, closeTransport, publish, check, nil)
}

// The lease checks a copy of the credential: a check that adopts it as a
// converted network's first Owner's membership names the member in it
// (convertedOwnerMemberSql), in the lease's goroutine, while the connection
// reads its own.
func startAuthorizationLeaseWithSweep(ctx context.Context, credential *ByJwt, closeTransport func(int), publish func(context.Context, time.Time) error, check func(context.Context, *ByJwt) error, timerSweep *timersweep.Sweep) (*AuthorizationLease, error) {
	return startAuthorizationLeaseWithAuthority(ctx, credential, closeTransport, publish, nil, check, timerSweep)
}

// publish and retire are the lease's connection authority, or nil for none.
func startAuthorizationLeaseWithAuthority(ctx context.Context, credential *ByJwt, closeTransport func(int), publish func(context.Context, time.Time) error, retire func(context.Context) error, check func(context.Context, *ByJwt) error, timerSweep *timersweep.Sweep) (*AuthorizationLease, error) {
	return startAuthorizationLeaseUntil(ctx, credential, authorizationLeaseHorizon(credential), closeTransport, publish, retire, check, timerSweep)
}

// The credential's acceptance horizon, where a lease of it retires its
// transport and its authority; zero for a credential a lease keeps until a
// definitive check refuses it.
func authorizationLeaseHorizon(credential *ByJwt) time.Time {
	terminal := credential.AcceptUntil()
	if credential.SessionId == nil && credential.RootClientId == nil && !rejectExpired() {
		terminal = time.Time{}
	} else if rejectExpired() && credential.ExpiresAt != nil {
		strict := credential.ExpiresAt.Time.Add(DefaultByJwtSettings().ClockLeeway)
		if terminal.IsZero() || strict.Before(terminal) {
			terminal = strict
		}
	}
	if credential.StrictExp && credential.ExpiresAt != nil {
		// the transport ends at exp, not at the next recheck after it
		// (validateStrictExp)
		if terminal.IsZero() || credential.ExpiresAt.Time.Before(terminal) {
			terminal = credential.ExpiresAt.Time
		}
	}
	return terminal
}

// terminal is the credential's horizon (authorizationLeaseHorizon), computed
// once by the caller.
func startAuthorizationLeaseUntil(ctx context.Context, credential *ByJwt, terminal time.Time, closeTransport func(int), publish func(context.Context, time.Time) error, retire func(context.Context) error, check func(context.Context, *ByJwt) error, timerSweep *timersweep.Sweep) (*AuthorizationLease, error) {
	credential = credential.clone()
	start := time.Now()
	checkCtx, cancelCheck := context.WithTimeout(ctx, 2*time.Second)
	unchecked, err := runAuthorizationCheck(checkCtx, check, credential)
	cancelCheck()
	if err != nil {
		return nil, err
	}
	deadline := start.Add(AuthorizationLeaseDuration)
	if !terminal.IsZero() && terminal.Before(deadline) {
		deadline = terminal
	}
	if !time.Now().Before(deadline) {
		return nil, errors.New("credential expired")
	}
	if publish != nil {
		// Best effort within the check budget, as at every recheck: until a
		// recheck publishes it, the endpoint's new streams stay on relay. A
		// Redis that does not answer must not refuse the transport
		// (decision 3) or hold its handshake for seconds.
		publishCtx, cancelPublish := context.WithTimeout(ctx, RevocationCheckBudget)
		err := publish(publishCtx, deadline)
		cancelPublish()
		if err != nil {
			if ctx.Err() != nil {
				// the publication may have reached Redis before the caller ended
				if retire != nil {
					retireCtx, cancelRetire := context.WithTimeout(context.Background(), 2*time.Second)
					_ = retire(retireCtx)
					cancelRetire()
				}
				return nil, ErrAuthUnavailable
			}
			unchecked = true
		}
	}
	// The caller's state-query source names the final check above, a query of
	// the caller's own admission. Rechecks are the lease's later work, which
	// that source does not describe and no other covers yet, so they count as
	// unknown.
	leaseCtx, cancel := context.WithCancel(WithStateQuerySource(ctx, StateQueryUnknown))
	lease := &AuthorizationLease{ctx: leaseCtx, cancel: cancel, state: authorizationLeaseState{deadline: deadline, generation: 1}, wake: make(chan struct{}, 1), terminal: terminal, credential: credential, closeTransport: closeTransport, publish: publish, retire: retire, check: check, started: start, admittedUnverified: unchecked, timerSweep: timerSweep}
	lease.observeOldToken(server.NowUtc())
	go lease.runTimer()
	go lease.runChecks()
	return lease, nil
}
func checkLeaseCredential(ctx context.Context, credential *ByJwt) (err error) {
	defer func() {
		if recover() != nil {
			err = ErrAuthUnavailable
		}
	}()
	return ValidateByJwtState(ctx, credential, true)
}

// Ends the lease: it stops renewing, then retires its connection authority.
// When Close returns the authority is retired, by this call or an earlier one.
func (self *AuthorizationLease) Close() {
	self.stop()
	self.retireAuthority()
}

// No recheck that has not yet renewed renews the lease or publishes its
// authority after this.
func (self *AuthorizationLease) stop() {
	self.cancel()
	self.stateLock.Lock()
	self.state.closed = true
	self.state.generation++
	self.stateLock.Unlock()
}

// Counts the open connection among those with an old token (old_tokens.go), at
// admission and at each recheck, since its token can expire while it is open.
func (self *AuthorizationLease) observeOldToken(now time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.ctx.Err() == nil {
		self.oldToken.observe(self.credential, now)
	}
}

// Only once ctx is done, after which nothing counts the connection again.
func (self *AuthorizationLease) endOldToken() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.oldToken.end()
}

// Only after stop. A publication already on its way when the lease stopped can
// still reach Redis after the retirement; the retirement fences the generation
// for good, so that publication publishes nothing (RetireConnectionAuthority).
func (self *AuthorizationLease) retireAuthority() {
	if self.retire == nil {
		return
	}
	self.retireOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = self.retire(ctx)
	})
}
func (self *AuthorizationLease) Recheck() {
	select {
	case self.wake <- struct{}{}:
	default:
	}
}
func (self *AuthorizationLease) closeWithCause(code int) {
	self.once.Do(func() {
		cause := "unavailable"
		switch code {
		case AuthorizationRevokedCloseCode:
			cause = "revoked"
		case AuthorizationExpiredCloseCode:
			cause = "expired"
		case AuthorizationRejectedCloseCode:
			cause = "invalid"
		}
		sessionLeaseRetirements.WithLabelValues(cause).Inc()
		self.stop()
		// the transport closes at once; the retirement of its authority, a
		// Redis write, follows
		self.closeTransport(code)
		self.retireAuthority()
	})
}

// Retires the transport at the credential's acceptance horizon, a definitive
// expiry that needs no store. Without a horizon only a definitive check retires.
// The horizon already carries the clock leeway past the token's expiry, and
// the wait is on the sweep, so the retirement comes at most a sweep tick after
// the horizon, never before it.
func (self *AuthorizationLease) runTimer() {
	// also for a lease whose context ends without a Close
	defer func() {
		<-self.ctx.Done()
		self.endOldToken()
	}()
	if self.terminal.IsZero() {
		<-self.ctx.Done()
		return
	}
	timer := self.timerSweep.NewTimer(time.Until(self.terminal))
	defer timer.Stop()
	select {
	case <-self.ctx.Done():
		return
	case <-timer.C:
	}
	self.stateLock.Lock()
	expired := self.state.expire(time.Now(), self.terminal)
	self.stateLock.Unlock()
	if expired {
		self.closeWithCause(AuthorizationExpiredCloseCode)
	}
}
func (self *AuthorizationLease) runChecks() {
	// keeps the cadence from the lease's start, each recheck at most a sweep
	// tick late against a lease of AuthorizationLeaseDuration
	ticker := self.timerSweep.NewTicker(AuthorizationRecheckInterval)
	defer ticker.Stop()
	// armed only after an unanswered check; a nil channel never fires
	var retry <-chan time.Time
	retryInterval := AuthorizationUnavailableRetryInterval
	verified := self.started
	if self.admittedUnverified {
		retry = time.After(self.retryDelay(retryInterval))
		retryInterval = min(2*retryInterval, AuthorizationUnavailableRetryMaxInterval)
	}
	for {
		select {
		case <-self.ctx.Done():
			return
		case <-ticker.C:
			if retry != nil {
				// the backoff paces rechecks while the store does not answer
				continue
			}
		case <-self.wake:
		case <-retry:
		}
		retry = nil
		self.observeOldToken(server.NowUtc())
		start := time.Now()
		self.stateLock.Lock()
		generation, closed, check := self.state.generation, self.state.closed, self.check
		self.stateLock.Unlock()
		if closed {
			return
		}
		ctx, cancel := context.WithTimeout(withRevocationCheckPath(self.ctx, revocationCheckPathLease), 2*time.Second)
		unchecked, err := runAuthorizationCheck(ctx, check, self.credential)
		cancel()
		if unchecked {
			err = errAuthorizationRecheckUnchecked
		}
		if err != nil {
			if errors.Is(err, ErrRevocationCheckStale) {
				// the credential's revocation checks have gone unanswered for
				// the cap: the transport closes, and its client reconnects
				noteAuthorizationUnanswered(self.credential, start.Sub(verified), err)
				self.closeWithCause(AuthorizationUnavailableCloseCode)
				return
			}
			if !authorizationRejectionDefinitive(err) {
				noteAuthorizationUnanswered(self.credential, start.Sub(verified), err)
				self.stateLock.Lock()
				held := self.state.hold(time.Now(), self.terminal, generation)
				deadline := self.state.deadline
				self.stateLock.Unlock()
				if held {
					// best effort: dependent stream grants keep the endpoint
					// while only the database is unavailable
					self.publishAuthority(generation, deadline)
				}
				retry = time.After(self.retryDelay(retryInterval))
				retryInterval = min(2*retryInterval, AuthorizationUnavailableRetryMaxInterval)
				continue
			}
			cause := AuthorizationRejectedCloseCode
			if errors.Is(err, ErrSessionRevoked) {
				cause = AuthorizationRevokedCloseCode
			} else if !self.terminal.IsZero() && !time.Now().Before(self.terminal) {
				cause = AuthorizationExpiredCloseCode
			}
			self.closeWithCause(cause)
			return
		}
		retryInterval = AuthorizationUnavailableRetryInterval
		verified = start
		self.stateLock.Lock()
		renewed := self.state.renew(start, time.Now(), self.terminal, generation)
		deadline, closed := self.state.deadline, self.state.closed
		self.stateLock.Unlock()
		if renewed {
			self.publishAuthority(generation, deadline)
		}
		if !renewed {
			if closed && !self.terminal.IsZero() && !time.Now().Before(self.terminal) {
				// the credential reached its horizon during the check
				self.closeWithCause(AuthorizationExpiredCloseCode)
			}
			return
		}
	}
}

// Publishes the deadline that generation of the lease renewed or held, unless
// the lease has stopped since.
func (self *AuthorizationLease) publishAuthority(generation uint64, deadline time.Time) {
	self.stateLock.Lock()
	publish := self.publish
	current := !self.state.closed && self.state.generation == generation
	self.stateLock.Unlock()
	if publish == nil || !current {
		return
	}
	ctx, cancel := context.WithTimeout(self.ctx, 2*time.Second)
	_ = publish(ctx, deadline)
	cancel()
}

// Starts a connection's lease, as StartConnectionAuthorizationLease does, but
// with check as its authoritative credential check and no published
// connection authority, so a test outside the package runs the real lease
// goroutines without the authorization store.
func Testing_StartConnectionAuthorizationLease(ctx context.Context, credential *ByJwt, timerSweep *timersweep.Sweep, check func(context.Context, *ByJwt) error, closeTransport func(int)) (*AuthorizationLease, error) {
	return startAuthorizationLeaseWithSweep(ctx, credential, closeTransport, nil, check, timerSweep)
}

// Starts a connection's lease, as StartConnectionAuthorizationLease does, with
// its published connection authority, but with check as its authoritative
// credential check, so a test outside the package runs the real lease and its
// publications without the credential's session records.
func Testing_StartConnectionAuthorizationLeaseWithAuthority(ctx context.Context, credential *ByJwt, generation server.Id, version uint32, timerSweep *timersweep.Sweep, check func(context.Context, *ByJwt) error, closeTransport func(int)) (*AuthorizationLease, error) {
	return startConnectionAuthorizationLease(ctx, credential, generation, version, timerSweep, check, closeTransport)
}

// The sweep the lease's timers wait on, nil for a sweep of each timer's own.
func (self *AuthorizationLease) Testing_TimerSweep() *timersweep.Sweep {
	return self.timerSweep
}

// Routes every later recheck through interpose(check), so a test outside the
// package can observe each authoritative result or stand in for a store that
// does not answer. The admission check has already run. A recheck already in
// flight keeps the check it started with.
func (self *AuthorizationLease) Testing_InterposeRecheck(interpose func(check func(context.Context, *ByJwt) error) func(context.Context, *ByJwt) error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.check = interpose(self.check)
}

// Routes every later publication of the connection authority through
// interpose(publish), so a test outside the package can hold a renewal's
// publication. Admission has already published.
func (self *AuthorizationLease) Testing_InterposePublish(interpose func(publish func(context.Context, time.Time) error) func(context.Context, time.Time) error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.publish != nil {
		self.publish = interpose(self.publish)
	}
}

// Closes when the lease ends: when it retires its transport, or when the
// transport's own close closes it.
func (self *AuthorizationLease) Testing_Done() <-chan struct{} {
	return self.ctx.Done()
}

// Testing_Expire delivers the horizon timer's retirement at an explicit clock,
// without waiting for the credential's horizon. Before the horizon it is a
// no-op: an elapsed renewal deadline alone retires nothing.
func (self *AuthorizationLease) Testing_Expire(now time.Time) {
	self.stateLock.Lock()
	expired := self.state.expire(now, self.terminal)
	self.stateLock.Unlock()
	if expired {
		self.closeWithCause(AuthorizationExpiredCloseCode)
	}
}
