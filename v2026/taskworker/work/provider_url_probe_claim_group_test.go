// The scheduler's claims against a synthetic due queue and synthetic turns, on
// virtual time: how many claims a full pass makes, how long a free slot waits,
// and when a claim waits for no group.
package work

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/server/v2026/qualityprobe"
	"github.com/urnetwork/server/v2026/qualityprobe/fleetprobe"
	"github.com/urnetwork/server/v2026/qualityprobe/ingest"
	"github.com/urnetwork/server/v2026/qualityprobe/prober"
)

// A due queue of providerCount providers and the turns that measure them. It
// records when each claim was made and each slot was filled again. The mutex
// guards every field.
type urlClaimGroupFixture struct {
	stateLock sync.Mutex
	startedAt time.Time
	// the providers a claim returns at most, whatever it asks for
	claimLimit    int
	providerCount int
	issuedCount   int
	// the offsets from startedAt of the claims that returned a provider
	claimOffsets []time.Duration
	starts       map[string]int
	startCount   int
	endCount     int
	passSlots    int
	// when each free slot's last turn ended, oldest first
	freeSlotTimes  []time.Time
	longestFree    time.Duration
	unstartedPeak  int
	overLimitCount int
	turnDuration   func(index int) time.Duration
}

func newUrlClaimGroupFixture(passSlots int, claimLimit int, providerCount int, turnDuration func(index int) time.Duration) *urlClaimGroupFixture {
	return &urlClaimGroupFixture{
		startedAt:     time.Now(),
		claimLimit:    claimLimit,
		providerCount: providerCount,
		starts:        map[string]int{},
		passSlots:     passSlots,
		turnDuration:  turnDuration,
	}
}

// Implements providerEgressProbePass.fullDue.
func (self *urlClaimGroupFixture) due(_ context.Context, limit int) ([]ingest.DueProvider, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.unstartedPeak = max(self.unstartedPeak, self.issuedCount-self.startCount)
	if freeSlots := self.passSlots - (self.startCount - self.endCount); limit < 1 || freeSlots < limit {
		self.overLimitCount++
	}
	due := []ingest.DueProvider{}
	for len(due) < min(limit, self.claimLimit) && self.issuedCount < self.providerCount {
		due = append(due, ingest.DueProvider{ClientId: fmt.Sprintf("synthetic-%03d", self.issuedCount), ClaimOrdinal: 1})
		self.issuedCount++
	}
	if 0 < len(due) {
		self.claimOffsets = append(self.claimOffsets, time.Since(self.startedAt))
	}
	return due, nil
}

// Implements providerEgressProbePass.runFull.
func (self *urlClaimGroupFixture) run(ctx context.Context, providers []prober.Provider, options fleetprobe.FullOptions) (prober.Summary, error) {
	provider := providers[0]
	var index int
	if _, err := fmt.Sscanf(provider.ClientId, "synthetic-%d", &index); err != nil {
		return prober.Summary{}, err
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.starts[provider.ClientId]++
		self.startCount++
		if 0 < len(self.freeSlotTimes) {
			self.longestFree = max(self.longestFree, time.Since(self.freeSlotTimes[0]))
			self.freeSlotTimes = self.freeSlotTimes[1:]
		}
	}()
	defer func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.endCount++
		self.freeSlotTimes = append(self.freeSlotTimes, time.Now())
	}()
	select {
	case <-ctx.Done():
		return prober.Summary{Attempted: 1, Failed: 1}, nil
	case <-time.After(self.turnDuration(index)):
	}
	if err := options.HealthResults.SubmitEgressHealth(ctx, provider.ClientId, testHealthRun(1, 1)); err != nil {
		return prober.Summary{}, err
	}
	err := options.Attempts.(qualityprobe.UrlProbeCompletionReporter).ReportUrlProbeCompletion(ctx, qualityprobe.UrlProbeCompletion{
		ClientId: provider.ClientId, ClaimOrdinal: provider.ClaimOrdinal, CompletedAt: time.Now(), AllowPacing: true,
	})
	return prober.Summary{Attempted: 1, Submitted: 1}, err
}

// A pass of passSlots slots over the fixture.
func urlClaimGroupPass(fixture *urlClaimGroupFixture) (*providerEgressProbePass, *ProviderEgressProbeArgs) {
	pass, args, _ := urlAdmissionPass()
	args.UrlProbe.Limit, args.UrlProbe.Concurrency = fixture.passSlots, fixture.passSlots
	pass.fullDue = fixture.due
	pass.runFull = fixture.run
	return pass, args
}

// A full pass's turns end one by one. A claim costs its statement about the
// same however many providers it returns, so one claim per ended turn paid that
// cost once a probe. Claims must take the ended turns in groups, while every
// due provider still starts once and no slot stays free for more than two
// seconds with providers due.
func TestUrlProbeFullPassClaimsForGroupsOfEndedTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const passSlots = 64
		const providerCount = 200
		// eight turns end a second, no two at the same time
		fixture := newUrlClaimGroupFixture(passSlots, passSlots, providerCount, func(index int) time.Duration {
			return 7*time.Second + time.Duration(index%passSlots)*125*time.Millisecond + time.Duration(index)*time.Millisecond
		})
		pass, args := urlClaimGroupPass(fixture)
		ctx, cancel := context.WithTimeout(t.Context(), 900*time.Second)
		defer cancel()
		result, err := pass.run(ctx, args)
		if err != nil || result.UrlDue != providerCount || result.Attempted != providerCount || result.Submitted != providerCount {
			t.Fatalf("the pass lost due providers: result=%+v error=%v", result, err)
		}
		if len(fixture.starts) != providerCount || fixture.startCount != providerCount {
			t.Fatalf("%d providers started %d turns, want %d of each", len(fixture.starts), fixture.startCount, providerCount)
		}
		refillClaims := len(fixture.claimOffsets) - 1
		if refills := providerCount - passSlots; refills < 3*refillClaims {
			t.Fatalf("%d claims refilled %d slots, want at least 3 slots a claim", refillClaims, refills)
		}
		if 2*time.Second < fixture.longestFree {
			t.Fatalf("a slot stayed free for %s with providers due, want at most 2s", fixture.longestFree)
		}
		if fixture.unstartedPeak != 0 || fixture.overLimitCount != 0 {
			t.Fatalf("the pass held %d claimed providers it had not started and asked %d times for more than its free slots, want none", fixture.unstartedPeak, fixture.overLimitCount)
		}
	})
}

// With no turn running, no other turn can end and fill the group: the next
// claim is immediate.
func TestUrlProbeClaimsAtOnceWhenNoTurnRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newUrlClaimGroupFixture(64, 1, 5, func(int) time.Duration { return time.Second })
		pass, args := urlClaimGroupPass(fixture)
		ctx, cancel := context.WithTimeout(t.Context(), 900*time.Second)
		defer cancel()
		result, err := pass.run(ctx, args)
		want := []time.Duration{0, time.Second, 2 * time.Second, 3 * time.Second, 4 * time.Second}
		if err != nil || result.Submitted != 5 || !slices.Equal(fixture.claimOffsets, want) {
			t.Fatalf("claims at %v, want %v: result=%+v error=%v", fixture.claimOffsets, want, result, err)
		}
	})
}

// A pass stops admitting a fixed reserve before its deadline. A slot that
// frees with less than a group's wait left is filled at once, since its group
// would end after the cutoff and leave it unused.
func TestUrlProbeClaimsAtOnceBeforeTheAdmissionCutoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = 900 * time.Second
		var firstTurn time.Duration
		fixture := newUrlClaimGroupFixture(64, 64, 65, func(index int) time.Duration {
			switch index {
			case 0:
				return firstTurn
			case 64:
				return time.Second
			default:
				return 600 * time.Second
			}
		})
		pass, args := urlClaimGroupPass(fixture)
		firstTurn = limit - providerUrlProbeRunBudget(args) - 3*providerEgressControlPlaneTimeout - time.Second
		ctx, cancel := context.WithTimeout(t.Context(), limit)
		defer cancel()
		result, err := pass.run(ctx, args)
		if want := []time.Duration{0, firstTurn}; err != nil || result.Submitted != 65 || !slices.Equal(fixture.claimOffsets, want) {
			t.Fatalf("claims at %v, want %v: result=%+v error=%v", fixture.claimOffsets, want, result, err)
		}
	})
}

// A canceled pass does not wait for its group and claims nothing more.
func TestUrlProbeCanceledPassLeavesItsClaimGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newUrlClaimGroupFixture(64, 64, 200, func(index int) time.Duration {
			if index == 0 {
				return time.Second
			}
			return 300 * time.Second
		})
		pass, args := urlClaimGroupPass(fixture)
		ctx, cancel := context.WithTimeout(t.Context(), 900*time.Second)
		defer cancel()
		time.AfterFunc(1500*time.Millisecond, cancel)
		result, err := pass.run(ctx, args)
		if elapsed := time.Since(fixture.startedAt); !errors.Is(err, context.Canceled) || elapsed != 1500*time.Millisecond ||
			len(fixture.claimOffsets) != 1 || result.UrlDue != 64 || result.Attempted != 64 {
			t.Fatalf("a canceled pass ended after %s with %d claims, want 1.5s and 1: result=%+v error=%v", elapsed, len(fixture.claimOffsets), result, err)
		}
	})
}

// A group is a share of the pass's slots, at least one and at most a bound, so
// a small pass claims after every ended turn. A zero setting turns grouping
// off rather than waiting for a group that never fills.
func TestUrlProbeClaimGroupSlots(t *testing.T) {
	settings := defaultProviderUrlProbeClaimGroupSettings()
	for _, c := range []struct {
		passSlots  int
		groupSlots int
	}{{1, 1}, {8, 1}, {31, 1}, {32, 2}, {64, 4}, {256, 16}, {1024, 16}} {
		if groupSlots := settings.groupSlots(c.passSlots); groupSlots != c.groupSlots {
			t.Errorf("a pass of %d slots groups %d, want %d", c.passSlots, groupSlots, c.groupSlots)
		}
	}
	for _, settings := range []*providerUrlProbeClaimGroupSettings{
		{PassSlotsPerGroupSlot: 0, MaxGroupSlots: 16, MaxWait: 2 * time.Second},
		{PassSlotsPerGroupSlot: 16, MaxGroupSlots: 0, MaxWait: 2 * time.Second},
		{PassSlotsPerGroupSlot: 16, MaxGroupSlots: 16, MaxWait: 0},
	} {
		if groupSlots := settings.groupSlots(1024); groupSlots != 1 {
			t.Errorf("settings %+v group %d slots, want 1", settings, groupSlots)
		}
	}
	if first, second := defaultProviderUrlProbeClaimGroupSettings(), defaultProviderUrlProbeClaimGroupSettings(); first == second {
		t.Error("the default settings are shared")
	}
}
