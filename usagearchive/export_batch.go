package usagearchive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"
)

// The bounds of an export's batches. A week leaf is read in batches of rows in
// contract_id order, each in a REPEATABLE READ READ ONLY transaction of its
// own, so no snapshot the export holds outlives a batch, and none is held
// between batches.
//
// On 2026-11-30 the export read the week of 2026-10-05 (201M rows) in one
// snapshot, its figures and then its COPY. The snapshot held Main's vacuum
// horizon for 1h16m while all ten autovacuum workers were busy: tuples
// returned rose from 2 to 19 million/s and the api's mean from about 40 to
// 326 ms, and fell back within five minutes of the COPY's cancel.
type ExportBatchSettings struct {
	// rows a batch reads at first and at most
	MaxRows int
	// rows a batch reads at least once it shrinks
	MinRows int
	// the time a batch is sized toward: the next batch halves after a batch
	// over it, and grows by half after one under a quarter of it
	Target time.Duration
	// a batch over Slow means Main reads slowly: the export pauses
	// SlowPause, holding no transaction, before its next, smaller batch
	Slow      time.Duration
	SlowPause time.Duration
	// what PostgreSQL enforces on each batch's transaction: a statement past
	// StatementTimeout is canceled and a lock wait past LockTimeout fails; a
	// transaction idle past IdleTimeout, or open past TransactionTimeout
	// (PostgreSQL 17 and later), ends its session. Each fails the export,
	// which keeps the parts it finished before the batch.
	StatementTimeout   time.Duration
	LockTimeout        time.Duration
	IdleTimeout        time.Duration
	TransactionTimeout time.Duration
	// a part (export_parts.go) closes at the first batch boundary at which it
	// holds at least this many rows, and the next batch starts the next part.
	// A part is what a run keeps when it stops: at its deadline the part in
	// progress closes too, but a stop inside a batch (a cancel, a crash, a
	// failed batch) loses the part in progress. Non-positive: a part closes
	// only at the week's end or the run's deadline.
	PartRows int64
	// the statements the exporter counts a week's rows in, each over an equal
	// slice of the week's contract ids (countWeekRows); non-positive is one
	CountSlices int
}

// Batches of at most 2M rows, sized toward 30 s; a batch over 2 minutes
// pauses the export for 10; PostgreSQL ends a batch's statement at 4 minutes
// and its transaction at 5. Parts of 20M rows, about 7 minutes of a run at
// the 50k rows/s of 2026-12-19, so a stop inside a batch costs at most that
// much, and the week of 2026-11-16 (882M rows) is about 45 files. A week is
// counted an hour of its ids at a time.
func DefaultExportBatchSettings() *ExportBatchSettings {
	return &ExportBatchSettings{
		MaxRows:            2_000_000,
		MinRows:            10_000,
		Target:             30 * time.Second,
		Slow:               2 * time.Minute,
		SlowPause:          10 * time.Minute,
		StatementTimeout:   4 * time.Minute,
		LockTimeout:        30 * time.Second,
		IdleTimeout:        1 * time.Minute,
		TransactionTimeout: 5 * time.Minute,
		PartRows:           20_000_000,
		CountSlices:        168,
	}
}

// The export stopped at a batch boundary at its deadline. It keeps the parts
// it finished (ExportStopped).
var ErrExportDeadline = errors.New("the export reached its deadline")

// An export that stopped at its deadline, and what it keeps: the week's parts
// finished so far, the part in progress closed at the stop included. The next
// export of the week resumes after them. It wraps ErrExportDeadline.
type ExportStopped struct {
	Leaf string
	// the parts kept, of every run, and of this run
	Parts        int
	PartsThisRun int
	// the rows the parts kept hold, and where the next part reads from
	Rows           int64
	NextContractId string
	err            error
}

func (self *ExportStopped) Error() string {
	return fmt.Sprintf("%s; %d parts of the week (%d rows, %d parts from this run) are kept, and the next run reads on from %s", self.err, self.Parts, self.Rows, self.PartsThisRun, self.NextContractId)
}

func (self *ExportStopped) Unwrap() error {
	return self.err
}

func (self *ExportSettings) now() time.Time {
	if self.Clock == nil {
		return time.Now()
	}
	return self.Clock()
}

func (self *ExportSettings) batch() *ExportBatchSettings {
	if self.Batch == nil {
		return DefaultExportBatchSettings()
	}
	return self.Batch
}

func (self *ExportSettings) logf(format string, args ...any) {
	if self.Logf != nil {
		self.Logf(format, args...)
	}
}

func (self *ExportSettings) sleep(ctx context.Context, d time.Duration) error {
	if self.Sleep != nil {
		return self.Sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Whether the deadline leaves no time for a wait of d from now.
func (self *ExportSettings) pastDeadline(now time.Time, d time.Duration) bool {
	return !self.Deadline.IsZero() && !now.Add(d).Before(self.Deadline)
}

// The statements that bound a batch's transaction, after the session
// settings its rows print under.
func exportBatchSessionSql(settings *ExportBatchSettings) []string {
	return append(SessionSettingsSql(),
		fmt.Sprintf(`SET LOCAL statement_timeout = %d`, settings.StatementTimeout.Milliseconds()),
		fmt.Sprintf(`SET LOCAL lock_timeout = %d`, settings.LockTimeout.Milliseconds()),
		fmt.Sprintf(`SET LOCAL idle_in_transaction_session_timeout = %d`, settings.IdleTimeout.Milliseconds()),
		// a server before PostgreSQL 17 has no transaction_timeout
		fmt.Sprintf(`SELECT set_config('transaction_timeout', '%d', true) WHERE current_setting('transaction_timeout', true) IS NOT NULL`, settings.TransactionTimeout.Milliseconds()),
		// the rows' digests are short expressions over many rows; compiling
		// them costs more than it saves
		`SET LOCAL jit = off`,
	)
}

// One batch's figures as PostgreSQL read them in the batch's snapshot.
type exportBatch struct {
	from          string
	to            string
	last          bool
	snapshotTime  string
	rows          int64
	nullCloseRows int64
	minContractId string
	maxContractId string
	minCloseTime  string
	maxCloseTime  string
	rowDigest     string
}

// Reads the batch of at most size rows from from on, in a transaction of its
// own: where the batch ends, its figures, and its COPY into stream, which
// must agree with the figures line for line. The last batch ends at the
// week's upper bound.
func exportWeekBatch(ctx context.Context, conn *pgx.Conn, table string, from string, upper string, size int, settings *ExportBatchSettings, stream io.Writer) (*exportBatch, error) {
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	// read only, so a rollback ends it
	defer tx.Rollback(context.WithoutCancel(ctx))
	for _, statement := range exportBatchSessionSql(settings) {
		if _, err := tx.Exec(ctx, statement); err != nil {
			return nil, err
		}
	}
	batch := &exportBatch{from: from}
	if err := tx.QueryRow(ctx, `SELECT (now() AT TIME ZONE 'UTC')::text`).Scan(&batch.snapshotTime); err != nil {
		return nil, err
	}
	err = tx.QueryRow(ctx, BatchNextSql(table, from), size).Scan(&batch.to)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		batch.to = upper
		batch.last = true
	case err != nil:
		return nil, err
	case !contractIdPattern.MatchString(batch.to) || batch.to <= from || upper < batch.to:
		return nil, fmt.Errorf("the batch from %s ends at %q, outside the week", from, batch.to)
	}
	if err := tx.QueryRow(ctx, StatsRangeSql(table, from, batch.to)).Scan(
		&batch.rows, &batch.nullCloseRows,
		&batch.minContractId, &batch.maxContractId,
		&batch.minCloseTime, &batch.maxCloseTime,
		&batch.rowDigest,
	); err != nil {
		return nil, err
	}
	figures := &streamFigures{}
	if _, err := tx.Conn().PgConn().CopyTo(ctx, io.MultiWriter(stream, figures), CopyOutRangeSql(table, from, batch.to)); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	if err := figures.Close(); err != nil {
		return nil, fmt.Errorf("the batch from %s: %w", from, err)
	}
	switch {
	case figures.Rows != batch.rows || figures.NullCloseRows != batch.nullCloseRows:
		return nil, fmt.Errorf("the batch from %s streamed %d rows (%d without a close time), PostgreSQL counted %d (%d)", from, figures.Rows, figures.NullCloseRows, batch.rows, batch.nullCloseRows)
	case figures.MinContractId != batch.minContractId || figures.MaxContractId != batch.maxContractId:
		return nil, fmt.Errorf("the batch from %s streamed ids [%s, %s], PostgreSQL read [%s, %s]", from, figures.MinContractId, figures.MaxContractId, batch.minContractId, batch.maxContractId)
	case figures.Digest() != batch.rowDigest:
		return nil, fmt.Errorf("the batch from %s streamed row digest %s, PostgreSQL computed %s", from, figures.Digest(), batch.rowDigest)
	}
	return batch, nil
}

// The week's figures: its batches' summed.
type exportTotals struct {
	snapshotTime  string
	rows          int64
	nullCloseRows int64
	minContractId string
	maxContractId string
	minCloseTime  time.Time
	maxCloseTime  time.Time
	minCloseText  string
	maxCloseText  string
	digest        big.Int
}

// PostgreSQL's text of a timestamp without time zone, under the session
// settings.
const closeTimeTextLayout = "2006-01-02 15:04:05.999999999"

func (self *exportTotals) add(batch *exportBatch) error {
	if self.snapshotTime == "" {
		self.snapshotTime = batch.snapshotTime
	}
	digest, ok := new(big.Int).SetString(batch.rowDigest, 10)
	if !ok {
		return fmt.Errorf("the batch from %s has row digest %q, not an integer", batch.from, batch.rowDigest)
	}
	self.digest.Add(&self.digest, digest)
	if batch.rows == 0 {
		return nil
	}
	self.rows += batch.rows
	self.nullCloseRows += batch.nullCloseRows
	if self.minContractId == "" {
		self.minContractId = batch.minContractId
	}
	self.maxContractId = batch.maxContractId
	for _, text := range []string{batch.minCloseTime, batch.maxCloseTime} {
		if text == "" {
			continue
		}
		at, err := time.Parse(closeTimeTextLayout, text)
		if err != nil {
			return fmt.Errorf("the batch from %s has close time %q: %w", batch.from, text, err)
		}
		if self.minCloseText == "" || at.Before(self.minCloseTime) {
			self.minCloseTime, self.minCloseText = at, text
		}
		if self.maxCloseText == "" || self.maxCloseTime.Before(at) {
			self.maxCloseTime, self.maxCloseText = at, text
		}
	}
	return nil
}

// Reads the week's batches into parts, from where progress ends to the week's
// upper bound, pacing the batches by settings, and records each part in
// progress as it closes (export_parts.go). Between batches it holds no
// transaction. It stops with ExportStopped (ErrExportDeadline) at the first
// batch boundary at or past the deadline, or when a pause would run past it,
// keeping the part in progress. Any other error loses the part in progress
// and keeps the ones before it.
func exportWeekBatches(ctx context.Context, leaf WeekLeaf, settings *ExportSettings, progress *exportProgress, read exportBatchReader) error {
	bounds := settings.batch()
	partsBefore := len(progress.Parts)
	rows := int64(0)
	size := max(1, bounds.MaxRows)
	from := progress.NextContractId
	var part *exportPartWriter
	defer func() {
		if part != nil {
			part.abort()
		}
	}()
	// closes the part in progress, if any, and records it
	closePart := func() error {
		if part == nil {
			return nil
		}
		closing := part
		part = nil
		finished, err := closing.finish(settings)
		if err != nil {
			return err
		}
		return progress.record(finished, leaf, settings)
	}
	stopped := func(err error) error {
		if err := closePart(); err != nil {
			return err
		}
		return &ExportStopped{
			Leaf:           leaf.Leaf,
			Parts:          len(progress.Parts),
			PartsThisRun:   len(progress.Parts) - partsBefore,
			Rows:           progress.rows(),
			NextContractId: progress.NextContractId,
			err:            err,
		}
	}
	for index := 1; ; index++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		start := settings.now()
		if settings.pastDeadline(start, 0) {
			return stopped(fmt.Errorf("%w (%s) before batch %d from %s: %d rows read", ErrExportDeadline, settings.Deadline.UTC().Format(time.RFC3339), index, from, rows))
		}
		if part == nil {
			var err error
			if part, err = newExportPartWriter(settings, progress); err != nil {
				return err
			}
		}
		batch, err := read(ctx, from, size, part.stream)
		if err != nil {
			return fmt.Errorf("batch %d from %s (%d rows): %w", index, from, size, err)
		}
		if err := part.add(batch); err != nil {
			return err
		}
		rows += batch.rows
		if settings.AfterBatch != nil {
			if err := settings.AfterBatch(index, batch.rows); err != nil {
				return err
			}
		}
		if batch.last {
			return closePart()
		}
		from = batch.to
		elapsed := settings.now().Sub(start)
		slow := bounds.Slow < elapsed
		if slow || bounds.Target < elapsed {
			size = size / 2
		} else if elapsed < bounds.Target/4 {
			size = size + max(1, size/2)
		}
		size = max(max(1, bounds.MinRows), min(bounds.MaxRows, size))
		if index%50 == 0 {
			settings.logf("%s: batch %d read, %d rows so far; the next %d rows from %s\n", leaf.Leaf, index, rows, size, from)
		}
		if 0 < bounds.PartRows && bounds.PartRows <= part.totals.rows {
			if err := closePart(); err != nil {
				return err
			}
		}
		if slow {
			if settings.pastDeadline(settings.now(), bounds.SlowPause) {
				return stopped(fmt.Errorf("%w (%s): batch %d took %s, over %s, and a pause of %s would pass it; %d rows read", ErrExportDeadline, settings.Deadline.UTC().Format(time.RFC3339), index, elapsed.Round(time.Millisecond), bounds.Slow, bounds.SlowPause, rows))
			}
			settings.logf("%s: batch %d (%d rows) took %s, over %s: Main reads slowly; pausing %s with no transaction open, then %d rows from %s\n", leaf.Leaf, index, batch.rows, elapsed.Round(time.Millisecond), bounds.Slow, bounds.SlowPause, size, from)
			if err := settings.sleep(ctx, bounds.SlowPause); err != nil {
				return err
			}
		}
	}
}
