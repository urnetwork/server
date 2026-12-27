package controller

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/server/v2026"
)

type competitionFreshClaimCaptureStore struct {
	*competitionIdleTestStore
	selectors chan Settings
	onClaim   func(context.Context, *Settings) (*queuedJob, error)
}

func (self *competitionFreshClaimCaptureStore) Claim(ctx context.Context, settings *Settings, _, _ string) (*queuedJob, error) {
	self.selectors <- *settings
	if self.onClaim != nil {
		return self.onClaim(ctx, settings)
	}
	return nil, nil
}

func newCompetitionFreshClaimCaptureFixture(t *testing.T) (*competitionIdleTestFixture, *competitionFreshClaimCaptureStore) {
	fixture := newCompetitionIdleTestFixture(t, nil, nil)
	settings := fixture.worker.settings
	settings.DistributedEvaluationPolicy = competitionDistributedSlotTestPolicy(t)
	settings.distributedRoundEpoch = 2
	host := settings.DistributedEvaluationPolicy.Hosts[0]
	settings.executorHostId, settings.executorSlotId = host.HostId, host.SlotId
	fixture.evaluator.check.HostId = host.HostId
	capture := &competitionFreshClaimCaptureStore{competitionIdleTestStore: fixture.store, selectors: make(chan Settings, 4)}
	fixture.worker.store = capture
	return fixture, capture
}

// A positive physical RPC cannot replace the separately acknowledged host
// check. Let that window become too short during the RPC, then prove a new
// genuine check resumes fresh admission without restarting the worker.
func TestCompetitionDistributedIdleClaimWaitsForFreshAcknowledgement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture, capture := newCompetitionFreshClaimCaptureFixture(t)
		entered, available := make(chan struct{}), make(chan struct{})
		firstPoll := true
		fixture.evaluator.onAvailable = func(ctx context.Context) (bool, error) {
			if firstPoll {
				firstPoll = false
				close(entered)
				select {
				case <-available:
				case <-ctx.Done():
					return false, ctx.Err()
				}
			}
			return true, nil
		}
		fixture.start()
		initial := competitionIdleReceive(t, fixture, fixture.store.registrations)
		competitionIdleReceive(t, fixture, entered)
		fixture.clock.Add(int64(40 * time.Second))
		close(available)
		selected := competitionIdleReceive(t, fixture, capture.selectors)
		if !selected.executorReconcileOnly || !selected.executorFreshClaimBefore.Equal(initial.At.Add(40*time.Second)) {
			t.Fatal("availability allowed a fresh attempt at the first running heartbeat's expiry")
		}
		fresh := fixture.refresh(t)
		selected = competitionIdleReceive(t, fixture, capture.selectors)
		if selected.executorReconcileOnly || !selected.executorFreshClaimBefore.Equal(fresh.At.Add(40*time.Second)) || fresh.Check.MicrocodeRevision == initial.Check.MicrocodeRevision {
			t.Fatal("a genuinely renewed check did not restore fresh admission")
		}
		fixture.cancel()
		if !errors.Is(fixture.result(t), context.Canceled) {
			t.Fatal("freshness deferral changed worker cancellation")
		}
	})
}

// A timely claim cannot spend a new attempt and then wait for a native idle
// check to join. Let the in-flight check pass the original host expiry before
// issuing its genuine new acknowledgement.
func TestCompetitionDistributedFreshClaimWaitsForJoinedIdleCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture, capture := newCompetitionFreshClaimCaptureFixture(t)
		entered, release := make(chan struct{}), make(chan struct{})
		fixture.evaluator.onCheck = func(ctx context.Context, call int) (HostSelfCheck, error) {
			check := fixture.evaluator.check
			if call == 2 {
				close(entered)
				select {
				case <-release:
					check.MicrocodeRevision = "synthetic-joined-renewal"
				case <-ctx.Done():
					return HostSelfCheck{}, ctx.Err()
				}
			}
			return check, nil
		}
		fixture.start()
		initial := competitionIdleReceive(t, fixture, fixture.store.registrations)
		competitionIdleReceive(t, fixture, capture.selectors)
		fixture.clock.Add(int64(20 * time.Second))
		fixture.ticks <- time.Now()
		competitionIdleReceive(t, fixture, entered)
		fixture.clock.Add(int64(19 * time.Second))
		fixture.polls <- time.Now()
		selected := competitionIdleReceive(t, fixture, capture.selectors)
		if !selected.executorReconcileOnly || !selected.executorFreshClaimBefore.Equal(initial.At.Add(40*time.Second)) {
			t.Fatal("in-flight idle check failed to defer only fresh claims")
		}
		fixture.clock.Add(int64(22 * time.Second))
		close(release)
		fresh := competitionIdleReceive(t, fixture, fixture.store.registrations)
		selected = competitionIdleReceive(t, fixture, capture.selectors)
		if selected.executorReconcileOnly || !selected.executorFreshClaimBefore.Equal(fresh.At.Add(40*time.Second)) || !fresh.At.After(initial.At.Add(time.Minute)) {
			t.Fatal("joined idle check did not supply a new acknowledged claim window")
		}
		fixture.cancel()
		if !errors.Is(fixture.result(t), context.Canceled) {
			t.Fatal("fresh handoff changed worker cancellation")
		}
	})
}

// Refresh can win after a fresh selector but before the first write. Joining
// the native check alone is not enough: the database ACK must also return.
func TestCompetitionDistributedFreshClaimWriteRefusesUnjoinedRegistration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture, capture := newCompetitionFreshClaimCaptureFixture(t)
		allowWrite, registering, acknowledge := make(chan struct{}), make(chan struct{}), make(chan struct{})
		writeAllowed := make(chan bool, 1)
		first := true
		capture.onClaim = func(ctx context.Context, _ *Settings) (*queuedJob, error) {
			if first {
				first = false
				select {
				case <-allowWrite:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				handoff, _ := ctx.Value(competitionIdleFreshClaimKey{}).(*competitionIdleFreshClaim)
				writeAllowed <- handoff == nil || handoff.beginWrite(ctx)
			}
			return nil, nil
		}
		fixture.store.onRegister = func(ctx context.Context, call int, _ HostSelfCheck) error {
			if call == 2 {
				close(registering)
				select {
				case <-acknowledge:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}
		fixture.start()
		initial := competitionIdleReceive(t, fixture, fixture.store.registrations)
		if selected := competitionIdleReceive(t, fixture, capture.selectors); selected.executorReconcileOnly {
			t.Fatal("an idle worker could not begin its unlocked claim prefix")
		}
		fixture.clock.Add(int64(20 * time.Second))
		fixture.ticks <- time.Now()
		competitionIdleReceive(t, fixture, registering)
		close(allowWrite)
		if competitionIdleReceive(t, fixture, writeAllowed) {
			t.Fatal("a prior selector authorized a fresh write during an unjoined host registration")
		}
		fixture.polls <- time.Now()
		if selected := competitionIdleReceive(t, fixture, capture.selectors); !selected.executorReconcileOnly ||
			!selected.executorFreshClaimBefore.Equal(initial.At.Add(40*time.Second)) {
			t.Fatal("a returned check prematurely replaced the acknowledged host window")
		}
		close(acknowledge)
		fresh := competitionIdleReceive(t, fixture, fixture.store.registrations)
		if selected := competitionIdleReceive(t, fixture, capture.selectors); selected.executorReconcileOnly ||
			!selected.executorFreshClaimBefore.Equal(fresh.At.Add(40*time.Second)) {
			t.Fatal("joined registration did not reopen fresh admission")
		}
		fixture.cancel()
		if !errors.Is(fixture.result(t), context.Canceled) {
			t.Fatal("held registration changed worker shutdown")
		}
	})
}

func TestCompetitionDistributedFreshClaimReobservesAvailabilityAfterNewAck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture, capture := newCompetitionFreshClaimCaptureFixture(t)
		observations := make(chan int, 3)
		release := make(chan struct{})
		calls := 0
		fixture.evaluator.onAvailable = func(ctx context.Context) (bool, error) {
			calls++
			observations <- calls
			if calls == 1 {
				select {
				case <-release:
				case <-ctx.Done():
					return false, ctx.Err()
				}
			}
			// The second, authoritative probe cannot borrow the first one's
			// positive physical reply; require a third genuinely free result.
			return calls != 2, nil
		}
		fixture.start()
		competitionIdleReceive(t, fixture, fixture.store.registrations)
		competitionIdleReceive(t, fixture, observations)
		fresh := fixture.refresh(t)
		synctest.Wait()
		close(release)
		if selected := competitionIdleReceive(t, fixture, capture.selectors); !selected.executorReconcileOnly {
			t.Fatal("old availability borrowed a newer joined acknowledgement")
		}
		if competitionIdleReceive(t, fixture, observations) != 2 {
			t.Fatal("promotion did not re-observe physical custody")
		}
		if selected := competitionIdleReceive(t, fixture, capture.selectors); !selected.executorReconcileOnly {
			t.Fatal("an occupied re-observation admitted a fresh claim")
		}
		fixture.polls <- time.Now()
		competitionIdleReceive(t, fixture, observations)
		if selected := competitionIdleReceive(t, fixture, capture.selectors); selected.executorReconcileOnly ||
			!selected.executorFreshClaimBefore.Equal(fresh.At.Add(40*time.Second)) {
			t.Fatal("a new free observation could not use the same joined ACK")
		}
		fixture.cancel()
		if !errors.Is(fixture.result(t), context.Canceled) {
			t.Fatal("re-observation changed worker shutdown")
		}
	})
}

func TestCompetitionDistributedFreshClaimWriteCannotBorrowNewerAck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture, capture := newCompetitionFreshClaimCaptureFixture(t)
		release := make(chan struct{})
		writeAllowed := make(chan bool, 1)
		observations := make(chan struct{}, 2)
		fixture.evaluator.onAvailable = func(context.Context) (bool, error) {
			observations <- struct{}{}
			return true, nil
		}
		first := true
		capture.onClaim = func(ctx context.Context, _ *Settings) (*queuedJob, error) {
			if first {
				first = false
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				handoff, _ := ctx.Value(competitionIdleFreshClaimKey{}).(*competitionIdleFreshClaim)
				writeAllowed <- handoff == nil || handoff.beginWrite(ctx)
			}
			return nil, nil
		}
		fixture.start()
		competitionIdleReceive(t, fixture, fixture.store.registrations)
		competitionIdleReceive(t, fixture, observations)
		if selected := competitionIdleReceive(t, fixture, capture.selectors); selected.executorReconcileOnly {
			t.Fatal("initial physical proof did not enter the transaction prefix")
		}
		newAck := fixture.refresh(t)
		synctest.Wait()
		close(release)
		if competitionIdleReceive(t, fixture, writeAllowed) {
			t.Fatal("a newer joined ACK replayed the old physical observation inside the claim")
		}
		competitionIdleReceive(t, fixture, observations)
		if selected := competitionIdleReceive(t, fixture, capture.selectors); selected.executorReconcileOnly ||
			!selected.executorFreshClaimBefore.Equal(newAck.At.Add(40*time.Second)) {
			t.Fatal("new physical proof did not restore the joined ACK's claim window")
		}
		fixture.cancel()
		if !errors.Is(fixture.result(t), context.Canceled) {
			t.Fatal("stale write refusal changed worker shutdown")
		}
	})
}

// If the final write wins instead, retain a due tick until the complete store
// call returns. Never resume from a possibly committed error.
func TestCompetitionDistributedFreshClaimWriteOwnsIdleEdge(t *testing.T) {
	for _, resultErr := range []error{nil, errors.New("synthetic unconfirmed fresh claim")} {
		name := "no_claim_resumes_tick"
		if resultErr != nil {
			name = "uncertain_result_stops_tick"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fixture, capture := newCompetitionFreshClaimCaptureFixture(t)
				writing := make(chan bool, 1)
				release := make(chan struct{})
				first := true
				capture.onClaim = func(ctx context.Context, _ *Settings) (*queuedJob, error) {
					if !first {
						return nil, nil
					}
					first = false
					handoff, _ := ctx.Value(competitionIdleFreshClaimKey{}).(*competitionIdleFreshClaim)
					writing <- handoff != nil && handoff.beginWrite(ctx)
					select {
					case <-release:
						return nil, resultErr
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				fixture.start()
				competitionIdleReceive(t, fixture, fixture.store.registrations)
				competitionIdleReceive(t, fixture, capture.selectors)
				if !competitionIdleReceive(t, fixture, writing) {
					t.Fatal("a joined, timely idle owner refused the fresh write")
				}
				fixture.clock.Add(int64(20 * time.Second))
				fixture.ticks <- time.Now()
				synctest.Wait()
				if fixture.evaluator.checkCalls.Load() != 1 || fixture.store.registerCalls.Load() != 1 {
					t.Fatal("a new idle exchange overlapped the fresh store write")
				}
				close(release)
				if resultErr != nil {
					if !errors.Is(fixture.result(t), resultErr) || fixture.evaluator.checkCalls.Load() != 1 {
						t.Fatal("uncertain claim lost its original error or reopened idle refresh")
					}
					return
				}
				competitionIdleReceive(t, fixture, fixture.store.registrations)
				if fixture.evaluator.checkCalls.Load() != 2 {
					t.Fatal("the held idle tick was dropped after an acknowledged no-claim result")
				}
				fixture.cancel()
				if !errors.Is(fixture.result(t), context.Canceled) {
					t.Fatal("retained idle tick changed worker shutdown")
				}
			})
		})
	}
}

type competitionFreshClaimHeartbeatStore struct {
	Store
	heartbeatTimes chan time.Time
}

func (self *competitionFreshClaimHeartbeatStore) Heartbeat(context.Context, *Settings, string, server.Id) error {
	self.heartbeatTimes <- time.Now()
	return nil
}

// A delayed claim acknowledgement does not move its first running heartbeat.
// Neither can the immutable scoring clock from a previous attempt move it.
func TestCompetitionDistributedFreshClaimFirstHeartbeatUsesAcquisitionClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newCompetitionIdleTestFixture(t, nil, nil)
		fixture.worker.heartbeatSettings.LeaseRetry.Now = time.Now
		heartbeats := &competitionFreshClaimHeartbeatStore{Store: fixture.store, heartbeatTimes: make(chan time.Time, 2)}
		fixture.worker.store = heartbeats
		now := time.Now()
		start, claim, lease := now.Add(-time.Minute), now.Add(-2*time.Second), now.Add(time.Minute)
		deadline := start.Add(time.Duration(fixture.worker.settings.EvaluationPolicy.ScoreTimeoutSeconds) * time.Second)
		roundId := server.NewId()
		job := &queuedJob{
			ScoreJobResult: ScoreJobResult{JobId: server.NewId(), RoundId: roundId, StartedAt: &start},
			AttemptCount:   2, LeaseExpiresAt: &lease, ExecutionDeadline: &deadline, executorFreshClaimAt: claim,
		}
		check := fixture.evaluator.check
		check.RebaselinePassed, check.RebaselineRoundId = true, &roundId
		fixture.worker.confirmedHostLeaseExpiresAt = now.Add(19 * time.Second)
		fixture.evaluator.onEvaluate = func(ctx context.Context, _ *queuedJob) EvaluationOutcome {
			<-ctx.Done()
			return EvaluationOutcome{Error: terminalInfrastructureError("synthetic_canceled", "synthetic explicit shutdown")}
		}
		result := make(chan error, 1)
		go func() { result <- fixture.worker.evaluateOne(fixture.ctx, job, check) }()
		defer fixture.cancel()
		for _, offset := range []time.Duration{20 * time.Second, 40 * time.Second} {
			select {
			case heartbeat := <-heartbeats.heartbeatTimes:
				if !heartbeat.Equal(claim.Add(offset)) || !job.StartedAt.Equal(start) || !job.ExecutionDeadline.Equal(deadline) || job.AttemptCount != 2 {
					t.Fatal("running heartbeat shifted the acquisition or original scoring clock")
				}
			case err := <-result:
				t.Fatal("running heartbeat missed the remaining host window", err)
			}
		}
		fixture.cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatal("running heartbeat changed evaluation cancellation", err)
		}
	})
}

type competitionFreshClaimHandbackStore struct {
	Store
	handbacks  int
	onHandback func(context.Context, string, server.Id, string) error
}

func (self *competitionFreshClaimHandbackStore) HandBack(ctx context.Context, workerId string, jobId server.Id, reason string) error {
	self.handbacks++
	return self.onHandback(ctx, workerId, jobId, reason)
}

func TestCompetitionDistributedFreshClaimLateCommitCannotDispatch(t *testing.T) {
	for _, stale := range []struct {
		name string
		host time.Duration
		job  time.Duration
	}{
		{name: "host_at_expiry", job: time.Minute},
		{name: "job_at_expiry", host: time.Minute},
	} {
		t.Run(stale.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fixture := newCompetitionIdleTestFixture(t, nil, nil)
				fixture.worker.heartbeatSettings.LeaseRetry.Now = time.Now
				now := time.Now()
				start, claim, lease := now.Add(-time.Minute), now.Add(-20*time.Second), now.Add(stale.job)
				deadline := start.Add(time.Duration(fixture.worker.settings.EvaluationPolicy.ScoreTimeoutSeconds) * time.Second)
				roundId := server.NewId()
				job := &queuedJob{
					ScoreJobResult: ScoreJobResult{JobId: server.NewId(), RoundId: roundId, StartedAt: &start},
					AttemptCount:   2, LeaseExpiresAt: &lease, ExecutionDeadline: &deadline, executorFreshClaimAt: claim,
					ExecutorHostId: "synthetic-claimed.example", SlotId: 1, SlotFencingToken: 9, executorSettings: fixture.worker.settings,
				}
				check := fixture.evaluator.check
				check.RebaselinePassed, check.RebaselineRoundId = true, &roundId
				fixture.worker.confirmedHostLeaseExpiresAt = now.Add(stale.host)
				handbackFailure := errors.New("synthetic handback failure")
				store := &competitionFreshClaimHandbackStore{Store: fixture.store,
					onHandback: func(ctx context.Context, workerId string, jobId server.Id, reason string) error {
						authority, ok := ctx.Value(competitionJobAuthorityKey{}).(competitionJobAuthority)
						if !ok || authority.JobId != job.JobId || authority.Attempt != job.AttemptCount || authority.Cycle != job.EvaluationCycle ||
							authority.ExecutorHostId != job.ExecutorHostId || authority.SlotId != job.SlotId || authority.SlotFencingToken != job.SlotFencingToken ||
							workerId != fixture.worker.workerId || jobId != job.JobId || reason != "heartbeat_failed" {
							t.Error("late commit handback was not scoped to the exact committed authority")
						}
						return handbackFailure
					},
				}
				fixture.worker.store = store
				err := fixture.worker.evaluateOne(fixture.ctx, job, check)
				if !errors.Is(err, ErrLeaseLost) || !errors.Is(err, handbackFailure) || store.handbacks != 1 || fixture.evaluator.evaluateCalls.Load() != 0 ||
					!job.StartedAt.Equal(start) || !job.ExecutionDeadline.Equal(deadline) || job.AttemptCount != 2 {
					t.Fatal("late commit dispatched native work, lost its handback cause, or changed its clock", err)
				}
			})
		})
	}
}

// Even a timely dispatch can outlast its host window while obtaining the job
// and other authority locks. No attempt, score deadline, or slot is consumed.
func TestCompetitionDistributedFreshClaimRechecksHostWindow(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: true, RerunCount: 0}).Run(t, func(tb testing.TB) {
		fixture := newCompetitionDistributedPgFixture(t, tb, true, true)
		settings := fixture.selected(0)
		settings.executorFreshClaimBefore = fixture.clock.Now().Add(time.Second)
		fixture.store.beforeLeaseRowLockForTest = func(phase string) {
			if phase == "distributed_job" {
				fixture.clock.Advance(time.Second)
			}
		}
		const worker = "synthetic-window-owner"
		if job, err := fixture.store.Claim(tb.Context(), settings, worker, testWorkerImageDigest()); job != nil || err != nil {
			tb.Fatalf("expired host window did not defer the claim: job=%v err=%v", job != nil, err)
		}
		// A previously eligible selector can also lose to a refresh that
		// starts during the real transaction's row/authority checks.
		idleCtx, stopIdle := context.WithCancel(tb.Context())
		defer stopIdle()
		idle := &competitionIdleHostHeartbeat{ctx: idleCtx, cancel: stopIdle}
		handoff := &competitionIdleFreshClaim{idle: idle}
		claimCtx := context.WithValue(tb.Context(), competitionIdleFreshClaimKey{}, handoff)
		settings.executorFreshClaimBefore = fixture.clock.Now().Add(40 * time.Second)
		tickStarted := false
		fixture.store.beforeLeaseRowLockForTest = func(phase string) {
			if phase == "distributed_job" && !tickStarted {
				tickStarted = idle.beginRefresh()
			}
		}
		if job, err := fixture.store.Claim(claimCtx, settings, worker, testWorkerImageDigest()); err != nil || job != nil || !tickStarted || handoff.held {
			tb.Fatalf("unjoined idle refresh did not defer the fresh write: job=%v err=%v", job != nil, err)
		}
		handoff.finish(true)
		fixture.store.beforeLeaseRowLockForTest = nil
		freshCtx, stopFresh := context.WithCancel(tb.Context())
		defer stopFresh()
		freshOwner := &competitionIdleHostHeartbeat{ctx: freshCtx, cancel: stopFresh}
		staged := &competitionIdleFreshClaim{idle: freshOwner}
		settings.executorFreshClaimBefore = fixture.clock.Now().Add(time.Second)
		stagingReached := false
		fixture.store.beforeDistributedClaimCommitForTest = func() {
			stagingReached = true
			fixture.clock.Advance(time.Second)
		}
		if job, err := fixture.store.Claim(context.WithValue(tb.Context(), competitionIdleFreshClaimKey{}, staged), settings, worker, testWorkerImageDigest()); err != nil || job != nil || !stagingReached || !staged.held {
			tb.Fatalf("expiry after staged claim writes did not roll back: job=%v err=%v", job != nil, err)
		}
		staged.finish(true)
		job, err := fixture.store.GetJob(tb.Context(), settings, fixture.sourceJob.JobId, &Principal{Id: "synthetic-operator", Role: "operator"})
		if err != nil || job == nil || job.State != "queued" || job.AttemptCount != 0 || job.StartedAt != nil || job.ExecutionDeadline != nil {
			tb.Fatal("deferred claim consumed a fresh job clock", err)
		}
		fixture.store.beforeDistributedClaimCommitForTest = nil
		settings.executorFreshClaimBefore = fixture.clock.Now().Add(40 * time.Second)
		fresh := &competitionIdleFreshClaim{idle: freshOwner}
		job, err = fixture.store.Claim(context.WithValue(tb.Context(), competitionIdleFreshClaimKey{}, fresh), settings, worker, testWorkerImageDigest())
		if err != nil || job == nil || !fresh.held || job.AttemptCount != 1 || job.SlotFencingToken != 1 || job.StartedAt == nil ||
			!job.StartedAt.Equal(fixture.clock.Now()) || job.ExecutionDeadline == nil || !job.executorFreshClaimAt.Equal(fixture.clock.Now()) {
			tb.Fatal("a later timely host window could not claim the original queued job", err)
		}
		fresh.finish(false)
		fixture.clock.Advance(2 * time.Minute)
		settings.executorFreshClaimBefore = time.Time{}
		reconciled, err := fixture.store.Claim(claimCtx, settings, worker, testWorkerImageDigest())
		if err != nil || reconciled == nil || reconciled.JobId != job.JobId || reconciled.AttemptCount != job.AttemptCount ||
			reconciled.ExecutionDeadline == nil || !reconciled.ExecutionDeadline.Equal(*job.ExecutionDeadline) ||
			reconciled.SlotFencingToken != job.SlotFencingToken+1 || !reconciled.executorFreshClaimAt.IsZero() {
			tb.Fatal("existing custody incorrectly required a fresh host window or changed the original clock", err)
		}
	})
}
