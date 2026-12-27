// Which of the configured chain endpoints answers a client-key authority read,
// and what its answer must show before a registration is signed over it.
//
// Every registration reads the operator's current finalized boundary first, and
// fails closed without it. On 2026-12-02 one endpoint was configured, on one
// site, and that site's outage failed every registration for eight hours. A
// second endpoint alone would not have been enough: each read tried the dead
// first endpoint again, for its whole bound, and whatever answered next was
// used, a node whose finalized head had stopped or had left the chain included.
//
// The rules apply while st.yml lists client_key_rpc_urls. Without it a read tries
// rpc_urls in order and uses the first answer that passes the read's own
// verification, as it did before them (readBoundary).
//
// The rules:
//   - Endpoints are tried in configured order: st.yml rpc_urls, then
//     client_key_rpc_urls, which only these reads use. One that failed rests, and
//     is tried after the others until its rest ends, so a dead first endpoint
//     holds a read once per rest instead of every read. The rest doubles with
//     each failure in a row, up to a ceiling. A complete read ends it, which is
//     all a recovery needs.
//   - An answer is fresh. Its finalized block's own timestamp is at most
//     MaxFinalizedAge old, and no other endpoint has finalized a block that is
//     newer by more than MaxFinalizedLag. The second half finds a node that fell
//     behind at once; without it, a chain whose finality stopped everywhere
//     would stop registrations as soon as a node could be told from it.
//   - An answer is uncontested. The endpoint gives the last block this process
//     accepted the hash it was accepted with, and the other endpoints that have
//     finalized its block give that block the same hash, or at least outvote
//     those that do not. Endpoints that do not answer, or have not reached the
//     block, say nothing, so one backup that answers is enough to survive a dead
//     first endpoint. A tie is contested: the read fails closed.
//
// An answer that fails a rule is an endpoint's failure, like a refused
// connection: the next endpoint restarts the complete read, and a read with no
// endpoint left fails. One endpoint's answer is used whole, never spliced with
// another's (readBoundary). The rules cost one request to each endpoint for each
// finalized block a process has not accepted yet, about every 12 seconds, and
// none on the reads between.
//
// A read at an exact historical boundary (the validator's observation) uses only
// the order, and only an endpoint that does not answer it rests: its boundary and
// hash come from the caller, and an endpoint may not keep that block's state.
package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethclient"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urnetwork/glog/v2026"
)

// The finalized block an endpoint answered with is too old, or dated ahead of
// this process's clock.
var errStClientKeyEndpointStale = errors.New("client-key chain endpoint's finalized block is not current")

// The endpoints, or the endpoint and what this process accepted before, give one
// finalized block different hashes.
var errStClientKeyEndpointContested = errors.New("client-key chain endpoints disagree on a finalized block")

// The results of one endpoint's complete read.
const (
	stClientKeyChainReadOk = "ok"
	// no answer: the dial, the transport, the endpoint's own error or its bound
	stClientKeyChainReadUnreachable = "unreachable"
	// an answer that failed the authority read's own verification
	stClientKeyChainReadRefused   = "refused"
	stClientKeyChainReadStale     = "stale"
	stClientKeyChainReadContested = "contested"
)

// What one endpoint said about a block another endpoint answered with.
const (
	stClientKeyChainCheckConfirmed    = "confirmed"
	stClientKeyChainCheckContradicted = "contradicted"
	// it has finalized a block newer than MaxFinalizedLag
	stClientKeyChainCheckNewer = "newer"
	// it did not answer, is on another chain, or has not finalized the block
	stClientKeyChainCheckUnknown = "unknown"
)

type stClientKeyEndpointSettings struct {
	// How long one endpoint's complete read may hold a read while another
	// endpoint is left to try. A healthy read is five small requests.
	FailoverAfter time.Duration
	// The bound on the last endpoint of a pass, which has nothing to hand the
	// read to. A pass of one endpoint has only this one.
	AttemptBudget time.Duration
	// The rest after a failure: MinRest doubled per failure in a row, at most
	// MaxRest. An app's window client waits up to 30 s for its registration, so
	// the first endpoint's bound once a minute is the most it costs.
	MinRest time.Duration
	MaxRest time.Duration
	// The oldest finalized block an answer may be made over, by its own
	// timestamp. Finality lags about 40 seconds on Finney; a node that stopped
	// following it is found by MaxFinalizedLag when another endpoint can tell,
	// and by this bound when none can.
	MaxFinalizedAge time.Duration
	// The farthest an answer may trail another endpoint's finalized block, by
	// their timestamps. It also bounds how long a block answers for itself:
	// past it, the other endpoints are asked again.
	MaxFinalizedLag time.Duration
	// The farthest ahead of this process's clock a finalized block may be dated.
	MaxFinalizedLead time.Duration
	// How long the other endpoints may take to say what they know of a block, and
	// at most half of what is left of the answering endpoint's own bound. They are
	// asked at once, and one that does not answer says nothing.
	CheckBudget time.Duration
	// Accepted blocks remembered, the newest ones.
	AcceptedBlocks int
}

func defaultStClientKeyEndpointSettings() *stClientKeyEndpointSettings {
	return &stClientKeyEndpointSettings{
		FailoverAfter:    5 * time.Second,
		AttemptBudget:    10 * time.Second,
		MinRest:          5 * time.Second,
		MaxRest:          time.Minute,
		MaxFinalizedAge:  30 * time.Minute,
		MaxFinalizedLag:  2 * time.Minute,
		MaxFinalizedLead: 30 * time.Second,
		CheckBudget:      2 * time.Second,
		AcceptedBlocks:   64,
	}
}

// Fixed-label collectors. An endpoint is its position, 0 first, in st.yml's
// rpc_urls and then client_key_rpc_urls: a URL may hold a key.
type stClientKeyEndpointMetrics struct {
	reads          *prometheus.CounterVec
	checks         *prometheus.CounterVec
	finalizedBlock *prometheus.GaugeVec
	finalizedAge   *prometheus.GaugeVec
}

func newStClientKeyEndpointMetrics() *stClientKeyEndpointMetrics {
	metrics := &stClientKeyEndpointMetrics{
		reads: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "urnetwork_client_key_chain_reads_total",
			Help: "Client-key authority reads of the chain while st.yml lists client_key_rpc_urls, by the endpoint's position (0 first, in rpc_urls and then client_key_rpc_urls) and result: ok, unreachable (no answer within its bound), refused (an answer that failed verification), stale (its finalized block is too old, or dated ahead), contested (the endpoints, or the endpoint and what was accepted before, give one finalized block different hashes)",
		}, []string{"endpoint", "result"}),
		checks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "urnetwork_client_key_chain_checks_total",
			Help: "What an endpoint said about the finalized block another endpoint answered a client-key read with, by the asked endpoint's position and result: confirmed, contradicted, newer (it has finalized a much newer block), unknown (it did not answer, or has not finalized the block)",
		}, []string{"endpoint", "result"}),
		finalizedBlock: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "urnetwork_client_key_chain_finalized_block",
			Help: "The finalized block of the endpoint's last answer to a client-key read or check, by its position",
		}, []string{"endpoint"}),
		finalizedAge: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "urnetwork_client_key_chain_finalized_age_seconds",
			Help: "How old the finalized block of the endpoint's last answer to a client-key read or check was then, by the block's own timestamp and the endpoint's position",
		}, []string{"endpoint"}),
	}
	for _, result := range []string{stClientKeyChainReadOk, stClientKeyChainReadUnreachable, stClientKeyChainReadRefused, stClientKeyChainReadStale, stClientKeyChainReadContested} {
		metrics.reads.WithLabelValues("0", result)
	}
	return metrics
}

var defaultStClientKeyEndpointMetrics = newStClientKeyEndpointMetrics()

func init() {
	prometheus.MustRegister(
		defaultStClientKeyEndpointMetrics.reads,
		defaultStClientKeyEndpointMetrics.checks,
		defaultStClientKeyEndpointMetrics.finalizedBlock,
		defaultStClientKeyEndpointMetrics.finalizedAge,
	)
}

// A failed endpoint's rest. One that did not answer is not asked about other
// endpoints' blocks either; one that answered wrongly still is, or a contested
// endpoint's rest would leave the one it contests unopposed.
type stClientKeyEndpointRest struct {
	failures int
	until    time.Time
	silent   bool
}

// One finalized block this process signed registrations over, or could have.
type stClientKeyAcceptedBlock struct {
	block uint64
	hash  common.Hash
	time  time.Time
}

// One header as the endpoint's raw JSON-RPC gives it. Subtensor's hash is
// explicit and is never rebuilt from the header.
type stClientKeyChainHeader struct {
	Number    *hexutil.Big    `json:"number"`
	Hash      common.Hash     `json:"hash"`
	Timestamp *hexutil.Uint64 `json:"timestamp"`
}

func (self *stClientKeyChainHeader) read() (accepted stClientKeyAcceptedBlock, err error) {
	if self == nil || self.Number == nil || !self.Number.ToInt().IsUint64() || self.Hash == (common.Hash{}) || self.Timestamp == nil || *self.Timestamp == 0 {
		return accepted, errors.New("client-key chain block is absent or incomplete")
	}
	return stClientKeyAcceptedBlock{block: self.Number.ToInt().Uint64(), hash: self.Hash, time: time.Unix(int64(*self.Timestamp), 0)}, nil
}

// One client's endpoints. Safe for concurrent use: nothing is held across I/O.
type stClientKeyEndpoints struct {
	settings *stClientKeyEndpointSettings
	metrics  *stClientKeyEndpointMetrics
	now      func() time.Time

	stateLock sync.Mutex
	urlRests  map[string]*stClientKeyEndpointRest
	// ascending by block, one entry a block
	accepted []stClientKeyAcceptedBlock
	// the block whose disagreement was last logged
	loggedBlock uint64
}

func newStClientKeyEndpoints(settings *stClientKeyEndpointSettings, metrics *stClientKeyEndpointMetrics, now func() time.Time) *stClientKeyEndpoints {
	return &stClientKeyEndpoints{settings: settings, metrics: metrics, now: now, urlRests: map[string]*stClientKeyEndpointRest{}}
}

// The endpoints of client-key authority reads, in order, each once.
func (self *StConfig) clientKeyRpcUrls() []string {
	urls := slices.Clone(self.RpcUrls)
	for _, url := range self.ClientKeyRpcUrls {
		if !slices.Contains(urls, url) {
			urls = append(urls, url)
		}
	}
	return urls
}

// The client's endpoints, with the defaults on first use.
func (self *CoreStClient) clientKeyEndpoints() *stClientKeyEndpoints {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.clientKeyChain == nil {
		self.clientKeyChain = newStClientKeyEndpoints(defaultStClientKeyEndpointSettings(), defaultStClientKeyEndpointMetrics, time.Now)
	}
	return self.clientKeyChain
}

// The order one pass tries the endpoints in: those not at rest, then those at
// rest, each in configured order, so a read with no other endpoint left still
// tries one at rest.
func (self *stClientKeyEndpoints) pass(urls []string) []stRpcAttempt {
	ordered := make([]string, 0, len(urls))
	atRest := []string{}
	now := self.now()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for _, url := range urls {
			if rest := self.urlRests[url]; rest != nil && now.Before(rest.until) {
				atRest = append(atRest, url)
			} else {
				ordered = append(ordered, url)
			}
		}
	}()
	ordered = append(ordered, atRest...)
	attempts := make([]stRpcAttempt, len(ordered))
	for index, url := range ordered {
		attempts[index] = stRpcAttempt{url: url, budget: self.settings.FailoverAfter}
	}
	if 0 < len(attempts) {
		attempts[len(attempts)-1].budget = self.settings.AttemptBudget
	}
	return attempts
}

// Learns one endpoint's complete read: a success ends its rest, and any failure
// starts or doubles it, except an answer a historical read refused.
func (self *stClientKeyEndpoints) outcome(urls []string, url string, historical bool, err error) {
	result := stClientKeyChainReadOk
	switch {
	case err == nil:
	case errors.Is(err, errStClientKeyEndpointContested):
		result = stClientKeyChainReadContested
	case errors.Is(err, errStClientKeyEndpointStale):
		result = stClientKeyChainReadStale
	case errors.Is(err, context.DeadlineExceeded), retryableStRpcRead(err):
		result = stClientKeyChainReadUnreachable
	default:
		result = stClientKeyChainReadRefused
	}
	if historical && result == stClientKeyChainReadRefused {
		return
	}
	position := stClientKeyEndpointPosition(urls, url)
	self.metrics.reads.WithLabelValues(position, result).Inc()
	if err == nil {
		self.endRest(url)
	} else if self.rest(url, result == stClientKeyChainReadUnreachable) {
		glog.Infof("[st]client-key chain endpoint %s failed (%s) and rests\n", position, result)
	}
}

func (self *stClientKeyEndpoints) endRest(url string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.urlRests, url)
}

// Starts the endpoint's rest, or doubles it, and returns whether this failure is
// its first in a row.
func (self *stClientKeyEndpoints) rest(url string, silent bool) bool {
	now := self.now()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	rest := self.urlRests[url]
	if rest == nil {
		rest = &stClientKeyEndpointRest{}
		self.urlRests[url] = rest
	}
	rest.silent = silent
	rest.failures++
	duration := self.settings.MinRest
	for failure := 1; failure < rest.failures && duration < self.settings.MaxRest; failure++ {
		duration *= 2
	}
	rest.until = now.Add(min(duration, self.settings.MaxRest))
	return rest.failures == 1
}

// Whether the endpoint rests because it did not answer.
func (self *stClientKeyEndpoints) silent(url string) bool {
	now := self.now()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	rest := self.urlRests[url]
	return rest != nil && rest.silent && now.Before(rest.until)
}

// The block if it was accepted before, and the newest one accepted before it. One
// older than any answer may be says nothing: the endpoints that stayed on the
// chain while this process read none decide again.
func (self *stClientKeyEndpoints) recall(block uint64) (known *stClientKeyAcceptedBlock, before *stClientKeyAcceptedBlock) {
	now := self.now()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for index := range self.accepted {
		entry := self.accepted[index]
		if self.settings.MaxFinalizedAge < now.Sub(entry.time) {
			continue
		}
		if entry.block == block {
			known = &entry
		} else if entry.block < block {
			before = &entry
		}
	}
	return
}

func (self *stClientKeyEndpoints) accept(entry stClientKeyAcceptedBlock) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	index, found := slices.BinarySearchFunc(self.accepted, entry.block, func(entry stClientKeyAcceptedBlock, block uint64) int {
		switch {
		case entry.block < block:
			return -1
		case block < entry.block:
			return 1
		}
		return 0
	})
	if found {
		self.accepted[index] = entry
		return
	}
	self.accepted = slices.Insert(self.accepted, index, entry)
	if excess := len(self.accepted) - self.settings.AcceptedBlocks; 0 < excess {
		self.accepted = slices.Delete(self.accepted, 0, excess)
	}
}

// Decides whether the current boundary one endpoint's complete read returned may
// be signed over. client is that endpoint's. The caller's bound covers it.
func (self *stClientKeyEndpoints) admit(ctx context.Context, owner *CoreStClient, urls []string, url string, client *ethclient.Client, domain protocol.ClientKeyHistoryDomain, boundary protocol.ClientKeyEffectiveBoundary) error {
	position := stClientKeyEndpointPosition(urls, url)
	known, before := self.recall(boundary.Block)
	if known != nil && known.hash != common.Hash(boundary.Hash) {
		return fmt.Errorf("%w: endpoint %s answers block %d with another hash than was accepted", errStClientKeyEndpointContested, position, boundary.Block)
	}
	entry := stClientKeyAcceptedBlock{}
	if known != nil {
		entry = *known
	} else {
		var err error
		if entry, err = self.readAccepted(ctx, client, position, boundary, before); err != nil {
			return err
		}
	}
	age := self.observe(position, entry)
	if self.settings.MaxFinalizedAge < age || age < -self.settings.MaxFinalizedLead {
		return fmt.Errorf("%w: endpoint %s's block %d is %s old", errStClientKeyEndpointStale, position, entry.block, age.Round(time.Second))
	}
	if known == nil || self.settings.MaxFinalizedLag < age {
		if err := self.crossCheck(ctx, owner, urls, url, domain, entry); err != nil {
			return err
		}
	}
	self.accept(entry)
	return nil
}

// The boundary's header from the endpoint that answered with it, and the last
// block accepted before it, which the endpoint must still know by its hash.
func (self *stClientKeyEndpoints) readAccepted(ctx context.Context, client *ethclient.Client, position string, boundary protocol.ClientKeyEffectiveBoundary, before *stClientKeyAcceptedBlock) (entry stClientKeyAcceptedBlock, err error) {
	var header, beforeHeader *stClientKeyChainHeader
	calls := []gethrpc.BatchElem{stClientKeyChainBlockCall(hexutil.EncodeUint64(boundary.Block), &header)}
	if before != nil {
		calls = append(calls, stClientKeyChainBlockCall(hexutil.EncodeUint64(before.block), &beforeHeader))
	}
	if err := stClientKeyChainBatch(ctx, client, calls); err != nil {
		return entry, err
	}
	if entry, err = header.read(); err != nil {
		return entry, err
	}
	if entry.block != boundary.Block || entry.hash != common.Hash(boundary.Hash) {
		return entry, fmt.Errorf("%w: endpoint %s changed block %d while it was read", errStClientKeyEndpointContested, position, boundary.Block)
	}
	if before != nil {
		earlier, err := beforeHeader.read()
		if err != nil {
			return entry, err
		}
		if earlier.block != before.block || earlier.hash != before.hash {
			return entry, fmt.Errorf("%w: endpoint %s answers block %d with another hash than was accepted", errStClientKeyEndpointContested, position, before.block)
		}
	}
	return entry, nil
}

// Asks the other endpoints about entry's block at once. Those that rest because
// they did not answer are left out, and one that fails to answer in the whole of
// its time rests like one whose read failed.
func (self *stClientKeyEndpoints) crossCheck(ctx context.Context, owner *CoreStClient, urls []string, url string, domain protocol.ClientKeyHistoryDomain, entry stClientKeyAcceptedBlock) error {
	others := []string{}
	for _, other := range urls {
		if other != url && !slices.Contains(others, other) && !self.silent(other) {
			others = append(others, other)
		}
	}
	if len(others) == 0 {
		return nil
	}
	// a silent endpoint must not spend the time the answering one has left, and
	// one asked for less than its time has not failed
	budget := self.settings.CheckBudget
	if deadline, bounded := ctx.Deadline(); bounded {
		budget = min(budget, time.Until(deadline)/2)
	}
	whole := self.settings.CheckBudget <= budget
	checkCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	results := make([]string, len(others))
	checks := sync.WaitGroup{}
	for index, other := range others {
		checks.Add(1)
		go func() {
			defer checks.Done()
			results[index] = self.ask(checkCtx, owner, urls, other, domain, entry, whole)
		}()
	}
	checks.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	confirmed, contradicted := 1, 0
	for index, other := range others {
		position := stClientKeyEndpointPosition(urls, other)
		self.metrics.checks.WithLabelValues(position, results[index]).Inc()
		switch results[index] {
		case stClientKeyChainCheckConfirmed:
			confirmed++
		case stClientKeyChainCheckContradicted:
			contradicted++
		case stClientKeyChainCheckNewer:
			return fmt.Errorf("%w: endpoint %s has finalized a block more than %s newer than block %d", errStClientKeyEndpointStale, position, self.settings.MaxFinalizedLag, entry.block)
		}
	}
	if confirmed <= contradicted {
		if self.logs(entry.block) {
			glog.Errorf("[st]client-key chain endpoints disagree on finalized block %d: %d give it hash %s and %d another\n", entry.block, confirmed, entry.hash, contradicted)
		}
		return fmt.Errorf("%w: %d give block %d hash %s and %d another", errStClientKeyEndpointContested, confirmed, entry.block, entry.hash, contradicted)
	}
	return nil
}

// Whether the block's disagreement is not logged yet: every read repeats it.
func (self *stClientKeyEndpoints) logs(block uint64) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.loggedBlock == block {
		return false
	}
	self.loggedBlock = block
	return true
}

// What one other endpoint knows of entry's block. It must be on the same chain
// and have finalized the block to say anything, and the newer block it claims
// must not be dated ahead of the clock, so an endpoint cannot talk a current
// one out of its answer.
func (self *stClientKeyEndpoints) ask(ctx context.Context, owner *CoreStClient, urls []string, url string, domain protocol.ClientKeyHistoryDomain, entry stClientKeyAcceptedBlock, whole bool) string {
	var genesis *common.Hash
	var finalized, header *stClientKeyChainHeader
	client, err := owner.client(ctx, url)
	if err == nil {
		err = stClientKeyChainBatch(ctx, client, []gethrpc.BatchElem{
			{Method: "chain_getBlockHash", Args: []any{uint64(0)}, Result: &genesis},
			stClientKeyChainBlockCall("finalized", &finalized),
			stClientKeyChainBlockCall(hexutil.EncodeUint64(entry.block), &header),
		})
	}
	if err != nil {
		if client != nil && retryableStRpcRead(err) {
			owner.dropClient(url, client)
		}
		if whole && !errors.Is(ctx.Err(), context.Canceled) {
			self.rest(url, true)
		}
		return stClientKeyChainCheckUnknown
	}
	head, err := finalized.read()
	if err != nil || genesis == nil || [32]byte(*genesis) != domain.GenesisHash {
		return stClientKeyChainCheckUnknown
	}
	age := self.observe(stClientKeyEndpointPosition(urls, url), head)
	if age < -self.settings.MaxFinalizedLead {
		return stClientKeyChainCheckUnknown
	}
	if self.settings.MaxFinalizedLag < head.time.Sub(entry.time) {
		return stClientKeyChainCheckNewer
	}
	if head.block < entry.block {
		return stClientKeyChainCheckUnknown
	}
	other, err := header.read()
	if err != nil || other.block != entry.block {
		return stClientKeyChainCheckUnknown
	}
	if other.hash != entry.hash {
		return stClientKeyChainCheckContradicted
	}
	return stClientKeyChainCheckConfirmed
}

// Publishes the finalized block an endpoint answered with, and returns its age.
func (self *stClientKeyEndpoints) observe(position string, entry stClientKeyAcceptedBlock) time.Duration {
	age := self.now().Sub(entry.time)
	self.metrics.finalizedBlock.WithLabelValues(position).Set(float64(entry.block))
	self.metrics.finalizedAge.WithLabelValues(position).Set(age.Seconds())
	return age
}

// An endpoint's metric label.
func stClientKeyEndpointPosition(urls []string, url string) string {
	return strconv.Itoa(slices.Index(urls, url))
}

func stClientKeyChainBlockCall(tag string, header **stClientKeyChainHeader) gethrpc.BatchElem {
	return gethrpc.BatchElem{Method: "eth_getBlockByNumber", Args: []any{tag, false}, Result: header}
}

// One request. A member's error is the request's.
func stClientKeyChainBatch(ctx context.Context, client *ethclient.Client, calls []gethrpc.BatchElem) error {
	if err := client.Client().BatchCallContext(ctx, calls); err != nil {
		return errors.Join(err, ctx.Err())
	}
	for index := range calls {
		if err := calls[index].Error; err != nil {
			return err
		}
	}
	return nil
}
