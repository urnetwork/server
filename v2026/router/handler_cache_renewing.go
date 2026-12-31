package router

import (
	"context"
	"errors"
	"runtime/debug"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// How long a renewing key's last published value stays answerable after its
// own lifetime ends. A miss whose refresh is slower than its wait, or that
// falls in a fence, answers with it instead of 503 (cacheJsonWithRenewingFill);
// the provider list's created_time says how old the answer is, and the provider
// status counts' evaluate_time. Only those renew their fills.
//
// It outlasts a peak's worth of failing fills. On 2026-12-11 from 19 to 22Z,
// with Main's primary at 62 to 70 busy cores, no fill of the two largest
// networks' provider lists finished inside its 2-minute budget: each ran out
// the budget and fenced its key for 5 minutes, about 12 times an hour. Kept 15
// minutes then, the last good list expired a quarter of an hour into the peak,
// and their once-a-minute pollers were answered the fence's 503 for the hours
// that followed.
const handlerCacheLastGoodTtl = 6 * time.Hour

// A renewing key's fresh value lives longer the longer its fill took:
// handlerCacheRenewingValueTtlFactor times the fill, and never shorter than
// the key's own ttl. It stays within handlerCacheRenewingValueTtlLimit, and at
// least one fill budget inside the last good value's lifetime, so a refresh
// that starts when the value expires can run its whole budget while the last
// good value still answers (cacheJsonWithRenewingFill).
//
// Before 2026-11-18 every value lived the key's ttl (30 s for the provider
// list) however long its fill took, and a once-a-minute poller started a new
// fill on every request: for the largest networks, a fill of a minute or more
// of database reads, back to back.
const (
	handlerCacheRenewingValueTtlFactor = 4
	handlerCacheRenewingValueTtlLimit  = 5 * time.Minute
)

// The lifetime of a value its fill took fillDuration to produce. A fill
// that takes a quarter of the ttl or less keeps the ttl unchanged.
func renewingHandlerCacheValueTtl(ttl time.Duration, fillTimeout time.Duration, fillDuration time.Duration) time.Duration {
	limit := min(handlerCacheRenewingValueTtlLimit, handlerCacheLastGoodTtl-fillTimeout)
	return max(ttl, min(handlerCacheRenewingValueTtlFactor*fillDuration, limit))
}

// How long a fill that ran its whole budget fences its key: as long as a value
// from a fill of that length would have lived (renewingHandlerCacheValueTtl),
// 5 minutes for the provider list. A key whose fill cannot finish inside its
// budget then fills no more often than a key whose fill just finishes, once
// per budget and fence, and a miss inside the fence answers the key's last
// good value, or 503 without one, without a fill.
//
// Before 2026-11-28 such a fill left the short failure fence
// (handlerCacheFailureFenceTtl, 5 s) like any failed fill. The provider lists
// of the largest networks ran past their 2-minute budget on every fill, so no
// fill published, and the next once-a-minute poll started the next one: about
// 24 fills an hour from 2026-11-26, each holding its database reads to the
// budget, with the list answering 503 throughout.
func renewingHandlerCacheBudgetFenceTtl(ttl time.Duration, fillTimeout time.Duration) time.Duration {
	return renewingHandlerCacheValueTtl(ttl, fillTimeout, fillTimeout)
}

// Only explicitly selected expensive handlers renew their fill ownership.
// Ordinary cache callers retain their existing lease-expiry behavior.
type handlerCacheRenewingStore interface {
	handlerCacheStore
	renew(context.Context, string, string, time.Duration) (bool, error)
}

// An expired or replaced token cannot be revived by its previous owner.
func (self redisHandlerCacheStore) renew(
	ctx context.Context,
	key string,
	token string,
	ttl time.Duration,
) (renewed bool, returnErr error) {
	const script = `
		if redis.call('GET', KEYS[1]) ~= ARGV[1] then
			return 0
		end
		return redis.call('PEXPIRE', KEYS[1], ARGV[2])
	`
	// The ordinary pool does not apply caller deadlines to socket I/O. This
	// one-key EVAL uses the existing no-retry, deadline-aware pool instead.
	operationCtx, cancel := context.WithTimeout(ctx, min(2*time.Second, ttl/6))
	defer cancel()
	returnErr = server.RedisWithDeadline(operationCtx, func(client server.RedisClient) error {
		result, err := client.Eval(operationCtx, script, []string{key}, token, max(int64(1), ttl.Milliseconds())).Int64()
		renewed = result == 1
		return err
	})
	return
}

// Captures the original cache acquisition without changing its lookup,
// ambiguous-acquisition, retry-fence or guarded-publication behavior.
type handlerCacheRenewingAttempt struct {
	handlerCacheRenewingStore
	key   string
	token string
	ttl   time.Duration
	// the key's own value ttl and fill budget, and how long this attempt's
	// fill took; a fill that did not run leaves it zero
	valueTtl     time.Duration
	fillTimeout  time.Duration
	fillDuration time.Duration
	// whether this attempt's fill ran to the end of its budget, or to a bound
	// of its own (NewCacheFillEndedError), which fences the key for
	// renewingHandlerCacheBudgetFenceTtl (fence)
	fillBudgetEnded bool
}

func (self *handlerCacheRenewingAttempt) acquire(
	ctx context.Context,
	key string,
	token string,
	ttl time.Duration,
) (bool, error) {
	self.key, self.token, self.ttl = key, token, ttl
	return self.handlerCacheRenewingStore.acquire(ctx, key, token, ttl)
}

// A publication also keeps its value as the key's last good answer. That write
// is best effort: losing it leaves the previous last good answer in place. The
// value lives as long as its fill's cost allows (renewingHandlerCacheValueTtl),
// with the same jitter as the key's own ttl.
func (self *handlerCacheRenewingAttempt) publish(
	ctx context.Context,
	keys handlerCacheKeys,
	token string,
	value string,
	ttl time.Duration,
) (bool, error) {
	if grown := renewingHandlerCacheValueTtl(self.valueTtl, self.fillTimeout, self.fillDuration); self.valueTtl < grown {
		ttl = max(ttl, handlerCacheValueTtl(grown))
	}
	published, err := self.handlerCacheRenewingStore.publish(ctx, keys, token, value, ttl)
	if err == nil && published {
		_ = self.handlerCacheRenewingStore.set(ctx, keys.last, value, handlerCacheLastGoodTtl, false)
	}
	return published, err
}

// The fence of an attempt whose fill ran its whole budget lasts
// renewingHandlerCacheBudgetFenceTtl instead of the short failure fence. A
// fence only shortens a lease, so the lease is first renewed to that length;
// when the renewal does not apply (a lost lease, Redis), the short fence is
// left as before. Every other failure leaves the short fence.
func (self *handlerCacheRenewingAttempt) fence(
	ctx context.Context,
	key string,
	token string,
	ttl time.Duration,
) (bool, error) {
	if self.fillBudgetEnded {
		if budgetTtl := renewingHandlerCacheBudgetFenceTtl(self.valueTtl, self.fillTimeout); ttl < budgetTtl {
			if renewed, err := self.handlerCacheRenewingStore.renew(ctx, key, token, budgetTtl); err == nil && renewed {
				ttl = budgetTtl
			}
		}
	}
	return self.handlerCacheRenewingStore.fence(ctx, key, token, ttl)
}

// Renew within both the old lease's conservative lifetime and a short Redis
// call budget. The start of the successful call bounds the new lease below;
// a delayed acknowledgement never adds assumed ownership time.
func (self *handlerCacheRenewingAttempt) renewBefore(ctx context.Context, before time.Time) (time.Time, error) {
	started := time.Now()
	if !started.Before(before) {
		return time.Time{}, &handlerCacheUnavailableError{}
	}
	deadline := minTime(before, started.Add(min(2*time.Second, self.ttl/6)))
	callCtx, cancel := context.WithDeadline(ctx, deadline)
	renewed, err := self.renew(callCtx, self.key, self.token, self.ttl)
	callErr := callCtx.Err()
	cancel()
	if err != nil || callErr != nil || !renewed || !time.Now().Before(deadline) {
		return time.Time{}, &handlerCacheUnavailableError{}
	}
	return started.Add(self.ttl), nil
}

func minTime(a time.Time, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (self *handlerCacheRenewingAttempt) keep(
	ctx context.Context,
	fillCtx context.Context,
	leaseBefore time.Time,
) error {
	timer := time.NewTimer(self.ttl / 3)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			// Normal joined shutdown cancels only the renewal context.
			return fillCtx.Err()
		case <-timer.C:
			var err error
			leaseBefore, err = self.renewBefore(ctx, leaseBefore)
			if ctx.Err() != nil {
				return fillCtx.Err()
			}
			if err != nil {
				return err
			}
			timer.Reset(self.ttl / 3)
		}
	}
}

// A lost or uncertain renewal cancels the exact context used by the expensive
// fill. The callback must return before this owner returns; it is never left as
// a detached database operation. Failures keep the lease, which cacheJson then
// cuts to the failure fence; renewal is joined first, so it cannot extend it.
func renewingHandlerCacheFill[R any](
	ctx context.Context,
	attempt *handlerCacheRenewingAttempt,
	fillTimeout time.Duration,
	fill func(context.Context) (*R, error),
) (*R, error) {
	fillCtx, cancelFill := context.WithTimeout(ctx, fillTimeout)
	defer cancelFill()
	leaseBefore, err := attempt.renewBefore(fillCtx, time.Now().Add(attempt.ttl))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	renewCtx, cancelRenew := context.WithCancel(fillCtx)
	joined := make(chan error, 1)
	go func() {
		err := attempt.keep(renewCtx, fillCtx, leaseBefore)
		if err != nil {
			cancelFill()
		}
		joined <- err
	}()
	var renewalErr error
	stopped := false
	stop := func() {
		if !stopped {
			cancelRenew()
			renewalErr = <-joined
			stopped = true
		}
	}
	defer stop()
	fillStarted := time.Now()
	value, fillErr := callRenewingHandlerCacheFill(fillCtx, fill)
	attempt.fillDuration = time.Since(fillStarted)
	stop()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if fillCtx.Err() == context.DeadlineExceeded {
		attempt.fillBudgetEnded = true
		glog.Infof("[h]renewing cache fill ended at its %s budget; the key is fenced for %s\n", fillTimeout, renewingHandlerCacheBudgetFenceTtl(attempt.valueTtl, fillTimeout))
		return nil, context.DeadlineExceeded
	}
	if renewalErr != nil {
		return nil, &handlerCacheUnavailableError{}
	}
	var unavailable *handlerCacheUnavailableError
	if errors.As(fillErr, &unavailable) && unavailable.fillEnded {
		attempt.fillBudgetEnded = true
	}
	return value, fillErr
}

// The db layer ends work whose context has ended by raising its done stop
// (server.DbContextDoneError) instead of returning an error. When the fill's
// own context has ended (the owner budget, or the cancel of a lost renewal),
// that raise is this owner's own stop, which renewingHandlerCacheFill
// classifies, and the fill returns the context's error. Any other raise, and
// a done stop while the fill context is live (a narrower context of the
// fill's own), is raised again unchanged.
//
// Before 2026-11-18 the stop escaped as a panic: the largest network's
// provider list ran into its 2-minute budget in the database every ~3
// minutes, and each time the api logged "[h]renewing cache fill panic: Done"
// with a stack, and a caller still waiting had the panic raised in it.
func callRenewingHandlerCacheFill[R any](
	fillCtx context.Context,
	fill func(context.Context) (*R, error),
) (value *R, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			stop, ok := recovered.(error)
			ended := fillCtx.Err()
			if !ok || ended == nil || !(errors.Is(stop, server.DbContextDoneError) || errors.Is(stop, ended)) {
				panic(recovered)
			}
			value, err = nil, ended
		}
	}()
	return fill(fillCtx)
}

// A miss of a renewing key is answered from a fill its caller cannot cancel.
//
// The coordinated attempt (cacheJson: take the lease, or wait for its holder)
// runs on its own goroutine under the caller's context without its
// cancellation, and an owner's fill keeps the owner budget (fillTimeout) and
// lease renewal of renewingHandlerCacheFill. The caller waits for that outcome
// until its own end; when it leaves first, the fill still publishes and the
// next request of the key finds the value.
//
// A miss that has no answer after handlerCacheFillWaitLimit, or whose attempt
// ends unavailable (a failure fence, a lost lease, Redis, the fill budget),
// answers the key's last published value while one is kept
// (handlerCacheLastGoodTtl, 6 hours) instead of 503. A fill that answers
// within the wait is answered fresh, as before, and other fill errors keep
// their status.
//
// Before 2026-11-18 the fill ran under its caller's context. A provider list
// slower than its callers' patience (the lb cuts an upstream at 30 s; clients
// give up after about 10 s) was canceled with each caller and never
// published, so every request of that network answered 503 or nothing. One
// client's list took 2 s to fill on 2026-11-14 and more than 10 s from the
// evening of 11-16, and none of its requests succeeded after that.
func cacheJsonWithRenewingFill[R any](
	ctx context.Context,
	store handlerCacheRenewingStore,
	key string,
	ttl time.Duration,
	fillTimeout time.Duration,
	fill func(context.Context) (*R, error),
) (*R, error) {
	if handlerCacheFillLeaseTtl(ttl) < time.Second || fillTimeout <= 0 {
		return nil, &handlerCacheUnavailableError{}
	}
	keys := newHandlerCacheKeys(key)
	if cachedValue, ok, err := getCachedJson[R](ctx, store, keys.value); err != nil {
		return nil, &handlerCacheUnavailableError{}
	} else if ok {
		return cachedValue, nil
	}

	outcomes := make(chan handlerCacheRenewingOutcome[R])
	abandoned := make(chan struct{})
	defer close(abandoned)
	go runRenewingHandlerCacheAttempt(context.WithoutCancel(ctx), store, key, ttl, fillTimeout, fill, outcomes, abandoned)

	wait := time.NewTimer(handlerCacheFillWaitLimit)
	defer wait.Stop()
	waitDone := wait.C
	for {
		select {
		case outcome := <-outcomes:
			if outcome.panicked {
				panic(outcome.panicValue)
			}
			if outcome.err != nil && handlerCacheRenewingUnavailable(outcome.err) {
				if lastGood, ok, err := getCachedJson[R](ctx, store, keys.last); err == nil && ok {
					return lastGood, nil
				}
			}
			return outcome.value, outcome.err
		case <-waitDone:
			waitDone = nil
			if lastGood, ok, err := getCachedJson[R](ctx, store, keys.last); err == nil && ok {
				return lastGood, nil
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// One coordinated attempt's result, or the panic that ended it.
type handlerCacheRenewingOutcome[R any] struct {
	value      *R
	err        error
	panicked   bool
	panicValue any
}

// Runs one coordinated attempt and hands its outcome to the caller while the
// caller waits. A panic is logged with its own stack and handed over to be
// raised again in the caller; once the caller has left, it is only logged.
func runRenewingHandlerCacheAttempt[R any](
	ctx context.Context,
	store handlerCacheRenewingStore,
	key string,
	ttl time.Duration,
	fillTimeout time.Duration,
	fill func(context.Context) (*R, error),
	outcomes chan<- handlerCacheRenewingOutcome[R],
	abandoned <-chan struct{},
) {
	var outcome handlerCacheRenewingOutcome[R]
	defer func() {
		if recovered := recover(); recovered != nil {
			glog.Errorf("[h]renewing cache fill panic: %v\n%s", recovered, debug.Stack())
			outcome = handlerCacheRenewingOutcome[R]{panicked: true, panicValue: recovered}
		}
		select {
		case outcomes <- outcome:
		case <-abandoned:
		}
	}()
	attempt := &handlerCacheRenewingAttempt{handlerCacheRenewingStore: store, valueTtl: ttl, fillTimeout: fillTimeout}
	outcome.value, outcome.err = cacheJson(ctx, attempt, key, ttl, func() (*R, error) {
		return renewingHandlerCacheFill(ctx, attempt, fillTimeout, fill)
	})
}

// What a renewing fill returns when it could not run now, as when every slot
// for such fills is taken. The key's last good value answers, or 503 without
// one, and the key may fill again after the short failure fence.
func NewCacheFillUnavailableError() error {
	return &handlerCacheUnavailableError{}
}

// What a renewing fill returns when it gave up at a bound of its own, as at a
// statement's timeout. It counts as a fill that ran its whole budget: the last
// good value answers, or 503 without one, and the key is fenced for
// renewingHandlerCacheBudgetFenceTtl, so polls do not start the same costly
// work again every few seconds.
func NewCacheFillEndedError() error {
	return &handlerCacheUnavailableError{fillEnded: true}
}

// An attempt that ended without an answer: a fence, a lost lease or a Redis
// failure (503), or the owner budget. A fill's own refusal is not one.
func handlerCacheRenewingUnavailable(err error) bool {
	var unavailable *handlerCacheUnavailableError
	return errors.As(err, &unavailable) || errors.Is(err, context.DeadlineExceeded)
}

// Opt-in ownership for an expensive network-scoped cache fill. Response TTL,
// key scope and failure policy match CacheWithNetworkAuth. A lease loss cancels
// only the copied session's fill context; it cannot mutate the caller session.
// The fill's context does not end with the caller (cacheJsonWithRenewingFill).
func CacheWithNetworkAuthRenewingFill[R any](
	impl ImplFunction[*R],
	key string,
	ttl time.Duration,
	fillTimeout time.Duration,
) ImplFunction[*R] {
	return func(clientSession *session.ClientSession) (*R, error) {
		store, ok := defaultHandlerCacheStore.(handlerCacheRenewingStore)
		if !ok {
			return nil, &handlerCacheUnavailableError{}
		}
		return cacheJsonWithRenewingFill(clientSession.Ctx, store, KeyWithNetworkAuth(clientSession, key), ttl, fillTimeout,
			func(ctx context.Context) (*R, error) {
				owned := *clientSession
				owned.Ctx, owned.Cancel = context.WithCancel(ctx)
				defer owned.Cancel()
				return impl(&owned)
			})
	}
}

// The input key uses the same network and serialized-argument scope as the
// existing cache. No distinct lookback requests are silently combined.
func CacheWithNetworkAuthInputRenewingFill[T any, R any](
	impl ImplWithInputFunction[T, *R],
	key string,
	ttl time.Duration,
	fillTimeout time.Duration,
) ImplWithInputFunction[T, *R] {
	return func(input T, clientSession *session.ClientSession) (*R, error) {
		return CacheWithNetworkAuthRenewingFill(func(owned *session.ClientSession) (*R, error) {
			return impl(input, owned)
		}, inputCacheKey(key, input), ttl, fillTimeout)(clientSession)
	}
}
