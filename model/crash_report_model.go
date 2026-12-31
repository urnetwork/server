package model

// Crash and hang reports the apps send when the user answers Send to the
// prompt that asks about the reports the app kept on the device (sdk
// crash_reports.go, crash_report_view_controller.go). Owner, 2026-12-08:
// "Store the recent crash reports by default, and then on next start if there
// are any stored, ask the user if they want to send."
//
// A report is stored in MinIO, in the feedback log bucket (vault minio.yml
// `feedback_log_bucket`) under the crash/ prefix, one object per report, and
// expires after CrashReportSettings.Retention (a code-owned ILM rule,
// CrashReportLifecycleRules, and the upload reaper, controller
// blob_reaper.go, which removes expired reports whether or not MinIO's
// lifecycle scanner runs). The object holds the report re-encoded from an
// allow list (NormalizeCrashReport): its kind, the app's version and build,
// the os version, the device's model, the cpu architecture, the bundle id, the
// day it happened, the exception's type, code and signal, an objective-c
// exception's name and class, the termination reason, a hang's duration, and
// the call stacks as binary names, binary uuids, offsets and sample counts, or
// as function names with their source file's name and line.
// Nothing of who sent it: no network, user or client id, no address, no time
// finer than the day it was stored. bringyourctl crash-reports lists and reads
// them (ListCrashReports, GetCrashReport), and nothing else does.

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// The object-key namespace of the reports in the feedback log bucket.
const CrashReportKeyPrefix = "crash"

// The kinds and sources of a report, and the platforms that send one.
const (
	CrashReportKindCrash = "crash"
	CrashReportKindHang  = "hang"
	// apple's MetricKit
	CrashReportSourceMetricKit = "metrickit"
	// the crash output of the Go runtime, an uncaught Java or Kotlin exception,
	// and a crash of the app's native code (sdk crash_files.go)
	CrashReportSourceGo     = "go"
	CrashReportSourceJava   = "java"
	CrashReportSourceNative = "native"
)

var crashReportSources = []string{
	CrashReportSourceMetricKit,
	CrashReportSourceGo,
	CrashReportSourceJava,
	CrashReportSourceNative,
}

var crashReportPlatforms = []string{"ios", "macos", "android", "windows", "linux"}

// The day layout of a report and of its key.
const crashReportDayLayout = "2006-01-02"

// The highest line of a source file a frame keeps.
const crashReportMaxLine = 10_000_000

// The bounds of a stored report and how long it is kept.
type CrashReportSettings struct {
	// how long a stored report is kept: the bucket's ILM rule on crash/
	Retention time.Duration
	// the largest report, its json as stored, in bytes
	MaxReportByteCount int
	// the most reports one request sends
	MaxReportsPerRequest int
	// the most call stacks (threads) of a report, the most frames of all of
	// them, and the deepest frame
	MaxCallStackCount int
	MaxFrameCount     int
	MaxFrameDepth     int
	// the longest text of each kind
	MaxTokenLength        int
	MaxBinaryNameLength   int
	MaxFunctionNameLength int
	MaxReasonLength       int
	// how far back a report being stored is looked for under the days before
	// its own (StoreCrashReport): a resend that crossed midnight (utc) finds
	// the copy its first send stored. Each day back is one list of the store
	// per report. Non-positive looks under the report's own day only.
	ResendLookback time.Duration
}

// A new value on every call.
func DefaultCrashReportSettings() *CrashReportSettings {
	return &CrashReportSettings{
		Retention:             30 * 24 * time.Hour,
		MaxReportByteCount:    256 * 1024,
		MaxReportsPerRequest:  10,
		MaxCallStackCount:     64,
		MaxFrameCount:         4096,
		MaxFrameDepth:         512,
		MaxTokenLength:        64,
		MaxBinaryNameLength:   128,
		MaxFunctionNameLength: 256,
		MaxReasonLength:       200,
		// the day before: a resend comes seconds after its first send. The
		// sdk's resend at its next start can be later, and is stored again
		// under its own day
		ResendLookback: 24 * time.Hour,
	}
}

// CrashReport is one report as the sdk sends it (sdk crashReport) and as it is
// stored. Only these fields are read; anything else in a request is dropped.
type CrashReport struct {
	ReportId           string                  `json:"report_id"`
	Platform           string                  `json:"platform"`
	Source             string                  `json:"source"`
	Kind               string                  `json:"kind"`
	Day                string                  `json:"day,omitempty"`
	AppVersion         string                  `json:"app_version,omitempty"`
	AppBuild           string                  `json:"app_build,omitempty"`
	OsVersion          string                  `json:"os_version,omitempty"`
	DeviceType         string                  `json:"device_type,omitempty"`
	Architecture       string                  `json:"architecture,omitempty"`
	BundleId           string                  `json:"bundle_id,omitempty"`
	ExceptionType      *int                    `json:"exception_type,omitempty"`
	ExceptionCode      string                  `json:"exception_code,omitempty"`
	Signal             *int                    `json:"signal,omitempty"`
	ExceptionName      string                  `json:"exception_name,omitempty"`
	ExceptionClass     string                  `json:"exception_class,omitempty"`
	TerminationReason  string                  `json:"termination_reason,omitempty"`
	HangDuration       string                  `json:"hang_duration,omitempty"`
	CallStackPerThread bool                    `json:"call_stack_per_thread"`
	CallStacks         []*CrashReportCallStack `json:"call_stacks"`
	Truncated          bool                    `json:"truncated,omitempty"`
}

type CrashReportCallStack struct {
	ThreadAttributed bool                `json:"thread_attributed"`
	Frames           []*CrashReportFrame `json:"frames"`
}

type CrashReportFrame struct {
	BinaryName string `json:"binary_name,omitempty"`
	BinaryUuid string `json:"binary_uuid,omitempty"`
	Offset     uint64 `json:"offset"`
	// a function by its name, in place of a binary and an offset, with its
	// source file's name, never a path, and the line
	Function    string              `json:"function,omitempty"`
	File        string              `json:"file,omitempty"`
	Line        int                 `json:"line,omitempty"`
	SampleCount int                 `json:"sample_count,omitempty"`
	SubFrames   []*CrashReportFrame `json:"sub_frames,omitempty"`
}

// StoredCrashReport is a stored object: the report and the day it was
// stored.
type StoredCrashReport struct {
	StoredDay string       `json:"stored_day"`
	Report    *CrashReport `json:"report"`
}

// NormalizeCrashReport is the report as it is stored: the identifying fields
// checked, each other field kept only when it is a value of its kind within
// its bound, the call stacks within theirs (Truncated when cut). An error
// refuses the report: no id, an unknown platform, source or kind, a report
// that does not say what happened (saysWhatHappened), or one too large.
func NormalizeCrashReport(report *CrashReport, settings *CrashReportSettings) (*CrashReport, error) {
	if report == nil {
		return nil, errors.New("no report")
	}
	reportId, ok := crashReportIdOf(report.ReportId)
	if !ok {
		return nil, errors.New("report_id is not an id")
	}
	if !slices.Contains(crashReportPlatforms, report.Platform) {
		return nil, fmt.Errorf("unknown platform")
	}
	if !slices.Contains(crashReportSources, report.Source) {
		return nil, fmt.Errorf("unknown source")
	}
	if report.Kind != CrashReportKindCrash && report.Kind != CrashReportKindHang {
		return nil, fmt.Errorf("unknown kind")
	}
	out := &CrashReport{
		ReportId:           reportId,
		Platform:           report.Platform,
		Source:             report.Source,
		Kind:               report.Kind,
		Day:                crashReportDay(report.Day),
		AppVersion:         crashReportToken(report.AppVersion, settings.MaxTokenLength, isCrashReportVersionByte),
		AppBuild:           crashReportToken(report.AppBuild, settings.MaxTokenLength, isCrashReportVersionByte),
		OsVersion:          crashReportToken(report.OsVersion, settings.MaxTokenLength, isCrashReportOsVersionByte),
		DeviceType:         crashReportToken(report.DeviceType, settings.MaxTokenLength, isCrashReportDeviceTypeByte),
		Architecture:       crashReportToken(report.Architecture, settings.MaxTokenLength, isCrashReportIdentifierByte),
		BundleId:           crashReportToken(report.BundleId, settings.MaxTokenLength, isCrashReportBundleIdByte),
		ExceptionCode:      crashReportExceptionCode(report.ExceptionCode),
		ExceptionName:      crashReportToken(report.ExceptionName, settings.MaxTokenLength, isCrashReportIdentifierByte),
		ExceptionClass:     crashReportToken(report.ExceptionClass, settings.MaxTokenLength, isCrashReportIdentifierByte),
		TerminationReason:  crashReportReason(report.TerminationReason, settings.MaxReasonLength),
		HangDuration:       crashReportToken(report.HangDuration, settings.MaxTokenLength, isCrashReportMeasureByte),
		CallStackPerThread: report.CallStackPerThread,
		Truncated:          report.Truncated,
	}
	if report.ExceptionType != nil && 0 <= *report.ExceptionType && *report.ExceptionType <= 0xffff {
		exceptionType := *report.ExceptionType
		out.ExceptionType = &exceptionType
	}
	if report.Signal != nil && 0 <= *report.Signal && *report.Signal <= 0xffff {
		signal := *report.Signal
		out.Signal = &signal
	}
	frameCount := 0
	out.CallStacks = []*CrashReportCallStack{}
	for _, callStack := range report.CallStacks {
		if callStack == nil {
			continue
		}
		if settings.MaxCallStackCount <= len(out.CallStacks) {
			out.Truncated = true
			break
		}
		var truncated bool
		stack := &CrashReportCallStack{ThreadAttributed: callStack.ThreadAttributed}
		stack.Frames, frameCount, truncated = normalizeCrashReportFrames(callStack.Frames, 1, frameCount, settings)
		if truncated {
			out.Truncated = true
		}
		out.CallStacks = append(out.CallStacks, stack)
	}
	if !out.saysWhatHappened() {
		return nil, errors.New("it does not say what happened")
	}
	content, err := json.Marshal(&StoredCrashReport{StoredDay: crashReportDayLayout, Report: out})
	if err != nil {
		return nil, err
	}
	if settings.MaxReportByteCount < len(content) {
		return nil, fmt.Errorf("report larger than %d bytes", settings.MaxReportByteCount)
	}
	return out, nil
}

// Whether the report says anything of what happened: a fact of the exception,
// the signal or the termination, how long a hang took, or a frame of a binary.
// The app, the os and the device alone say where, and nothing can be done with
// that. The sdk keeps no such report (sdk crashReport.saysWhatHappened).
func (self *CrashReport) saysWhatHappened() bool {
	if self.ExceptionType != nil || self.ExceptionCode != "" || self.Signal != nil ||
		self.ExceptionName != "" || self.ExceptionClass != "" ||
		self.TerminationReason != "" || self.HangDuration != "" {
		return true
	}
	return slices.ContainsFunc(self.CallStacks, func(callStack *CrashReportCallStack) bool {
		return crashReportFramesNameAPlace(callStack.Frames)
	})
}

// Whether a frame names its function, or its binary by name or uuid: an offset
// alone is into nothing.
func crashReportFramesNameAPlace(frames []*CrashReportFrame) bool {
	return slices.ContainsFunc(frames, func(frame *CrashReportFrame) bool {
		return frame.Function != "" || frame.BinaryName != "" || frame.BinaryUuid != "" || crashReportFramesNameAPlace(frame.SubFrames)
	})
}

func normalizeCrashReportFrames(frames []*CrashReportFrame, depth int, frameCount int, settings *CrashReportSettings) ([]*CrashReportFrame, int, bool) {
	out := []*CrashReportFrame{}
	truncated := false
	for _, frame := range frames {
		if frame == nil {
			continue
		}
		if settings.MaxFrameDepth < depth || settings.MaxFrameCount <= frameCount {
			return out, frameCount, true
		}
		normal := &CrashReportFrame{
			BinaryName: crashReportToken(frame.BinaryName, settings.MaxBinaryNameLength, isCrashReportBinaryNameByte),
			BinaryUuid: crashReportBinaryUuid(frame.BinaryUuid),
			Offset:     frame.Offset,
			Function:   crashReportFunction(frame.Function, settings.MaxFunctionNameLength),
		}
		if normal.Function != "" {
			// a file without its function is no place
			normal.File = crashReportToken(frame.File, settings.MaxBinaryNameLength, isCrashReportBinaryNameByte)
			if normal.File != "" && 0 < frame.Line && frame.Line <= crashReportMaxLine {
				normal.Line = frame.Line
			}
		}
		if 0 < frame.SampleCount {
			normal.SampleCount = frame.SampleCount
		}
		frameCount += 1
		out = append(out, normal)
		if 0 < len(frame.SubFrames) {
			var subTruncated bool
			normal.SubFrames, frameCount, subTruncated = normalizeCrashReportFrames(frame.SubFrames, depth+1, frameCount, settings)
			if subTruncated {
				truncated = true
			}
			if len(normal.SubFrames) == 0 {
				normal.SubFrames = nil
			}
		}
	}
	return out, frameCount, truncated
}

// a value of a kind: trimmed, at most maxLength bytes, each byte one allowed
// accepts; "" otherwise. Never cut or mangled.
func crashReportToken(value string, maxLength int, allowed func(c byte) bool) string {
	value = strings.TrimSpace(value)
	if value == "" || maxLength < len(value) {
		return ""
	}
	for i := 0; i < len(value); i += 1 {
		if !allowed(value[i]) {
			return ""
		}
	}
	return value
}

func isCrashReportLetterOrDigit(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9'
}

func isCrashReportVersionByte(c byte) bool {
	return isCrashReportLetterOrDigit(c) || c == '.' || c == '-' || c == '_' || c == '+'
}

func isCrashReportBundleIdByte(c byte) bool {
	return isCrashReportLetterOrDigit(c) || c == '.' || c == '-' || c == '_'
}

func isCrashReportOsVersionByte(c byte) bool {
	return isCrashReportLetterOrDigit(c) || c == ' ' || c == '.' || c == '(' || c == ')' || c == '-' || c == '_'
}

func isCrashReportIdentifierByte(c byte) bool {
	return isCrashReportLetterOrDigit(c) || c == '_' || c == '.' || c == '-'
}

func isCrashReportDeviceTypeByte(c byte) bool {
	return isCrashReportLetterOrDigit(c) || c == ',' || c == '.' || c == '_' || c == '-'
}

func isCrashReportBinaryNameByte(c byte) bool {
	return isCrashReportLetterOrDigit(c) || c == '.' || c == '_' || c == '-' || c == '+' || c == ' '
}

// A function's name, "" for anything else. A path of the person's machine is not
// one: a name has "/" only between the parts of a Go package.
func crashReportFunction(value string, maxLength int) string {
	function := crashReportToken(value, maxLength, isCrashReportFunctionByte)
	if strings.HasPrefix(function, "/") {
		return ""
	}
	return function
}

// A byte of a function's name as Go and Java print it, such as
// example.com/app.(*Client).run.func1 or com.example.Main$go$1.<init>.
func isCrashReportFunctionByte(c byte) bool {
	return isCrashReportLetterOrDigit(c) || strings.IndexByte("._-/$*()[]<>,", c) != -1
}

func isCrashReportMeasureByte(c byte) bool {
	return isCrashReportLetterOrDigit(c) || c == ' ' || c == '.' || c == ','
}

func isCrashReportHex(value string, length int) bool {
	if len(value) != length {
		return false
	}
	for i := 0; i < len(value); i += 1 {
		c := value[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

// a report's id as its object is named: 32 lower case hex digits, whatever the
// spelling it came in
func crashReportIdOf(value string) (string, bool) {
	reportId, err := server.ParseId(value)
	if err != nil {
		return "", false
	}
	return hex.EncodeToString(reportId.Bytes()), true
}

// a day yyyy-mm-dd, "" otherwise
func crashReportDay(value string) string {
	if _, err := time.Parse(crashReportDayLayout, value); err != nil {
		return ""
	}
	return value
}

// an exception code 0x and at most 8 hex digits, "" otherwise: a wider one
// can hold an address
func crashReportExceptionCode(value string) string {
	digits, ok := strings.CutPrefix(value, "0x")
	if !ok || digits == "" || 8 < len(digits) {
		return ""
	}
	for i := 0; i < len(digits); i += 1 {
		c := digits[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return ""
		}
	}
	return value
}

// a binary uuid, upper case with dashes, "" otherwise
func crashReportBinaryUuid(value string) string {
	compact := strings.ReplaceAll(strings.ToUpper(strings.TrimSpace(value)), "-", "")
	if len(compact) != 32 {
		return ""
	}
	for i := 0; i < len(compact); i += 1 {
		c := compact[i]
		if !('0' <= c && c <= '9' || 'A' <= c && c <= 'F') {
			return ""
		}
	}
	return compact[0:8] + "-" + compact[8:12] + "-" + compact[12:16] + "-" + compact[16:20] + "-" + compact[20:32]
}

// The termination reason as the sdk sanitized it: one line of printable
// ascii within the bound; "" when it is not, or holds what the sdk redacts
// (a path, an email address).
func crashReportReason(value string, maxLength int) string {
	value = strings.TrimSpace(value)
	if value == "" || maxLength < len(value) {
		return ""
	}
	for i := 0; i < len(value); i += 1 {
		c := value[i]
		if c < 0x20 || 0x7e < c {
			return ""
		}
	}
	if strings.Contains(value, "/") || strings.Contains(value, "@") {
		return ""
	}
	return value
}

// Returns the store of the crash reports, or ok=false when it is off. It is on
// exactly when feedback log storage is: the vault minio.yml names a
// `feedback_log_bucket` and a minio authority. A local blob backend stores no
// reports.
func LoadCrashReportStore() (store server.BlobStore, ok bool) {
	config, present := server.LoadBlobStoreConfig()
	if !present || config.Local || config.FeedbackLogBucket == "" {
		return nil, false
	}
	crashConfig := *config
	crashConfig.Bucket = config.FeedbackLogBucket
	crashConfig.Prefix = CrashReportKeyPrefix
	store, err := server.NewBlobStore(&crashConfig)
	if err != nil {
		glog.Infof("[crash]crash report store disabled: %s\n", err)
		return nil, false
	}
	return store, true
}

// Expires every stored report after the retention; applied with the bucket's
// other code-owned rules (controller ApplyBlobRetention).
func CrashReportLifecycleRules(store server.BlobStore, settings *CrashReportSettings) []server.BlobLifecycleRule {
	return []server.BlobLifecycleRule{
		{
			KeyPrefix: store.Prefix() + "/",
			TTL:       settings.Retention,
		},
	}
}

// The key of a report: crash/<stored day>/<platform>/<report id>.json.
func CrashReportKey(store server.BlobStore, storedDay string, platform string, reportId string) string {
	return fmt.Sprintf("%s/%s/%s/%s.json", store.Prefix(), storedDay, platform, reportId)
}

// Stores one normalized report, once: a report already stored under its id
// (an upload retried) is left as it is. Returns whether it was stored now. A
// report under another id is another report. Two copies of one report stored
// at once on one day are stored once (PutIfAbsent); two that straddle
// midnight at once can each store it under its own day, a duplicate of a
// diagnostic that no invariant counts.
func StoreCrashReport(ctx context.Context, store server.BlobStore, report *CrashReport, settings *CrashReportSettings, now time.Time) (bool, error) {
	storedDay := now.UTC().Format(crashReportDayLayout)
	// the days before the report's own that a resend of it reaches back to
	// (ResendLookback): its first send stored it under one of them when the
	// two straddle midnight
	today := now.UTC().Truncate(24 * time.Hour)
	for day := now.UTC().Add(-settings.ResendLookback).Truncate(24 * time.Hour); day.Before(today); day = day.Add(24 * time.Hour) {
		key := CrashReportKey(store, day.Format(crashReportDayLayout), report.Platform, report.ReportId)
		objects, err := store.List(ctx, key)
		if err != nil {
			return false, err
		}
		for _, object := range objects {
			if object.Key == key {
				return false, nil
			}
		}
	}
	content, err := json.Marshal(&StoredCrashReport{StoredDay: storedDay, Report: report})
	if err != nil {
		return false, err
	}
	temporary, err := os.CreateTemp("", "urnetwork-crash-report-*.json")
	if err != nil {
		return false, err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	_, err = temporary.Write(content)
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return false, err
	}
	// the day's own retries are kept once; a report retried later than
	// ResendLookback is stored again under its day
	return store.PutIfAbsent(ctx, CrashReportKey(store, storedDay, report.Platform, report.ReportId), temporaryPath, "application/json")
}

// CrashReportListing is a stored report's place: what its key says.
type CrashReportListing struct {
	ReportId  string `json:"report_id"`
	Platform  string `json:"platform"`
	StoredDay string `json:"stored_day"`
	Key       string `json:"key"`
	ByteCount int64  `json:"byte_count"`
}

// The listing of a key, ok=false when it is not a report's.
func crashReportListingOf(store server.BlobStore, object server.BlobObject) (*CrashReportListing, bool) {
	rest, ok := strings.CutPrefix(object.Key, store.Prefix()+"/")
	if !ok {
		return nil, false
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 3 {
		return nil, false
	}
	storedDay, platform, name := parts[0], parts[1], parts[2]
	reportId, ok := strings.CutSuffix(name, ".json")
	if !ok || crashReportDay(storedDay) == "" || !slices.Contains(crashReportPlatforms, platform) || !isCrashReportHex(reportId, 32) {
		return nil, false
	}
	return &CrashReportListing{
		ReportId:  reportId,
		Platform:  platform,
		StoredDay: storedDay,
		Key:       object.Key,
		ByteCount: object.Size,
	}, true
}

// Lists the reports stored on or after since's day, the oldest first, at most
// limit (0: no bound).
func ListCrashReports(ctx context.Context, store server.BlobStore, since time.Time, limit int) ([]*CrashReportListing, error) {
	objects, err := store.List(ctx, store.Prefix()+"/")
	if err != nil {
		return nil, err
	}
	sinceDay := since.UTC().Format(crashReportDayLayout)
	listings := []*CrashReportListing{}
	for _, object := range objects {
		listing, ok := crashReportListingOf(store, object)
		if !ok || listing.StoredDay < sinceDay {
			continue
		}
		listings = append(listings, listing)
	}
	slices.SortFunc(listings, func(a *CrashReportListing, b *CrashReportListing) int {
		if c := strings.Compare(a.StoredDay, b.StoredDay); c != 0 {
			return c
		}
		return strings.Compare(a.Key, b.Key)
	})
	if 0 < limit && limit < len(listings) {
		listings = listings[:limit]
	}
	return listings, nil
}

// ErrCrashReportNotFound: no stored report has the id.
var ErrCrashReportNotFound = errors.New("crash report not found")

// Reads one stored report by its id.
func GetCrashReport(ctx context.Context, store server.BlobStore, reportId string, settings *CrashReportSettings) (*StoredCrashReport, error) {
	reportId, ok := crashReportIdOf(reportId)
	if !ok {
		return nil, ErrCrashReportNotFound
	}
	objects, err := store.List(ctx, store.Prefix()+"/")
	if err != nil {
		return nil, err
	}
	for _, object := range objects {
		listing, ok := crashReportListingOf(store, object)
		if !ok || listing.ReportId != reportId {
			continue
		}
		reader, err := store.Get(ctx, listing.Key)
		if err != nil {
			return nil, err
		}
		content, err := io.ReadAll(io.LimitReader(reader, int64(settings.MaxReportByteCount)+1))
		reader.Close()
		if err != nil {
			return nil, err
		}
		if settings.MaxReportByteCount < len(content) {
			return nil, fmt.Errorf("stored report larger than %d bytes", settings.MaxReportByteCount)
		}
		var stored StoredCrashReport
		decoder := json.NewDecoder(bytes.NewReader(content))
		if err := decoder.Decode(&stored); err != nil {
			return nil, err
		}
		return &stored, nil
	}
	return nil, ErrCrashReportNotFound
}
