package model

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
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

// §7.9's authorization log at api (D-TEAM-19): the sequencer that appends each
// network's statements, bases and ticks to proj/<network_id>/<n>/_ on the first
// metadata cluster, and the reads readers and gates follow. api holds no config
// key, so it verifies as a gate does, with a rows-only ConfigLog at its tip:
// a statement by ConfigLog.Check, a base by ConfigLog.CheckBase, and a base's
// config head by walking its config_pushes from the newest base's head
// (ConfigLog.CheckConfigPushes, plan-TEAM-api-config-head-reach), since api
// never reads the config repo.
//
//	verify     the retry identity first: a statement whose id an applied entry
//	           among the last 4,096 holds, or a base this log holds, answers
//	           that entry's {n, A_n}; then the verdict at the tip, at the time
//	           the entry will carry, a refusal answering 403 (a base whose tip
//	           moved, or whose shrunk_repo_ids are not the repos it shrinks at
//	           that time, 409, so its writer signs again; QD-746) with the tip
//	append     PUT proj/<network_id>/<n>/_ If-None-Match at tip+1, the entry's
//	           time api's clock, read once for the verdict and the entry
//	412        another api instance won the position: read its entry, apply it
//	           and verify again at the new tip
//	catch-up   a refused statement naming a later pin can meet the same entry
//	           before its PUT. Verify the store's next entry and retry.
//	unknown    a timeout or lost response: GET the position; the same bytes are
//	           success, another entry a loss (apply it and go on at the next
//	           position), 404 repeats the PUT with the same bytes
//	base       its config pushes walk to its head, then its rows (projrows/,
//	           an equal object answering 200, and found by a read first, so
//	           rows an earlier base's match send no PUT), then the entry; base
//	           1 comes with its Signed Genesis, written at position 0 after
//	           entry 1, the race's commit point, and a retry of base 1 repeats
//	           a missing step (plan-TEAM-genesis-custody)
//	after      network_acl_head advances to the new pin (§8.17)
//
// sidecartest.FakeApi copies these steps for T2, and sidecartest's
// RunConfigLogStoreSuite runs on both (TEAM-M2-12), so a schedule relies only
// on what both do.
//
// Each network's verifier lives in this process's memory; reads come from the
// store, so every api instance reads alike. An append holds its network's lock
// across its store requests, serializing this instance's appends to one
// network, while other instances race it at the store as §7.9 says. Writes are
// P0 and never queued (§11.13): with a write budget installed
// (SetWriteBudget), each proj/ and projrows/ PUT carries P0 in its ctx, as a
// cluster evsservice.BudgetedBlobs wraps requires, the budget passing it
// without spending, and each object this sequencer creates is spent once as P0
// of kind log, which never waits or refuses, at §11.13's create row, once the
// store shows the PUT took effect, by the rule api's rev/ and hold/ writers
// spend theirs by (api_write_spend.go, which holds the spend). §11.13 prices a
// write in drive bytes, a create's and not a read's, so a PUT that writes
// nothing spends nothing: a 412, a PUT a read shows never landed, and an
// immutable object found already standing, which then gets no PUT. A PUT whose
// outcome stays unknown, the read after it failing too, is spent as issued,
// and the create of its key that settles it spends nothing more, so a retry
// spends once (UnsettledWriteCount). What the process reports is then what the
// objects it created price at as created. Without a budget, the bytes sent are
// counted in a metric alone.
// Holds no Postgres connection across store I/O: network_acl_head advances
// after the append, in its own transaction. Safe for concurrent use.
//
// After each entry this instance lands, settings' hooks run, best effort: the
// one script that writes {acl_<networkId>}e and INCRs {acl_<networkId>}v
// (config_log_redis.go), and the team hints (§7.17). Before a statement or base
// is appended, never a retry of one, settings' Limiter charges §7.9's append
// limits, answering 429, and a revocation already in the log answers its entry
// (config_log_limit.go). A statement that takes an admission is refused past
// config_admissions by settings' AdmissionCap, with QuotaRefusal
// (sidecar_admission_model.go). settings' Effects schedules §7.10's effects
// task (config_log_effects.go) once before an append's first PUT, so a process
// killed after the PUT still owes its effects, and again after each entry this
// instance lands, so they run at once. settings' Activation schedules the
// activation task of each open proposal a recovery window holds that a landed
// statement signed, at its window's end, and again when a retry finds that
// statement in the log (config_log_tick.go; QD-745). api's
// process installs a sequencer built
// with NewApiConfigLogSettings, which sets all of these, and taskworker's one
// with none of them in a slot of its own (SetConfigLogSequencer's and
// InstallWorkerConfigLogSequencer's); a test's sequencer sets
// what it tests. Ticks' schedule and retention are config_log_tick.go's and
// config_log_retention.go's (TEAM-M2-14); a site loss's uploads, adoption and
// resumption are config_log_reseed.go's (TEAM-M3-02, §19.10), whose resumed
// marker settings' BaseLanded sets when a base lands past an adopted run
// (QD-724).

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
	// The clock entries' time_ms comes from. nil is real time.
	Clock sidecar.Clock
	// Whether a network is on the team tier, which a directory RepoCreate needs at api alone (§8.8). nil is
	// NetworkTierOf's answer, team; a test passes its own.
	TeamTier func(ctx context.Context, networkId server.Id) bool
	// §16.6's spend check in each network's verifier, which every decision a GrantActivate carries must pass at
	// api as at every reader (sidecar.ConfigLogSettings.AclSpendCheck; ACL-M2-07). nil installs none, so api refuses
	// every GrantActivate as unbuilt, as it has until a process installs sidecar.NewSpendCheck here.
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
	// Schedules the activation task of an open proposal a recovery window holds (§7.9's Recovery; QD-745), to run
	// at runAt, the end of its window: called after each statement this instance lands, for each such proposal
	// the entry signed. Best effort: the task judges the proposal at the tip when it runs. nil schedules nothing.
	Activation func(ctx context.Context, networkId server.Id, proposalId []byte, runAt time.Time)
	// §20.4's config_admissions for a tick's activations, which admit where the tick lands: an error refuses a
	// tick that passed at state, the tip, sequenced at timeMs; a *QuotaRefusalError is answered as the
	// QuotaRefusal itself. nil limits nothing.
	ActivationCap func(ctx context.Context, networkId server.Id, state *sidecar.ConfigState, tick *bridge.ApiTick, timeMs int64) error
	// Told each base at its pin, after this instance lands it and again when a retry finds it in the log: after a
	// site loss, the base past a network's adopted run sets its resumed marker (§7.9, QD-724;
	// config_log_reseed_redis.go). Best effort. nil tells nothing.
	BaseLanded func(ctx context.Context, networkId server.Id, pin *bridge.AuthPin)
}

func DefaultConfigLogSettings() *ConfigLogSettings {
	return &ConfigLogSettings{
		AppendAttemptCount:  64,
		ReadPageCount:       1024,
		NetworkCount:        10000,
		UnsettledWriteCount: 1024,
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

// Called with the network and position just before an entry's PUT, and just
// after its outcome is known: the barriers T2 and T3 schedules hold an append
// at. nil in production.
var Testing_ConfigLogBeforePut func(networkId server.Id, n uint64)
var Testing_ConfigLogAfterPut func(networkId server.Id, n uint64)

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
}

// The 4xx body RaiseHttpError answers with.
func (self *ConfigLogError) HttpErrorResultBody() any {
	refusal := &ConfigLogRefusal{Code: self.Code, Tip: configLogPinJson(self.Tip)}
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

// One network's log at this instance.
type configLogNetwork struct {
	networkId server.Id

	// serializes this instance's loads and appends for the network, and guards
	// what follows
	stateLock sync.Mutex
	// the rows-only verifier at this instance's tip, nil until loaded
	log           *sidecar.ConfigLog
	signedGenesis []byte
	// each base the verifier applied, by the SHA-256 of its Signed bytes
	basePins map[[sha256.Size]byte]*bridge.AuthPin
	// each base the store held at load and this instance applied since, in
	// position order: what retention reads (config_log_retention.go)
	bases   []*configLogBaseInfo
	lastUse time.Time
	// the newest position whose §7.10 effects this process applied
	// (config_log_effects.go); 0 walks every retained entry again, each one
	// applied before found by its admin event
	effectsThrough uint64
	// the time_ms of the newest tick entry this verifier loaded or applied,
	// which spaces api's ticks (config_log_tick.go); false with none
	lastTickTimeMs int64
	lastTick       bool
}

func newConfigLogNetwork(networkId server.Id) *configLogNetwork {
	return &configLogNetwork{networkId: networkId, basePins: map[[sha256.Size]byte]*bridge.AuthPin{}}
}

// A base's facts retention needs.
type configLogBaseInfo struct {
	n             uint64
	timeMs        int64
	foldedThrough uint64
	rowsSha256    []byte
}

// api's log sequencer over the first metadata cluster.
type ConfigLogSequencer struct {
	cluster  sidecar.BlobCluster
	settings *ConfigLogSettings
	// advances network_acl_head after an append; AdvanceNetworkAclHead in api
	advanceHead func(ctx context.Context, networkId server.Id, version uint64, chain []byte, hasDocument bool) (bool, error)

	// the process's write budget's spend, P0 of kind log
	spend *apiWriteSpend

	stateLock sync.Mutex
	networks  map[server.Id]*configLogNetwork
}

// A sequencer on cluster, which advances network_acl_head with advanceHead
// after each append; nil advances nothing (a test's). settings may be nil for
// the defaults.
func NewConfigLogSequencer(
	cluster sidecar.BlobCluster,
	settings *ConfigLogSettings,
	advanceHead func(ctx context.Context, networkId server.Id, version uint64, chain []byte, hasDocument bool) (bool, error),
) *ConfigLogSequencer {
	if settings == nil {
		settings = DefaultConfigLogSettings()
	}
	return &ConfigLogSequencer{
		cluster:     cluster,
		settings:    settings,
		advanceHead: advanceHead,
		spend:       newApiWriteSpend(cluster, sidecar.WriteP0KindLog, settings.UnsettledWriteCount),
		networks:    map[server.Id]*configLogNetwork{},
	}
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
func (self *ConfigLogSequencer) p0Context(ctx context.Context, byteCount int) context.Context {
	configLogAppendByteCounter.Add(float64(byteCount))
	return self.spend.p0Context(ctx)
}

// The sequencer's PUT of body to one of the log's keys, every write it makes:
// a create, of a proj/ position or an immutable projrows/ or genesis object, so
// no object at its key shows it never landed (api_write_spend.go). The
// sequencer settles its writes by its own reads of the key, an object other
// than its own forgetting the unsettled write (apiWriteSpend.forget).
func configLogCreate(body []byte) *apiWrite {
	return newApiWrite(evsservice.WriteOperationCreate, body, "", func(found bool, body []byte, etag string) bool {
		return !found
	})
}

// Creates one of the log's immutable keys, a base's rows or base 1's genesis
// (§11.8's write row, an equal object answering 200), unless it holds body
// already: a base whose rows an earlier base's match, such as a config head
// change that leaves the rows as they were, and a retry of base 1 find them
// standing and send no PUT, which would write nothing (§11.13's cost row
// prices a create, and a read nothing). Otherwise PutImmutable creates it, spent
// once the store shows the create took effect.
func (self *ConfigLogSequencer) putImmutable(ctx context.Context, key string, body []byte) error {
	held, found, err := func() ([]byte, bool, error) {
		object, err := self.cluster.Get(ctx, key)
		if errors.Is(err, sidecar.ErrBlobNotFound) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		defer object.Body.Close()
		// one byte past body is enough to tell a longer object
		held, err := io.ReadAll(io.LimitReader(object.Body, int64(len(body))+1))
		return held, true, err
	}()
	if err != nil {
		return err
	}
	if found {
		self.spend.forget(key)
		if !bytes.Equal(held, body) {
			return fmt.Errorf("%w: %s", sidecar.ErrBlobImmutableMismatch, key)
		}
		return nil
	}
	_, err = sidecar.PutImmutable(self.p0Context(ctx, len(body)), self.cluster, key, body, nil)
	var unknown *sidecar.BlobUnknownError
	switch {
	case err == nil:
		// nothing stood at the read, so the create took effect; a rival's
		// create of the same bytes in between, which PutImmutable answers
		// alike, is spent here too
		self.spend.spendWritten(ctx, key, configLogCreate(body))
	case errors.As(err, &unknown):
		self.spend.spendUnsettled(ctx, key, configLogCreate(body))
	case errors.Is(err, sidecar.ErrBlobImmutableMismatch):
		self.spend.forget(key)
	}
	return err
}

func (self *ConfigLogSequencer) now() time.Time {
	if self.settings.Clock != nil {
		return self.settings.Clock.Now()
	}
	return time.Now()
}

// The network's log, made empty on first use, the least recently used dropped
// past NetworkCount.
func (self *ConfigLogSequencer) network(networkId server.Id) *configLogNetwork {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	network := self.networks[networkId]
	if network == nil {
		if 0 < self.settings.NetworkCount && self.settings.NetworkCount <= len(self.networks) {
			var oldest *configLogNetwork
			for _, candidate := range self.networks {
				if oldest == nil || candidate.lastUse.Before(oldest.lastUse) {
					oldest = candidate
				}
			}
			// an append under way keeps its pointer and finishes; the next
			// request loads the network again from the store
			delete(self.networks, oldest.networkId)
		}
		network = newConfigLogNetwork(networkId)
		self.networks[networkId] = network
	}
	network.lastUse = self.now()
	return network
}

// A key's bytes, false for none.
func configLogGet(ctx context.Context, cluster sidecar.BlobCluster, key string) ([]byte, bool, error) {
	object, err := cluster.Get(ctx, key)
	if errors.Is(err, sidecar.ErrBlobNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer object.Body.Close()
	body, err := io.ReadAll(object.Body)
	if err != nil {
		return nil, false, err
	}
	return body, true, nil
}

// The rows a base names, from projrows/.
func (self *ConfigLogSequencer) rowsSource(ctx context.Context) sidecar.ConfigRowsOnlySource {
	return func(networkId sidecar.Id, rowsSha256 []byte) ([]byte, error) {
		rows, found, err := configLogGet(ctx, self.cluster, sidecar.ConfigRowsKey(networkId, rowsSha256))
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("no rows at %x", rowsSha256[:8])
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

// The settings of a network's verifier at this sequencer: a rows-only log's, with the spend check and, where they name
// them, the prefix rules' settings the sequencer's settings name.
func (self *ConfigLogSequencer) verifierSettings() *sidecar.ConfigLogSettings {
	settings := configLogVerifierSettings()
	settings.AclSpendCheck = self.settings.AclSpendCheck
	if self.settings.AclPrefix != nil {
		settings.AclPrefix = self.settings.AclPrefix
	}
	return settings
}

// Loads the verifier from the store when this instance holds none: entry 0's
// genesis, or genesisHint while entry 0 is unwritten and the hint is entry 1's
// prev_chain (a retry of base 1 whose genesis step failed), then the retained
// entries. Nil with no error when the network has no log.
func (self *configLogNetwork) loadWithLock(ctx context.Context, sequencer *ConfigLogSequencer, genesisHint []byte) error {
	if self.log != nil {
		return nil
	}
	networkId := sidecar.Id(self.networkId)
	signedGenesis, found, err := configLogGet(ctx, sequencer.cluster, sidecar.ConfigEntryKey(networkId, 0))
	if err != nil {
		return err
	}
	positions, _, err := sequencer.listPositions(ctx, self.networkId, 0, 1<<30)
	if err != nil {
		return err
	}
	entries := make([][]byte, 0, len(positions))
	for _, n := range positions {
		entryBytes, found, err := configLogGet(ctx, sequencer.cluster, sidecar.ConfigEntryKey(networkId, n))
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("entry %d listed and gone", n)
		}
		entries = append(entries, entryBytes)
	}
	if !found {
		if len(entries) == 0 || genesisHint == nil {
			return nil
		}
		first := &bridge.AuthEntry{}
		if err := proto.Unmarshal(entries[0], first); err != nil {
			return err
		}
		genesisChain := bridge.GenesisChain(genesisHint)
		if first.GetN() != 1 || !bytes.Equal(first.GetPrevChain(), genesisChain[:]) {
			return nil
		}
		signedGenesis = genesisHint
	}
	log, err := sidecar.NewConfigLogRowsOnly(sequencer.verifierSettings(), signedGenesis)
	if err != nil {
		return err
	}
	if log.State().NetworkId() != networkId {
		return &sidecar.ConfigRunError{Reason: "genesis names another network"}
	}
	if len(entries) > 0 && positions[0] == 1 {
		_, err = log.ApplyRun(entries, sequencer.rowsSource(ctx))
	} else if len(entries) > 0 {
		retained := &sidecar.ConfigRetained{SignedGenesis: signedGenesis, Entries: entries}
		log, err = sidecar.RestoreConfigLogRowsOnly(sequencer.verifierSettings(), retained, sequencer.rowsSource(ctx), nil)
	}
	if err != nil {
		return err
	}
	self.log, self.signedGenesis = log, signedGenesis
	self.lastTickTimeMs, self.lastTick = 0, false
	for _, entryBytes := range entries {
		self.noteBaseWithLock(entryBytes)
		self.noteTickWithLock(entryBytes)
	}
	return nil
}

// Remembers a base entry's pin by its Signed bytes, for a retry of the same
// base.
func (self *configLogNetwork) noteBaseWithLock(entryBytes []byte) {
	entry := &bridge.AuthEntry{}
	if proto.Unmarshal(entryBytes, entry) != nil || entry.GetKind() != bridge.AuthEntryKindBase {
		return
	}
	chain, err := bridge.AuthChainDigest(entry.GetN(), entry.GetPrevChain(), entry.GetKind(), entry.GetTimeMs(), entry.GetBody())
	if err != nil {
		return
	}
	self.basePins[sha256.Sum256(entry.GetBody())] = &bridge.AuthPin{Version: entry.GetN(), Chain: chain[:]}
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

// Applies an entry this instance or another wrote. A malformed or misrouted entry
// leaves the verified state available for a retry. A fork or missing history forces
// a fresh read, including when another genesis's base 1 won a race.
func (self *configLogNetwork) applyWithLock(ctx context.Context, sequencer *ConfigLogSequencer, entryBytes []byte) error {
	if _, err := self.log.Apply(entryBytes, sequencer.rowsSource(ctx)); err != nil {
		if errors.Is(err, sidecar.ErrConfigEntryMalformed) {
			return err
		}
		glog.Errorf("[config]%s dropping the verifier: %v\n", self.networkId, err)
		self.log, self.signedGenesis = nil, nil
		clear(self.basePins)
		self.bases = nil
		return err
	}
	self.noteBaseWithLock(entryBytes)
	self.noteTickWithLock(entryBytes)
	return nil
}

// One append as the sequencer runs it.
type configLogAppend struct {
	kind uint32
	body []byte
	// the genesis base 1 carries
	genesis []byte
	// the entry a retry finds, or the verdict at the tip at timeMs, the time
	// the entry is stamped with, so a reader judges it at the time api did
	// (a base's own shrinks, QD-746)
	verify func(network *configLogNetwork, timeMs int64) (*bridge.AuthPin, error)
	// charged once, after the first verify finds no retry and passes: §7.9's
	// append limits, a 429, or an entry already in the log to answer with
	charge func(ctx context.Context, network *configLogNetwork) (*bridge.AuthPin, error)
	// written before the entry (a base's rows) and after it (base 1's
	// genesis), each again on a retry
	before func(ctx context.Context) error
	after  func(ctx context.Context) error
}

// A refused statement's claimed pin can prompt a store read. Only a committed
// entry applied by the normal verifier advances the tip, one per append attempt.
func (self *ConfigLogSequencer) followStatementPinWithLock(ctx context.Context, network *configLogNetwork, signedBytes []byte) (bool, error) {
	signed := &bridge.Signed{}
	if err := proto.Unmarshal(signedBytes, signed); err != nil {
		return false, nil
	}
	signedType := bridge.SignedType(signed.GetType())
	purpose, ok := sidecar.ConfigStatementPurpose(signedType)
	if !ok {
		return false, nil
	}
	body, err := sidecar.ParseConfigStatement(purpose, signedType, signed.GetBody())
	statement, ok := body.(interface {
		GetHeader() *bridge.StatementHeader
	})
	if err != nil || !ok {
		return false, nil
	}
	header := statement.GetHeader()
	networkId := sidecar.Id(network.networkId)
	tip := network.log.Pin().GetVersion()
	if !bytes.Equal(header.GetNetworkId(), networkId.Bytes()) || header.GetAt().GetVersion() <= tip {
		return false, nil
	}

	positions, _, err := self.listPositions(ctx, network.networkId, tip, 1)
	if err != nil || len(positions) == 0 {
		return false, err
	}
	next := tip + 1
	if positions[0] != next {
		return false, fmt.Errorf("entry %d missing before stored entry %d", next, positions[0])
	}
	entry, found, err := configLogGet(ctx, self.cluster, sidecar.ConfigEntryKey(networkId, next))
	if err != nil {
		return false, err
	}
	if !found {
		return false, fmt.Errorf("entry %d listed and gone", next)
	}
	if err := network.applyWithLock(ctx, self, entry); err != nil {
		return false, err
	}
	if network.log.Pin().GetVersion() != next {
		return false, fmt.Errorf("stored entry %d did not advance the verifier", next)
	}
	return true, nil
}

// §7.9's sequencing steps for one entry.
func (self *ConfigLogSequencer) append(ctx context.Context, networkId server.Id, request *configLogAppend) (pin *bridge.AuthPin, returnErr error) {
	kindLabel := fmt.Sprintf("%d", request.kind)
	defer func() {
		outcome := "appended"
		configLogError := &ConfigLogError{}
		if errors.As(returnErr, &configLogError) {
			outcome = fmt.Sprintf("%d", configLogError.Status)
		}
		configLogAppendCounter.WithLabelValues(kindLabel, outcome).Inc()
	}()
	unavailable := func(tip *bridge.AuthPin, err error) error {
		return &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Tip: tip, Err: err}
	}

	network := self.network(networkId)
	network.stateLock.Lock()
	defer network.stateLock.Unlock()

	if err := network.loadWithLock(ctx, self, request.genesis); err != nil {
		return nil, unavailable(nil, err)
	}
	if network.log == nil {
		if request.genesis == nil {
			return nil, &ConfigLogError{Status: http.StatusForbidden, Code: "config_no_log", Err: errors.New("only base 1 with its genesis starts a log")}
		}
		log, err := sidecar.NewConfigLogRowsOnly(self.verifierSettings(), request.genesis)
		if err != nil {
			return nil, &ConfigLogError{Status: http.StatusForbidden, Code: "config_refused", Err: err}
		}
		if log.State().NetworkId() != sidecar.Id(networkId) {
			return nil, &ConfigLogError{Status: http.StatusForbidden, Code: "config_refused", Err: errors.New("the genesis names another network")}
		}
		network.log, network.signedGenesis = log, request.genesis
	} else if request.genesis != nil && !bytes.Equal(request.genesis, network.signedGenesis) {
		// no network whose log exists takes a new base 1
		return nil, &ConfigLogError{Status: http.StatusConflict, Code: "config_tip_moved", Tip: network.log.Pin(), Err: errors.New("the network's log has another genesis")}
	}

	// landedBytes is the entry this call landed, nil for one a retry found
	finish := func(pin *bridge.AuthPin, landedBytes []byte) (*bridge.AuthPin, error) {
		if request.after != nil {
			if err := request.after(ctx); err != nil {
				return nil, unavailable(pin, err)
			}
		}
		self.advance(ctx, networkId, network, pin)
		if request.kind == bridge.AuthEntryKindBase && self.settings.BaseLanded != nil {
			self.settings.BaseLanded(ctx, networkId, pin)
		}
		if landedBytes != nil {
			self.published(ctx, networkId, network, pin, landedBytes)
		} else {
			// a retry of an entry whose first answer was lost, perhaps with
			// its process: the activations it owes are scheduled again
			self.scheduleActivationsWithLock(ctx, networkId, network, pin.GetVersion())
		}
		return pin, nil
	}
	charged := false
	// whether this request scheduled its effects task's intent
	intended := false
	for range self.settings.AppendAttemptCount {
		// one time an attempt: the verdict's and the entry's
		timeMs := self.now().UnixMilli()
		found, err := request.verify(network, timeMs)
		if err != nil {
			if request.kind == bridge.AuthEntryKindStatement && (errors.Is(err, sidecar.ErrConfigReplay) || errors.Is(err, sidecar.ErrConfigSigner)) {
				tip := network.log.Pin()
				progressed, readErr := self.followStatementPinWithLock(ctx, network, request.body)
				if readErr != nil {
					return nil, unavailable(tip, readErr)
				}
				if progressed {
					continue
				}
			}
			// a cap's refusal answers as the QuotaRefusal itself (§20.7)
			quotaRefusal := &QuotaRefusalError{}
			if errors.As(err, &quotaRefusal) {
				return nil, quotaRefusal
			}
			status, code := http.StatusForbidden, "config_refused"
			if errors.Is(err, sidecar.ErrConfigTipMoved) {
				status, code = http.StatusConflict, "config_tip_moved"
			}
			return nil, &ConfigLogError{Status: status, Code: code, Tip: network.log.Pin(), Err: err}
		}
		if found != nil {
			return finish(found, nil)
		}
		if !charged && request.charge != nil {
			charged = true
			existing, err := request.charge(ctx, network)
			if err != nil {
				return nil, err
			}
			if existing != nil {
				return finish(existing, nil)
			}
		}
		tip := network.log.Pin()
		n := tip.GetVersion() + 1
		entryBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(&bridge.AuthEntry{
			NetworkId: sidecar.Id(networkId).Bytes(),
			N:         n,
			PrevChain: tip.GetChain(),
			Kind:      request.kind,
			TimeMs:    timeMs,
			Body:      request.body,
		})
		if err != nil {
			return nil, unavailable(tip, err)
		}
		if request.before != nil {
			if err := request.before(ctx); err != nil {
				return nil, unavailable(tip, err)
			}
		}
		if !intended && self.settings.Effects != nil {
			intended = true
			self.settings.Effects(ctx, networkId, true)
		}
		if hook := Testing_ConfigLogBeforePut; hook != nil {
			hook(networkId, n)
		}
		landed, err := self.put(ctx, network, sidecar.ConfigEntryKey(sidecar.Id(networkId), n), entryBytes, tip)
		if hook := Testing_ConfigLogAfterPut; hook != nil {
			hook(networkId, n)
		}
		if err != nil {
			return nil, err
		}
		if landed != nil {
			return finish(landed, entryBytes)
		}
	}
	return nil, unavailable(network.log.Pin(), errors.New("too many lost positions"))
}

// After this instance landed entryBytes at pin: the read cache's script and the
// team hints, each best effort, since a lost cache costs cluster reads and a
// lost hint a client's resync.
func (self *ConfigLogSequencer) published(ctx context.Context, networkId server.Id, network *configLogNetwork, pin *bridge.AuthPin, entryBytes []byte) {
	if self.settings.EntryCache != nil {
		base := uint64(0)
		if network.log != nil {
			base = network.log.State().Base().GetVersion()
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
	self.scheduleActivationsWithLock(ctx, networkId, network, pin.GetVersion())
}

// One entry's PUT at its position until its outcome is known: the new pin when
// it landed, nil when another entry took the position (applied, so the caller
// verifies again at the next), or an error. The entry is spent once the store
// shows this PUT took effect; a 412 and a PUT a read shows never landed spend
// nothing, and one whose outcome stays unknown is spent as issued.
func (self *ConfigLogSequencer) put(ctx context.Context, network *configLogNetwork, key string, entryBytes []byte, tip *bridge.AuthPin) (*bridge.AuthPin, error) {
	for range self.settings.AppendAttemptCount {
		_, putErr := self.cluster.PutIfNoneMatch(self.p0Context(ctx, len(entryBytes)), key, entryBytes, nil)
		var unknown *sidecar.BlobUnknownError
		switch {
		case putErr == nil:
			self.spend.spendWritten(ctx, key, configLogCreate(entryBytes))
			if err := network.applyWithLock(ctx, self, entryBytes); err != nil {
				return nil, &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Tip: tip, Err: err}
			}
			return network.log.Pin(), nil
		case errors.Is(putErr, sidecar.ErrBlobPrecondition), errors.As(putErr, &unknown):
			held, found, err := configLogGet(ctx, self.cluster, key)
			switch {
			case err != nil:
				if unknown != nil {
					// it may have landed, which a retry of the append finds out
					self.spend.spendUnsettled(ctx, key, configLogCreate(entryBytes))
				}
				return nil, &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Tip: tip, Err: fmt.Errorf("the outcome is unknown: %w", err)}
			case !found:
				// it never landed and never will, and a 412 over nothing held
				// nothing: the same bytes again
				continue
			case bytes.Equal(held, entryBytes):
				if unknown != nil {
					// this PUT landed and its answer was lost
					self.spend.spendWritten(ctx, key, configLogCreate(entryBytes))
				} else {
					// an earlier PUT of the same bytes landed, spent when its
					// outcome stayed unknown
					self.spend.forget(key)
				}
				if err := network.applyWithLock(ctx, self, held); err != nil {
					return nil, &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Tip: tip, Err: err}
				}
				return network.log.Pin(), nil
			}
			// another instance's entry, or an earlier one of this append's
			// whose outcome stayed unknown, spent then: a loss here, applied,
			// and verified again at the next position
			self.spend.forget(key)
			if err := network.applyWithLock(ctx, self, held); err != nil {
				return nil, &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Tip: tip, Err: err}
			}
			return nil, nil
		default:
			return nil, &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Tip: tip, Err: putErr}
		}
	}
	return nil, &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Tip: tip, Err: errors.New("the store never took the entry")}
}

// Raises network_acl_head to pin, with whether the rows there hold a document
// (§8.17). Best effort: the entry is committed in the store, which is what
// readers and the restore step read, so a failure here is logged and the head
// catches up at the next append.
func (self *ConfigLogSequencer) advance(ctx context.Context, networkId server.Id, network *configLogNetwork, pin *bridge.AuthPin) {
	if self.advanceHead == nil || network.log == nil {
		return
	}
	state, err := network.log.StateAt(pin)
	if err != nil {
		state = network.log.State()
	}
	hasDocument := false
	if acl, err := state.Acl(); err == nil {
		hasDocument = acl.HasDocument()
	}
	if _, err := self.advanceHead(ctx, networkId, pin.GetVersion(), pin.GetChain(), hasDocument); err != nil && !errors.Is(err, ErrNetworkAclHeadUnavailable) {
		glog.Warningf("[config]%s network_acl_head stays below %d: %v\n", networkId, pin.GetVersion(), err)
	}
}

// §7.9's statement row: the retry identity, then the verdict at the tip and,
// for a directory RepoCreate, the team tier, which api alone checks since
// readers know no tier (§8.8, §20.5), then the append.
func (self *ConfigLogSequencer) AppendStatement(ctx context.Context, networkId server.Id, signed []byte) (*bridge.AuthPin, error) {
	return self.append(ctx, networkId, &configLogAppend{
		kind: bridge.AuthEntryKindStatement,
		body: signed,
		verify: func(network *configLogNetwork, timeMs int64) (*bridge.AuthPin, error) {
			verdict := network.log.Check(signed, timeMs)
			if pin, found := network.log.FindStatement(verdict.StatementId); found {
				return pin, nil
			}
			if verdict.Refusal == nil && sidecar.AclStatementNeedsTeamTier(signed) && !self.teamTier(ctx, networkId) {
				return nil, fmt.Errorf("%w: the directory is the team tier's", sidecar.ErrConfigRule)
			}
			if verdict.Refusal == nil && self.settings.AdmissionCap != nil {
				if err := self.settings.AdmissionCap(ctx, networkId, network.log.State(), signed, verdict, timeMs); err != nil {
					return nil, err
				}
			}
			return nil, verdict.Refusal
		},
		charge: func(ctx context.Context, network *configLogNetwork) (*bridge.AuthPin, error) {
			return self.chargeStatement(ctx, networkId, network, signed)
		},
	})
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

// §7.9's base row: a retry of the same base answers its entry; else the
// verdict at the tip and the walk of its config pushes, the rows, then the
// entry, and for base 1 its genesis at position 0 after it.
func (self *ConfigLogSequencer) AppendBase(ctx context.Context, networkId server.Id, base *ConfigLogBase) (*bridge.AuthPin, error) {
	malformed := func(err error) error {
		return &ConfigLogError{Status: http.StatusForbidden, Code: "config_refused", Err: err}
	}
	signed := &bridge.Signed{}
	header := &bridge.ProjectionHeader{}
	if err := proto.Unmarshal(base.SignedHeader, signed); err != nil {
		return nil, malformed(err)
	}
	if err := proto.Unmarshal(signed.GetBody(), header); err != nil {
		return nil, malformed(err)
	}
	if (header.GetVersion() == 1) != (base.Genesis != nil) {
		return nil, malformed(errors.New("base 1 comes with its genesis, and no other base does"))
	}
	if base.Genesis != nil {
		genesisChain := bridge.GenesisChain(base.Genesis)
		if !bytes.Equal(header.GetPrevChain(), genesisChain[:]) {
			return nil, malformed(errors.New("base 1's prev_chain is not SHA-256 of its genesis"))
		}
	}
	bodyId := sha256.Sum256(base.SignedHeader)
	request := &configLogAppend{
		kind:    bridge.AuthEntryKindBase,
		body:    base.SignedHeader,
		genesis: base.Genesis,
		verify: func(network *configLogNetwork, timeMs int64) (*bridge.AuthPin, error) {
			if pin := network.basePins[bodyId]; pin != nil {
				return pin, nil
			}
			if err := network.log.CheckBase(base.SignedHeader, base.Rows, timeMs); err != nil {
				return nil, err
			}
			return nil, network.log.CheckConfigPushes(base.SignedHeader, base.ConfigPushes)
		},
		charge: func(ctx context.Context, network *configLogNetwork) (*bridge.AuthPin, error) {
			if self.settings.Limiter == nil {
				return nil, nil
			}
			return nil, self.settings.Limiter.ChargeBase(ctx, networkId)
		},
		before: func(ctx context.Context) error {
			rowsSha256 := sha256.Sum256(base.Rows)
			return self.putImmutable(ctx, sidecar.ConfigRowsKey(sidecar.Id(networkId), rowsSha256[:]), base.Rows)
		},
	}
	if base.Genesis != nil {
		request.after = func(ctx context.Context) error {
			return self.putImmutable(ctx, sidecar.ConfigEntryKey(sidecar.Id(networkId), 0), base.Genesis)
		}
	}
	return self.append(ctx, networkId, request)
}

// §7.9's tick row: api's own facts, a reap or a recovery window's end, which
// readers check by content, so api appends only a tick its verifier takes at
// the tip, judged as every reader judges it there (ConfigLog.CheckTick): each
// reaped id an ephemeral admission, each activation from its proposal's row,
// and then settings' ActivationCap for the admissions its activations take.
// Ticks never count against the append limits. Their schedule, at most once a
// minute per network, is config_log_tick.go's, whose tasks append through
// AppendTickSpaced.
func (self *ConfigLogSequencer) AppendTick(ctx context.Context, networkId server.Id, tick *bridge.ApiTick) (*bridge.AuthPin, error) {
	return self.AppendTickSpaced(ctx, networkId, tick, 0)
}

// AppendTick, refused with a *ConfigLogTickSpacingError while the network's
// newest tick is less than interval old by the time the entry would carry:
// §7.9's at most one tick a minute per network, held under the network's lock
// and again at each position an append tries, so against other instances'
// ticks too. A non-positive interval spaces nothing.
func (self *ConfigLogSequencer) AppendTickSpaced(ctx context.Context, networkId server.Id, tick *bridge.ApiTick, interval time.Duration) (*bridge.AuthPin, error) {
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(tick)
	if err != nil {
		return nil, err
	}
	return self.append(ctx, networkId, &configLogAppend{
		kind: bridge.AuthEntryKindTick,
		body: body,
		verify: func(network *configLogNetwork, timeMs int64) (*bridge.AuthPin, error) {
			if network.log.State().Base() == nil {
				return nil, errors.New("no tick before base 1")
			}
			if after, spaced := network.tickSpacedUntilWithLock(interval); spaced && timeMs < after {
				return nil, &ConfigLogTickSpacingError{After: time.UnixMilli(after)}
			}
			return nil, self.checkTickWithLock(ctx, networkId, network, tick, timeMs)
		},
	})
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

// Reads the log from the store: the entries after after, a page at most, with
// the rows of their bases and, from 0, the genesis.
func (self *ConfigLogSequencer) Read(ctx context.Context, networkId server.Id, after uint64) (*ConfigLogRead, error) {
	read := &ConfigLogRead{Entries: [][]byte{}, Rows: [][]byte{}}
	positions, more, err := self.listPositions(ctx, networkId, after, self.settings.ReadPageCount)
	if err != nil {
		return nil, err
	}
	read.More = more
	if after == 0 {
		signedGenesis, found, err := configLogGet(ctx, self.cluster, sidecar.ConfigEntryKey(sidecar.Id(networkId), 0))
		if err != nil {
			return nil, err
		}
		if !found && 0 < len(positions) {
			return nil, ErrConfigLogGenesisMissing
		}
		read.SignedGenesis = signedGenesis
	}
	for _, n := range positions {
		entryBytes, found, err := configLogGet(ctx, self.cluster, sidecar.ConfigEntryKey(sidecar.Id(networkId), n))
		if err != nil {
			return nil, err
		}
		if !found {
			read.More = true
			break
		}
		entry := &bridge.AuthEntry{}
		if err := proto.Unmarshal(entryBytes, entry); err != nil {
			return nil, err
		}
		chain, err := bridge.AuthChainDigest(entry.GetN(), entry.GetPrevChain(), entry.GetKind(), entry.GetTimeMs(), entry.GetBody())
		if err != nil {
			return nil, err
		}
		read.Entries = append(read.Entries, entryBytes)
		read.Tip = &bridge.AuthPin{Version: n, Chain: chain[:]}
		if entry.GetKind() == bridge.AuthEntryKindBase {
			signed := &bridge.Signed{}
			header := &bridge.ProjectionHeader{}
			if proto.Unmarshal(entry.GetBody(), signed) == nil && proto.Unmarshal(signed.GetBody(), header) == nil {
				rows, found, err := configLogGet(ctx, self.cluster, sidecar.ConfigRowsKey(sidecar.Id(networkId), header.GetRowsSha256()))
				if err != nil {
					return nil, err
				}
				if found {
					read.Rows = append(read.Rows, rows)
				}
			}
		}
	}
	return read, nil
}

// The newest entry's pin as the store holds it, nil before base 1.
func (self *ConfigLogSequencer) Tip(ctx context.Context, networkId server.Id) (*bridge.AuthPin, error) {
	positions, _, err := self.listPositions(ctx, networkId, 0, 1<<30)
	if err != nil || len(positions) == 0 {
		return nil, err
	}
	n := positions[len(positions)-1]
	entryBytes, found, err := configLogGet(ctx, self.cluster, sidecar.ConfigEntryKey(sidecar.Id(networkId), n))
	if err != nil || !found {
		return nil, err
	}
	entry := &bridge.AuthEntry{}
	if err := proto.Unmarshal(entryBytes, entry); err != nil {
		return nil, err
	}
	chain, err := bridge.AuthChainDigest(entry.GetN(), entry.GetPrevChain(), entry.GetKind(), entry.GetTimeMs(), entry.GetBody())
	if err != nil {
		return nil, err
	}
	return &bridge.AuthPin{Version: n, Chain: chain[:]}, nil
}

// Whether the client's sidecar stands admitted at its network's tip as this
// instance's verifier holds it: an admitted client may append anything the
// log takes, an unadmitted one may read the log and post a recovery-signed
// statement only (§7.9's Recovery `before admission` row).
func (self *ConfigLogSequencer) Admitted(ctx context.Context, networkId server.Id, sidecarId sidecar.Id) (bool, error) {
	network := self.network(networkId)
	network.stateLock.Lock()
	defer network.stateLock.Unlock()
	if err := network.loadWithLock(ctx, self, nil); err != nil {
		return false, err
	}
	if network.log == nil {
		return false, nil
	}
	row := network.log.State().SidecarRow(sidecarId)
	return row != nil && row.GetRevokedAt() == 0 && row.GetParkedAt() == 0, nil
}

// The identity key the network's verified state admits sidecarId under, nil
// when it holds no live admission of it, revoked and parked rows included:
// what api asks before it takes a restored sidecar's binding again (§5.6,
// §19.10), so a binding re-registers only an identity key the log admits.
func (self *ConfigLogSequencer) AdmittedIdentityKey(ctx context.Context, networkId server.Id, sidecarId sidecar.Id) ([]byte, error) {
	network := self.network(networkId)
	network.stateLock.Lock()
	defer network.stateLock.Unlock()
	if err := network.loadWithLock(ctx, self, nil); err != nil {
		return nil, err
	}
	if network.log == nil {
		return nil, nil
	}
	// the row holds the key's hash (D-TEAM-44); the state finds the key by it, and none found is no key
	state := network.log.State()
	row := state.SidecarRow(sidecarId)
	if row == nil || row.GetRevokedAt() != 0 || row.GetParkedAt() != 0 {
		return nil, nil
	}
	identityKey := state.IdentityKey(sidecarId)
	if len(identityKey) == 0 {
		return nil, nil
	}
	return bytes.Clone(identityKey), nil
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
