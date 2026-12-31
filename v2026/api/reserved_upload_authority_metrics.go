package api

// The SN25 validator authority this process's reserved upload lane holds, as
// gauges, so that a lapse pages weeks ahead and a runtime the lane refuses
// pages at once (sn EPOCH-CLOSE-AUTONOMY.md B1 and B6; the alerts are warp
// grafana/alerting/sn-validator-authority.yml):
//   - the validator's treasury production approval, which the admission loads
//     from the pinned validator config at start. Past its last native block
//     the lane refuses every validator upload and the validator stops
//     steering; the stopgap then keeps the validator's weights in reserve
//     mode, the safe default, until a renewed approval is installed on the
//     validator and every api process has restarted onto its pin. Each process
//     serves the window it loaded, so a process still on an old pin shows;
//   - the native runtime at the finalized head the admission last read, and
//     whether the admission admits it: the approved runtime or a successor the
//     signed config admits. One it refuses stops steering the same way until a
//     release that admits it is installed on the validator and the api.
//
// The admission reads both; this only copies them out on a scrape. A process
// whose lane has not started serves none of these (SnValidatorApiLaneOff reads
// that), and a lane off mainnet has no approval window.

import (
	"strconv"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urfoundation/sn/v2026/validator"
)

// Subtensor's target block time. The window's end is a block number; its time
// is estimated from the newest head the admission read, which over a window
// of months is off by minutes at most.
const reservedUploadNativeBlockSeconds = 12

var (
	reservedUploadApprovalUntilDesc = prometheus.NewDesc(
		"urnetwork_api_reserved_upload_approval_valid_through_timestamp_seconds",
		"When the SN25 validator's treasury production approval this process's reserved upload lane loaded lapses: the chain time of the newest finalized native head the admission read, plus 12 s for each block to the approval's last native block. Past it the lane refuses every validator upload and the validator stops steering (the stopgap keeps its weights in reserve mode) until a renewed approval is installed on the validator and every api process restarts onto its pin.",
		nil,
		nil,
	)
	reservedUploadApprovalBlockDesc = prometheus.NewDesc(
		"urnetwork_api_reserved_upload_approval_valid_through_native_block",
		"The last native block of the SN25 validator's treasury production approval this process's reserved upload lane loaded, as signed. After a renewal every api process should serve the new approval's.",
		nil,
		nil,
	)
	reservedUploadApprovalEpochDesc = prometheus.NewDesc(
		"urnetwork_api_reserved_upload_approval_valid_through_native_epoch",
		"The last native epoch of the SN25 validator's treasury production approval this process's reserved upload lane loaded, as signed.",
		nil,
		nil,
	)
	reservedUploadRuntimeAdmittedDesc = prometheus.NewDesc(
		"urnetwork_api_reserved_upload_native_runtime_admitted",
		"1 when the native runtime at the newest head this process's reserved upload admission judged is one it admits, the approved runtime or a successor the signed validator config admits; 0 when it refused it, unreviewed or not an admitted successor, which also stops the validator's steering until a release that admits it is installed on the validator and the api. Labeled with that runtime's spec and transaction version.",
		[]string{"spec_version", "transaction_version"},
		nil,
	)
)

// What the gauges read from a running lane.
type reservedUploadAuthority interface {
	ApprovalWindow() (validator.ValidatorUploadApprovalWindow, bool)
	NativeStatus() validator.ValidatorUploadNativeStatus
}

// Serves the lane last started in this process.
type reservedUploadAuthorityCollector struct {
	lane atomic.Pointer[reservedUploadLane]
	// the running lane's authority, nil when none runs; replaced in tests
	authority func() reservedUploadAuthority
}

var reservedUploadAuthorityMetrics = newReservedUploadAuthorityCollector()

func init() {
	prometheus.MustRegister(reservedUploadAuthorityMetrics)
}

func newReservedUploadAuthorityCollector() *reservedUploadAuthorityCollector {
	self := &reservedUploadAuthorityCollector{}
	self.authority = func() reservedUploadAuthority {
		lane := self.lane.Load()
		if lane == nil {
			return nil
		}
		running := lane.running.Load()
		if running == nil {
			return nil
		}
		return running
	}
	return self
}

// Serves this lane from now on.
func (self *reservedUploadAuthorityCollector) watch(lane *reservedUploadLane) {
	self.lane.Store(lane)
}

// Stops serving this lane, unless another has started since.
func (self *reservedUploadAuthorityCollector) forget(lane *reservedUploadLane) {
	self.lane.CompareAndSwap(lane, nil)
}

func (self *reservedUploadAuthorityCollector) Describe(descs chan<- *prometheus.Desc) {
	descs <- reservedUploadApprovalUntilDesc
	descs <- reservedUploadApprovalBlockDesc
	descs <- reservedUploadApprovalEpochDesc
	descs <- reservedUploadRuntimeAdmittedDesc
}

func (self *reservedUploadAuthorityCollector) Collect(metrics chan<- prometheus.Metric) {
	authority := self.authority()
	if authority == nil {
		return
	}
	status := authority.NativeStatus()
	if window, ok := authority.ApprovalWindow(); ok {
		metrics <- prometheus.MustNewConstMetric(reservedUploadApprovalBlockDesc, prometheus.GaugeValue, float64(window.ValidThroughNativeBlock))
		metrics <- prometheus.MustNewConstMetric(reservedUploadApprovalEpochDesc, prometheus.GaugeValue, float64(window.ValidThroughNativeEpoch))
		if until, ok := reservedUploadApprovalUntil(window, status); ok {
			metrics <- prometheus.MustNewConstMetric(reservedUploadApprovalUntilDesc, prometheus.GaugeValue, until)
		}
	}
	if !status.RuntimeObserved.IsZero() {
		admitted := 0.0
		if status.RuntimeAdmitted {
			admitted = 1
		}
		metrics <- prometheus.MustNewConstMetric(reservedUploadRuntimeAdmittedDesc, prometheus.GaugeValue, admitted,
			strconv.FormatUint(uint64(status.Runtime.SpecVersion), 10), strconv.FormatUint(uint64(status.Runtime.TransactionVersion), 10))
	}
}

// When the approval's last block is due, in Unix seconds: the head's chain
// time plus a block time for each block to it. A head past the window is
// never read, so once it has lapsed this is the time of the last head read
// inside it, in the past. None before the admission has read a head.
func reservedUploadApprovalUntil(window validator.ValidatorUploadApprovalWindow, status validator.ValidatorUploadNativeStatus) (float64, bool) {
	if status.HeadBlock == 0 || status.HeadTime.IsZero() {
		return 0, false
	}
	blocks := float64(window.ValidThroughNativeBlock) - float64(status.HeadBlock)
	return float64(status.HeadTime.UnixMilli())/1000 + blocks*reservedUploadNativeBlockSeconds, true
}
