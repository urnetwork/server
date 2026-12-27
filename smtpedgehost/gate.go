package smtpedgehost

// smtpedge's production send gate (SMTP-M9-20; §14.5, §14.7, plan-SMTP-small-readings#20, plan-SOCK-gate-data,
// I-12): smtpedgeservice.SmtpGate answered from memory, filled off every preamble's path. A miss asks for the
// network's load and answers not loaded, so the preamble answers TRY_LATER and the mail waits at its sender, never
// at the edge.
//
//	facts       model.GetSmtpGateFacts on the block's Postgres pool with Quota.Limits beside it, loaded on a miss
//	            and refreshed each FactsRefreshInterval while a preamble asked within FactsKeepInterval; past
//	            FactsMaxCount networks a new one is not loaded. A preamble about to be refused for the rest of
//	            the day waits for a load past every cache instead (Reread), so a plan bought before it counts
//	community   Community's tier limits from pro.yml, refreshed with the facts
//	mail_send   the subject's grant and Team scope labels from the same watched projection
//	breaker     §21.5's level and listed sending addresses from model.GetMailBreakerState (ABUSE-M9-02), read
//	            with the facts each FactsRefreshInterval. A read that fails, or rows that do not read whole, leave
//	            none loaded, TRY_LATER: a state last read a refresh ago is not kept, since the level it lacks could
//	            be a pause
//
// Safe for concurrent use. A preamble reads only in-memory decisions, but for Reread.

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/smtpedgeservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The gate's tunables.
type HostGateSettings struct {
	// How often loaded facts and Community's limits are read again: 60 s, the gate data's refresh
	// (plan-SOCK-gate-data).
	FactsRefreshInterval time.Duration
	// How long a network's facts stay loaded with no preamble asking: 1 h.
	FactsKeepInterval time.Duration
	// The most networks held: 100,000.
	FactsMaxCount int
	// How long one network's load may take: 10 s.
	LoadTimeout time.Duration
}

// The defaults.
func DefaultHostGateSettings() *HostGateSettings {
	return &HostGateSettings{
		FactsRefreshInterval: 60 * time.Second,
		FactsKeepInterval:    time.Hour,
		FactsMaxCount:        100000,
		LoadTimeout:          10 * time.Second,
	}
}

// What the gate loads from, a test's in place of Postgres and api.
type HostGateSource interface {
	// The network's facts, its limits among them, which come from no cache when reread.
	Facts(ctx context.Context, networkId sidecar.Id, reread bool) (*smtpedgeservice.SmtpGateFacts, error)
	// Community's tier limits.
	CommunityLimits(ctx context.Context) (*sidecar.QuotaLimits, error)
	// §21.5's breaker state; an error is a state that could not be read whole.
	Breaker(ctx context.Context) (*smtpedgeservice.SmtpBreakerState, error)
}

// A Quota whose Limits answers from a cache, as quotahost.HostQuota's does however old it is, and what reads past it.
type limitsReloader interface {
	ReloadLimits(ctx context.Context, networkId connect.Id) (*sidecar.QuotaLimits, error)
}

// The block's source: the model on its Postgres pool, and Quota.Limits.
type modelGateSource struct {
	root  string
	quota sidecar.Quota
}

// The block's gate source: the model on the process's Postgres pool for the networks under root, and quota's
// limits, nil answering every network's facts not loaded.
func NewModelGateSource(root string, quota sidecar.Quota) HostGateSource {
	return &modelGateSource{root: root, quota: quota}
}

func (self *modelGateSource) Facts(ctx context.Context, networkId sidecar.Id, reread bool) (facts *smtpedgeservice.SmtpGateFacts, returnErr error) {
	if self.quota == nil {
		return nil, errNoQuota
	}
	if r := server.HandleError(func() {
		facts, returnErr = model.GetSmtpGateFacts(ctx, server.Id(networkId), self.root)
	}); r != nil {
		return nil, errGateLoad
	}
	if returnErr != nil {
		return nil, returnErr
	}
	readLimits := self.quota.Limits
	if reloader, ok := self.quota.(limitsReloader); ok && reread {
		readLimits = reloader.ReloadLimits
	}
	limits, err := readLimits(ctx, connect.Id(networkId))
	if err != nil {
		return nil, err
	}
	facts.Limits = limits
	return facts, nil
}

// Community's plan, with enforce_sidecar_limits's state as NetworkQuotaLimits sets it.
func (self *modelGateSource) CommunityLimits(ctx context.Context) (*sidecar.QuotaLimits, error) {
	pro := model.Pro()
	limits := pro.TierFor(model.NetworkTierFree).Sidecar.Limits()
	return &sidecar.QuotaLimits{Tier: string(model.NetworkTierFree), Limits: limits, Enforced: pro.EnforceSidecarLimits}, nil
}

// §21.5's breaker state as the standing abuse_action rows hold it: the level, value for value, and the listed
// sending addresses.
func (self *modelGateSource) Breaker(ctx context.Context) (state *smtpedgeservice.SmtpBreakerState, returnErr error) {
	if r := server.HandleError(func() {
		breaker, ok := model.GetMailBreakerState(ctx)
		if !ok {
			returnErr = errBreakerLoad
			return
		}
		state = &smtpedgeservice.SmtpBreakerState{
			Level:           smtpedgeservice.SmtpBreakerLevel(breaker.Level),
			ListedAddresses: slices.Clone(breaker.ListedAddresses),
		}
	}); r != nil {
		return nil, errBreakerLoad
	}
	return state, returnErr
}

var (
	// The breaker rows did not read whole, or this binary links no MG5.
	errBreakerLoad = errors.New("smtpedge gate: the breaker state did not load")
	// The block has no Quota, so no network's limits can be read.
	errNoQuota = errors.New("smtpedge gate: no quota")
	// The model raised on a read.
	errGateLoad = errors.New("smtpedge gate: a facts read failed")
)

// One network's loaded facts.
type hostGateEntry struct {
	facts *smtpedgeservice.SmtpGateFacts
	// when the last reread these hold began; zero for none
	rereadTime time.Time
	// when a preamble last asked
	askTime time.Time
}

// One load of a network's facts. A network has one at a time, so what an earlier one found never replaces a later one's.
type hostGateLoad struct {
	// closed when it ends
	done chan struct{}
	// when it began, for a reread; zero for a miss's or a refresh's, whose limits may be a cache's
	rereadTime time.Time
}

// The gate. newHostGate makes one, running until ctx ends.
type hostGate struct {
	mail     *sidecar.AclGateView
	ctx      context.Context
	source   HostGateSource
	clock    sidecar.Clock
	settings *HostGateSettings
	group    sync.WaitGroup

	stateLock      sync.Mutex
	networkIdFacts map[sidecar.Id]*hostGateEntry
	loading        map[sidecar.Id]*hostGateLoad
	community      *sidecar.QuotaLimits
	// nil until a refresh read it, and again after one that could not
	breaker *smtpedgeservice.SmtpBreakerState
}

var _ smtpedgeservice.SmtpGate = (*hostGate)(nil)

func newHostGate(ctx context.Context, source HostGateSource, clock sidecar.Clock, settings *HostGateSettings) *hostGate {
	self := &hostGate{
		ctx:            ctx,
		source:         source,
		clock:          clock,
		settings:       settings,
		networkIdFacts: map[sidecar.Id]*hostGateEntry{},
		loading:        map[sidecar.Id]*hostGateLoad{},
	}
	self.group.Add(1)
	go self.run()
	return self
}

// Waits for the gate's goroutines once ctx ended.
func (self *hostGate) wait() {
	self.group.Wait()
}

// The network's database facts. A miss starts their background load.
func (self *hostGate) Facts(networkId sidecar.Id) (*smtpedgeservice.SmtpGateFacts, bool) {
	now := self.clock.Now()
	facts, ok := func() (*smtpedgeservice.SmtpGateFacts, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if entry, ok := self.networkIdFacts[networkId]; ok {
			entry.askTime = now
			return entry.facts, true
		}
		if self.networkCountWithLock() < self.settings.FactsMaxCount {
			self.startLoadWithLock(networkId, now, time.Time{})
		}
		return nil, false
	}()
	if !ok {
		return nil, false
	}
	// A copy for the projection's scope labels.
	kept := *facts
	return &kept, true
}

// The networks held, and those a load is to add.
func (self *hostGate) networkCountWithLock() int {
	count := len(self.networkIdFacts)
	for networkId := range self.loading {
		if _, ok := self.networkIdFacts[networkId]; !ok {
			count += 1
		}
	}
	return count
}

// Starts a load of the network's facts off the caller's path, a reread unless rereadTime is zero, or answers the one
// running.
func (self *hostGate) startLoadWithLock(networkId sidecar.Id, askTime time.Time, rereadTime time.Time) *hostGateLoad {
	if load, ok := self.loading[networkId]; ok {
		return load
	}
	load := &hostGateLoad{done: make(chan struct{}), rereadTime: rereadTime}
	self.loading[networkId] = load
	self.group.Add(1)
	go func() {
		defer self.group.Done()
		self.load(networkId, askTime, rereadTime)
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		delete(self.loading, networkId)
		close(load.done)
	}()
	return load
}

// Loads the network's facts again, or joins the load running, answering a channel closed at its end.
func (self *hostGate) refresh(networkId sidecar.Id, askTime time.Time) <-chan struct{} {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.startLoadWithLock(networkId, askTime, time.Time{}).done
}

// See smtpedgeservice.SmtpGate. LoadTimeout bounds each load it waits for.
func (self *hostGate) Reread(ctx context.Context, networkId sidecar.Id, interval time.Duration) bool {
	askTime := self.clock.Now()
	for {
		load, wait, read := func() (*hostGateLoad, time.Duration, bool) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			now := self.clock.Now()
			entry, ok := self.networkIdFacts[networkId]
			if ok && !entry.rereadTime.Before(askTime) {
				return nil, 0, true
			}
			if load, running := self.loading[networkId]; running {
				return load, 0, false
			}
			if ok && !entry.rereadTime.IsZero() {
				if wait := entry.rereadTime.Add(interval).Sub(now); 0 < wait {
					return nil, wait, false
				}
			}
			return self.startLoadWithLock(networkId, askTime, now), 0, false
		}()
		if read {
			return true
		}
		if load == nil {
			select {
			case <-self.clock.After(wait):
				continue
			case <-ctx.Done():
				return false
			}
		}
		select {
		case <-load.done:
			// one that began after the call is the answer even where it failed
			if !load.rereadTime.Before(askTime) {
				return true
			}
		case <-ctx.Done():
			return false
		}
	}
}

// Loads one network's facts, keeping them on success. startLoadWithLock's alone.
func (self *hostGate) load(networkId sidecar.Id, askTime time.Time, rereadTime time.Time) {
	ctx, cancel := context.WithCancel(self.ctx)
	stop := self.clock.AfterFunc(self.settings.LoadTimeout, cancel)
	defer func() {
		stop()
		cancel()
	}()
	facts, err := self.source.Facts(ctx, networkId, !rereadTime.IsZero())
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if entry, ok := self.networkIdFacts[networkId]; ok && rereadTime.IsZero() {
		// what the last reread found is in the limits' cache too, so this load's are at least as new
		rereadTime = entry.rereadTime
	}
	if err != nil || facts == nil {
		delete(self.networkIdFacts, networkId)
		return
	}
	self.networkIdFacts[networkId] = &hostGateEntry{facts: facts, rereadTime: rereadTime, askTime: askTime}
}

// Each preamble takes its subject's grant and scopes from one watched projection. Database facts
// refresh separately. Reading both starts both loads even when neither has arrived.
func (self *hostGate) SendFacts(networkId sidecar.Id, sidecarId sidecar.Id, now time.Time) (*smtpedgeservice.SmtpGateFacts, sidecar.AclDecision) {
	facts, _ := self.Facts(networkId)
	grant, labels := self.mail.MaySendMailWithScopes(networkId, sidecar.AclSidecarSubject(sidecarId), now)
	if facts != nil {
		facts.ScopeLabels = labels
	}
	return facts, grant
}

// See smtpedgeservice.SmtpGate: §21.5's state as the last refresh read it, a copy, or not loaded.
func (self *hostGate) Breaker() (*smtpedgeservice.SmtpBreakerState, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.breaker == nil {
		return nil, false
	}
	return &smtpedgeservice.SmtpBreakerState{
		Level:           self.breaker.Level,
		ListedAddresses: slices.Clone(self.breaker.ListedAddresses),
	}, true
}

// Reads §21.5's breaker state once, bounded by LoadTimeout, keeping it or, when it did not read, nothing.
func (self *hostGate) loadBreaker() {
	ctx, cancel := context.WithCancel(self.ctx)
	stop := self.clock.AfterFunc(self.settings.LoadTimeout, cancel)
	defer func() {
		stop()
		cancel()
	}()
	breaker, err := self.source.Breaker(ctx)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if err != nil || breaker == nil {
		self.breaker = nil
		return
	}
	self.breaker = breaker
}

// See smtpedgeservice.SmtpGate.
func (self *hostGate) CommunityLimits() (*sidecar.QuotaLimits, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.community == nil {
		return nil, false
	}
	return &sidecar.QuotaLimits{
		Tier: self.community.Tier, Limits: maps.Clone(self.community.Limits), Enforced: self.community.Enforced,
		StorageHosted: self.community.StorageHosted, StorageRule: self.community.StorageRule,
	}, true
}

// Refreshes §21.5's breaker state, Community's limits and every network asked within FactsKeepInterval, forgetting
// the rest, each FactsRefreshInterval until ctx ends.
func (self *hostGate) run() {
	defer self.group.Done()
	for {
		self.loadBreaker()
		if community, err := self.source.CommunityLimits(self.ctx); err == nil && community != nil {
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				self.community = community
			}()
		}
		now := self.clock.Now()
		refresh := func() map[sidecar.Id]time.Time {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			refresh := map[sidecar.Id]time.Time{}
			for networkId, entry := range self.networkIdFacts {
				if self.settings.FactsKeepInterval < now.Sub(entry.askTime) {
					delete(self.networkIdFacts, networkId)
					continue
				}
				refresh[networkId] = entry.askTime
			}
			return refresh
		}()
		for networkId, askTime := range refresh {
			if self.ctx.Err() != nil {
				return
			}
			<-self.refresh(networkId, askTime)
		}
		select {
		case <-self.ctx.Done():
			return
		case <-self.clock.After(self.settings.FactsRefreshInterval):
		}
	}
}
