package sidecart3

// What evs's block tells its operator, recorded (INTEGRATION.md 10.8 item 17; TIER-19, TIER-21, TIER-23 to TIER-29):
//
//   - each request's transfer, its octets by part and the network they counted to, as evs's meter counted it
//     (evshost.HostDeps.TransferRecorder);
//   - each usage batch evs sent, its answer and how often it was sent, whose events debit transfer balances and move
//     the stored count (Quota.ReportUsage);
//   - each over-limit list evs read, and what it refuses a network with (Quota.OverLimit).
//
// The block keeps its real Quota: Quota wraps it and passes every call through. Changed closes at each thing recorded,
// so a test waits on a condition with no poll. The faults fail evs's own calls:
//
//	EvsUsageFaultReportDown        a batch is not sent on, and evs hears an error
//	EvsUsageFaultReportAnswerLost  a batch is applied and evs hears an error, so it sends it again under its id
//	EvsUsageFaultOverLimitDown     the list's read fails, and evs keeps the one it has
//
// Safe for concurrent use.

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
)

var (
	// What evs hears where a fault acted.
	ErrEvsUsageFault = errors.New("sidecart3: the evs usage recorder's fault")
	// A fault or a count the recorder does not know.
	ErrEvsUsageArgs = errors.New("sidecart3: the evs usage recorder has no such fault")
	// More was recorded than the settings keep, so a total would lie.
	ErrEvsUsageOverflow = errors.New("sidecart3: the evs usage recorder kept less than it was told")
)

// A call of evs's that fails on purpose, by its identifier.
type EvsUsageFault string

const (
	// a batch does not reach the Quota
	EvsUsageFaultReportDown EvsUsageFault = "report_down"
	// the Quota takes a batch and evs never hears of it
	EvsUsageFaultReportAnswerLost EvsUsageFault = "report_answer_lost"
	// a read of the networks over their limits fails
	EvsUsageFaultOverLimitDown EvsUsageFault = "over_limit_down"
)

// Tunables of the recorder.
type EvsUsageRecorderSettings struct {
	// The most requests and the most batches kept: a case's, far past what one makes.
	KeptCount int
}

// The defaults, the only place one is set.
func DefaultEvsUsageRecorderSettings() *EvsUsageRecorderSettings {
	return &EvsUsageRecorderSettings{KeptCount: 1 << 16}
}

// One batch evs sent, by its id.
type EvsUsageBatch struct {
	Batch *sidecar.UsageBatch
	// How many times evs sent it, and whether an answer without error reached evs.
	SendCount int
	Answered  bool
	// Whether the Quota behind took it at least once.
	Applied bool
}

// See the file header.
type EvsUsageRecorder struct {
	settings *EvsUsageRecorderSettings

	stateLock          sync.Mutex
	transfers          []*evsservice.TransferMeterRecord
	batches            []*EvsUsageBatch
	idBatches          map[connect.Id]*EvsUsageBatch
	overLimit          *sidecar.QuotaOverLimit
	overLimitReadCount int
	overflowed         bool
	faultRemaining     map[EvsUsageFault]int
	faultActed         map[EvsUsageFault]int
	changed            chan struct{}
}

var _ evsservice.TransferMeterRecorder = (*EvsUsageRecorder)(nil)

// settings nil takes the defaults.
func NewEvsUsageRecorder(settings *EvsUsageRecorderSettings) *EvsUsageRecorder {
	if settings == nil {
		settings = DefaultEvsUsageRecorderSettings()
	}
	return &EvsUsageRecorder{settings: settings, idBatches: map[connect.Id]*EvsUsageBatch{}, faultRemaining: map[EvsUsageFault]int{},
		faultActed: map[EvsUsageFault]int{}, changed: make(chan struct{})}
}

// Wakes who waits on Changed. Called with the lock.
func (self *EvsUsageRecorder) changeWithLock() {
	close(self.changed)
	self.changed = make(chan struct{})
}

// Closed at the next thing recorded. Take it before reading what it guards.
func (self *EvsUsageRecorder) Changed() <-chan struct{} {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.changed
}

// Arms fault on evs's next count calls.
func (self *EvsUsageRecorder) Arm(fault EvsUsageFault, count int) error {
	switch fault {
	case EvsUsageFaultReportDown, EvsUsageFaultReportAnswerLost, EvsUsageFaultOverLimitDown:
	default:
		return fmt.Errorf("%w: %q", ErrEvsUsageArgs, fault)
	}
	if count < 0 {
		return fmt.Errorf("%w: %d calls", ErrEvsUsageArgs, count)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.faultRemaining[fault] = count
	return nil
}

// How many calls fault acted on.
func (self *EvsUsageRecorder) Acted(fault EvsUsageFault) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.faultActed[fault]
}

// Whether fault acts on this call, which uses up one of those armed.
func (self *EvsUsageRecorder) act(fault EvsUsageFault) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.faultRemaining[fault] == 0 {
		return false
	}
	self.faultRemaining[fault] -= 1
	self.faultActed[fault] += 1
	self.changeWithLock()
	return true
}

// ErrEvsUsageOverflow where the recorder was told more than it keeps, nil otherwise: a case that adds up what it
// recorded asks it first.
func (self *EvsUsageRecorder) Complete() error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.overflowed {
		return ErrEvsUsageOverflow
	}
	return nil
}

// evs's meter at each request's end (evsservice.TransferMeterRecorder).
func (self *EvsUsageRecorder) RecordTransfer(record *evsservice.TransferMeterRecord) {
	copied := *record
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.settings.KeptCount <= len(self.transfers) {
		self.overflowed = true
		return
	}
	self.transfers = append(self.transfers, &copied)
	self.changeWithLock()
}

// The requests that counted to networkId, the oldest first, copies.
func (self *EvsUsageRecorder) Transfers(networkId connect.Id) []*evsservice.TransferMeterRecord {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	records := []*evsservice.TransferMeterRecord{}
	for _, record := range self.transfers {
		if record.NetworkId == networkId {
			copied := *record
			records = append(records, &copied)
		}
	}
	return records
}

// The octets that crossed evs for networkId and count to its balance: every request's but a re-seed's (§11.13).
func (self *EvsUsageRecorder) TransferByteCount(networkId connect.Id) int64 {
	total := int64(0)
	for _, record := range self.Transfers(networkId) {
		if !record.Reseed {
			total += record.ByteCount()
		}
	}
	return total
}

// Every batch evs sent, in the order first sent, copies.
func (self *EvsUsageRecorder) Batches() []*EvsUsageBatch {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	batches := make([]*EvsUsageBatch, len(self.batches))
	for i, batch := range self.batches {
		copied := *batch
		batches[i] = &copied
	}
	return batches
}

// What evs reported of networkId in the batches the Quota took, each once: the octets to debit and what moved the
// stored count.
func (self *EvsUsageRecorder) Reported(networkId connect.Id) (transferByteCount int64, storedByteDelta int64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, batch := range self.batches {
		if !batch.Applied {
			continue
		}
		for _, event := range batch.Batch.Events {
			if event.NetworkId == networkId {
				transferByteCount += event.TransferByteCount
				storedByteDelta += event.StoredByteDelta
			}
		}
	}
	return transferByteCount, storedByteDelta
}

// How evs refuses networkId's payload-adding writes, as the newest list it read has it, nil where it names it not,
// and how many lists evs has read.
func (self *EvsUsageRecorder) StorageRefusal(networkId connect.Id) (*sidecar.QuotaRefusal, int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.overLimit == nil {
		return nil, self.overLimitReadCount
	}
	return self.overLimit.StorageNetworkIdRefusals[networkId], self.overLimitReadCount
}

// quota with evs's calls recorded, its readiness its own.
func (self *EvsUsageRecorder) Quota(quota sidecar.Quota) sidecar.Quota {
	return &evsUsageQuota{Quota: quota, recorder: self}
}

// A Quota with evs's calls to it recorded and its faults armed.
type evsUsageQuota struct {
	sidecar.Quota
	recorder *EvsUsageRecorder
}

// What evs's block waits on before it serves (evshost.HostDeps.Quota): the wrapped Quota's own answer.
func (self *evsUsageQuota) Ready() error {
	if readiness, ok := self.Quota.(interface{ Ready() error }); ok {
		return readiness.Ready()
	}
	return nil
}

// Records the batch and what became of it: refused before the Quota where the report is down, taken and answered with
// an error where the answer is lost.
func (self *evsUsageQuota) ReportUsage(ctx context.Context, batch *sidecar.UsageBatch) error {
	if batch == nil {
		return self.Quota.ReportUsage(ctx, batch)
	}
	sent := self.recorder.sent(batch)
	if sent == nil {
		return self.Quota.ReportUsage(ctx, batch)
	}
	if self.recorder.act(EvsUsageFaultReportDown) {
		return ErrEvsUsageFault
	}
	err := self.Quota.ReportUsage(ctx, batch)
	lost := err == nil && self.recorder.act(EvsUsageFaultReportAnswerLost)
	self.recorder.answered(sent, err == nil, err == nil && !lost)
	if lost {
		return ErrEvsUsageFault
	}
	return err
}

// The Quota's newest list, kept as the one evs acts on.
func (self *evsUsageQuota) OverLimit(ctx context.Context) (*sidecar.QuotaOverLimit, error) {
	if self.recorder.act(EvsUsageFaultOverLimitDown) {
		return nil, ErrEvsUsageFault
	}
	overLimit, err := self.Quota.OverLimit(ctx)
	if err == nil {
		self.recorder.stateLock.Lock()
		defer self.recorder.stateLock.Unlock()
		self.recorder.overLimit = overLimit
		self.recorder.overLimitReadCount += 1
		self.recorder.changeWithLock()
	}
	return overLimit, err
}

// The batch's record, its send counted; nil past what the recorder keeps.
func (self *EvsUsageRecorder) sent(batch *sidecar.UsageBatch) *EvsUsageBatch {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	recorded, ok := self.idBatches[batch.BatchId]
	if !ok {
		if self.settings.KeptCount <= len(self.batches) {
			self.overflowed = true
			return nil
		}
		copied := *batch
		copied.Events = make([]*sidecar.UsageEvent, len(batch.Events))
		for i, event := range batch.Events {
			eventCopied := *event
			copied.Events[i] = &eventCopied
		}
		recorded = &EvsUsageBatch{Batch: &copied}
		self.idBatches[batch.BatchId] = recorded
		self.batches = append(self.batches, recorded)
	}
	recorded.SendCount += 1
	return recorded
}

// Adds one send's end to the batch's record.
func (self *EvsUsageRecorder) answered(batch *EvsUsageBatch, applied bool, answered bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	batch.Applied = batch.Applied || applied
	batch.Answered = batch.Answered || answered
	self.changeWithLock()
}
