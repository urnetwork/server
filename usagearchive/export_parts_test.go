package usagearchive

// The export in parts and its resume across runs (export_parts.go), over a
// synthetic week whose batches a reader serves as PostgreSQL's would
// (exportWeekBatch), with a clock the tests move: a week too big for one
// run's deadline finishes over two runs; a run stopped inside a part, a crash
// included, resumes after the last part it kept; a kept part or a progress
// file that changed sets the export aside and the week starts again; a copy
// with a part missing or changed never verifies; and a copy that is one file
// still verifies and reads as before.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

// A week of synthetic archive rows in contract id order, and the batches a
// run read from it.
type testPartsWeek struct {
	leaf  WeekLeaf
	ids   []string
	lines []string
	// each batch's from, in the order the runs read them
	reads []string
}

func newTestPartsWeek(t *testing.T, rows int) *testPartsWeek {
	week, ok := WeekOfLeaf("st_provider_usage_archive_w20260601")
	if !ok {
		t.Fatal("no week")
	}
	self := &testPartsWeek{
		leaf: WeekLeaf{
			Leaf:            "st_provider_usage_archive_w20260601",
			WeekStart:       week,
			LowerContractId: "018f0000-0000-0000-0000-000000000000",
			UpperContractId: "018fffff-ffff-0000-0000-000000000000",
		},
	}
	for i := range rows {
		id := fmt.Sprintf("018f0000-0000-7000-8000-%012d", i+1)
		closeTime := fmt.Sprintf("2026-06-0%d 10:00:0%d.5", 1+i%6, i%10)
		if i%4 == 1 {
			closeTime = `\N`
		}
		self.ids = append(self.ids, id)
		self.lines = append(self.lines, fmt.Sprintf("%s\tsettled\t%s\t{\"byte_count\": %d, \"note\": \"a\\\\\\\\b\"}", id, closeTime, i+1))
	}
	return self
}

// The batch of at most size rows from from on, as exportWeekBatch reads it:
// it ends at the id of the row after it, or at the week's upper bound when no
// row follows.
func (self *testPartsWeek) read(ctx context.Context, from string, size int, stream io.Writer) (*exportBatch, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	self.reads = append(self.reads, from)
	start := sort.SearchStrings(self.ids, from)
	end := min(len(self.ids), start+size)
	batch := &exportBatch{from: from, snapshotTime: fmt.Sprintf("2026-06-20 01:00:%02d", len(self.reads)%60)}
	if end < len(self.ids) {
		batch.to = self.ids[end]
	} else {
		batch.to = self.leaf.UpperContractId
		batch.last = true
	}
	var digest digestSum
	for _, line := range self.lines[start:end] {
		if _, err := stream.Write([]byte(line + "\n")); err != nil {
			return nil, err
		}
		fields := strings.Split(line, "\t")
		if batch.rows == 0 {
			batch.minContractId = fields[0]
		}
		batch.maxContractId = fields[0]
		batch.rows++
		if fields[2] == `\N` {
			batch.nullCloseRows++
		} else {
			if batch.minCloseTime == "" || fields[2] < batch.minCloseTime {
				batch.minCloseTime = fields[2]
			}
			if batch.maxCloseTime < fields[2] {
				batch.maxCloseTime = fields[2]
			}
		}
		digest.Add(LineDigest([]byte(line)))
	}
	batch.rowDigest = digest.String()
	return batch, nil
}

// The week's COPY stream.
func (self *testPartsWeek) stream() string {
	return strings.Join(self.lines, "\n") + "\n"
}

func (self *testPartsWeek) digest() string {
	var digest digestSum
	for _, line := range self.lines {
		digest.Add(LineDigest([]byte(line)))
	}
	return digest.String()
}

// A run's settings: batches of batchRows rows, parts of partRows, each batch
// an hour on the clock, and a deadline the given batches from the run's
// start (none when zero).
func testPartsSettings(dir string, now *time.Time, batchRows int, partRows int64, deadlineBatches int) *ExportSettings {
	settings := &ExportSettings{
		Dir:   dir,
		Host:  "test",
		Clock: func() time.Time { return *now },
		Batch: &ExportBatchSettings{
			MaxRows:   batchRows,
			MinRows:   1,
			Target:    time.Hour,
			Slow:      2 * time.Hour,
			SlowPause: 10 * time.Minute,
			PartRows:  partRows,
		},
		AfterBatch: func(batch int, rows int64) error {
			*now = now.Add(time.Hour)
			return nil
		},
	}
	if 0 < deadlineBatches {
		settings.Deadline = now.Add(time.Duration(deadlineBatches) * time.Hour)
	}
	return settings
}

func testPartsStart() *time.Time {
	now := time.Date(2026, 6, 30, 1, 0, 0, 0, time.UTC)
	return &now
}

// The names in dir.
func testPartsDir(t *testing.T, dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// The one unfinished export's progress file in dir.
func testPartsProgressPath(t *testing.T, dir string) string {
	paths, err := filepath.Glob(filepath.Join(dir, "*"+progressSuffix))
	if err != nil || len(paths) != 1 {
		t.Fatalf("progress files %v, %v", paths, err)
	}
	return paths[0]
}

// The stored copy, decoded: what a restore loads.
func testPartsStoredStream(t *testing.T, dir string, manifest *Manifest) string {
	stored, err := openStoredCopy(dir, manifest)
	if err != nil {
		t.Fatal(err)
	}
	defer stored.Close()
	decoder, err := zstd.NewReader(stored)
	if err != nil {
		t.Fatal(err)
	}
	defer decoder.Close()
	data, err := io.ReadAll(decoder)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The manifest verifies from storage and holds exactly the week: its figures,
// its stream, and its file hash, the parts' concatenation's.
func testPartsVerifyWeek(t *testing.T, dir string, week *testPartsWeek, manifest *Manifest) {
	t.Helper()
	manifestPath := filepath.Join(dir, ManifestPathOf(manifest.File))
	reread, err := VerifyManifest(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if reread.Format != PartsManifestFormat || reread.Rows != int64(len(week.lines)) || reread.RowDigest != week.digest() || reread.VerifiedTime == "" {
		t.Fatalf("the manifest has format %s, %d rows, digest %s, verified %q; the week %d rows, digest %s", reread.Format, reread.Rows, reread.RowDigest, reread.VerifiedTime, len(week.lines), week.digest())
	}
	if reread.MinContractId != week.ids[0] || reread.MaxContractId != week.ids[len(week.ids)-1] {
		t.Fatalf("the manifest spans [%s, %s]", reread.MinContractId, reread.MaxContractId)
	}
	if got := testPartsStoredStream(t, dir, reread); got != week.stream() {
		t.Fatalf("the stored copy reads %q, not the week %q", got, week.stream())
	}
	concatenated := sha256.New()
	for _, part := range reread.Parts {
		data, err := os.ReadFile(filepath.Join(dir, part.File))
		if err != nil {
			t.Fatal(err)
		}
		concatenated.Write(data)
	}
	if got := hex.EncodeToString(concatenated.Sum(nil)); got != reread.FileSha256 {
		t.Fatalf("the parts concatenated hash %s, the manifest %s", got, reread.FileSha256)
	}
	copySum := sha256.Sum256([]byte(week.stream()))
	if hex.EncodeToString(copySum[:]) != reread.CopySha256 {
		t.Fatal("the manifest's COPY hash is not the week's stream's")
	}
}

// The root cause of the stall from 2026-12-21: a run that reached its
// deadline inside a week kept nothing, so the next run read the week from its
// first batch again, and a week bigger than one run's deadline (the week of
// 2026-11-16, 882M rows, at most about 55k rows/s in 210 minutes) could never
// finish. Here each run has the time of two batches and the week needs three:
// the first run keeps its two batches as a part, the second reads only the
// third, and the week verifies as one copy.
func TestExportWeekInPartsFinishesOverTwoRuns(t *testing.T) {
	week := newTestPartsWeek(t, 6)
	dir := t.TempDir()
	now := testPartsStart()

	_, err := exportWeek(t.Context(), week.leaf, testPartsSettings(dir, now, 2, 0, 2), week.read)
	var stopped *ExportStopped
	if !errors.As(err, &stopped) || !errors.Is(err, ErrExportDeadline) {
		t.Fatalf("the first run ended with %v, not at its deadline", err)
	}
	if stopped.Parts != 1 || stopped.PartsThisRun != 1 || stopped.Rows != 4 || stopped.NextContractId != week.ids[4] {
		t.Fatalf("the first run kept %+v", stopped)
	}
	if manifests, err := ListManifests(dir); err != nil || len(manifests) != 0 {
		t.Fatalf("a week cut by the deadline has manifests %v, %v", manifests, err)
	}

	manifest, err := exportWeek(t.Context(), week.leaf, testPartsSettings(dir, now, 2, 0, 2), week.read)
	if err != nil {
		t.Fatal(err)
	}
	// the second run read only the third batch
	if !slices.Equal(week.reads, []string{week.leaf.LowerContractId, week.ids[2], week.ids[4]}) {
		t.Fatalf("the runs read the batches from %v", week.reads)
	}
	if len(manifest.Parts) != 2 || manifest.Parts[0].Rows != 4 || manifest.Parts[1].Rows != 2 || manifest.Parts[0].ToContractId != week.ids[4] || manifest.Parts[1].ToContractId != week.leaf.UpperContractId {
		t.Fatalf("the copy's parts are %+v", manifest.Parts)
	}
	testPartsVerifyWeek(t, dir, week, manifest)
	name := strings.TrimSuffix(manifest.File, copySuffix)
	if got := testPartsDir(t, dir); !slices.Equal(got, []string{name + manifestSuffix, partFileName(name, 1), partFileName(name, 2)}) {
		t.Fatalf("the directory holds %v", got)
	}
}

// Parts close at PartRows rows on batch boundaries, and the parts in order are
// the week's copy.
func TestExportWeekInPartsClosesPartsAtPartRows(t *testing.T) {
	week := newTestPartsWeek(t, 7)
	dir := t.TempDir()
	manifest, err := exportWeek(t.Context(), week.leaf, testPartsSettings(dir, testPartsStart(), 1, 2, 0), week.read)
	if err != nil {
		t.Fatal(err)
	}
	rows := []int64{}
	for _, part := range manifest.Parts {
		rows = append(rows, part.Rows)
	}
	if !slices.Equal(rows, []int64{2, 2, 2, 1}) {
		t.Fatalf("parts of %v rows", rows)
	}
	testPartsVerifyWeek(t, dir, week, manifest)
}

// A run stopped inside a part, by a failure or by a crash that removed
// nothing, keeps the parts before it: the next run removes what the stopped
// one left of the part (a .partial, or a part file the progress file does not
// name), reads on from the last kept part, and the week verifies.
func TestExportWeekInPartsResumesAfterACrashInsideAPart(t *testing.T) {
	week := newTestPartsWeek(t, 6)
	dir := t.TempDir()
	now := testPartsStart()
	settings := testPartsSettings(dir, now, 1, 2, 0)
	settings.AfterBatch = func(batch int, rows int64) error {
		*now = now.Add(time.Hour)
		if batch == 3 {
			return errors.New("the run stops inside its second part")
		}
		return nil
	}
	if _, err := exportWeek(t.Context(), week.leaf, settings, week.read); err == nil || errors.Is(err, ErrExportDeadline) {
		t.Fatalf("the first run ended with %v", err)
	}
	progressPath := testPartsProgressPath(t, dir)
	name := strings.TrimSuffix(filepath.Base(progressPath), progressSuffix)
	if got := testPartsDir(t, dir); !slices.Equal(got, []string{partFileName(name, 1), name + progressSuffix}) {
		t.Fatalf("the stopped run left %v", got)
	}
	// what a crash leaves: the part in progress, before and after its rename,
	// and a later part's file
	for _, stray := range []string{partFileName(name, 2) + partialSuffix, partFileName(name, 2), partFileName(name, 3)} {
		if err := os.WriteFile(filepath.Join(dir, stray), []byte("left by a crash"), 0o640); err != nil {
			t.Fatal(err)
		}
	}

	week.reads = nil
	manifest, err := exportWeek(t.Context(), week.leaf, testPartsSettings(dir, now, 1, 2, 0), week.read)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(week.reads, week.ids[2:]) {
		t.Fatalf("the second run read the batches from %v", week.reads)
	}
	if manifest.File != name+copySuffix || len(manifest.Parts) != 3 {
		t.Fatalf("the copy %s has %d parts", manifest.File, len(manifest.Parts))
	}
	testPartsVerifyWeek(t, dir, week, manifest)
	if got := testPartsDir(t, dir); !slices.Equal(got, []string{name + manifestSuffix, partFileName(name, 1), partFileName(name, 2), partFileName(name, 3)}) {
		t.Fatalf("the directory holds %v", got)
	}
}

// A crash inside the first part leaves the export's progress file with no
// part, and the part's .partial: the next run resumes the same export from
// the week's first batch.
func TestExportWeekInPartsResumesAfterACrashInsideItsFirstPart(t *testing.T) {
	week := newTestPartsWeek(t, 3)
	dir := t.TempDir()
	now := testPartsStart()
	settings := testPartsSettings(dir, now, 2, 0, 0)
	progress, err := newExportProgress(week.leaf, settings)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, partFileName(progress.name(), 1)+partialSuffix), []byte("left by a crash"), 0o640); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(24 * time.Hour)
	manifest, err := exportWeek(t.Context(), week.leaf, settings, week.read)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.File != progress.File {
		t.Fatalf("the week was copied as %s, not resumed as %s", manifest.File, progress.File)
	}
	testPartsVerifyWeek(t, dir, week, manifest)
	if got := testPartsDir(t, dir); !slices.Equal(got, []string{progress.name() + manifestSuffix, partFileName(progress.name(), 1)}) {
		t.Fatalf("the directory holds %v", got)
	}
}

// A run that keeps no part leaves no file: a failed first batch, or a
// deadline before it.
func TestExportWeekInPartsKeepsNoFileWhenItKeepsNoPart(t *testing.T) {
	week := newTestPartsWeek(t, 3)
	dir := t.TempDir()
	failed := func(ctx context.Context, from string, size int, stream io.Writer) (*exportBatch, error) {
		stream.Write([]byte(week.lines[0]))
		return nil, errors.New("the batch's lock timed out")
	}
	if _, err := exportWeek(t.Context(), week.leaf, testPartsSettings(dir, testPartsStart(), 2, 0, 0), failed); err == nil {
		t.Fatal("a failed batch exported the week")
	}
	if got := testPartsDir(t, dir); len(got) != 0 {
		t.Fatalf("a failed export left %v", got)
	}
	now := testPartsStart()
	settings := testPartsSettings(dir, now, 2, 0, 0)
	settings.Deadline = *now
	_, err := exportWeek(t.Context(), week.leaf, settings, week.read)
	var stopped *ExportStopped
	if !errors.As(err, &stopped) || stopped.PartsThisRun != 0 || stopped.Parts != 0 {
		t.Fatalf("a run past its deadline ended with %v", err)
	}
	if got := testPartsDir(t, dir); len(got) != 0 || len(week.reads) != 0 {
		t.Fatalf("a run past its deadline read %v and left %v", week.reads, got)
	}
}

// Three parts of one row, kept by a first run that stopped at its deadline:
// the export's progress file.
func testPartsKeepThree(t *testing.T, week *testPartsWeek, dir string, now *time.Time) string {
	t.Helper()
	_, err := exportWeek(t.Context(), week.leaf, testPartsSettings(dir, now, 1, 1, 3), week.read)
	var stopped *ExportStopped
	if !errors.As(err, &stopped) || stopped.Parts != 3 {
		t.Fatalf("the first run ended with %v", err)
	}
	return testPartsProgressPath(t, dir)
}

// A second run after the first changed something it kept: the export must be
// set aside once, the week copied again in full under a new name, and nothing
// of the first export kept but its abandoned progress file.
func testPartsExpectStartedAgain(t *testing.T, week *testPartsWeek, dir string, now *time.Time, progressPath string, what string) {
	t.Helper()
	name := strings.TrimSuffix(filepath.Base(progressPath), progressSuffix)
	settings := testPartsSettings(dir, now, 1, 1, 0)
	abandoned := []string{}
	settings.Abandoned = func(path string, reason error) {
		abandoned = append(abandoned, path)
	}
	*now = now.Add(24 * time.Hour)
	manifest, err := exportWeek(t.Context(), week.leaf, settings, week.read)
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	if !slices.Equal(abandoned, []string{progressPath}) {
		t.Fatalf("%s: set aside %v", what, abandoned)
	}
	if manifest.File == name+copySuffix {
		t.Fatalf("%s: the changed export was finished as the week's copy", what)
	}
	testPartsVerifyWeek(t, dir, week, manifest)
	newName := strings.TrimSuffix(manifest.File, copySuffix)
	want := []string{name + abandonedSuffix, newName + manifestSuffix}
	for i := range manifest.Parts {
		want = append(want, partFileName(newName, i+1))
	}
	sort.Strings(want)
	if got := testPartsDir(t, dir); !slices.Equal(got, want) {
		t.Fatalf("%s: the directory holds %v, not %v", what, got, want)
	}
}

// A kept part that changed or went missing is never resumed after, nor part
// of the week's copy: the export is set aside, its parts removed, and the
// week copied again from its first batch.
func TestExportWeekInPartsStartsAgainWhenAKeptPartChanged(t *testing.T) {
	for _, change := range []struct {
		what   string
		change func(path string) error
	}{
		{"a byte of a part changed", func(path string) error {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			data[len(data)/2] ^= 0x01
			return os.WriteFile(path, data, 0o640)
		}},
		{"a part removed", os.Remove},
		{"a part cut short", func(path string) error {
			return os.Truncate(path, 4)
		}},
		{"a byte appended to a part", func(path string) error {
			file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o640)
			if err != nil {
				return err
			}
			defer file.Close()
			_, err = file.Write([]byte{0})
			return err
		}},
	} {
		week := newTestPartsWeek(t, 5)
		dir := t.TempDir()
		now := testPartsStart()
		progressPath := testPartsKeepThree(t, week, dir, now)
		name := strings.TrimSuffix(filepath.Base(progressPath), progressSuffix)
		if err := change.change(filepath.Join(dir, partFileName(name, 2))); err != nil {
			t.Fatal(err)
		}
		week.reads = nil
		testPartsExpectStartedAgain(t, week, dir, now, progressPath, change.what)
		if week.reads[0] != week.leaf.LowerContractId {
			t.Fatalf("%s: the second run read from %s, not the week's first batch", change.what, week.reads[0])
		}
	}
}

// A progress file that does not read as written, or whose figures its parts
// do not hold, is never resumed after or finished: the export is set aside
// and the week copied again. Figures changed so that the parts still pass
// the resume's size and SHA-256 check are found when the week is finished,
// and nothing is written of that export.
func TestExportWeekInPartsStartsAgainWhenTheProgressDoesNotRead(t *testing.T) {
	type progressFields = map[string]any
	edit := func(change func(progress progressFields)) func(data []byte) []byte {
		return func(data []byte) []byte {
			progress := progressFields{}
			if err := json.Unmarshal(data, &progress); err != nil {
				t.Fatal(err)
			}
			change(progress)
			edited, err := json.MarshalIndent(progress, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			return edited
		}
	}
	part := func(progress progressFields, index int) map[string]any {
		return progress["parts"].([]any)[index].(map[string]any)
	}
	for _, change := range []struct {
		what   string
		change func(data []byte) []byte
	}{
		{"cut short", func(data []byte) []byte { return data[:len(data)/2] }},
		{"empty", func(data []byte) []byte { return nil }},
		{"two values", func(data []byte) []byte { return append(slices.Clone(data), data...) }},
		{"an unknown field", edit(func(progress progressFields) { progress["complete"] = true })},
		{"another format", edit(func(progress progressFields) { progress["format"] = "st_provider_usage_archive_export_progress/v0" })},
		{"other bounds", edit(func(progress progressFields) { progress["upper_contract_id"] = "018fffff-fffe-0000-0000-000000000000" })},
		{"another copy", edit(func(progress progressFields) {
			progress["file"] = "st_provider_usage_archive_w20260601-20260101T000000Z.copy.zst"
		})},
		{"the next id behind the parts", edit(func(progress progressFields) { progress["next_contract_id"] = part(progress, 1)["to_contract_id"] })},
		{"the last id wrong", edit(func(progress progressFields) { progress["last_contract_id"] = part(progress, 0)["max_contract_id"] })},
		{"a gap between parts", edit(func(progress progressFields) {
			progress["parts"] = append([]any{}, progress["parts"].([]any)[0], progress["parts"].([]any)[2])
		})},
		{"a part renamed", edit(func(progress progressFields) {
			part(progress, 1)["file"] = strings.Replace(part(progress, 1)["file"].(string), ".part000002", ".part000004", 1)
		})},
		{"a part's start moved", edit(func(progress progressFields) {
			part(progress, 1)["from_contract_id"] = part(progress, 0)["from_contract_id"]
		})},
		{"a part's hash", edit(func(progress progressFields) { part(progress, 0)["file_sha256"] = strings.Repeat("0", 64) })},
		{"a part's rows", edit(func(progress progressFields) { part(progress, 0)["rows"] = 2 })},
		{"a part's digest", edit(func(progress progressFields) { part(progress, 2)["row_digest"] = "12345" })},
		{"a part's ids", edit(func(progress progressFields) {
			// inside the part's range, so only its stream tells
			part(progress, 0)["min_contract_id"] = "018f0000-0000-0000-0000-000000000001"
		})},
	} {
		week := newTestPartsWeek(t, 5)
		dir := t.TempDir()
		now := testPartsStart()
		progressPath := testPartsKeepThree(t, week, dir, now)
		data, err := os.ReadFile(progressPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(progressPath, change.change(data), 0o640); err != nil {
			t.Fatal(err)
		}
		testPartsExpectStartedAgain(t, week, dir, now, progressPath, change.what)
	}
}

// Two unfinished exports of one week are never resumed: both are set aside.
func TestExportWeekInPartsSetsAsideTwoUnfinishedExports(t *testing.T) {
	week := newTestPartsWeek(t, 5)
	dir := t.TempDir()
	now := testPartsStart()
	first := testPartsKeepThree(t, week, dir, now)
	// a second export of the week, started by hand beside the first
	*now = now.Add(time.Hour)
	second, err := newExportProgress(week.leaf, testPartsSettings(dir, now, 1, 1, 0))
	if err != nil {
		t.Fatal(err)
	}
	settings := testPartsSettings(dir, now, 1, 1, 0)
	abandoned := []string{}
	settings.Abandoned = func(path string, reason error) {
		abandoned = append(abandoned, filepath.Base(path))
	}
	*now = now.Add(24 * time.Hour)
	manifest, err := exportWeek(t.Context(), week.leaf, settings, week.read)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(abandoned, []string{filepath.Base(first), second.name() + progressSuffix}) {
		t.Fatalf("set aside %v", abandoned)
	}
	testPartsVerifyWeek(t, dir, week, manifest)
}

// A copy in parts verifies only whole: every part present and unchanged,
// covering the week, each matching its figures, and the manifest the parts'
// sums. A copy missing its last part, even with the figures of the parts it
// has, does not verify, so it is never registered.
func TestVerifyManifestRefusesACopyInPartsThatIsNotWhole(t *testing.T) {
	week := newTestPartsWeek(t, 6)
	dir := t.TempDir()
	manifest, err := exportWeek(t.Context(), week.leaf, testPartsSettings(dir, testPartsStart(), 2, 2, 0), week.read)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Parts) != 3 {
		t.Fatalf("%d parts", len(manifest.Parts))
	}
	manifestPath := filepath.Join(dir, ManifestPathOf(manifest.File))
	if _, err := VerifyManifest(manifestPath); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	partPath := func(index int) string {
		return filepath.Join(dir, manifest.Parts[index].File)
	}
	// the manifest of the first parts alone, with their figures
	firstParts := func(m *Manifest, count int) {
		m.Parts = m.Parts[:count]
		totals, err := sumParts(m.Parts)
		if err != nil {
			t.Fatal(err)
		}
		m.Rows, m.NullCloseRows, m.RowDigest = totals.rows, totals.nullCloseRows, totals.digest.String()
		m.MinContractId, m.MaxContractId = totals.minContractId, totals.maxContractId
		m.MinCloseTime, m.MaxCloseTime = totals.minCloseText, totals.maxCloseText
		m.CopyBytes, m.FileBytes = 0, 0
		fileHash, copyHash := sha256.New(), sha256.New()
		for _, part := range m.Parts {
			m.CopyBytes += part.CopyBytes
			m.FileBytes += part.FileBytes
			data, err := os.ReadFile(filepath.Join(dir, part.File))
			if err != nil {
				t.Fatal(err)
			}
			fileHash.Write(data)
		}
		copyHash.Write([]byte(strings.Join(week.lines[:2*count], "\n") + "\n"))
		m.FileSha256, m.CopySha256 = hex.EncodeToString(fileHash.Sum(nil)), hex.EncodeToString(copyHash.Sum(nil))
	}
	for _, change := range []struct {
		what   string
		change func(m *Manifest)
		file   func() (restore func())
	}{
		{what: "a part removed", file: func() func() {
			data, _ := os.ReadFile(partPath(1))
			os.Remove(partPath(1))
			return func() { os.WriteFile(partPath(1), data, 0o640) }
		}},
		{what: "a byte of a part changed", file: func() func() {
			data, _ := os.ReadFile(partPath(2))
			changed := slices.Clone(data)
			changed[len(changed)/2] ^= 0x01
			os.WriteFile(partPath(2), changed, 0o640)
			return func() { os.WriteFile(partPath(2), data, 0o640) }
		}},
		{what: "a part replaced by another", file: func() func() {
			data, _ := os.ReadFile(partPath(0))
			other, _ := os.ReadFile(partPath(1))
			os.WriteFile(partPath(0), other, 0o640)
			return func() { os.WriteFile(partPath(0), data, 0o640) }
		}},
		{what: "the last part left out, with the figures of the rest", change: func(m *Manifest) { firstParts(m, 2) }},
		{what: "only the first part, with its figures", change: func(m *Manifest) { firstParts(m, 1) }},
		{what: "a middle part left out", change: func(m *Manifest) {
			m.Parts = []ManifestPart{m.Parts[0], m.Parts[2]}
		}},
		{what: "two parts swapped", change: func(m *Manifest) {
			m.Parts[1], m.Parts[2] = m.Parts[2], m.Parts[1]
		}},
		{what: "another row digest", change: func(m *Manifest) { m.RowDigest = "1" }},
		{what: "another row count", change: func(m *Manifest) { m.Rows++ }},
		{what: "a part's other digest", change: func(m *Manifest) { m.Parts[1].RowDigest = "1" }},
		{what: "another file hash", change: func(m *Manifest) { m.FileSha256 = strings.Repeat("0", 64) }},
		{what: "the one-file format", change: func(m *Manifest) { m.Format = ManifestFormat }},
		{what: "no parts", change: func(m *Manifest) { m.Parts = nil }},
		{what: "another week's bounds", change: func(m *Manifest) { m.UpperContractId = week.ids[5] }},
	} {
		restore := func() {}
		if change.file != nil {
			restore = change.file()
		}
		if change.change != nil {
			edited, err := ReadManifest(manifestPath)
			if err != nil {
				t.Fatal(err)
			}
			change.change(edited)
			if err := WriteManifest(manifestPath, edited); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := VerifyManifest(manifestPath); err == nil {
			t.Fatalf("a copy with %s verified", change.what)
		}
		restore()
		if err := os.WriteFile(manifestPath, original, 0o640); err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyManifest(manifestPath); err != nil {
			t.Fatalf("after %s: %v", change.what, err)
		}
	}
}

// A copy that is one file, as exports wrote until 2026-12-21, still reads,
// verifies and loads as before: a one-part copy is the same file under the
// one-file format.
func TestVerifyManifestStillVerifiesACopyThatIsOneFile(t *testing.T) {
	week := newTestPartsWeek(t, 4)
	dir := t.TempDir()
	manifest, err := exportWeek(t.Context(), week.leaf, testPartsSettings(dir, testPartsStart(), 10, 0, 0), week.read)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Parts) != 1 {
		t.Fatalf("%d parts", len(manifest.Parts))
	}
	if err := os.Rename(filepath.Join(dir, manifest.Parts[0].File), filepath.Join(dir, manifest.File)); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(dir, ManifestPathOf(manifest.File))
	// the keys an export wrote before 2026-12-21, and no others
	oneFile := map[string]any{
		"format": ManifestFormat, "leaf": manifest.Leaf, "week_start": manifest.WeekStart,
		"lower_contract_id": manifest.LowerContractId, "upper_contract_id": manifest.UpperContractId,
		"rows": manifest.Rows, "null_close_rows": manifest.NullCloseRows,
		"min_contract_id": manifest.MinContractId, "max_contract_id": manifest.MaxContractId,
		"min_close_time": manifest.MinCloseTime, "max_close_time": manifest.MaxCloseTime,
		"row_digest": manifest.RowDigest, "copy_sha256": manifest.CopySha256, "copy_bytes": manifest.CopyBytes,
		"file": manifest.File, "file_sha256": manifest.FileSha256, "file_bytes": manifest.FileBytes,
		"snapshot_time": manifest.SnapshotTime, "export_host": manifest.ExportHost, "verified_time": manifest.VerifiedTime,
	}
	data, err := json.MarshalIndent(oneFile, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, data, 0o640); err != nil {
		t.Fatal(err)
	}
	reread, err := VerifyManifest(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if reread.Format != ManifestFormat || len(reread.Parts) != 0 || reread.RowDigest != week.digest() {
		t.Fatalf("the one-file copy reads as %s with %d parts, digest %s", reread.Format, len(reread.Parts), reread.RowDigest)
	}
	if err := VerifyCopy(filepath.Join(dir, manifest.File), reread); err != nil {
		t.Fatal(err)
	}
	if got := testPartsStoredStream(t, dir, reread); got != week.stream() {
		t.Fatalf("the one-file copy reads %q", got)
	}
	manifests, err := ListManifests(dir)
	if err != nil || len(manifests[week.leaf.Leaf]) != 1 {
		t.Fatalf("the one-file copy is listed as %v, %v", manifests, err)
	}
	// a one-file manifest that lists parts does not read
	oneFile["parts"] = []any{}
	oneFile["parts"] = append(oneFile["parts"].([]any), map[string]any{"file": "x"})
	data, _ = json.Marshal(oneFile)
	if err := os.WriteFile(manifestPath, data, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadManifest(manifestPath); err == nil {
		t.Fatal("a one-file manifest with parts read")
	}
	if !bytes.Contains(data, []byte(`"parts"`)) {
		t.Fatal("the test manifest lost its parts")
	}
}
