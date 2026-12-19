package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026"
)

// One object of feedbackLogsTestStore.
type feedbackLogsTestObject struct {
	body []byte
	// the listed size; zero lists len(body)
	size     int64
	modified time.Time
}

// An in-memory feedback log bucket. It has every server.ReapableBlobStore
// method, so a command that widened its reader could reach a write; a write
// is counted and changes nothing.
type feedbackLogsTestStore struct {
	objects    map[string]*feedbackLogsTestObject
	listCalls  int
	writeCalls []string
}

func newFeedbackLogsTestStore() *feedbackLogsTestStore {
	return &feedbackLogsTestStore{objects: map[string]*feedbackLogsTestObject{}}
}

func (self *feedbackLogsTestStore) add(key string, body []byte, modified time.Time) {
	self.objects[key] = &feedbackLogsTestObject{body: body, modified: modified}
}

func (self *feedbackLogsTestStore) Put(ctx context.Context, key string, localPath string, contentType string) error {
	self.writeCalls = append(self.writeCalls, "Put "+key)
	return errors.New("read only")
}

func (self *feedbackLogsTestStore) PutIfAbsent(ctx context.Context, key string, localPath string, contentType string) (bool, error) {
	self.writeCalls = append(self.writeCalls, "PutIfAbsent "+key)
	return false, errors.New("read only")
}

func (self *feedbackLogsTestStore) RemoveObjects(ctx context.Context, keys []string) ([]string, error) {
	self.writeCalls = append(self.writeCalls, "RemoveObjects "+strings.Join(keys, ","))
	return nil, errors.New("read only")
}

func (self *feedbackLogsTestStore) SetLifecycle(ctx context.Context, rules []server.BlobLifecycleRule) error {
	self.writeCalls = append(self.writeCalls, "SetLifecycle")
	return errors.New("read only")
}

func (self *feedbackLogsTestStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	object, ok := self.objects[key]
	if !ok {
		return nil, errors.New("no such key")
	}
	return io.NopCloser(bytes.NewReader(object.body)), nil
}

func (self *feedbackLogsTestStore) List(ctx context.Context, keyPrefix string) ([]server.BlobObject, error) {
	return nil, errors.New("not used")
}

func (self *feedbackLogsTestStore) ListModifiedPage(ctx context.Context, keyPrefix string, startAfter string, limit int) ([]server.BlobObjectModified, bool, error) {
	self.listCalls += 1
	if limit <= 0 || server.MaximumBlobListPageObjects < limit {
		return nil, false, fmt.Errorf("page limit %d", limit)
	}
	keys := []string{}
	for key := range self.objects {
		if strings.HasPrefix(key, keyPrefix) && startAfter < key {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	more := limit < len(keys)
	if more {
		keys = keys[:limit]
	}
	page := []server.BlobObjectModified{}
	for _, key := range keys {
		object := self.objects[key]
		size := object.size
		if size == 0 {
			size = int64(len(object.body))
		}
		page = append(page, server.BlobObjectModified{Key: key, Size: size, LastModified: object.modified})
	}
	return page, more, nil
}

func (self *feedbackLogsTestStore) Bucket() string    { return "feedback-logs-test" }
func (self *feedbackLogsTestStore) Prefix() string    { return "logs" }
func (self *feedbackLogsTestStore) Authority() string { return "memory" }

var _ server.ReapableBlobStore = (*feedbackLogsTestStore)(nil)

var feedbackLogsTestNow = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

// Replaces the command's store and clock with store and feedbackLogsTestNow
// for the test, and returns settings with a two-object page, so every listing
// pages, and a private directory of the test's own as the default out parent.
func useFeedbackLogsTestStore(t *testing.T, store *feedbackLogsTestStore) *feedbackLogsSettings {
	t.Helper()
	previousLoad, previousNow := loadFeedbackLogReaderForCtl, feedbackLogsNow
	loadFeedbackLogReaderForCtl = func() (feedbackLogReader, error) { return store, nil }
	feedbackLogsNow = func() time.Time { return feedbackLogsTestNow }
	t.Cleanup(func() {
		loadFeedbackLogReaderForCtl, feedbackLogsNow = previousLoad, previousNow
		if len(store.writeCalls) != 0 {
			t.Errorf("the command wrote to the store: %v", store.writeCalls)
		}
	})
	settings := defaultFeedbackLogsSettings()
	settings.ListPageObjectCount = 2
	settings.OutParentDir = t.TempDir()
	return settings
}

func runFeedbackLogs(t *testing.T, settings *feedbackLogsSettings, args ...string) (int, string, string) {
	t.Helper()
	opts, err := parseFeedbackLogsArgs(args)
	if err != nil {
		t.Fatal(args, err)
	}
	var stdout, stderr bytes.Buffer
	code := feedbackLogsCommand(opts, settings, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func parseFeedbackLogsArgs(args []string) (docopt.Opts, error) {
	return (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, args, "test")
}

func feedbackLogsTestId(n int) server.Id {
	return server.RequireParseId(fmt.Sprintf("00000000-0000-0000-0000-%012d", n))
}

func decodeFeedbackLogListings(t *testing.T, stdout string) []feedbackLogListing {
	t.Helper()
	listings := []feedbackLogListing{}
	decoder := json.NewDecoder(strings.NewReader(stdout))
	for decoder.More() {
		var listing feedbackLogListing
		if err := decoder.Decode(&listing); err != nil {
			t.Fatal(err)
		}
		listings = append(listings, listing)
	}
	return listings
}

func TestFeedbackLogsCommandLine(t *testing.T) {
	feedbackId := feedbackLogsTestId(1).String()
	for _, args := range [][]string{
		{"feedback-logs", "list"},
		{"feedback-logs", "list", "--since=2h"},
		{"feedback-logs", "list", "--since=2026-12-17T00:00:00Z", "--limit=5"},
		{"feedback-logs", "get", feedbackId},
		{"feedback-logs", "get", feedbackId, "--out=feedback.zip"},
	} {
		opts, err := parseFeedbackLogsArgs(args)
		if err != nil {
			t.Fatal(args, err)
		}
		if feedbackLogs, _ := opts.Bool("feedback-logs"); !feedbackLogs {
			t.Fatal("not feedback-logs", args)
		}
	}
	for _, args := range [][]string{
		{"feedback-logs"},
		{"feedback-logs", "get"},
		{"feedback-logs", "list", "extra"},
		{"feedback-logs", "delete", feedbackId},
		{"feedback-logs", "put", feedbackId},
		{"feedback-logs", "list", "--out=feedback.zip"},
	} {
		if _, err := parseFeedbackLogsArgs(args); err == nil {
			t.Fatal("an invalid command line was accepted", args)
		}
	}
}

// list prints every stored feedback zip, both key forms, the newest first,
// and skips keys that are not a feedback zip's.
func TestFeedbackLogsListNewestFirst(t *testing.T) {
	store := newFeedbackLogsTestStore()
	settings := useFeedbackLogsTestStore(t, store)
	networkId := feedbackLogsTestId(900)
	store.add("logs/feedback_"+feedbackLogsTestId(1).String()+".zip", []byte("one"), feedbackLogsTestNow.Add(-3*time.Hour))
	store.add("logs/feedback_"+feedbackLogsTestId(2).String()+".zip", []byte("two!"), feedbackLogsTestNow.Add(-time.Minute))
	store.add("logs/network_"+networkId.String()+"/feedback_"+feedbackLogsTestId(3).String()+".zip", []byte("three"), feedbackLogsTestNow.Add(-2*time.Hour))
	store.add("logs/feedback_"+feedbackLogsTestId(4).String()+".zip", []byte("four"), feedbackLogsTestNow.Add(-8*24*time.Hour))
	for _, key := range []string{
		"logs/feedback_not-an-id.zip",
		// not the canonical lowercase form the server writes
		"logs/feedback_00000000-0000-0000-0000-0000000000AB.zip",
		"logs/feedback_000000000000000000000000000000ab.zip",
		"logs/feedback_" + feedbackLogsTestId(6).String() + ".tar",
		"logs/network_x/feedback_" + feedbackLogsTestId(7).String() + ".zip",
		"logs/a/b/feedback_" + feedbackLogsTestId(8).String() + ".zip",
		"crash/2026-12-17/ios/00000000000000000000000000000009.json",
	} {
		store.add(key, []byte("other"), feedbackLogsTestNow)
	}

	code, stdout, stderr := runFeedbackLogs(t, settings, "feedback-logs", "list")
	if code != 0 || stderr != "" {
		t.Fatalf("list: %d %q", code, stderr)
	}
	listings := decodeFeedbackLogListings(t, stdout)
	ids := []server.Id{}
	for _, listing := range listings {
		ids = append(ids, listing.FeedbackId)
	}
	if !slices.Equal(ids, []server.Id{feedbackLogsTestId(2), feedbackLogsTestId(3), feedbackLogsTestId(1), feedbackLogsTestId(4)}) {
		t.Fatalf("list order: %s", stdout)
	}
	if listings[0].Key != "logs/feedback_"+feedbackLogsTestId(2).String()+".zip" || listings[0].ByteCount != 4 || !listings[0].LastModified.Equal(feedbackLogsTestNow.Add(-time.Minute)) {
		t.Fatalf("list's first line: %+v", listings[0])
	}
	if !strings.Contains(stdout, `"feedback_id":"`+feedbackLogsTestId(2).String()+`"`) || !strings.Contains(stdout, `"last_modified":"2026-12-17T11:59:00Z"`) {
		t.Fatalf("list's json: %s", stdout)
	}
	if listings[1].Key != "logs/network_"+networkId.String()+"/feedback_"+feedbackLogsTestId(3).String()+".zip" {
		t.Fatalf("the earlier key form: %+v", listings[1])
	}
	if store.listCalls < 4 {
		t.Fatalf("list did not page: %d calls", store.listCalls)
	}

	code, stdout, _ = runFeedbackLogs(t, settings, "feedback-logs", "list", "--limit=2")
	if ids := decodeFeedbackLogListings(t, stdout); code != 0 || len(ids) != 2 || ids[0].FeedbackId != feedbackLogsTestId(2) || ids[1].FeedbackId != feedbackLogsTestId(3) {
		t.Fatalf("list limit: %d %q", code, stdout)
	}
	for _, limit := range []string{"-1", "x"} {
		if code, _, _ := runFeedbackLogs(t, settings, "feedback-logs", "list", "--limit="+limit); code != 2 {
			t.Fatalf("--limit=%s: %d", limit, code)
		}
	}

	// past the bound, an error rather than a listing that could miss the newest
	settings.MaxListObjectCount = 9
	if code, stdout, stderr := runFeedbackLogs(t, settings, "feedback-logs", "list"); code != 1 || stdout != "" || !strings.Contains(stderr, "more than 9 objects") {
		t.Fatalf("list past the bound: %d %q %q", code, stdout, stderr)
	}
}

// --since keeps the zips written at or after a time, given as RFC 3339 or as
// a duration back from now.
func TestFeedbackLogsListSince(t *testing.T) {
	store := newFeedbackLogsTestStore()
	settings := useFeedbackLogsTestStore(t, store)
	for i, age := range []time.Duration{time.Minute, time.Hour, 2 * time.Hour, 26 * time.Hour} {
		store.add("logs/feedback_"+feedbackLogsTestId(i+1).String()+".zip", []byte("zip"), feedbackLogsTestNow.Add(-age))
	}
	for _, c := range []struct {
		since string
		ids   []server.Id
	}{
		{since: "90m", ids: []server.Id{feedbackLogsTestId(1), feedbackLogsTestId(2)}},
		{since: "2h", ids: []server.Id{feedbackLogsTestId(1), feedbackLogsTestId(2), feedbackLogsTestId(3)}},
		{since: "2026-12-17T11:00:00Z", ids: []server.Id{feedbackLogsTestId(1), feedbackLogsTestId(2)}},
		{since: "2026-12-17T06:00:00-05:00", ids: []server.Id{feedbackLogsTestId(1), feedbackLogsTestId(2)}},
		{since: "48h", ids: []server.Id{feedbackLogsTestId(1), feedbackLogsTestId(2), feedbackLogsTestId(3), feedbackLogsTestId(4)}},
		{since: "2026-12-17T12:00:01Z", ids: []server.Id{}},
	} {
		code, stdout, stderr := runFeedbackLogs(t, settings, "feedback-logs", "list", "--since="+c.since)
		ids := []server.Id{}
		for _, listing := range decodeFeedbackLogListings(t, stdout) {
			ids = append(ids, listing.FeedbackId)
		}
		if code != 0 || stderr != "" || !slices.Equal(ids, c.ids) {
			t.Errorf("--since=%s: %d %q %q", c.since, code, stdout, stderr)
		}
	}
	for _, since := range []string{"yesterday", "2026-12-17", "-2h", "0s"} {
		if code, _, stderr := runFeedbackLogs(t, settings, "feedback-logs", "list", "--since="+since); code != 2 || !strings.Contains(stderr, "--since must be") {
			t.Errorf("a bad --since=%s: %d %q", since, code, stderr)
		}
	}
}

// get writes the zip at the current key to a new private directory under the
// out parent, the file 0600 and the directory 0700, and prints where.
func TestFeedbackLogsGetCurrentKey(t *testing.T) {
	store := newFeedbackLogsTestStore()
	settings := useFeedbackLogsTestStore(t, store)
	feedbackId := feedbackLogsTestId(1)
	body := []byte("PK\x03\x04 the current zip")
	store.add("logs/feedback_"+feedbackId.String()+".zip", body, feedbackLogsTestNow.Add(-time.Hour))
	// the earlier form of the same feedback, which the current key outranks
	store.add("logs/network_"+feedbackLogsTestId(900).String()+"/feedback_"+feedbackId.String()+".zip", []byte("legacy"), feedbackLogsTestNow)
	// a key that only starts with the current key
	store.add("logs/feedback_"+feedbackId.String()+".zip.partial", []byte("partial"), feedbackLogsTestNow)

	code, stdout, stderr := runFeedbackLogs(t, settings, "feedback-logs", "get", feedbackId.String())
	if code != 0 || stderr != "" {
		t.Fatalf("get: %d %q", code, stderr)
	}
	var fetched feedbackLogFetched
	if err := json.Unmarshal([]byte(stdout), &fetched); err != nil {
		t.Fatal(err)
	}
	if fetched.Key != "logs/feedback_"+feedbackId.String()+".zip" || fetched.FeedbackId != feedbackId || fetched.ByteCount != int64(len(body)) {
		t.Fatalf("get: %s", stdout)
	}
	if filepath.Dir(filepath.Dir(fetched.Path)) != settings.OutParentDir || filepath.Base(fetched.Path) != "feedback_"+feedbackId.String()+".zip" {
		t.Fatalf("get's path %q is not in a new directory under %q", fetched.Path, settings.OutParentDir)
	}
	if content, err := os.ReadFile(fetched.Path); err != nil || !bytes.Equal(content, body) {
		t.Fatalf("get wrote %q, %v", content, err)
	}
	assertFeedbackLogsMode(t, fetched.Path, 0600)
	assertFeedbackLogsMode(t, filepath.Dir(fetched.Path), 0700|os.ModeDir)

	// a second get makes a second directory and never reuses the first
	code, stdout, _ = runFeedbackLogs(t, settings, "feedback-logs", "get", feedbackId.String())
	var second feedbackLogFetched
	if code != 0 || json.Unmarshal([]byte(stdout), &second) != nil || filepath.Dir(second.Path) == filepath.Dir(fetched.Path) {
		t.Fatalf("a second get: %d %q", code, stdout)
	}
}

// With no zip at the current key, get finds the earlier form,
// logs/network_<network_id>/feedback_<feedback_id>.zip, by listing.
func TestFeedbackLogsGetLegacyKey(t *testing.T) {
	store := newFeedbackLogsTestStore()
	settings := useFeedbackLogsTestStore(t, store)
	feedbackId := feedbackLogsTestId(3)
	legacyKey := "logs/network_" + feedbackLogsTestId(901).String() + "/feedback_" + feedbackId.String() + ".zip"
	body := []byte("PK\x03\x04 the earlier zip")
	store.add(legacyKey, body, feedbackLogsTestNow.Add(-time.Hour))
	for i := range 5 {
		store.add("logs/network_"+feedbackLogsTestId(910+i).String()+"/feedback_"+feedbackLogsTestId(20+i).String()+".zip", []byte("other"), feedbackLogsTestNow)
	}

	out := filepath.Join(t.TempDir(), "legacy.zip")
	code, stdout, stderr := runFeedbackLogs(t, settings, "feedback-logs", "get", feedbackId.String(), "--out="+out)
	if code != 0 || stderr != "" {
		t.Fatalf("get: %d %q", code, stderr)
	}
	var fetched feedbackLogFetched
	if err := json.Unmarshal([]byte(stdout), &fetched); err != nil {
		t.Fatal(err)
	}
	if fetched.Key != legacyKey || fetched.FeedbackId != feedbackId || fetched.Path != out {
		t.Fatalf("get: %s", stdout)
	}
	if content, err := os.ReadFile(out); err != nil || !bytes.Equal(content, body) {
		t.Fatalf("get wrote %q, %v", content, err)
	}
	assertFeedbackLogsMode(t, out, 0600)
}

// A feedback with no stored zip, or an argument that is no id, is code 2 and
// writes nothing.
func TestFeedbackLogsGetNotFound(t *testing.T) {
	store := newFeedbackLogsTestStore()
	settings := useFeedbackLogsTestStore(t, store)
	store.add("logs/feedback_"+feedbackLogsTestId(1).String()+".zip", []byte("zip"), feedbackLogsTestNow)

	for _, feedbackIdText := range []string{feedbackLogsTestId(2).String(), "not-an-id", "../feedback"} {
		code, stdout, stderr := runFeedbackLogs(t, settings, "feedback-logs", "get", feedbackIdText)
		if code != 2 || stdout != "" || stderr == "" {
			t.Errorf("get %s: %d %q %q", feedbackIdText, code, stdout, stderr)
		}
	}
	if entries, err := os.ReadDir(settings.OutParentDir); err != nil || len(entries) != 0 {
		t.Fatalf("a get that found nothing left %v, %v", entries, err)
	}
}

// --out names a new file, written 0600, or a directory to write
// feedback_<feedback_id>.zip in; get never writes over an existing file.
func TestFeedbackLogsGetOutPath(t *testing.T) {
	store := newFeedbackLogsTestStore()
	settings := useFeedbackLogsTestStore(t, store)
	feedbackId := feedbackLogsTestId(1)
	body := []byte("PK\x03\x04 zip")
	store.add("logs/feedback_"+feedbackId.String()+".zip", body, feedbackLogsTestNow)
	dir := t.TempDir()

	out := filepath.Join(dir, "chosen.zip")
	if code, _, stderr := runFeedbackLogs(t, settings, "feedback-logs", "get", feedbackId.String(), "--out="+out); code != 0 {
		t.Fatalf("get --out=<file>: %d %q", code, stderr)
	}
	assertFeedbackLogsMode(t, out, 0600)

	code, stdout, stderr := runFeedbackLogs(t, settings, "feedback-logs", "get", feedbackId.String(), "--out="+dir)
	var fetched feedbackLogFetched
	if code != 0 || json.Unmarshal([]byte(stdout), &fetched) != nil || fetched.Path != filepath.Join(dir, "feedback_"+feedbackId.String()+".zip") {
		t.Fatalf("get --out=<dir>: %d %q %q", code, stdout, stderr)
	}
	assertFeedbackLogsMode(t, fetched.Path, 0600)

	existing := filepath.Join(dir, "existing.zip")
	if err := os.WriteFile(existing, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{existing, dir} {
		if code, _, stderr := runFeedbackLogs(t, settings, "feedback-logs", "get", feedbackId.String(), "--out="+path); code != 2 || !strings.Contains(stderr, "exists") {
			t.Fatalf("get over %s: %d %q", path, code, stderr)
		}
	}
	if content, err := os.ReadFile(existing); err != nil || string(content) != "keep" {
		t.Fatalf("get changed an existing file: %q %v", content, err)
	}
	if entries, err := os.ReadDir(settings.OutParentDir); err != nil || len(entries) != 0 {
		t.Fatalf("get with --out made a directory: %v, %v", entries, err)
	}
}

// A read that does not match the listed size, or a zip past the bound, fails
// and leaves no file.
func TestFeedbackLogsGetIncomplete(t *testing.T) {
	store := newFeedbackLogsTestStore()
	settings := useFeedbackLogsTestStore(t, store)
	shortId, largeId := feedbackLogsTestId(1), feedbackLogsTestId(2)
	store.objects["logs/feedback_"+shortId.String()+".zip"] = &feedbackLogsTestObject{body: []byte("short"), size: 100, modified: feedbackLogsTestNow}
	store.add("logs/feedback_"+largeId.String()+".zip", bytes.Repeat([]byte("z"), 64), feedbackLogsTestNow)
	settings.MaxZipByteCount = 32

	for _, feedbackId := range []server.Id{shortId, largeId} {
		code, stdout, stderr := runFeedbackLogs(t, settings, "feedback-logs", "get", feedbackId.String())
		if code != 1 || stdout != "" || stderr == "" {
			t.Errorf("get %s: %d %q %q", feedbackId, code, stdout, stderr)
		}
	}
	if entries, err := os.ReadDir(settings.OutParentDir); err != nil || len(entries) != 0 {
		t.Fatalf("a failed get left %v, %v", entries, err)
	}
}

func TestFeedbackLogsStorageOff(t *testing.T) {
	previousLoad := loadFeedbackLogReaderForCtl
	loadFeedbackLogReaderForCtl = func() (feedbackLogReader, error) { return nil, errFeedbackLogStorageOff }
	defer func() { loadFeedbackLogReaderForCtl = previousLoad }()
	settings := defaultFeedbackLogsSettings()
	settings.OutParentDir = t.TempDir()
	for _, args := range [][]string{
		{"feedback-logs", "list"},
		{"feedback-logs", "get", feedbackLogsTestId(1).String()},
	} {
		if code, _, stderr := runFeedbackLogs(t, settings, args...); code != 1 || !strings.Contains(stderr, "storage is off") {
			t.Fatalf("%v with storage off: %d %q", args, code, stderr)
		}
	}
}

// The command holds the bucket as a feedbackLogReader, which can only list
// and read.
func TestFeedbackLogsReaderIsReadOnly(t *testing.T) {
	readerType := reflect.TypeFor[feedbackLogReader]()
	names := []string{}
	for i := range readerType.NumMethod() {
		names = append(names, readerType.Method(i).Name)
	}
	if !slices.Equal(names, []string{"Get", "ListModifiedPage"}) {
		t.Fatalf("feedbackLogReader has %v", names)
	}
}

// Nothing in the command's file calls a store write, builds its own MinIO
// client, or turns its reader back into a wider store, and no other file of
// the package opens the feedback log bucket.
func TestFeedbackLogsCommandCallsNoWrite(t *testing.T) {
	writeNames := map[string]bool{
		"Put": true, "PutIfAbsent": true, "PutRetained": true, "PutObject": true, "FPutObject": true,
		"RemoveObjects": true, "RemoveObject": true, "RemoveObjectsWithResult": true, "RemoveBucket": true,
		"CopyObject": true, "ComposeObject": true, "SetLifecycle": true, "SetBucketLifecycle": true, "MakeBucket": true,
	}
	fileSet := token.NewFileSet()
	file, err := parser.ParseFile(fileSet, "feedback_logs.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, importSpec := range file.Imports {
		path, _ := strconv.Unquote(importSpec.Path.Value)
		if strings.Contains(path, "minio") {
			t.Errorf("feedback_logs.go imports %s", path)
		}
	}
	ast.Inspect(file, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.SelectorExpr:
			if writeNames[node.Sel.Name] {
				t.Errorf("feedback_logs.go names %s at %s", node.Sel.Name, fileSet.Position(node.Pos()))
			}
		case *ast.TypeAssertExpr:
			if ident, ok := node.Type.(*ast.Ident); !ok || ident.Name != "feedbackLogReader" {
				t.Errorf("feedback_logs.go asserts a type other than feedbackLogReader at %s", fileSet.Position(node.Pos()))
			}
		case *ast.TypeSwitchStmt:
			t.Errorf("feedback_logs.go switches on a type at %s", fileSet.Position(node.Pos()))
		}
		return true
	})

	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if path == "feedback_logs.go" || strings.HasSuffix(path, "_test.go") {
			continue
		}
		other, err := parser.ParseFile(fileSet, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(other, func(node ast.Node) bool {
			if selector, ok := node.(*ast.SelectorExpr); ok && selector.Sel.Name == "LoadFeedbackLogStore" {
				t.Errorf("%s opens the feedback log bucket at %s", path, fileSet.Position(selector.Pos()))
			}
			return true
		})
	}
}

func assertFeedbackLogsMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode() != mode {
		t.Fatalf("%s has mode %v, not %v", path, info.Mode(), mode)
	}
}
