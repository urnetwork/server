package work

// The crypto payment rail's tasks (mmm/ZCASH-CONTRACT.md §3.8): a
// scan chain and an address refill chain per scanned coin (Zcash, Monero),
// and the hourly unlink job. Thin shells: the work is in
// controller/crypto_pay_scan.go.
//
// A coin's chains always run: the kill switch gates selling only, and payments
// to invoices already handed out must still be seen and credited (mmm/ZCASH-CONTRACT.md
// §3.13.1). Startup schedules both chains of every scanned coin, and every run
// schedules its successor: after the scan interval (the refill's minute) when
// the coin's daemon is configured, and with a doubling backoff up to
// cryptoPayIdleMaxDelay while it is not (no vault file, or an unreadable
// one), so a vault fix is picked up within minutes without a restart. A
// coin's RunOnce key holds one row per chain, so two scans of one coin never
// overlap.

import (
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// A scan or a refill is abandoned after this long.
const cryptoPayTaskMaxTime = 10 * time.Minute

// The pool is topped up this often.
const cryptoAddressRefillInterval = 1 * time.Minute

// The unlink job runs this often: it unlinks a payment whose client showed the
// refund code once it is final (one the scanner did not unlink in the scan
// that marked it final, and every USDC and Solana Pay payment), and any other
// payment 30 days after its credit (controller.RunCryptoPaymentUnlink).
const cryptoPaymentUnlinkInterval = 1 * time.Hour

// A taskworker that starts runs the unlink job this soon, whenever the
// pending run was due: the first run of a build that unlinks once final
// clears the links an older build's credits kept of final payments whose
// refund code was shown.
const cryptoPaymentUnlinkStartDelay = 1 * time.Minute

// The longest a chain waits while its coin's daemon is not configured.
const cryptoPayIdleMaxDelay = 10 * time.Minute

// cryptoPayIdleDelay is the wait after the idle-th run in a row that found no
// daemon configured: the chain's interval, doubled per idle run, at most
// cryptoPayIdleMaxDelay.
func cryptoPayIdleDelay(interval time.Duration, idle int) time.Duration {
	delay := interval
	for i := 0; i < idle && delay < cryptoPayIdleMaxDelay; i += 1 {
		delay *= 2
	}
	return min(delay, cryptoPayIdleMaxDelay)
}

type CryptoPaymentScanArgs struct {
	Asset string `json:"asset"`
	// the runs in a row that found the coin's daemon not configured
	Idle int `json:"idle,omitempty"`
}

type CryptoPaymentScanResult = controller.CryptoPaymentScanResult

// ScheduleCryptoPaymentScans starts the scan and refill chains of every
// scanned coin.
func ScheduleCryptoPaymentScans(clientSession *session.ClientSession, tx server.PgTx) {
	now := server.NowUtc()
	for _, asset := range controller.CryptoScannedAssets() {
		scheduleCryptoPaymentScan(clientSession, tx, &CryptoPaymentScanArgs{Asset: asset}, now)
		scheduleCryptoAddressRefill(clientSession, tx, &CryptoAddressRefillArgs{Asset: asset}, now)
	}
}

func scheduleCryptoPaymentScan(clientSession *session.ClientSession, tx server.PgTx, args *CryptoPaymentScanArgs, runAt time.Time) {
	task.ScheduleTaskInTx(
		tx,
		CryptoPaymentScan,
		args,
		clientSession,
		task.RunOnce("crypto_scan_"+args.Asset),
		task.RunAt(runAt),
		task.MaxTime(cryptoPayTaskMaxTime),
	)
}

// CryptoPaymentScan is one scan of a coin.
func CryptoPaymentScan(
	args *CryptoPaymentScanArgs,
	clientSession *session.ClientSession,
) (*CryptoPaymentScanResult, error) {
	return controller.RunCryptoPaymentScan(clientSession, args.Asset)
}

// CryptoPaymentScanPost schedules the next scan: after the scan interval, or
// later while the coin's daemon is not configured.
func CryptoPaymentScanPost(
	args *CryptoPaymentScanArgs,
	result *CryptoPaymentScanResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	next := &CryptoPaymentScanArgs{Asset: args.Asset}
	delay := controller.CryptoPaymentScanIntervalFor(args.Asset)
	if result == nil || !result.Configured {
		next.Idle = args.Idle + 1
		delay = cryptoPayIdleDelay(delay, next.Idle)
	}
	scheduleCryptoPaymentScan(clientSession, tx, next, server.NowUtc().Add(delay))
	return nil
}

type CryptoAddressRefillArgs struct {
	Asset string `json:"asset"`
	// the runs in a row that found the coin's daemon not configured
	Idle int `json:"idle,omitempty"`
}

type CryptoAddressRefillResult = controller.CryptoAddressRefillResult

func scheduleCryptoAddressRefill(clientSession *session.ClientSession, tx server.PgTx, args *CryptoAddressRefillArgs, runAt time.Time) {
	task.ScheduleTaskInTx(
		tx,
		CryptoAddressRefill,
		args,
		clientSession,
		task.RunOnce("crypto_address_refill_"+args.Asset),
		task.RunAt(runAt),
		task.MaxTime(cryptoPayTaskMaxTime),
	)
}

// CryptoAddressRefill keeps a coin's address pool at its target.
func CryptoAddressRefill(
	args *CryptoAddressRefillArgs,
	clientSession *session.ClientSession,
) (*CryptoAddressRefillResult, error) {
	return controller.RunCryptoAddressRefill(clientSession, args.Asset)
}

// CryptoAddressRefillPost schedules the next refill: after a minute, or later
// while the coin's daemon is not configured.
func CryptoAddressRefillPost(
	args *CryptoAddressRefillArgs,
	result *CryptoAddressRefillResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	next := &CryptoAddressRefillArgs{Asset: args.Asset}
	delay := cryptoAddressRefillInterval
	if result == nil || !result.Configured {
		next.Idle = args.Idle + 1
		delay = cryptoPayIdleDelay(delay, next.Idle)
	}
	scheduleCryptoAddressRefill(clientSession, tx, next, server.NowUtc().Add(delay))
	return nil
}

type CryptoPaymentUnlinkArgs struct{}

type CryptoPaymentUnlinkResult = controller.CryptoPaymentUnlinkResult

// ScheduleCryptoPaymentUnlink starts the unlink job at a taskworker's start,
// a minute on: a run already pending later is brought forward (a RunOnce
// task keeps the earlier time). It runs whatever coins are on: paid invoices
// outlive a kill switch.
//
// The job runs as CryptoPaymentUnlinkFinal, under a RunOnce key of its own,
// which a build before the unlink once final does not know, so a worker of
// such a build still polling during a deploy never takes the first run and
// pushes it back a day (F10 of the second review). Such a build's own
// crypto_payment_unlink task ends at its next run here
// (CryptoPaymentUnlinkPost).
func ScheduleCryptoPaymentUnlink(clientSession *session.ClientSession, tx server.PgTx) {
	scheduleCryptoPaymentUnlink(clientSession, tx, server.NowUtc().Add(cryptoPaymentUnlinkStartDelay))
}

// The unlink job's RunOnce key.
const cryptoPaymentUnlinkRunOnceKey = "crypto_payment_unlink_final"

func scheduleCryptoPaymentUnlink(clientSession *session.ClientSession, tx server.PgTx, runAt time.Time) {
	task.ScheduleTaskInTx(
		tx,
		CryptoPaymentUnlinkFinal,
		&CryptoPaymentUnlinkArgs{},
		clientSession,
		task.RunOnce(cryptoPaymentUnlinkRunOnceKey),
		task.RunAt(runAt),
		task.MaxTime(cryptoPayTaskMaxTime),
	)
}

// CryptoPaymentUnlink is the unlink job as a build before the unlink once
// final scheduled it (crypto_payment_unlink): a pending one still runs here
// (controller.RunCryptoPaymentUnlink), and its post hands the job to
// CryptoPaymentUnlinkFinal.
func CryptoPaymentUnlink(
	args *CryptoPaymentUnlinkArgs,
	clientSession *session.ClientSession,
) (*CryptoPaymentUnlinkResult, error) {
	return controller.RunCryptoPaymentUnlink(clientSession)
}

// The post of a task an older build scheduled (crypto_payment_unlink): it
// hands the job to CryptoPaymentUnlinkFinal, and its own key ends here.
func CryptoPaymentUnlinkPost(
	args *CryptoPaymentUnlinkArgs,
	result *CryptoPaymentUnlinkResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	scheduleCryptoPaymentUnlink(clientSession, tx, server.NowUtc().Add(cryptoPaymentUnlinkInterval))
	return nil
}

// CryptoPaymentUnlinkFinal is the unlink job (controller.RunCryptoPaymentUnlink),
// under its own name and RunOnce key (ScheduleCryptoPaymentUnlink).
func CryptoPaymentUnlinkFinal(
	args *CryptoPaymentUnlinkArgs,
	clientSession *session.ClientSession,
) (*CryptoPaymentUnlinkResult, error) {
	return controller.RunCryptoPaymentUnlink(clientSession)
}

func CryptoPaymentUnlinkFinalPost(
	args *CryptoPaymentUnlinkArgs,
	result *CryptoPaymentUnlinkResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	scheduleCryptoPaymentUnlink(clientSession, tx, server.NowUtc().Add(cryptoPaymentUnlinkInterval))
	return nil
}
