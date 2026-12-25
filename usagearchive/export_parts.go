package usagearchive

// A week's copy in parts, and the export that resumes it across runs.
//
// # Files
//
// An export of a week is named <leaf>-<its first run's start, UTC>, and each
// of its files starts with that name, in the copies' directory:
//   - <name>.part000001.copy.zst, and on: the parts, in contract id order.
//     Each is the COPY text of the week's rows in one contract id range
//     [from, to), read by one run in consecutive batches and compressed with
//     zstd. A part closes on a batch boundary: at ExportBatchSettings.PartRows
//     rows, at the week's end, or at the run's deadline.
//   - <name>.progress.json: from the export's start until its manifest is
//     written, the parts finished so far with their figures, the largest
//     contract id they hold, and the contract id the next part reads from. A
//     run that keeps no part removes it.
//   - <name>.manifest.json: once the parts reach the week's end and verify,
//     the week's manifest (PartsManifestFormat), which lists them. The
//     progress file is then removed.
//
// The parts concatenated in order are one zstd stream, the week's COPY: the
// manifest's file name, size and hashes are the concatenation's, and no file
// of that name is stored.
//
// # Writing a part
//
// A part is written to <part>.partial, synced, renamed into place, read back
// from storage and matched against the figures PostgreSQL read for its
// batches, and only then recorded in the progress file, which is replaced
// atomically. So whatever stops a run, a crash included, the progress file
// names only parts that verified on storage. A part file it does not name, or
// a .partial, is what a stopped run left: the next run removes it and writes
// that part again.
//
// # Resuming, fail closed
//
// A run resumes the week's unfinished export only when its progress file
// reads as an export of the leaf writes it (the format, the leaf and its
// bounds, parts, if any, that cover the week from its lower bound with no
// gap, each part's name, ids and figures inside its range, the next contract
// id where the parts end) and every part it lists is on storage with its recorded
// size and SHA-256. Anything else, more than one unfinished export of the week
// included, sets the export aside: its parts are removed, its progress file is
// renamed <name>.progress.abandoned.json, and the week starts again from its
// first batch under a new name. Nothing of an abandoned export is ever
// verified as the week's copy, so nothing of it reaches the ledger.
//
// # Finishing
//
// A week is finished only when its parts reach its upper bound: every part is
// read back once more and must match its own figures, and the parts read in
// order must be one stream whose ids strictly increase and whose figures are
// the parts' sums. Only then is the manifest written; parts that do not
// verify so are set aside as above, and the week starts again. VerifyManifest
// reads every part the same way, and only a manifest that verifies is
// registered in the ledger, with the week's summed rows and digest, which the
// server's drop fence matches against the leaf in PostgreSQL before any drop.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

// One part of a week's copy: the rows in [FromContractId, ToContractId) as
// PostgreSQL read them in the part's batches, and the stored file.
type ManifestPart struct {
	File           string `json:"file"`
	FromContractId string `json:"from_contract_id"`
	ToContractId   string `json:"to_contract_id"`
	Batches        int    `json:"batches"`
	// the batches' figures, summed; the part's COPY stream and its stored
	// file both match them
	Rows          int64  `json:"rows"`
	NullCloseRows int64  `json:"null_close_rows"`
	MinContractId string `json:"min_contract_id"`
	MaxContractId string `json:"max_contract_id"`
	MinCloseTime  string `json:"min_close_time"`
	MaxCloseTime  string `json:"max_close_time"`
	RowDigest     string `json:"row_digest"`
	CopySha256    string `json:"copy_sha256"`
	CopyBytes     int64  `json:"copy_bytes"`
	FileSha256    string `json:"file_sha256"`
	FileBytes     int64  `json:"file_bytes"`
	// the part's first batch's transaction's clock (UTC, PostgreSQL's text),
	// the host that wrote the part, and when the stored part was read back
	// and matched
	SnapshotTime string `json:"snapshot_time"`
	ExportHost   string `json:"export_host"`
	VerifiedTime string `json:"verified_time"`
}

// An unfinished export of a week, as its progress file holds it.
type exportProgress struct {
	Format          string `json:"format"`
	Leaf            string `json:"leaf"`
	WeekStart       string `json:"week_start"`
	LowerContractId string `json:"lower_contract_id"`
	UpperContractId string `json:"upper_contract_id"`
	// <name>.copy.zst, the copy the parts make
	File  string         `json:"file"`
	Parts []ManifestPart `json:"parts"`
	// the largest contract id the finished parts hold ("" while they hold no
	// row), and the last part's end, where the next part reads from
	LastContractId string `json:"last_contract_id"`
	NextContractId string `json:"next_contract_id"`
	UpdateTime     string `json:"update_time"`
}

const (
	progressSuffix  = ".progress.json"
	abandonedSuffix = ".progress.abandoned.json"
)

// An export's name: the leaf and its first run's start.
var exportNamePattern = regexp.MustCompile(`^(st_provider_usage_archive_w[0-9]{8})-[0-9]{8}T[0-9]{6}Z$`)

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// The file of the export's part at index, from 1.
func partFileName(name string, index int) string {
	return fmt.Sprintf("%s.part%06d%s", name, index, copySuffix)
}

// Reads the batch of at most size rows from from on into stream, and returns
// the figures PostgreSQL read for it (exportWeekBatch).
type exportBatchReader func(ctx context.Context, from string, size int, stream io.Writer) (*exportBatch, error)

func (self *exportProgress) name() string {
	return strings.TrimSuffix(self.File, copySuffix)
}

func (self *exportProgress) path(dir string) string {
	return filepath.Join(dir, self.name()+progressSuffix)
}

// Whether the parts reach the week's end. Only for a progress that validates.
func (self *exportProgress) complete() bool {
	return self.NextContractId == self.UpperContractId
}

// The rows the finished parts hold.
func (self *exportProgress) rows() int64 {
	rows := int64(0)
	for _, part := range self.Parts {
		rows += part.Rows
	}
	return rows
}

// A new export of the week, named for now, with no part yet, and its progress
// file.
func newExportProgress(leaf WeekLeaf, settings *ExportSettings) (*exportProgress, error) {
	name := fmt.Sprintf("%s-%s", leaf.Leaf, settings.now().UTC().Format("20060102T150405Z"))
	for _, suffix := range []string{copySuffix, manifestSuffix, progressSuffix, abandonedSuffix} {
		if _, err := os.Lstat(filepath.Join(settings.Dir, name+suffix)); err == nil {
			return nil, fmt.Errorf("%s exists: an export of this name was started before", name+suffix)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	progress := &exportProgress{
		Format:          ProgressFormat,
		Leaf:            leaf.Leaf,
		WeekStart:       leaf.WeekStart.Format(time.DateOnly),
		LowerContractId: leaf.LowerContractId,
		UpperContractId: leaf.UpperContractId,
		File:            name + copySuffix,
		Parts:           []ManifestPart{},
		NextContractId:  leaf.LowerContractId,
		UpdateTime:      settings.now().UTC().Format(time.RFC3339Nano),
	}
	// written before the first part, so every file of the export is named by
	// its progress file or its manifest, whatever stops a run
	if err := progress.validate(leaf); err != nil {
		return nil, err
	}
	if err := writeReviewJson(progress.path(settings.Dir), progress); err != nil {
		return nil, err
	}
	return progress, nil
}

// Whether the progress reads as an export of leaf writes it (the file's
// comment). It does not read the parts' files.
func (self *exportProgress) validate(leaf WeekLeaf) error {
	switch {
	case self.Format != ProgressFormat:
		return fmt.Errorf("format %q is not %q", self.Format, ProgressFormat)
	case self.Leaf != leaf.Leaf || self.WeekStart != leaf.WeekStart.Format(time.DateOnly) || self.LowerContractId != leaf.LowerContractId || self.UpperContractId != leaf.UpperContractId:
		return fmt.Errorf("it is an export of %s, the week of %s [%s, %s), not of %s [%s, %s)", self.Leaf, self.WeekStart, self.LowerContractId, self.UpperContractId, leaf.Leaf, leaf.LowerContractId, leaf.UpperContractId)
	}
	if match := exportNamePattern.FindStringSubmatch(self.name()); !strings.HasSuffix(self.File, copySuffix) || match == nil || match[1] != self.Leaf {
		return fmt.Errorf("it names the copy %q, not <leaf>-<start>%s of %s", self.File, copySuffix, self.Leaf)
	}
	if err := validateParts(self.Parts, self.name(), self.LowerContractId, self.UpperContractId); err != nil {
		return err
	}
	end := self.LowerContractId
	if 0 < len(self.Parts) {
		end = self.Parts[len(self.Parts)-1].ToContractId
	}
	if self.NextContractId != end {
		return fmt.Errorf("the next part reads from %q, not from %s, where the parts end", self.NextContractId, end)
	}
	if want := partsMaxContractId(self.Parts); self.LastContractId != want {
		return fmt.Errorf("the last contract id is %q, not %q, the largest the parts hold", self.LastContractId, want)
	}
	return nil
}

// The largest contract id the parts hold, or "".
func partsMaxContractId(parts []ManifestPart) string {
	for i := len(parts) - 1; 0 <= i; i-- {
		if 0 < parts[i].Rows {
			return parts[i].MaxContractId
		}
	}
	return ""
}

// Whether the parts of the export name follow each other from lower with no
// gap, each named for its place, ending by upper, with figures inside its
// range. The last part may end before upper.
func validateParts(parts []ManifestPart, name string, lower string, upper string) error {
	if !contractIdPattern.MatchString(lower) || !contractIdPattern.MatchString(upper) || upper <= lower {
		return fmt.Errorf("the week's bounds [%q, %q) are not two contract ids in order", lower, upper)
	}
	from := lower
	for i, part := range parts {
		what := fmt.Sprintf("part %d", i+1)
		switch {
		case part.File != partFileName(name, i+1):
			return fmt.Errorf("%s is %q, not %q", what, part.File, partFileName(name, i+1))
		case part.FromContractId != from:
			return fmt.Errorf("%s starts at %q, not at %s where the part before it ends", what, part.FromContractId, from)
		case !contractIdPattern.MatchString(part.ToContractId) || part.ToContractId <= part.FromContractId || upper < part.ToContractId:
			return fmt.Errorf("%s ends at %q, not after its start %s and by the week's end %s", what, part.ToContractId, part.FromContractId, upper)
		case part.Batches < 1:
			return fmt.Errorf("%s has %d batches", what, part.Batches)
		case part.Rows < 0 || part.NullCloseRows < 0 || part.Rows < part.NullCloseRows:
			return fmt.Errorf("%s has %d rows, %d of them without a close time", what, part.Rows, part.NullCloseRows)
		case part.CopyBytes < 0 || part.FileBytes <= 0:
			return fmt.Errorf("%s has %d bytes of COPY text in a file of %d bytes", what, part.CopyBytes, part.FileBytes)
		case !sha256Pattern.MatchString(part.CopySha256) || !sha256Pattern.MatchString(part.FileSha256):
			return fmt.Errorf("%s has SHA-256 %q and %q, not two lowercase hex SHA-256 sums", what, part.CopySha256, part.FileSha256)
		}
		if _, ok := new(big.Int).SetString(part.RowDigest, 10); !ok {
			return fmt.Errorf("%s has row digest %q, not an integer", what, part.RowDigest)
		}
		if part.Rows == 0 {
			if part.MinContractId != "" || part.MaxContractId != "" || part.MinCloseTime != "" || part.MaxCloseTime != "" || part.RowDigest != "0" {
				return fmt.Errorf("%s has no rows but ids [%q, %q], close times [%q, %q] and digest %s", what, part.MinContractId, part.MaxContractId, part.MinCloseTime, part.MaxCloseTime, part.RowDigest)
			}
		} else if !contractIdPattern.MatchString(part.MinContractId) || !contractIdPattern.MatchString(part.MaxContractId) || part.MinContractId < part.FromContractId || part.MaxContractId < part.MinContractId || part.ToContractId <= part.MaxContractId {
			return fmt.Errorf("%s holds contract ids [%q, %q], outside its range [%s, %s)", what, part.MinContractId, part.MaxContractId, part.FromContractId, part.ToContractId)
		}
		from = part.ToContractId
	}
	return nil
}

// The parts' figures summed, as an export's batches are.
func sumParts(parts []ManifestPart) (*exportTotals, error) {
	totals := &exportTotals{}
	for _, part := range parts {
		err := totals.add(&exportBatch{
			from:          part.FromContractId,
			to:            part.ToContractId,
			snapshotTime:  part.SnapshotTime,
			rows:          part.Rows,
			nullCloseRows: part.NullCloseRows,
			minContractId: part.MinContractId,
			maxContractId: part.MaxContractId,
			minCloseTime:  part.MinCloseTime,
			maxCloseTime:  part.MaxCloseTime,
			rowDigest:     part.RowDigest,
		})
		if err != nil {
			return nil, err
		}
	}
	return totals, nil
}

// Whether a copy in parts reads as an export writes it: its name, parts that
// cover the week's bounds with no gap, and figures and sizes that are the
// parts' sums. It does not read the parts' files.
func validateManifestParts(manifest *Manifest) error {
	name := strings.TrimSuffix(manifest.File, copySuffix)
	if match := exportNamePattern.FindStringSubmatch(name); !strings.HasSuffix(manifest.File, copySuffix) || match == nil || match[1] != manifest.Leaf {
		return fmt.Errorf("it names the copy %q, not <leaf>-<start>%s of %s", manifest.File, copySuffix, manifest.Leaf)
	}
	if len(manifest.Parts) == 0 {
		return errors.New("it lists no part")
	}
	if err := validateParts(manifest.Parts, name, manifest.LowerContractId, manifest.UpperContractId); err != nil {
		return err
	}
	if end := manifest.Parts[len(manifest.Parts)-1].ToContractId; end != manifest.UpperContractId {
		return fmt.Errorf("its parts end at %s, before the week's end %s", end, manifest.UpperContractId)
	}
	totals, err := sumParts(manifest.Parts)
	if err != nil {
		return err
	}
	copyBytes, fileBytes := int64(0), int64(0)
	for _, part := range manifest.Parts {
		copyBytes += part.CopyBytes
		fileBytes += part.FileBytes
	}
	switch {
	case totals.rows != manifest.Rows || totals.nullCloseRows != manifest.NullCloseRows:
		return fmt.Errorf("its parts hold %d rows (%d without a close time), not the week's %d (%d)", totals.rows, totals.nullCloseRows, manifest.Rows, manifest.NullCloseRows)
	case totals.digest.String() != manifest.RowDigest:
		return fmt.Errorf("its parts' row digests sum to %s, not the week's %s", totals.digest.String(), manifest.RowDigest)
	case totals.minContractId != manifest.MinContractId || totals.maxContractId != manifest.MaxContractId:
		return fmt.Errorf("its parts span [%s, %s], not the week's [%s, %s]", totals.minContractId, totals.maxContractId, manifest.MinContractId, manifest.MaxContractId)
	case totals.minCloseText != manifest.MinCloseTime || totals.maxCloseText != manifest.MaxCloseTime:
		return fmt.Errorf("its parts closed from %q to %q, not the week's %q to %q", totals.minCloseText, totals.maxCloseText, manifest.MinCloseTime, manifest.MaxCloseTime)
	case totals.snapshotTime != manifest.SnapshotTime:
		return fmt.Errorf("its first part's snapshot is %q, not the week's %q", totals.snapshotTime, manifest.SnapshotTime)
	case copyBytes != manifest.CopyBytes || fileBytes != manifest.FileBytes:
		return fmt.Errorf("its parts hold %d bytes of COPY text in %d bytes, not the week's %d in %d", copyBytes, fileBytes, manifest.CopyBytes, manifest.FileBytes)
	}
	return nil
}

// Reads a copy in parts back from storage: the manifest must validate
// (validateManifestParts), every part must match its own figures, and the
// parts in order its figures, sizes and hashes.
func verifyParts(dir string, manifest *Manifest) error {
	if err := validateManifestParts(manifest); err != nil {
		return err
	}
	readBack, err := readParts(dir, manifest)
	if err != nil {
		return err
	}
	if readBack.fileSha256 != manifest.FileSha256 || readBack.fileBytes != manifest.FileBytes {
		return fmt.Errorf("the parts are %d bytes with SHA-256 %s, not %d bytes with %s", readBack.fileBytes, readBack.fileSha256, manifest.FileBytes, manifest.FileSha256)
	}
	if readBack.copySha256 != manifest.CopySha256 || readBack.copyBytes != manifest.CopyBytes {
		return fmt.Errorf("the parts' COPY stream is %d bytes with SHA-256 %s, not %d bytes with %s", readBack.copyBytes, readBack.copySha256, manifest.CopyBytes, manifest.CopySha256)
	}
	return nil
}

// The parts of a copy read back in order, as one file and one COPY stream.
type partsReadBack struct {
	fileSha256 string
	fileBytes  int64
	copySha256 string
	copyBytes  int64
}

// Reads every part of the manifest back from storage in order, matching each
// against its own figures (verifyPart), and the parts' COPY streams in order,
// as one stream, against the manifest's figures and bounds: so no row repeats
// or goes out of order across parts. Returns the concatenation's sizes and
// hashes.
func readParts(dir string, manifest *Manifest) (*partsReadBack, error) {
	fileHash := sha256.New()
	fileCount := &countingWriter{}
	copyHash := sha256.New()
	copyCount := &countingWriter{}
	figures := &streamFigures{}
	for i := range manifest.Parts {
		part := &manifest.Parts[i]
		if err := verifyPart(filepath.Join(dir, part.File), part, io.MultiWriter(fileHash, fileCount), io.MultiWriter(copyHash, copyCount, figures)); err != nil {
			return nil, fmt.Errorf("part %d, %s: %w", i+1, part.File, err)
		}
	}
	if err := figures.Close(); err != nil {
		return nil, fmt.Errorf("the parts in order: %w", err)
	}
	if err := figures.match(manifest, "the parts in order"); err != nil {
		return nil, err
	}
	return &partsReadBack{
		fileSha256: hex.EncodeToString(fileHash.Sum(nil)),
		fileBytes:  fileCount.n,
		copySha256: hex.EncodeToString(copyHash.Sum(nil)),
		copyBytes:  copyCount.n,
	}, nil
}

// Reads one stored part back from storage, past the page cache where the
// platform allows, and matches it against its figures, as VerifyCopy does a
// whole copy: the file's size and SHA-256, the decompressed stream's size and
// SHA-256, and its lines' count, digest, ids inside the part's range and rows
// without a close time. The file's bytes also go to fileSink and the stream to
// copySink, in order.
func verifyPart(path string, part *ManifestPart, fileSink io.Writer, copySink io.Writer) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	dropCachedPages(file)
	fileHash := sha256.New()
	fileCount := &countingWriter{}
	// every byte read from the file passes the file's hash once, under the
	// buffer the decoder reads from
	stored := bufio.NewReaderSize(io.TeeReader(file, io.MultiWriter(fileHash, fileCount, fileSink)), 1024*1024)
	decoder, err := zstd.NewReader(stored, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return err
	}
	defer decoder.Close()
	copyHash := sha256.New()
	copyCount := &countingWriter{}
	figures := &streamFigures{}
	if _, err := io.Copy(io.MultiWriter(copyHash, copyCount, figures, copySink), decoder); err != nil {
		return err
	}
	// whatever follows the last frame still counts in the file's hash
	if _, err := io.Copy(io.Discard, stored); err != nil {
		return err
	}
	if err := figures.Close(); err != nil {
		return err
	}
	if got := hex.EncodeToString(fileHash.Sum(nil)); got != part.FileSha256 || fileCount.n != part.FileBytes {
		return fmt.Errorf("the file is %d bytes with SHA-256 %s, not %d bytes with %s", fileCount.n, got, part.FileBytes, part.FileSha256)
	}
	if got := hex.EncodeToString(copyHash.Sum(nil)); got != part.CopySha256 || copyCount.n != part.CopyBytes {
		return fmt.Errorf("the COPY stream is %d bytes with SHA-256 %s, not %d bytes with %s", copyCount.n, got, part.CopyBytes, part.CopySha256)
	}
	return figures.matchFigures("the stored part", part.Rows, part.NullCloseRows, part.MinContractId, part.MaxContractId, part.RowDigest, part.FromContractId, part.ToContractId, "its range")
}

// Whether the stored part has the size and SHA-256 recorded for it, read past
// the page cache: what a run checks of each part before it resumes after them.
func checkPartFile(path string, part *ManifestPart) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	dropCachedPages(file)
	fileHash := sha256.New()
	n, err := io.Copy(fileHash, bufio.NewReaderSize(file, 1024*1024))
	if err != nil {
		return err
	}
	if got := hex.EncodeToString(fileHash.Sum(nil)); got != part.FileSha256 || n != part.FileBytes {
		return fmt.Errorf("the file is %d bytes with SHA-256 %s, not %d bytes with %s", n, got, part.FileBytes, part.FileSha256)
	}
	return nil
}

// The week's unfinished export in settings.Dir to resume, or nil to start a
// new one. A progress file whose manifest exists is what a run that finished
// the week left: it is removed. An unfinished export that does not verify
// (loadExportProgress), or any of several, is abandoned (abandonExport). Part
// files the resumed export does not list, and its .partial files, are
// removed.
func resumeExport(leaf WeekLeaf, settings *ExportSettings) (*exportProgress, error) {
	paths, err := filepath.Glob(filepath.Join(settings.Dir, leaf.Leaf+"-*"+progressSuffix))
	if err != nil {
		return nil, err
	}
	unfinished := []string{}
	for _, path := range paths {
		name := strings.TrimSuffix(filepath.Base(path), progressSuffix)
		if _, err := os.Lstat(filepath.Join(settings.Dir, name+manifestSuffix)); err == nil {
			if err := os.Remove(path); err != nil {
				return nil, err
			}
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		unfinished = append(unfinished, path)
	}
	switch len(unfinished) {
	case 0:
		return nil, nil
	case 1:
	default:
		names := []string{}
		for _, path := range unfinished {
			names = append(names, filepath.Base(path))
		}
		reason := fmt.Errorf("the week has %d unfinished exports, %s", len(unfinished), strings.Join(names, ", "))
		for _, path := range unfinished {
			if err := abandonExport(path, reason, settings); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	progress, err := loadExportProgress(unfinished[0], leaf)
	if err != nil {
		if err := abandonExport(unfinished[0], err, settings); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if err := removeStrayParts(settings.Dir, progress.name(), progress.Parts, settings); err != nil {
		return nil, err
	}
	return progress, nil
}

// Reads a progress file as written: one JSON object of exactly its fields,
// named for its export, that validates for leaf, whose parts are each on
// storage with their recorded size and SHA-256.
func loadExportProgress(path string, leaf WeekLeaf) (*exportProgress, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	progress := &exportProgress{}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(progress); err != nil {
		return nil, fmt.Errorf("it does not read: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("it holds more than one JSON value")
	}
	if want := progress.name() + progressSuffix; filepath.Base(path) != want {
		return nil, fmt.Errorf("it is the progress file of %s, %s", progress.File, want)
	}
	if err := progress.validate(leaf); err != nil {
		return nil, err
	}
	for i := range progress.Parts {
		part := &progress.Parts[i]
		if err := checkPartFile(filepath.Join(filepath.Dir(path), part.File), part); err != nil {
			return nil, fmt.Errorf("part %d, %s: %w", i+1, part.File, err)
		}
	}
	return progress, nil
}

// Sets an unfinished export aside: its part files are removed, its progress
// file is renamed <name>.progress.abandoned.json, and settings.Abandoned is
// told. A name whose manifest exists is never touched.
func abandonExport(path string, reason error, settings *ExportSettings) error {
	dir := filepath.Dir(path)
	name := strings.TrimSuffix(filepath.Base(path), progressSuffix)
	if _, err := os.Lstat(filepath.Join(dir, name+manifestSuffix)); err == nil {
		return fmt.Errorf("%s has a manifest: its parts are a finished copy's", name)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := removeStrayParts(dir, name, nil, settings); err != nil {
		return err
	}
	if err := os.Rename(path, filepath.Join(dir, name+abandonedSuffix)); err != nil {
		return err
	}
	if err := syncDir(dir); err != nil {
		return err
	}
	settings.logf("%s: set aside, its parts removed, and the week starts again from its first batch: %s\n", filepath.Base(path), reason)
	if settings.Abandoned != nil {
		settings.Abandoned(path, reason)
	}
	return nil
}

// Removes the export's part files, and .partial files of parts, that keep does
// not list: what a stopped run left. Files of other names are left alone.
func removeStrayParts(dir string, name string, keep []ManifestPart, settings *ExportSettings) error {
	pattern := regexp.MustCompile(`^` + regexp.QuoteMeta(name) + `\.part[0-9]{6}` + regexp.QuoteMeta(copySuffix) + `(` + regexp.QuoteMeta(partialSuffix) + `)?$`)
	kept := map[string]bool{}
	for _, part := range keep {
		kept[part.File] = true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	removed := false
	for _, entry := range entries {
		if kept[entry.Name()] || !pattern.MatchString(entry.Name()) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		removed = true
		settings.logf("%s: removed, a part no progress file records\n", entry.Name())
	}
	if removed {
		return syncDir(dir)
	}
	return nil
}

// A part being written: the batches' COPY text through zstd into
// <part>.partial, with the figures of both sides.
type exportPartWriter struct {
	part        ManifestPart
	path        string
	partialPath string
	file        *os.File
	fileHash    hash.Hash
	fileCount   *countingWriter
	buffered    *bufio.Writer
	encoder     *zstd.Encoder
	copyHash    hash.Hash
	copyCount   *countingWriter
	figures     *streamFigures
	totals      *exportTotals
	// what the batches' COPY writes to
	stream io.Writer
}

// The export's next part, from the progress's next contract id. A .partial of
// the same part, left by a stopped run, is removed first.
func newExportPartWriter(settings *ExportSettings, progress *exportProgress) (*exportPartWriter, error) {
	name := partFileName(progress.name(), len(progress.Parts)+1)
	path := filepath.Join(settings.Dir, name)
	partialPath := path + partialSuffix
	if err := os.Remove(partialPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	file, err := os.OpenFile(partialPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return nil, err
	}
	writer := &exportPartWriter{
		part: ManifestPart{
			File:           name,
			FromContractId: progress.NextContractId,
			ExportHost:     settings.Host,
		},
		path:        path,
		partialPath: partialPath,
		file:        file,
		fileHash:    sha256.New(),
		fileCount:   &countingWriter{},
		copyHash:    sha256.New(),
		copyCount:   &countingWriter{},
		figures:     &streamFigures{},
		totals:      &exportTotals{},
	}
	writer.buffered = bufio.NewWriterSize(io.MultiWriter(file, writer.fileHash, writer.fileCount), 1024*1024)
	level := settings.Level
	if level == 0 {
		level = zstd.SpeedBetterCompression
	}
	encoder, err := zstd.NewWriter(writer.buffered, zstd.WithEncoderLevel(level), zstd.WithEncoderConcurrency(max(1, settings.Concurrency)))
	if err != nil {
		file.Close()
		os.Remove(partialPath)
		return nil, err
	}
	writer.encoder = encoder
	writer.stream = io.MultiWriter(encoder, writer.copyHash, writer.copyCount, writer.figures)
	return writer, nil
}

// Counts a batch whose COPY went into the part.
func (self *exportPartWriter) add(batch *exportBatch) error {
	if err := self.totals.add(batch); err != nil {
		return err
	}
	self.part.Batches++
	self.part.ToContractId = batch.to
	return nil
}

// Stops writing the part and removes it: it is not kept.
func (self *exportPartWriter) abort() {
	self.encoder.Close()
	if self.file != nil {
		self.file.Close()
	}
	os.Remove(self.partialPath)
}

// Closes the part, matches its COPY stream against its batches' figures,
// stores it under its name and reads it back from storage. Returns the part
// as it is recorded; on an error no file of it is kept.
func (self *exportPartWriter) finish(settings *ExportSettings) (part *ManifestPart, returnErr error) {
	stored := false
	defer func() {
		if returnErr != nil {
			if self.file != nil {
				self.file.Close()
			}
			os.Remove(self.partialPath)
			if stored {
				os.Remove(self.path)
			}
		}
	}()
	if err := self.encoder.Close(); err != nil {
		return nil, err
	}
	if err := self.buffered.Flush(); err != nil {
		return nil, err
	}
	if err := self.figures.Close(); err != nil {
		return nil, err
	}
	totals := self.totals
	self.part.SnapshotTime = totals.snapshotTime
	self.part.Rows = totals.rows
	self.part.NullCloseRows = totals.nullCloseRows
	self.part.MinContractId = totals.minContractId
	self.part.MaxContractId = totals.maxContractId
	self.part.MinCloseTime = totals.minCloseText
	self.part.MaxCloseTime = totals.maxCloseText
	self.part.RowDigest = totals.digest.String()
	self.part.CopySha256 = hex.EncodeToString(self.copyHash.Sum(nil))
	self.part.CopyBytes = self.copyCount.n
	self.part.FileSha256 = hex.EncodeToString(self.fileHash.Sum(nil))
	self.part.FileBytes = self.fileCount.n
	if err := self.figures.matchFigures("the part's COPY stream", self.part.Rows, self.part.NullCloseRows, self.part.MinContractId, self.part.MaxContractId, self.part.RowDigest, self.part.FromContractId, self.part.ToContractId, "its range"); err != nil {
		return nil, err
	}
	if err := self.file.Sync(); err != nil {
		return nil, err
	}
	err := self.file.Close()
	self.file = nil
	if err != nil {
		return nil, err
	}
	if err := os.Rename(self.partialPath, self.path); err != nil {
		return nil, err
	}
	stored = true
	if err := syncDir(settings.Dir); err != nil {
		return nil, err
	}
	// the stored part, read back from storage
	if err := verifyPart(self.path, &self.part, io.Discard, io.Discard); err != nil {
		return nil, fmt.Errorf("the stored part %s does not verify: %w", self.part.File, err)
	}
	self.part.VerifiedTime = settings.now().UTC().Format(time.RFC3339Nano)
	return &self.part, nil
}

// Records a finished part in the progress file, which is replaced atomically.
// When that fails the part's file is removed, and the progress is as before.
func (self *exportProgress) record(part *ManifestPart, leaf WeekLeaf, settings *ExportSettings) error {
	count := len(self.Parts)
	lastContractId, nextContractId, updateTime := self.LastContractId, self.NextContractId, self.UpdateTime
	self.Parts = append(self.Parts, *part)
	if 0 < part.Rows {
		self.LastContractId = part.MaxContractId
	}
	self.NextContractId = part.ToContractId
	self.UpdateTime = settings.now().UTC().Format(time.RFC3339Nano)
	err := self.validate(leaf)
	if err == nil {
		// the same atomic write as the manifests'
		err = writeReviewJson(self.path(settings.Dir), self)
	}
	if err != nil {
		self.Parts = self.Parts[:count]
		self.LastContractId, self.NextContractId, self.UpdateTime = lastContractId, nextContractId, updateTime
		os.Remove(filepath.Join(settings.Dir, part.File))
		return fmt.Errorf("record %s: %w", part.File, err)
	}
	settings.logf("%s: part %d kept, %d rows up to %s; %d rows in %d parts so far\n", self.Leaf, len(self.Parts), part.Rows, part.ToContractId, self.rows(), len(self.Parts))
	return nil
}

// The parts of a finished export do not make the week's copy: the export is
// set aside, never recorded.
var errPartsUnverified = errors.New("the week's parts do not verify as its copy")

// Finishes an export whose parts reach the week's end: every part is read
// back from storage once more (readParts), and the manifest, the parts' sums
// with the concatenation's hashes, is written and returned. The progress
// file is then removed. Parts that do not verify fail with
// errPartsUnverified, and nothing is written.
func finishExport(leaf WeekLeaf, settings *ExportSettings, progress *exportProgress) (*Manifest, error) {
	unverified := func(err error) error {
		return fmt.Errorf("%w: %w", errPartsUnverified, err)
	}
	if err := progress.validate(leaf); err != nil {
		return nil, unverified(err)
	}
	if !progress.complete() {
		return nil, unverified(fmt.Errorf("its parts end at %s, before the week's end %s", progress.NextContractId, progress.UpperContractId))
	}
	manifest := &Manifest{
		Format:          PartsManifestFormat,
		Leaf:            progress.Leaf,
		WeekStart:       progress.WeekStart,
		LowerContractId: progress.LowerContractId,
		UpperContractId: progress.UpperContractId,
		File:            progress.File,
		ExportHost:      settings.Host,
		Parts:           slices.Clone(progress.Parts),
	}
	totals, err := sumParts(manifest.Parts)
	if err != nil {
		return nil, unverified(err)
	}
	// the first part's first batch's clock: the copy holds the rows each
	// batch read from then on
	manifest.SnapshotTime = totals.snapshotTime
	manifest.Rows = totals.rows
	manifest.NullCloseRows = totals.nullCloseRows
	manifest.MinContractId = totals.minContractId
	manifest.MaxContractId = totals.maxContractId
	manifest.MinCloseTime = totals.minCloseText
	manifest.MaxCloseTime = totals.maxCloseText
	manifest.RowDigest = totals.digest.String()
	for _, part := range manifest.Parts {
		manifest.CopyBytes += part.CopyBytes
		manifest.FileBytes += part.FileBytes
	}
	if err := validateManifestParts(manifest); err != nil {
		return nil, unverified(err)
	}
	// every part, read back from storage once more, and the parts in order
	// as one copy
	readBack, err := readParts(settings.Dir, manifest)
	if err != nil {
		return nil, unverified(err)
	}
	manifest.CopySha256 = readBack.copySha256
	manifest.FileSha256 = readBack.fileSha256
	if readBack.copyBytes != manifest.CopyBytes || readBack.fileBytes != manifest.FileBytes {
		return nil, unverified(fmt.Errorf("the stored parts are %d bytes of %d bytes of COPY text, not %d of %d", readBack.fileBytes, readBack.copyBytes, manifest.FileBytes, manifest.CopyBytes))
	}
	manifest.VerifiedTime = settings.now().UTC().Format(time.RFC3339Nano)
	if err := WriteManifest(filepath.Join(settings.Dir, ManifestPathOf(manifest.File)), manifest); err != nil {
		return nil, err
	}
	// a progress file that outlives its manifest is removed by the next run
	if err := os.Remove(progress.path(settings.Dir)); err == nil {
		syncDir(settings.Dir)
	}
	return manifest, nil
}

// The stored bytes of a copy: its one file, or its parts concatenated in
// order, which zstd reads as one stream of frames.
func openStoredCopy(dir string, manifest *Manifest) (io.ReadCloser, error) {
	if manifest.Format != PartsManifestFormat {
		return os.Open(filepath.Join(dir, manifest.File))
	}
	stored := &storedParts{}
	readers := []io.Reader{}
	for _, part := range manifest.Parts {
		file, err := os.Open(filepath.Join(dir, part.File))
		if err != nil {
			stored.Close()
			return nil, err
		}
		stored.files = append(stored.files, file)
		readers = append(readers, file)
	}
	stored.Reader = io.MultiReader(readers...)
	return stored, nil
}

// A copy's parts, read in order as one file.
type storedParts struct {
	io.Reader
	files []*os.File
}

func (self *storedParts) Close() error {
	var first error
	for _, file := range self.files {
		if err := file.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}
