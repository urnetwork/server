package usagearchive

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/klauspost/compress/zstd"
)

// One verified export of one week, as its manifest file holds it.
type Manifest struct {
	Format string `json:"format"`
	// the week leaf and its contract id bounds, [lower, upper)
	Leaf            string `json:"leaf"`
	WeekStart       string `json:"week_start"`
	LowerContractId string `json:"lower_contract_id"`
	UpperContractId string `json:"upper_contract_id"`
	// the figures PostgreSQL read in the export's batches, each in its own
	// snapshot, summed; the COPY stream and the stored file both match them
	Rows          int64  `json:"rows"`
	NullCloseRows int64  `json:"null_close_rows"`
	MinContractId string `json:"min_contract_id"`
	MaxContractId string `json:"max_contract_id"`
	MinCloseTime  string `json:"min_close_time"`
	MaxCloseTime  string `json:"max_close_time"`
	RowDigest     string `json:"row_digest"`
	// the uncompressed COPY stream and the stored file. A copy in parts
	// stores no file of this name: it is its parts concatenated in order, and
	// the hashes and sizes are the concatenation's
	CopySha256 string `json:"copy_sha256"`
	CopyBytes  int64  `json:"copy_bytes"`
	File       string `json:"file"`
	FileSha256 string `json:"file_sha256"`
	FileBytes  int64  `json:"file_bytes"`
	// the first batch's transaction's clock (UTC, PostgreSQL's text), the
	// host that wrote the file (for a copy in parts, the host that finished
	// it), and when the stored file was read back and matched
	SnapshotTime string `json:"snapshot_time"`
	ExportHost   string `json:"export_host"`
	VerifiedTime string `json:"verified_time,omitempty"`
	// a copy in parts (PartsManifestFormat): its parts in contract id order,
	// which cover the week's bounds with no gap and sum to the figures above
	Parts []ManifestPart `json:"parts,omitempty"`
}

const (
	copySuffix     = ".copy.zst"
	manifestSuffix = ".manifest.json"
	partialSuffix  = ".partial"
)

// The manifest of the file at path, by name.
func ManifestPathOf(copyPath string) string {
	return strings.TrimSuffix(copyPath, copySuffix) + manifestSuffix
}

// A week leaf's bounds, from its partition bound expression.
var rangeBoundPattern = regexp.MustCompile(`^FOR VALUES FROM \('([0-9a-f-]{36})'\) TO \('([0-9a-f-]{36})'\)$`)

// A week leaf of the archive and its contract id bounds.
type WeekLeaf struct {
	Leaf            string
	WeekStart       time.Time
	LowerContractId string
	UpperContractId string
}

// The archive's week leaves, oldest first. The DEFAULT partition and any leaf
// not named for a Monday week are left out.
func ListWeekLeaves(ctx context.Context, conn *pgx.Conn) ([]WeekLeaf, error) {
	rows, err := conn.Query(ctx, `
		SELECT child.relname, pg_get_expr(child.relpartbound, child.oid)
		FROM pg_inherits AS inheritance
		JOIN pg_class AS child ON child.oid = inheritance.inhrelid
		WHERE inheritance.inhparent = to_regclass('public.`+ArchiveTable+`')
		ORDER BY child.relname
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	leaves := []WeekLeaf{}
	for rows.Next() {
		var name, bound string
		if err := rows.Scan(&name, &bound); err != nil {
			return nil, err
		}
		week, ok := WeekOfLeaf(name)
		if !ok {
			continue
		}
		match := rangeBoundPattern.FindStringSubmatch(bound)
		if match == nil {
			return nil, fmt.Errorf("%s has bound %q, not a contract id range", name, bound)
		}
		leaves = append(leaves, WeekLeaf{Leaf: name, WeekStart: week, LowerContractId: match[1], UpperContractId: match[2]})
	}
	return leaves, rows.Err()
}

// Settings of one export.
type ExportSettings struct {
	// the directory the files go to; it must exist
	Dir string
	// recorded in the manifest
	Host string
	// zstd's level
	Level zstd.EncoderLevel
	// zstd's threads
	Concurrency int
	// now, for the names of the files and the batches' pace; nil is time.Now
	Clock func() time.Time
	// the batches' bounds; nil is DefaultExportBatchSettings
	Batch *ExportBatchSettings
	// the export stops at the first batch boundary at or past it, keeps the
	// parts it finished, the one it was writing included, and the next export
	// of the week reads on after them (ExportStopped); zero is none
	// (usagearchivectl's --max-duration sets it)
	Deadline time.Time
	// progress and pauses; nil prints nothing
	Logf func(format string, args ...any)
	// called after each batch's transaction ends, with the batch's number in
	// this run (from 1) and rows; an error stops the export, and the part the
	// batch went into is not kept
	AfterBatch func(batch int, rows int64) error
	// a pause; nil waits on the context
	Sleep func(ctx context.Context, d time.Duration) error
	// called when an unfinished export of the week cannot be resumed (its
	// progress file or one of its parts does not verify), with its progress
	// file and why: its parts are removed, the progress file is set aside, and
	// the week starts again from its first batch; nil reports nothing
	Abandoned func(progressPath string, reason error)
}

// Exports one week leaf to settings.Dir in parts and verifies the stored
// copy. It reads the week in batches of rows in contract_id order
// (export_batch.go), each in a REPEATABLE READ READ ONLY transaction of its
// own whose figures and COPY must agree line for line, and holds no
// transaction between batches. Consecutive batches go into one part, a file
// of its own (export_parts.go), which is closed at PartRows rows, at the
// week's end or at the deadline, read back from storage, and recorded in the
// export's progress file; only then is it kept.
//
// An unfinished export of the week in settings.Dir is resumed after its last
// part, once its progress file and every part it lists verify; one that does
// not is set aside and the week starts again from its first batch
// (settings.Abandoned). A deadline ends the export with ExportStopped, which
// keeps the parts; any other failure keeps the parts finished before it. An
// export that keeps no part leaves no file.
//
// Once a part reaches the week's upper bound, every part is read back from
// storage once more, each must match its own figures, and the parts in order
// must cover the week with no gap, sum to the week's figures and stream as
// one copy whose ids strictly increase. Only then is the manifest written,
// with VerifiedTime; it is returned, and also on disk. Parts that do not
// verify so are set aside, and the week starts again, once in a call. The
// archive only grows, so a row archived into a part's range after the part
// was read leaves the leaf with more rows than the copy, and the drop fence's
// count and digest of the leaf keep the week.
func ExportWeek(ctx context.Context, conn *pgx.Conn, leaf WeekLeaf, settings *ExportSettings) (*Manifest, error) {
	if !contractIdPattern.MatchString(leaf.LowerContractId) || !contractIdPattern.MatchString(leaf.UpperContractId) || leaf.UpperContractId <= leaf.LowerContractId {
		return nil, fmt.Errorf("%s has bounds [%q, %q), not two contract ids in order", leaf.Leaf, leaf.LowerContractId, leaf.UpperContractId)
	}
	table := `public."` + leaf.Leaf + `"`
	bounds := settings.batch()
	read := func(ctx context.Context, from string, size int, stream io.Writer) (*exportBatch, error) {
		return exportWeekBatch(ctx, conn, table, from, leaf.UpperContractId, size, bounds, stream)
	}
	return exportWeek(ctx, leaf, settings, read)
}

// ExportWeek over any reader of the week's batches.
func exportWeek(ctx context.Context, leaf WeekLeaf, settings *ExportSettings, read exportBatchReader) (*Manifest, error) {
	// a copy whose parts do not verify when the week is finished is set
	// aside, and the week starts again once in this run
	for attempt := 1; ; attempt++ {
		progress, err := resumeExport(leaf, settings)
		if err != nil {
			return nil, fmt.Errorf("export %s: %w", leaf.Leaf, err)
		}
		if progress == nil {
			if progress, err = newExportProgress(leaf, settings); err != nil {
				return nil, fmt.Errorf("export %s: %w", leaf.Leaf, err)
			}
		} else {
			settings.logf("%s: resuming %s after its %d parts (%d rows), from %s\n", leaf.Leaf, progress.File, len(progress.Parts), progress.rows(), progress.NextContractId)
		}
		if !progress.complete() {
			if err := exportWeekBatches(ctx, leaf, settings, progress, read); err != nil {
				if len(progress.Parts) == 0 {
					// nothing is kept, and an export that kept nothing
					// leaves no file
					if os.Remove(progress.path(settings.Dir)) == nil {
						syncDir(settings.Dir)
					}
				}
				return nil, fmt.Errorf("export %s: %w", leaf.Leaf, err)
			}
		}
		manifest, err := finishExport(leaf, settings, progress)
		if err == nil {
			return manifest, nil
		}
		if !errors.Is(err, errPartsUnverified) {
			// the parts verified: the next run finishes the week again
			return nil, fmt.Errorf("export %s: %w", leaf.Leaf, err)
		}
		if abandonErr := abandonExport(progress.path(settings.Dir), err, settings); abandonErr != nil {
			return nil, fmt.Errorf("export %s: %w; set aside: %w", leaf.Leaf, err, abandonErr)
		}
		if attempt == 2 {
			return nil, fmt.Errorf("export %s: %w", leaf.Leaf, err)
		}
	}
}

// Whether the streamed figures equal the manifest's.
func (self *streamFigures) match(manifest *Manifest, what string) error {
	return self.matchFigures(what, manifest.Rows, manifest.NullCloseRows, manifest.MinContractId, manifest.MaxContractId, manifest.RowDigest, manifest.LowerContractId, manifest.UpperContractId, "the week")
}

// Whether the streamed figures equal the ones PostgreSQL read, and the ids lie
// in [lower, upper), the bounds of what.
func (self *streamFigures) matchFigures(what string, rows int64, nullCloseRows int64, minContractId string, maxContractId string, rowDigest string, lower string, upper string, bounds string) error {
	switch {
	case self.Rows != rows:
		return fmt.Errorf("%s has %d rows, PostgreSQL counted %d", what, self.Rows, rows)
	case self.NullCloseRows != nullCloseRows:
		return fmt.Errorf("%s has %d rows without a close time, PostgreSQL counted %d", what, self.NullCloseRows, nullCloseRows)
	case self.MinContractId != minContractId || self.MaxContractId != maxContractId:
		return fmt.Errorf("%s spans [%s, %s], PostgreSQL read [%s, %s]", what, self.MinContractId, self.MaxContractId, minContractId, maxContractId)
	case self.Digest() != rowDigest:
		return fmt.Errorf("%s has row digest %s, PostgreSQL computed %s", what, self.Digest(), rowDigest)
	}
	if 0 < rows {
		if minContractId < lower || upper <= maxContractId {
			return fmt.Errorf("%s holds contract ids [%s, %s] outside %s [%s, %s)", what, minContractId, maxContractId, bounds, lower, upper)
		}
	}
	return nil
}

// Reads a copy that is one file (ManifestFormat) back from storage, past the
// page cache where the platform allows, and matches it against the manifest:
// the file's size and SHA-256, the decompressed stream's size and SHA-256, and
// its lines' count, digest, ids and rows without a close time. A copy in parts
// verifies with VerifyManifest.
func VerifyCopy(copyPath string, manifest *Manifest) error {
	if manifest.Format != ManifestFormat {
		return fmt.Errorf("manifest format %q is not %q", manifest.Format, ManifestFormat)
	}
	if filepath.Base(copyPath) != manifest.File {
		return fmt.Errorf("%s is not the manifest's file %s", copyPath, manifest.File)
	}
	file, err := os.Open(copyPath)
	if err != nil {
		return err
	}
	defer file.Close()
	dropCachedPages(file)
	fileHash := sha256.New()
	fileCount := &countingWriter{}
	// every byte read from the file passes the file's hash once, under the
	// buffer the decoder reads from
	stored := bufio.NewReaderSize(io.TeeReader(file, io.MultiWriter(fileHash, fileCount)), 1<<20)
	decoder, err := zstd.NewReader(stored, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return err
	}
	defer decoder.Close()
	copyHash := sha256.New()
	copyCount := &countingWriter{}
	figures := &streamFigures{}
	if _, err := io.Copy(io.MultiWriter(copyHash, copyCount, figures), decoder); err != nil {
		return err
	}
	// whatever follows the last frame still counts in the file's hash
	if _, err := io.Copy(io.Discard, stored); err != nil {
		return err
	}
	if err := figures.Close(); err != nil {
		return err
	}
	if got := hex.EncodeToString(fileHash.Sum(nil)); got != manifest.FileSha256 || fileCount.n != manifest.FileBytes {
		return fmt.Errorf("the file is %d bytes with SHA-256 %s, not %d bytes with %s", fileCount.n, got, manifest.FileBytes, manifest.FileSha256)
	}
	if got := hex.EncodeToString(copyHash.Sum(nil)); got != manifest.CopySha256 || copyCount.n != manifest.CopyBytes {
		return fmt.Errorf("the COPY stream is %d bytes with SHA-256 %s, not %d bytes with %s", copyCount.n, got, manifest.CopyBytes, manifest.CopySha256)
	}
	return figures.match(manifest, "the stored copy")
}

// Reads a manifest and its copy and verifies the copy: the one file, or every
// part (verifyParts).
func VerifyManifest(manifestPath string) (*Manifest, error) {
	manifest, err := ReadManifest(manifestPath)
	if err != nil {
		return nil, err
	}
	if manifest.Format == PartsManifestFormat {
		if want := ManifestPathOf(manifest.File); filepath.Base(manifestPath) != want {
			return manifest, fmt.Errorf("%s is not the manifest of %s, %s", manifestPath, manifest.File, want)
		}
		if err := verifyParts(filepath.Dir(manifestPath), manifest); err != nil {
			return manifest, fmt.Errorf("%s: %w", manifestPath, err)
		}
		return manifest, nil
	}
	copyPath := filepath.Join(filepath.Dir(manifestPath), manifest.File)
	if err := VerifyCopy(copyPath, manifest); err != nil {
		return manifest, fmt.Errorf("%s: %w", copyPath, err)
	}
	return manifest, nil
}

func ReadManifest(path string) (*Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	manifest := &Manifest{}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(manifest); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	switch manifest.Format {
	case ManifestFormat:
		if len(manifest.Parts) != 0 {
			return nil, fmt.Errorf("%s: a copy of format %q lists parts", path, manifest.Format)
		}
	case PartsManifestFormat:
		if len(manifest.Parts) == 0 {
			return nil, fmt.Errorf("%s: a copy of format %q lists no parts", path, manifest.Format)
		}
	default:
		return nil, fmt.Errorf("%s: format %q is neither %q nor %q", path, manifest.Format, ManifestFormat, PartsManifestFormat)
	}
	return manifest, nil
}

// Writes the manifest beside its file: a partial file, synced, renamed into
// place, and the directory synced.
func WriteManifest(path string, manifest *Manifest) error {
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	partial := path + partialSuffix
	file, err := os.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o640)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		os.Remove(partial)
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		os.Remove(partial)
		return err
	}
	if err := file.Close(); err != nil {
		os.Remove(partial)
		return err
	}
	if err := os.Rename(partial, path); err != nil {
		os.Remove(partial)
		return err
	}
	return syncDir(filepath.Dir(path))
}

// The verified manifests in dir, by leaf, each leaf's newest last.
func ListManifests(dir string) (map[string][]*Manifest, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "st_provider_usage_archive_w*"+manifestSuffix))
	if err != nil {
		return nil, err
	}
	byLeaf := map[string][]*Manifest{}
	for _, path := range paths {
		manifest, err := ReadManifest(path)
		if err != nil {
			return nil, err
		}
		if manifest.VerifiedTime == "" {
			continue
		}
		byLeaf[manifest.Leaf] = append(byLeaf[manifest.Leaf], manifest)
	}
	return byLeaf, nil
}

func syncDir(dir string) error {
	handle, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer handle.Close()
	if err := handle.Sync(); err != nil && !errors.Is(err, os.ErrInvalid) {
		return err
	}
	return nil
}

type countingWriter struct {
	n int64
}

func (self *countingWriter) Write(p []byte) (int, error) {
	self.n += int64(len(p))
	return len(p), nil
}
