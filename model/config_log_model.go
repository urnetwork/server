package model

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// §7.9's authorization log at api (D-TEAM-19, D-TEAM-34): a thin wrapper over
// the shared keyless sequencer core, sidecar.ConfigSequencer, which api and
// every Community store holder run, so one log code path verifies, sequences,
// retries and reads proj/<network_id>/<n>/_ for both (storage-log-server, T31).
// The core holds each network's rows-only verifier and its serialized writer,
// and makes every create of a log key (PutIfNoneMatch on ConfigEntryKey,
// ConfigRowsKey); nothing here writes those keys
// (TestConfigLogSequencerRunsTheSidecarCore holds that by a source scan).
//
// What is api's alone runs as the core's hooks, which NewApiConfigLogSettings'
// fields fill (configLogCoreHooks):
//
//	CheckStatement  the team tier for a directory RepoCreate (§8.8), an
//	                Owner's signature where a statement makes or removes an
//	                Owner or gives or takes billing, also while the network's
//	                readers don't ask for it yet (CheckOwnerSigned, §7.5), and
//	                config_admissions (AdmissionCap, §20.4); last, the
//	                removal's effects as owed (OweRemoval, decision 1592)
//	CheckTick       config_admissions for a tick's activations (ActivationCap),
//	                and OweRemoval for a removal that a tick activates
//	Limiter         §7.9's Redis append limits (config_log_limit.go), and before a base whose network's log api
//	                holds (ClaimHosted, network_log_hosted.go)
//	PutContext,     the write budget: every PUT carries P0, and each object
//	Wrote           the core creates is spent once the store shows it took
//	                effect (api_write_spend.go), an unsettled one as issued
//	Intent          §7.10's effects task, before an append's first PUT
//	Landed          {acl_}e and {acl_}v (EntryCache), the team hints and the
//	                effects task, after each entry this instance lands
//	Answered        network_acl_head (§8.17), BaseLanded's resumed marker
//	                (QD-724) and the activations an entry moved (QD-745), for
//	                a new entry and a retry alike
//	Barrier         settings' Barrier, where T2 and T3 schedules hold a write
//
// The DNS edge sync, the feature check and the forwarding host check stay in
// the controller. The wrapper keeps beside the core only what api's tasks read
// that the core does not: the effects watermark, and the bases and the newest
// tick a retention pass and an activation task read, each followed from the
// store by the core's own reads (configLogSide).
//
// sidecartest.FakeApi copies these steps for T2, and sidecartest's
// RunConfigLogStoreSuite and RunConfigLogAdoptSuite run on this wrapper at T2
// and T3 (FI-34), so a schedule relies only on what both do.

// Tunables of the sequencer. §7.9's 4,096 is ConfigLog's.
type ConfigLogSettings struct {
	// Taskworker dispatches due timers to API, the projection and cache writer.
	// Its own sequencer verifies inputs for retention and effects. Read from the
	// worker's slot alone: the issuer's handoff appends whatever its own says.
	QueueTicksAtIssuer bool
	// How many positions one append tries before it answers 503: each try is
	// another instance's landed entry or a lost race, so this bounds only a
	// stream of them.
	AppendAttemptCount int
	// The most entries one read answers; more follow from the last one's
	// position. 1,024, §7.9's fold span, so a reader at the newest base's tail
	// takes it in one read.
	ReadPageCount int
	// How many networks' verifiers this process keeps in memory, the least
	// recently used dropped past it and loaded again from the store on its next
	// append.
	NetworkCount int
	// How many writes whose outcome stayed unknown, the read after them failing
	// too, the sequencer remembers by key: each is spent as issued, once, and the
	// create of its key that settles it spends nothing more, since by the settle
	// rule at most one of the two took effect (api_write_spend.go). Past it such
	// a write is spent and not remembered, so the create that settles it spends
	// again, one object over. 1,024: each needs the store to fail both a write
	// and the read after it. Non-positive remembers none.
	UnsettledWriteCount int
	// How long after an entry's create is judged against the network's hand-back the store may still take it: the
	// create carries that deadline, which the store holds (x-ur-deadline-ms). 5 s, under the store's own request
	// timeout. Non-positive sends none, so ReleaseSettleTimeout must then cover the store's.
	AppendPutTimeout time.Duration
	// How long after api's log is stopped for another store its end is taken as final: AppendPutTimeout and what the
	// clocks of api's processes and the store may differ by. 6 s, inside a device's 15 s for one request. Non-positive
	// waits for nothing, for a log no other process appends to.
	ReleaseSettleTimeout time.Duration
	// The clock entries' time_ms comes from. nil is real time.
	Clock sidecar.Clock
	// Whether a network is on the team tier, which a directory RepoCreate needs at api alone (§8.8). nil is
	// NetworkTierOf's answer, team; a test passes its own.
	TeamTier func(ctx context.Context, networkId server.Id) bool
	// §16.6's spend check in each network's verifier, which every decision a GrantActivate carries must pass at
	// api as at every reader (sidecar.ConfigLogSettings.AclSpendCheck; ACL-M2-07). nil is sidecar's default, the check
	// every reader runs, so that whatever replays a stored log judges it as api did: a base names what each approval
	// before it came to, and under other rules an honest one reads as forged and a false one passes. A test passes its
	// own.
	AclSpendCheck sidecar.AclSpendCheck
	// The client-checked prefix rules' settings in each network's verifier (sidecar.ConfigLogSettings.AclPrefix),
	// whose switch must be every reader's. nil is sidecar's defaults, the rules dark at launch (QD-1032), so api
	// refuses every RepoPrefixRules as every reader does; a test passes the rules on to run them.
	AclPrefix *sidecar.AclPrefixSettings
	// Writes {acl_<networkId>}e and INCRs {acl_<networkId>}v after each entry this instance lands, with the
	// newest base's position at it (§7.9's read cache, §8.9). nil writes nothing.
	EntryCache func(ctx context.Context, networkId server.Id, n uint64, base uint64, entryBytes []byte) error
	// §7.9's append limits, charged once per statement or base before its append. nil limits nothing.
	Limiter ConfigLogLimiter
	// Marks that api holds the network's log before a base is written, refusing one the network keeps itself
	// (ClaimNetworkLogHosted). nil marks nothing.
	ClaimHosted func(ctx context.Context, networkId server.Id) error
	// Hints the network's clients on topic team after each entry this instance lands (§7.17). nil hints
	// nothing.
	Hint func(ctx context.Context, networkId server.Id, pin *bridge.AuthPin, entryBytes []byte)
	// §20.4's config_admissions at api's verifier: an error refuses a statement that passed at state, the tip,
	// sequenced at timeMs; a *QuotaRefusalError is answered as the QuotaRefusal itself. nil limits nothing.
	AdmissionCap func(ctx context.Context, networkId server.Id, state *sidecar.ConfigState, signed []byte, verdict sidecar.ConfigVerdict, timeMs int64) error
	// Schedules the network's §7.10 effects task: with intent before an append's first PUT, late enough that the
	// append's own outcome lands first, and without it after an entry lands, to run at once. Best effort: the
	// task finds what to do from the log. nil schedules nothing.
	Effects func(ctx context.Context, networkId server.Id, intent bool)
	// Names a statement or a tick that may remove a device as one appended here, before its first PUT
	// (network_log_removal.go): only the effects of an entry named so end a sign-in, so none does that is read again or
	// came with a log from elsewhere. An error refuses the append. nil names nothing, so no removal ends a sign-in.
	OweRemoval func(ctx context.Context, networkId server.Id, owed []byte) error
	// Schedules the activation task of an open proposal a recovery window holds (§7.9's Recovery; QD-745), to run
	// at runAt, the end of its window: called after each statement this instance lands, for each such proposal
	// the entry signed. Best effort: the task judges the proposal at the tip when it runs. nil schedules nothing.
	Activation func(ctx context.Context, networkId server.Id, proposalId []byte, runAt time.Time)
	// §20.4's config_admissions for a tick's activations, which admit where the tick lands: an error refuses a
	// tick that passed at state, the tip, sequenced at timeMs; a *QuotaRefusalError is answered as the
	// QuotaRefusal itself. nil limits nothing.
	ActivationCap func(ctx context.Context, networkId server.Id, state *sidecar.ConfigState, tick *bridge.ApiTick, timeMs int64) error
	// Refuses a statement, and a tick's activation, that rests on the signature of one of memberIds whom the team
	// suspended (network_member_suspend_model.go). nil asks nobody.
	SuspendedSignatures func(ctx context.Context, networkId server.Id, memberIds []sidecar.Id) error
	// Told each base at its pin, after this instance lands it and again when a retry finds it in the log: after a
	// site loss, the base past a network's adopted run sets its resumed marker (§7.9, QD-724;
	// config_log_reseed_redis.go). Best effort. nil tells nothing.
	BaseLanded func(ctx context.Context, networkId server.Id, pin *bridge.AuthPin)
	// Whether a site loss's adopted run waits for the base that resumes it (§7.9's site loss resume row): until then api
	// has not checked the run by descent and may discard it, so a statement or a tick is answered 503 and its signer
	// sends it again. nil is never.
	ResumeDue func(ctx context.Context, networkId server.Id) (bool, error)
	// The core's barriers (sidecar.ConfigSequencerHooks.Barrier): called at each durable step of an append,
	// "verified", "put.before", "put.after" and "appended", and of an adopted run's write, with the network and
	// the position, where T2 and T3 schedules hold or stop it. An error stops the step. nil in production.
	Barrier func(ctx context.Context, step string, networkId server.Id, n uint64) error
}

func DefaultConfigLogSettings() *ConfigLogSettings {
	return &ConfigLogSettings{
		AppendAttemptCount:   64,
		ReadPageCount:        1024,
		NetworkCount:         10000,
		UnsettledWriteCount:  1024,
		AppendPutTimeout:     5 * time.Second,
		ReleaseSettleTimeout: 6 * time.Second,
	}
}

var configLogAppendCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "config_log",
	Name:      "appends_total",
	Help:      "Authorization log appends by entry kind and outcome (§7.9)",
}, []string{"kind", "outcome"})

var configLogAppendByteCounter = prometheus.NewCounter(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "config_log",
	Name:      "p0_bytes_total",
	Help:      "Bytes of proj/ and projrows/ objects api sent to the store, each try counted, P0 and never queued (§11.13)",
})

func init() {
	prometheus.MustRegister(configLogAppendCounter, configLogAppendByteCounter)
}

// An append's refusal or failure: 403 refused at the tip, 409 a base whose tip
// moved or a network whose log has another genesis, 503 the store's outcome
// unknown or the store unavailable. Tip is the tip the signer re-evaluates at,
// nil before base 1. Answers as router.RaiseHttpError reads it: the status in
// the message and, for a 4xx, the JSON body with the code and the tip.
type ConfigLogError struct {
	Status int
	Code   string
	Tip    *bridge.AuthPin
	Err    error
	// The clients a refused move names (ConfigLogCodeMoveDevices).
	MissingClientIds []server.Id
}

// The status and a fixed message, which the router turns into the answer: the
// cause stays in the log.
func (self *ConfigLogError) Error() string {
	switch self.Status {
	case http.StatusForbidden:
		return fmt.Sprintf("%d The statement fails at the tip.", self.Status)
	case http.StatusConflict:
		return fmt.Sprintf("%d The tip moved.", self.Status)
	case http.StatusBadRequest:
		return fmt.Sprintf("%d The entry is malformed.", self.Status)
	}
	return fmt.Sprintf("%d The log is unavailable.", http.StatusServiceUnavailable)
}

// Why.
func (self *ConfigLogError) Unwrap() error {
	return self.Err
}

// The pin's JSON form.
type ConfigLogPin struct {
	N     uint64 `json:"n"`
	Chain []byte `json:"chain"`
}

func configLogPinJson(pin *bridge.AuthPin) *ConfigLogPin {
	if pin == nil {
		return nil
	}
	return &ConfigLogPin{N: pin.GetVersion(), Chain: pin.GetChain()}
}

// The refusal's JSON body: {"error", "code", "tip"}.
type ConfigLogRefusal struct {
	Error string        `json:"error"`
	Code  string        `json:"code"`
	Tip   *ConfigLogPin `json:"tip,omitempty"`
	// the devices that do not stand in a log that would move here, by their current clients
	Missing []server.Id `json:"missing,omitempty"`
}

// The 4xx body RaiseHttpError answers with.
func (self *ConfigLogError) HttpErrorResultBody() any {
	refusal := &ConfigLogRefusal{Code: self.Code, Tip: configLogPinJson(self.Tip), Missing: self.MissingClientIds}
	switch self.Status {
	case http.StatusForbidden:
		refusal.Error = "The statement fails at the tip."
	case http.StatusConflict:
		refusal.Error = "The tip moved."
	default:
		refusal.Error = "The entry is malformed."
	}
	return refusal
}

// The core's answer as api's: a cap's QuotaRefusal and the limiter's 429 as
// themselves, a status the core gives as a ConfigLogError with its cause, and
// anything else 503. A tick's spacing stays the refusal it is, 403
// config_refused at the tip, its cause api's ConfigLogTickSpacingError, so a
// tick task reads both the refusal and when the next tick may go.
func configLogCoreError(err error) error {
	if err == nil {
		return nil
	}
	quotaRefusal := &QuotaRefusalError{}
	if errors.As(err, &quotaRefusal) {
		return quotaRefusal
	}
	limit := &ConfigLogLimitError{}
	if errors.As(err, &limit) {
		return limit
	}
	// api's own refusal from a hook, already in its terms
	refusal := &ConfigLogError{}
	if errors.As(err, &refusal) {
		return refusal
	}
	var cause error
	spacing := &sidecar.ConfigSequencerTickSpacingError{}
	if errors.As(err, &spacing) {
		cause = &ConfigLogTickSpacingError{After: spacing.After}
	}
	status := &sidecar.ConfigSequencerError{}
	if errors.As(err, &status) {
		if cause == nil {
			cause = status.Err
		}
		if cause == nil {
			cause = errors.New(status.Code)
		}
		return &ConfigLogError{Status: status.Status, Code: status.Code, Tip: status.Tip, Err: cause}
	}
	if cause != nil {
		return &ConfigLogError{Status: http.StatusForbidden, Code: "config_refused", Err: cause}
	}
	return &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: err}
}

// What a read answers in api's terms: the genesis missing as
// ErrConfigLogGenesisMissing, a status as a ConfigLogError, the rest as is.
func configLogCoreReadError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sidecar.ErrConfigSequencerGenesisMissing) {
		return ErrConfigLogGenesisMissing
	}
	status := &sidecar.ConfigSequencerError{}
	if errors.As(err, &status) {
		return configLogCoreError(err)
	}
	return err
}

// A base's facts retention needs.
type configLogBaseInfo struct {
	n             uint64
	timeMs        int64
	foldedThrough uint64
	rowsSha256    []byte
}

// What api keeps of one network beside the core: what its tasks read that the
// core's verifier does not show, followed from the store's entries through the
// core's reads (configLogSide's refresh).
type configLogSide struct {
	// serializes this side's refresh and guards what follows
	stateLock sync.Mutex
	// the newest position this side has read
	through uint64
	// each base read, in position order: what retention reads
	bases []*configLogBaseInfo
	// the time_ms of the newest tick read, which spaces api's ticks
	// (config_log_tick.go); false with none
	lastTickTimeMs int64
	lastTick       bool
	// the newest position whose §7.10 effects this process applied
	// (config_log_effects.go); 0 walks every retained entry again
	effectsThrough uint64
	lastUse        time.Time
}

// Notes one entry the store holds.
func (self *configLogSide) noteWithLock(entryBytes []byte) {
	entry := &bridge.AuthEntry{}
	if proto.Unmarshal(entryBytes, entry) != nil {
		return
	}
	self.through = max(self.through, entry.GetN())
	switch entry.GetKind() {
	case bridge.AuthEntryKindTick:
		if !self.lastTick || self.lastTickTimeMs < entry.GetTimeMs() {
			self.lastTickTimeMs, self.lastTick = entry.GetTimeMs(), true
		}
	case bridge.AuthEntryKindBase:
		signed := &bridge.Signed{}
		header := &bridge.ProjectionHeader{}
		if proto.Unmarshal(entry.GetBody(), signed) != nil || proto.Unmarshal(signed.GetBody(), header) != nil {
			return
		}
		if 0 < len(self.bases) && entry.GetN() <= self.bases[len(self.bases)-1].n {
			return
		}
		self.bases = append(self.bases, &configLogBaseInfo{
			n:             entry.GetN(),
			timeMs:        entry.GetTimeMs(),
			foldedThrough: header.GetFoldedThrough(),
			rowsSha256:    header.GetRowsSha256(),
		})
	}
}

// The time_ms from which the network's next tick may be appended at interval,
// false when nothing spaces it: no interval, or no tick this side read.
func (self *configLogSide) tickSpacedUntilWithLock(interval time.Duration) (int64, bool) {
	if interval <= 0 || !self.lastTick {
		return 0, false
	}
	return self.lastTickTimeMs + interval.Milliseconds(), true
}

// api's log sequencer over the first metadata cluster: the shared core with
// api's hooks.
type ConfigLogSequencer struct {
	cluster  sidecar.BlobCluster
	settings *ConfigLogSettings
	// advances network_acl_head after an append; AdvanceNetworkAclHead in api
	advanceHead func(ctx context.Context, networkId server.Id, version uint64, chain []byte, hasDocument bool) (bool, error)
	// a holder's control files, nil at api, whose adoption and reseed gates
	// are its own (config_log_reseed.go)
	control sidecar.ConfigSequencerControl
	// a test fixture's hooks, run after api's
	fixture *sidecar.ConfigSequencerHooks

	// the process's write budget's spend, P0 of kind log
	spend *apiWriteSpend

	// the core, built at its first use so a world's settings set before the
	// first append (an AclSpendCheck, the prefix rules) are its verifier's
	coreOnce sync.Once
	core     *sidecar.ConfigSequencer

	stateLock sync.Mutex
	sides     map[server.Id]*configLogSide
}

// A sequencer on cluster, which advances network_acl_head with advanceHead
// after each append; nil advances nothing (a test's). settings may be nil for
// the defaults.
func NewConfigLogSequencer(
	cluster sidecar.BlobCluster,
	settings *ConfigLogSettings,
	advanceHead func(ctx context.Context, networkId server.Id, version uint64, chain []byte, hasDocument bool) (bool, error),
) *ConfigLogSequencer {
	return newConfigLogSequencer(cluster, settings, advanceHead, nil, nil)
}

// A sequencer as NewConfigLogSequencer makes it, over a holder's control
// files and with a fixture's hooks run after api's: what sidecartest's adopt
// suite and the FS-135 and FS-136 schedules build api's wrapper with
// (sidecart3.ConfigLogAdoptApi). Tests only.
func Testing_NewConfigLogSequencer(
	cluster sidecar.BlobCluster,
	settings *ConfigLogSettings,
	advanceHead func(ctx context.Context, networkId server.Id, version uint64, chain []byte, hasDocument bool) (bool, error),
	control sidecar.ConfigSequencerControl,
	fixture *sidecar.ConfigSequencerHooks,
) *ConfigLogSequencer {
	return newConfigLogSequencer(cluster, settings, advanceHead, control, fixture)
}

func newConfigLogSequencer(
	cluster sidecar.BlobCluster,
	settings *ConfigLogSettings,
	advanceHead func(ctx context.Context, networkId server.Id, version uint64, chain []byte, hasDocument bool) (bool, error),
	control sidecar.ConfigSequencerControl,
	fixture *sidecar.ConfigSequencerHooks,
) *ConfigLogSequencer {
	if settings == nil {
		settings = DefaultConfigLogSettings()
	}
	return &ConfigLogSequencer{
		cluster:     cluster,
		settings:    settings,
		advanceHead: advanceHead,
		control:     control,
		fixture:     fixture,
		spend:       newApiWriteSpend(cluster, sidecar.WriteP0KindLog, settings.UnsettledWriteCount),
		sides:       map[server.Id]*configLogSide{},
	}
}

// The shared sequencer core this wrapper runs, with api's hooks.
func (self *ConfigLogSequencer) Core() *sidecar.ConfigSequencer {
	self.coreOnce.Do(func() {
		self.core = sidecar.NewConfigSequencer(self.cluster, self.coreSettings(), self.coreHooks())
	})
	return self.core
}

// The core's settings from this sequencer's: the counts settings set, its
// clock, its verifiers' settings, the look-up of the keys their rows name by
// hash and a holder's control files.
func (self *ConfigLogSequencer) coreSettings() *sidecar.ConfigSequencerSettings {
	coreSettings := sidecar.DefaultConfigSequencerSettings()
	if 0 < self.settings.AppendAttemptCount {
		coreSettings.AppendAttemptCount = self.settings.AppendAttemptCount
	}
	if 0 < self.settings.ReadPageCount {
		coreSettings.ReadPageCount = self.settings.ReadPageCount
	}
	if 0 < self.settings.NetworkCount {
		coreSettings.NetworkCount = self.settings.NetworkCount
	}
	if self.settings.Clock != nil {
		coreSettings.Clock = self.settings.Clock
	}
	coreSettings.Verifier = self.verifierSettings()
	// the keys a verifier's rows name by hash and no entry it applied carried, from the network's identity rows
	// (D-TEAM-44)
	coreSettings.SigningKeyFetcher = func(networkId sidecar.Id) sidecar.SigningKeyFetcher {
		return sidecarSigningKeyIdentityFetcher{networkId: server.Id(networkId)}
	}
	coreSettings.Control = self.control
	return coreSettings
}

// Spends every proj/ and projrows/ object this sequencer creates from budget,
// as P0 of kind log on the cluster at the create row of prices, §11.13's cost
// rows (§11.13's reports row), and passes every PUT through it as P0 (see the
// file header). api and taskworker install the process's budget with their
// first metadata cluster. nil prices is the table a budget built with
// evsservice's default settings prices with; nil budget removes it.
func (self *ConfigLogSequencer) SetWriteBudget(budget sidecar.WriteBudget, prices *evsservice.PriceTable) {
	self.spend.setBudget(budget, prices)
}

// ctx for one PUT of an object of byteCount bytes: counted in the bytes sent
// and, with a budget installed, carrying P0, which the budget passes spending
// nothing yet, since a PUT may write nothing: the object's create is spent
// once the store shows what the PUT did (api_write_spend.go).
func (self *ConfigLogSequencer) p0Context(ctx context.Context, byteCount int64) context.Context {
	configLogAppendByteCounter.Add(float64(byteCount))
	return self.spend.p0Context(ctx)
}

// A create of one of the log's keys, of byteCount bytes: no object at its key
// shows it never landed (api_write_spend.go).
func configLogCreate(byteCount int64) *apiWrite {
	return &apiWrite{
		operation: evsservice.WriteOperationCreate,
		byteCount: int(byteCount),
		neverLanded: func(found bool, body []byte, etag string) bool {
			return !found
		},
	}
}

// The core's settlement of one create, spent as api's writers spend theirs:
// written once the store shows it took effect, unsettled as issued, and an
// object already standing, another's or an earlier try's, nothing.
func (self *ConfigLogSequencer) wrote(ctx context.Context, key string, byteCount int64, outcome sidecar.ConfigSequencerWriteOutcome) {
	switch outcome {
	case sidecar.ConfigSequencerWritten:
		self.spend.spendWritten(ctx, key, configLogCreate(byteCount))
	case sidecar.ConfigSequencerUnsettled:
		self.spend.spendUnsettled(ctx, key, configLogCreate(byteCount))
	default:
		self.spend.forget(key)
	}
}

func (self *ConfigLogSequencer) now() time.Time {
	if self.settings.Clock != nil {
		return self.settings.Clock.Now()
	}
	return time.Now()
}

// The network's side, made empty on first use, the least recently used
// dropped past NetworkCount.
func (self *ConfigLogSequencer) side(networkId server.Id) *configLogSide {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	side := self.sides[networkId]
	if side == nil {
		if 0 < self.settings.NetworkCount && self.settings.NetworkCount <= len(self.sides) {
			var oldest *configLogSide
			var oldestId server.Id
			for candidateId, candidate := range self.sides {
				if oldest == nil || candidate.lastUse.Before(oldest.lastUse) {
					oldest, oldestId = candidate, candidateId
				}
			}
			delete(self.sides, oldestId)
		}
		side = &configLogSide{}
		self.sides[networkId] = side
	}
	side.lastUse = self.now()
	return side
}

// Drops what the network's side followed after its store changed under it (an
// adopted run, a restore), so the next read follows the store from the start.
// The effects watermark stays: effects found again by their admin events.
func (self *ConfigLogSequencer) forgetSide(networkId server.Id) {
	side := self.side(networkId)
	side.stateLock.Lock()
	defer side.stateLock.Unlock()
	side.through, side.bases = 0, nil
	side.lastTickTimeMs, side.lastTick = 0, false
}

// The network's side, read up to the store's tip through the core's reads,
// under its lock: visit sees it at the tip.
func (self *ConfigLogSequencer) withSide(ctx context.Context, networkId server.Id, visit func(side *configLogSide) error) error {
	side := self.side(networkId)
	side.stateLock.Lock()
	defer side.stateLock.Unlock()
	for {
		read, err := self.Core().ReadEntries(ctx, sidecar.Id(networkId), side.through)
		if err != nil {
			return configLogCoreReadError(err)
		}
		for _, entryBytes := range read.Entries {
			side.noteWithLock(entryBytes)
		}
		if !read.More || len(read.Entries) == 0 {
			break
		}
	}
	return visit(side)
}

// A key's bytes, false for none: a read, which writes nothing.
func configLogGet(ctx context.Context, cluster sidecar.BlobCluster, key string) ([]byte, bool, error) {
	object, err := cluster.Get(ctx, key)
	if errors.Is(err, sidecar.ErrBlobNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer object.Body.Close()
	body := bytes.Buffer{}
	if _, err := body.ReadFrom(object.Body); err != nil {
		return nil, false, err
	}
	return body.Bytes(), true, nil
}

// The rows a base names, from projrows/.
func (self *ConfigLogSequencer) rowsSource(ctx context.Context) sidecar.ConfigRowsOnlySource {
	return func(networkId sidecar.Id, rowsSha256 []byte) ([]byte, error) {
		rows, found, err := configLogGet(ctx, self.cluster, sidecar.ConfigRowsKey(networkId, rowsSha256))
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("no rows at %x", rowsSha256[:min(8, len(rowsSha256))])
		}
		return rows, nil
	}
}

// The positions after after the store holds for the network, in order, at
// most limit, and whether more follow.
func (self *ConfigLogSequencer) listPositions(ctx context.Context, networkId server.Id, after uint64, limit int) ([]uint64, bool, error) {
	positions := []uint64{}
	startAfter := sidecar.ConfigEntryKey(sidecar.Id(networkId), after)
	for {
		infos, more, err := self.cluster.List(ctx, sidecar.ConfigEntryKeyPrefix(sidecar.Id(networkId)), startAfter, min(limit-len(positions), 999))
		if err != nil {
			return nil, false, err
		}
		for _, info := range infos {
			if n, ok := sidecar.ParseConfigEntryKey(sidecar.Id(networkId), info.Key); ok && after < n {
				positions = append(positions, n)
			}
			startAfter = info.Key
		}
		if !more || limit <= len(positions) {
			return positions, more, nil
		}
	}
}

// A rows-only log's settings, its refusals logged by the log.
func configLogVerifierSettings() *sidecar.ConfigLogSettings {
	settings := sidecar.DefaultConfigLogSettings()
	settings.Log = sidecar.NewNoopLogger()
	return settings
}

// The settings of a network's verifier at this sequencer: a rows-only log's, with the spend check and the prefix
// rules' settings of the sequencer's settings where they name them.
func (self *ConfigLogSequencer) verifierSettings() *sidecar.ConfigLogSettings {
	settings := configLogVerifierSettings()
	if self.settings.AclSpendCheck != nil {
		settings.AclSpendCheck = self.settings.AclSpendCheck
	}
	if self.settings.AclPrefix != nil {
		settings.AclPrefix = self.settings.AclPrefix
	}
	return settings
}

// The Recovery window api's verifiers judge activations by.
func (self *ConfigLogSequencer) recoveryWindow() time.Duration {
	if recovery := self.verifierSettings().Recovery; recovery != nil {
		return recovery.Window
	}
	return sidecar.DefaultConfigRecoverySettings().Window
}

// Adapts settings' Limiter, read when it charges, to the core's; a fixture's
// limiter where settings name none.
type configLogCoreLimiter struct {
	sequencer *ConfigLogSequencer
	fixture   sidecar.ConfigSequencerLimiter
}

func (self configLogCoreLimiter) ChargeStatement(ctx context.Context, networkId sidecar.Id) error {
	if limiter := self.sequencer.settings.Limiter; limiter != nil {
		return limiter.ChargeStatement(ctx, server.Id(networkId))
	}
	if self.fixture != nil {
		return self.fixture.ChargeStatement(ctx, networkId)
	}
	return nil
}

// The core charges a base once it verified and before anything of it is written, so a base refused here leaves nothing,
// and one let through has its network marked as held before its first object stands.
func (self configLogCoreLimiter) ChargeBase(ctx context.Context, networkId sidecar.Id) error {
	if limiter := self.sequencer.settings.Limiter; limiter != nil {
		if err := limiter.ChargeBase(ctx, server.Id(networkId)); err != nil {
			return err
		}
	} else if self.fixture != nil {
		if err := self.fixture.ChargeBase(ctx, networkId); err != nil {
			return err
		}
	}
	if claim := self.sequencer.settings.ClaimHosted; claim != nil {
		return claim(ctx, server.Id(networkId))
	}
	return nil
}

// api's checks and duties as the core's hooks (see the file header), each
// reading settings when it runs; then a fixture's.
func (self *ConfigLogSequencer) coreHooks() *sidecar.ConfigSequencerHooks {
	fixture := self.fixture
	if fixture == nil {
		fixture = &sidecar.ConfigSequencerHooks{}
	}
	hooks := &sidecar.ConfigSequencerHooks{
		PutContext: func(ctx context.Context, networkId sidecar.Id, key string, byteCount int64) context.Context {
			ctx = self.p0Context(ctx, byteCount)
			if fixture.PutContext != nil {
				ctx = fixture.PutContext(ctx, networkId, key, byteCount)
			}
			return ctx
		},
		Wrote: func(ctx context.Context, networkId sidecar.Id, key string, byteCount int64, outcome sidecar.ConfigSequencerWriteOutcome) {
			self.wrote(ctx, key, byteCount, outcome)
			if fixture.Wrote != nil {
				fixture.Wrote(ctx, networkId, key, byteCount, outcome)
			}
		},
		CheckStatement: func(ctx context.Context, networkId sidecar.Id, state *sidecar.ConfigState, signed []byte, verdict sidecar.ConfigVerdict, timeMs int64) error {
			if sidecar.AclStatementNeedsTeamTier(signed) && !self.teamTier(ctx, server.Id(networkId)) {
				return fmt.Errorf("%w: the directory and the team record are the team tier's", sidecar.ErrConfigRule)
			}
			if state != nil {
				if err := state.CheckOwnerSigned(signed, timeMs); err != nil {
					return err
				}
				if self.settings.SuspendedSignatures != nil {
					if err := self.settings.SuspendedSignatures(ctx, server.Id(networkId), state.SignatureMemberIds(signed)); err != nil {
						return err
					}
				}
			}
			if self.settings.AdmissionCap != nil {
				if err := self.settings.AdmissionCap(ctx, server.Id(networkId), state, signed, verdict, timeMs); err != nil {
					return err
				}
			}
			if fixture.CheckStatement != nil {
				if err := fixture.CheckStatement(ctx, networkId, state, signed, verdict, timeMs); err != nil {
					return err
				}
			}
			// last, so that only what is about to be written is named
			if owed, removes := configLogOwedStatement(verdict); removes && self.settings.OweRemoval != nil {
				return self.settings.OweRemoval(ctx, server.Id(networkId), owed)
			}
			return nil
		},
		CheckTick: func(ctx context.Context, networkId sidecar.Id, state *sidecar.ConfigState, tick *bridge.ApiTick, timeMs int64) error {
			if err := self.checkActivations(ctx, server.Id(networkId), state, tick, timeMs); err != nil {
				return err
			}
			if fixture.CheckTick != nil {
				if err := fixture.CheckTick(ctx, networkId, state, tick, timeMs); err != nil {
					return err
				}
			}
			if owed, removes := configLogOwedTick(tick); removes && self.settings.OweRemoval != nil {
				return self.settings.OweRemoval(ctx, server.Id(networkId), owed)
			}
			return nil
		},
		Intent: func(ctx context.Context, networkId sidecar.Id) {
			if self.settings.Effects != nil {
				self.settings.Effects(ctx, server.Id(networkId), true)
			}
			if fixture.Intent != nil {
				fixture.Intent(ctx, networkId)
			}
		},
		Landed: func(ctx context.Context, networkId sidecar.Id, pin *bridge.AuthPin, state *sidecar.ConfigState, entryBytes []byte) {
			self.published(ctx, server.Id(networkId), pin, state, entryBytes)
			if fixture.Landed != nil {
				fixture.Landed(ctx, networkId, pin, state, entryBytes)
			}
		},
		Answered: func(ctx context.Context, networkId sidecar.Id, pin *bridge.AuthPin, state *sidecar.ConfigState, base bool) error {
			if err := self.answered(ctx, server.Id(networkId), pin, state, base); err != nil {
				return err
			}
			if fixture.Answered != nil {
				return fixture.Answered(ctx, networkId, pin, state, base)
			}
			return nil
		},
		// the hand-back is read again right before each create is sent: one recorded since the append began stops it
		Admit: func(ctx context.Context, networkId sidecar.Id) (context.Context, error) {
			ctx = configLogPutContext(ctx, self.settings.AppendPutTimeout)
			if err := configLogHandbackAppendCheck(ctx, server.Id(networkId)); err != nil {
				var refused *ConfigLogError
				if errors.As(err, &refused) {
					return nil, &sidecar.ConfigSequencerError{Status: refused.Status, Code: refused.Code, Err: refused.Err}
				}
				return nil, err
			}
			if fixture.Admit != nil {
				return fixture.Admit(ctx, networkId)
			}
			return ctx, nil
		},
		Moved:    fixture.Moved,
		HideRead: fixture.HideRead,
		Barrier: func(ctx context.Context, step string, networkId sidecar.Id, n uint64) error {
			if self.settings.Barrier != nil {
				if err := self.settings.Barrier(ctx, step, server.Id(networkId), n); err != nil {
					return err
				}
			}
			if fixture.Barrier != nil {
				return fixture.Barrier(ctx, step, networkId, n)
			}
			return nil
		},
	}
	hooks.Limiter = configLogCoreLimiter{sequencer: self, fixture: fixture.Limiter}
	return hooks
}

// After this instance landed entryBytes at pin, state the tip there: the read
// cache's script and the team hints, each best effort, since a lost cache
// costs cluster reads and a lost hint a client's resync, then the effects task.
func (self *ConfigLogSequencer) published(ctx context.Context, networkId server.Id, pin *bridge.AuthPin, state *sidecar.ConfigState, entryBytes []byte) {
	if self.settings.EntryCache != nil {
		base := uint64(0)
		if state != nil {
			base = state.Base().GetVersion()
		}
		if err := self.settings.EntryCache(ctx, networkId, pin.GetVersion(), base, entryBytes); err != nil {
			glog.Warningf("[config]%s {acl_}e misses %d: %v\n", networkId, pin.GetVersion(), err)
		}
	}
	if self.settings.Hint != nil {
		self.settings.Hint(ctx, networkId, pin, entryBytes)
	}
	if self.settings.Effects != nil {
		self.settings.Effects(ctx, networkId, false)
	}
}

// After an append answers pin, a new entry or a retry's, state the log there:
// network_acl_head, a base's resumed marker, and the activations the entry
// moved, each best effort. An adoption's head is its own to raise, and an
// error where it doesn't rise: nothing else runs on a log that isn't here yet.
func (self *ConfigLogSequencer) answered(ctx context.Context, networkId server.Id, pin *bridge.AuthPin, state *sidecar.ConfigState, base bool) error {
	if finish, ok := ctx.Value(configLogAdoptionKey{}).(configLogAdoptionFinish); ok {
		if err := finish(ctx, pin, configLogHasDocument(state)); err != nil {
			return err
		}
	} else {
		self.advance(ctx, networkId, pin, state)
	}
	if base && self.settings.BaseLanded != nil {
		self.settings.BaseLanded(ctx, networkId, pin)
	}
	self.scheduleActivations(ctx, networkId, state, pin.GetVersion())
	return nil
}

// Raises network_acl_head to pin, with whether the rows there hold a document
// (§8.17). Best effort: the entry is committed in the store, which is what
// readers and the restore step read, so a failure here is logged and the head
// catches up at the next append.
func (self *ConfigLogSequencer) advance(ctx context.Context, networkId server.Id, pin *bridge.AuthPin, state *sidecar.ConfigState) {
	if state == nil {
		return
	}
	if err := self.raiseHead(ctx, networkId, pin, configLogHasDocument(state)); err != nil {
		glog.Warningf("[config]%s network_acl_head stays below %d: %v\n", networkId, pin.GetVersion(), err)
	}
}

// Raises network_acl_head to pin; nil too where this sequencer advances none.
func (self *ConfigLogSequencer) raiseHead(ctx context.Context, networkId server.Id, pin *bridge.AuthPin, hasDocument bool) error {
	if self.advanceHead == nil {
		return nil
	}
	if r := server.HandleError(func() {
		if _, err := self.advanceHead(ctx, networkId, pin.GetVersion(), pin.GetChain(), hasDocument); err != nil && !errors.Is(err, ErrNetworkAclHeadUnavailable) {
			server.Raise(err)
		}
	}); r != nil {
		return &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: fmt.Errorf("network_acl_head did not rise: %v", r)}
	}
	return nil
}

// Whether state's rows hold a document (§8.17).
func configLogHasDocument(state *sidecar.ConfigState) bool {
	if state == nil {
		return false
	}
	acl, err := state.Acl()
	return err == nil && acl.HasDocument()
}

// Counts an append by its kind and outcome.
func configLogCount(kind uint32, err error) {
	outcome := "appended"
	configLogError := &ConfigLogError{}
	if errors.As(err, &configLogError) {
		outcome = fmt.Sprintf("%d", configLogError.Status)
	} else if err != nil {
		outcome = "refused"
	}
	configLogAppendCounter.WithLabelValues(fmt.Sprintf("%d", kind), outcome).Inc()
}

// §7.9's statement row, run by the core: the retry identity, then the verdict
// at the tip and, for a directory RepoCreate, the team tier, which api alone
// checks since readers know no tier (§8.8, §20.5), and config_admissions, then
// the limits and the append.
func (self *ConfigLogSequencer) AppendStatement(ctx context.Context, networkId server.Id, signed []byte) (*bridge.AuthPin, error) {
	if err := configLogHandbackAppendCheck(ctx, networkId); err != nil {
		return nil, err
	}
	if err := self.resumeCheck(ctx, networkId); err != nil {
		return nil, err
	}
	pin, err := self.Core().AppendStatement(ctx, sidecar.Id(networkId), signed)
	err = configLogCoreError(err)
	configLogCount(bridge.AuthEntryKindStatement, err)
	return pin, err
}

// Refuses an entry other than a base while the network's restored log waits for
// the base that resumes it (ResumeDue), and while that is not known.
func (self *ConfigLogSequencer) resumeCheck(ctx context.Context, networkId server.Id) error {
	if self.settings.ResumeDue == nil {
		return nil
	}
	due, err := self.settings.ResumeDue(ctx, networkId)
	if err == nil && due {
		err = errors.New("the restored log waits for its resume base")
	}
	if err != nil {
		return &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: err}
	}
	return nil
}

// Whether the network is on the team tier: the settings' check, else
// NetworkTierOf's answer.
func (self *ConfigLogSequencer) teamTier(ctx context.Context, networkId server.Id) bool {
	if self.settings.TeamTier != nil {
		return self.settings.TeamTier(ctx, networkId)
	}
	return NetworkTierOf(ctx, networkId) == NetworkTierTeam
}

// A base as POST /network/config/projection carries it.
type ConfigLogBase struct {
	// The Signed ProjectionHeader, verbatim.
	SignedHeader []byte
	// The ProjectionRows bytes, verbatim.
	Rows []byte
	// The Signed Genesis, base 1 only (plan-TEAM-genesis-custody).
	Genesis []byte
	// The Signed EvsPush of each config version the base adds, oldest first,
	// at most 4,096, which api walks from the newest base's head to this
	// one's (plan-TEAM-api-config-head-reach); empty when the version is
	// unchanged. Not stored.
	ConfigPushes [][]byte
}

// §7.9's base row, run by the core: a retry of the same base answers its
// entry; else the verdict at the tip and the walk of its config pushes, the
// rows, then the entry, and for base 1 its genesis at position 0 after it.
func (self *ConfigLogSequencer) AppendBase(ctx context.Context, networkId server.Id, base *ConfigLogBase) (*bridge.AuthPin, error) {
	if err := configLogHandbackAppendCheck(ctx, networkId); err != nil {
		return nil, err
	}
	var coreBase *sidecar.ConfigLogBase
	if base != nil {
		coreBase = &sidecar.ConfigLogBase{SignedHeader: base.SignedHeader, Rows: base.Rows, Genesis: base.Genesis, ConfigPushes: base.ConfigPushes}
	}
	pin, err := self.Core().AppendBase(ctx, sidecar.Id(networkId), coreBase)
	err = configLogCoreError(err)
	configLogCount(bridge.AuthEntryKindBase, err)
	return pin, err
}

// §7.9's tick row: api's own facts, a reap or a recovery window's end, which
// readers check by content, so api appends only a tick its verifier takes at
// the tip, judged as every reader judges it there (ConfigLog.CheckTick), and
// then settings' ActivationCap for the admissions its activations take.
// Ticks never count against the append limits. Their schedule, at most once a
// minute per network, is config_log_tick.go's, whose tasks append through
// AppendTickSpaced.
func (self *ConfigLogSequencer) AppendTick(ctx context.Context, networkId server.Id, tick *bridge.ApiTick) (*bridge.AuthPin, error) {
	return self.AppendTickSpaced(ctx, networkId, tick, 0)
}

// AppendTick, refused with a *ConfigLogTickSpacingError while the network's
// newest tick is less than interval old by the time the entry would carry:
// §7.9's at most one tick a minute per network, held by the core at each
// position an append tries, so against other instances' ticks too. A
// non-positive interval spaces nothing.
func (self *ConfigLogSequencer) AppendTickSpaced(ctx context.Context, networkId server.Id, tick *bridge.ApiTick, interval time.Duration) (*bridge.AuthPin, error) {
	if err := configLogHandbackAppendCheck(ctx, networkId); err != nil {
		return nil, err
	}
	if err := self.resumeCheck(ctx, networkId); err != nil {
		return nil, err
	}
	pin, err := self.Core().AppendTickSpaced(ctx, sidecar.Id(networkId), tick, interval)
	err = configLogCoreError(err)
	configLogCount(bridge.AuthEntryKindTick, err)
	return pin, err
}

// What a read of the log answers (GET /network/config/projection).
type ConfigLogRead struct {
	// The Signed Genesis, verbatim, when the read starts at 0.
	SignedGenesis []byte
	// The entries after the position asked, verbatim and in order, from the
	// retention point when that position is before it; a page at most.
	Entries [][]byte
	// The rows of each base among Entries, verbatim.
	Rows [][]byte
	// The newest entry read, nil when none.
	Tip *bridge.AuthPin
	// More entries follow the last one.
	More bool
}

// Entry 1 exists and entry 0 does not yet: base 1's genesis step has not
// landed (plan-TEAM-genesis-custody #3), answered 503.
var ErrConfigLogGenesisMissing = errors.New("entry 1 exists without its genesis")

// Reads the log from the store through the core: the entries after after, a
// page at most, with the rows of their bases and, from 0, the genesis.
func (self *ConfigLogSequencer) Read(ctx context.Context, networkId server.Id, after uint64) (*ConfigLogRead, error) {
	projection, err := self.Core().Read(ctx, sidecar.Id(networkId), after)
	if err != nil {
		return nil, configLogCoreReadError(err)
	}
	return &ConfigLogRead{
		SignedGenesis: projection.SignedGenesis,
		Entries:       projection.Entries,
		Rows:          projection.Rows,
		Tip:           projection.Tip,
		More:          projection.More,
	}, nil
}

// The newest entry's pin as the store holds it, nil before base 1.
func (self *ConfigLogSequencer) Tip(ctx context.Context, networkId server.Id) (*bridge.AuthPin, error) {
	pin, err := self.Core().Tip(ctx, sidecar.Id(networkId))
	return pin, configLogCoreReadError(err)
}

// Whether the client's sidecar stands admitted at its network's tip: an
// admitted client may append anything the log takes, an unadmitted one may
// read the log and post a recovery-signed statement only (§7.9's Recovery
// `before admission` row).
func (self *ConfigLogSequencer) Admitted(ctx context.Context, networkId server.Id, sidecarId sidecar.Id) (bool, error) {
	admitted, err := self.Core().Admitted(ctx, sidecar.Id(networkId), sidecarId)
	return admitted, configLogCoreReadError(err)
}

// Whether the network's verified state admits sidecarId under exactly
// identityPublicKey: a live, unparked row whose identity_key_sha256 is that
// key's hash (D-TEAM-44). What api asks before it takes a restored sidecar's
// binding again (§5.6, §19.10), so a binding re-registers only an identity key
// the log admits. The row holds the hash alone and the caller brings the key,
// so the check needs no key look-up: a Postgres restore that lost the identity
// row, the one place api kept the key, still finds the row that names it.
func (self *ConfigLogSequencer) AdmitsIdentityKey(ctx context.Context, networkId server.Id, sidecarId sidecar.Id, identityPublicKey []byte) (bool, error) {
	state, err := self.Core().State(ctx, sidecar.Id(networkId))
	if err != nil || state == nil {
		return false, configLogCoreReadError(err)
	}
	row := state.SidecarRow(sidecarId)
	if row == nil || row.GetRevokedAt() != 0 || row.GetParkedAt() != 0 {
		return false, nil
	}
	return state.IdentityKeyMatches(sidecarId, identityPublicKey), nil
}

// This process's sequencers, in two slots (§19.4's writers that share a
// process, owner decision 788):
//
//	issuer  api's, built with NewApiConfigLogSettings on api's first cluster
//	        once it is wired (OPS's ServiceHost.Blobs): every log route reads
//	        it, and so do the issuer's handoffs of the worker's ticks
//	        (PublishConfigLogTickTask, PublishConfigLogActivationTask); until
//	        it is installed every log route answers 503, so nothing is taken
//	        unverified
//	worker  taskworker's, on its own first cluster under its own credentials
//	        (installEvsJobWriters): retention, effects and the tick and
//	        activation tasks, which hand their appends to the issuer, read it
//	        (CurrentWorkerConfigLogSequencer), and api's where the process holds
//	        none, as all's process does when its vault holds api's clusters
//	        alone
//
// api's sequencer cannot stand in for the worker's in a process that runs
// both, all's: its effects and its ticks would hold under api's settings, but
// retention deletes proj/ and projrows/ objects, and api's MinIO user on the
// first cluster deletes nothing (§19.4's api row as xops' policy-api.json.j2
// renders it for OPS-M2-04, which server's
// TestApiFileClusterUserReachesItsPrefixesAlone holds), so each keeps its own
// slot.
var configLogSequencer atomic.Pointer[ConfigLogSequencer]
var workerConfigLogSequencer atomic.Pointer[ConfigLogSequencer]

// Installs this process's issuer sequencer, api's; nil removes it.
func SetConfigLogSequencer(sequencer *ConfigLogSequencer) {
	configLogSequencer.Store(sequencer)
}

// This process's issuer sequencer, api's, or a 503 error while api has none.
func CurrentConfigLogSequencer() (*ConfigLogSequencer, error) {
	sequencer := configLogSequencer.Load()
	if sequencer == nil {
		return nil, &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: errors.New("api holds no first metadata cluster")}
	}
	return sequencer, nil
}

// Installs sequencer as this process's worker sequencer, taskworker's, until
// the returned function removes it; the removal takes out sequencer alone.
func InstallWorkerConfigLogSequencer(sequencer *ConfigLogSequencer) (remove func()) {
	workerConfigLogSequencer.Store(sequencer)
	return func() {
		workerConfigLogSequencer.CompareAndSwap(sequencer, nil)
	}
}

// The sequencer taskworker's log duties run through: the worker's, else api's,
// else a 503 error.
func CurrentWorkerConfigLogSequencer() (*ConfigLogSequencer, error) {
	if sequencer := workerConfigLogSequencer.Load(); sequencer != nil {
		return sequencer, nil
	}
	return CurrentConfigLogSequencer()
}

// Appends a statement to the network's log through this process's sequencer.
func AppendConfigStatement(ctx context.Context, networkId server.Id, signed []byte) (*bridge.AuthPin, error) {
	sequencer, err := CurrentConfigLogSequencer()
	if err != nil {
		return nil, err
	}
	return sequencer.AppendStatement(ctx, networkId, signed)
}

// Appends api's tick to the network's log through this process's sequencer.
func AppendApiTick(ctx context.Context, networkId server.Id, tick *bridge.ApiTick) (*bridge.AuthPin, error) {
	sequencer, err := CurrentConfigLogSequencer()
	if err != nil {
		return nil, err
	}
	return sequencer.AppendTick(ctx, networkId, tick)
}

// The network's newest entry's pin, nil before base 1.
func ConfigTip(ctx context.Context, networkId server.Id) (*bridge.AuthPin, error) {
	sequencer, err := CurrentConfigLogSequencer()
	if err != nil {
		return nil, err
	}
	return sequencer.Tip(ctx, networkId)
}
