package main

// bringyourctl feedback-logs: the log zips the apps upload when a user sends
// feedback with logs (POST /log/{feedback_id}/upload, controller
// UploadLogFile), read from MinIO with the host's vault (minio.yml
// `feedback_log_bucket`). What is stored is the server's scrubbed copy of each
// upload, kept 7 days (controller.FeedbackLogRetention).
//
//	bringyourctl feedback-logs list [--since=<since>] [--limit=<n>]
//	    one json object per line, the newest first: key, feedback_id,
//	    byte_count, last_modified
//	bringyourctl feedback-logs get <feedback_id> [--out=<path>]
//	    writes the stored zip to path with mode 0600, never over an existing
//	    file; path may be a directory, and omitted it is a new private
//	    directory under /mnt/data/temp. Prints one json object: key,
//	    feedback_id, byte_count, last_modified, path
//
// A zip's key is logs/feedback_<feedback_id>.zip (controller.FeedbackLogKey).
// get falls back to the earlier form,
// logs/network_<network_id>/feedback_<feedback_id>.zip, found by listing, and
// list shows both forms.
//
// Read only by construction: the command holds the bucket only as a
// feedbackLogReader, which lists and reads objects and has no method that
// puts, copies or removes one, and nothing in this file calls a store write
// (TestFeedbackLogsCommandCallsNoWrite). It reads no database. It prints the
// zips' keys and places, never a credential.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
)

// The command's tunables.
type feedbackLogsSettings struct {
	// Objects. One listing request's page, at most
	// server.MaximumBlobListPageObjects.
	ListPageObjectCount int
	// Objects. The most keys one command lists before it stops with an error
	// rather than print a listing that could miss the newest zip. Seven days
	// of uploads, one a network per 5 minutes, are far fewer.
	MaxListObjectCount int
	// Bytes. The largest zip get writes. A stored zip holds at most 100 MiB of
	// scrubbed log text (controller FeedbackLogScrubSettings.MaxTextByteCount),
	// compressed; the bound keeps a wrong listing from filling the disk.
	MaxZipByteCount int64
	// The directory get makes its own private directory in when --out is not
	// given: the hosts' scratch volume, not /tmp.
	OutParentDir string
	// The longest one command runs, its listing and download included.
	Timeout time.Duration
}

// A new instance on every call.
func defaultFeedbackLogsSettings() *feedbackLogsSettings {
	return &feedbackLogsSettings{
		ListPageObjectCount: 1000,
		MaxListObjectCount:  100000,
		MaxZipByteCount:     256 * 1024 * 1024,
		OutParentDir:        "/mnt/data/temp",
		Timeout:             10 * time.Minute,
	}
}

// All the command holds of the feedback log bucket: a listing with each
// object's write time and a read. Nothing in it writes, copies or removes.
type feedbackLogReader interface {
	// server.BlobStore.Get
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	// server.ReapableBlobStore.ListModifiedPage
	ListModifiedPage(ctx context.Context, keyPrefix string, startAfter string, limit int) (objects []server.BlobObjectModified, more bool, err error)
}

// the store and the clock, replaced by tests
var loadFeedbackLogReaderForCtl = loadFeedbackLogReader
var feedbackLogsNow = time.Now

var errFeedbackLogStorageOff = errors.New("feedback log storage is off: vault minio.yml names no feedback_log_bucket")

// The feedback log bucket, read only (controller.LoadFeedbackLogStore).
func loadFeedbackLogReader() (feedbackLogReader, error) {
	store, ok := controller.LoadFeedbackLogStore()
	if !ok {
		return nil, errFeedbackLogStorageOff
	}
	reader, ok := store.(feedbackLogReader)
	if !ok {
		return nil, errors.New("the feedback log store lists no write times")
	}
	return reader, nil
}

// A stored feedback zip.
type feedbackLogListing struct {
	Key          string    `json:"key"`
	FeedbackId   server.Id `json:"feedback_id"`
	ByteCount    int64     `json:"byte_count"`
	LastModified time.Time `json:"last_modified"`
}

// A fetched feedback zip and where get wrote it.
type feedbackLogFetched struct {
	feedbackLogListing
	Path string `json:"path"`
}

func feedbackLogsCommand(opts docopt.Opts, settings *feedbackLogsSettings, stdout io.Writer, stderr io.Writer) int {
	if list, _ := opts.Bool("list"); list {
		return feedbackLogsList(opts, settings, stdout, stderr)
	}
	if get, _ := opts.Bool("get"); get {
		return feedbackLogsGet(opts, settings, stdout, stderr)
	}
	fmt.Fprintln(stderr, "usage: bringyourctl feedback-logs list|get")
	return 2
}

func feedbackLogsList(opts docopt.Opts, settings *feedbackLogsSettings, stdout io.Writer, stderr io.Writer) int {
	var since time.Time
	if sinceText, _ := opts.String("--since"); sinceText != "" {
		parsed, err := parseFeedbackLogsSince(sinceText, feedbackLogsNow())
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		since = parsed
	}
	limit := 0
	if limitText, _ := opts.String("--limit"); limitText != "" {
		n, err := strconv.Atoi(limitText)
		if err != nil || n < 0 {
			fmt.Fprintf(stderr, "--limit must be a whole number, not %q\n", limitText)
			return 2
		}
		limit = n
	}

	reader, err := loadFeedbackLogReaderForCtl()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), settings.Timeout)
	defer cancel()
	listings, err := listFeedbackLogs(ctx, reader, controller.FeedbackLogKeyPrefix+"/", settings)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	listings = slices.DeleteFunc(listings, func(listing *feedbackLogListing) bool {
		return listing.LastModified.Before(since)
	})
	slices.SortFunc(listings, func(a *feedbackLogListing, b *feedbackLogListing) int {
		if c := b.LastModified.Compare(a.LastModified); c != 0 {
			return c
		}
		return strings.Compare(a.Key, b.Key)
	})
	if 0 < limit && limit < len(listings) {
		listings = listings[:limit]
	}
	encoder := json.NewEncoder(stdout)
	for _, listing := range listings {
		if err := encoder.Encode(listing); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	return 0
}

// An RFC 3339 time, or a duration back from now such as 2h.
func parseFeedbackLogsSince(text string, now time.Time) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, text); err == nil {
		return t, nil
	}
	if d, err := time.ParseDuration(text); err == nil && 0 < d {
		return now.Add(-d), nil
	}
	return time.Time{}, fmt.Errorf("--since must be an RFC 3339 time or a duration back from now (such as 2h), not %q", text)
}

func feedbackLogsGet(opts docopt.Opts, settings *feedbackLogsSettings, stdout io.Writer, stderr io.Writer) int {
	feedbackIdText, _ := opts.String("<feedback_id>")
	feedbackId, err := server.ParseId(feedbackIdText)
	if err != nil {
		fmt.Fprintf(stderr, "<feedback_id> must be an id, not %q\n", feedbackIdText)
		return 2
	}
	outPath, _ := opts.String("--out")

	reader, err := loadFeedbackLogReaderForCtl()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), settings.Timeout)
	defer cancel()

	// the current key, then the earlier form, which names the network and so
	// is found by listing
	var found *feedbackLogListing
	key := controller.FeedbackLogKey(feedbackId)
	objects, _, err := reader.ListModifiedPage(ctx, key, "", settings.ListPageObjectCount)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	for _, object := range objects {
		if object.Key == key {
			found = &feedbackLogListing{Key: object.Key, FeedbackId: feedbackId, ByteCount: object.Size, LastModified: object.LastModified.UTC()}
			break
		}
	}
	if found == nil {
		legacyListings, err := listFeedbackLogs(ctx, reader, controller.FeedbackLogKeyPrefix+"/network_", settings)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		for _, listing := range legacyListings {
			if listing.FeedbackId == feedbackId && (found == nil || found.LastModified.Before(listing.LastModified)) {
				found = listing
			}
		}
	}
	if found == nil {
		fmt.Fprintf(stderr, "no feedback log %q\n", feedbackIdText)
		return 2
	}
	if settings.MaxZipByteCount < found.ByteCount {
		fmt.Fprintf(stderr, "%s holds %d bytes, more than %d\n", found.Key, found.ByteCount, settings.MaxZipByteCount)
		return 1
	}

	fileName := fmt.Sprintf("feedback_%s.zip", feedbackId)
	madeDir := ""
	if outPath == "" {
		madeDir, err = os.MkdirTemp(settings.OutParentDir, "feedback-logs-")
		if err != nil {
			fmt.Fprintf(stderr, "%s (give --out=<path>)\n", err)
			return 1
		}
		outPath = filepath.Join(madeDir, fileName)
	} else if info, err := os.Stat(outPath); err == nil && info.IsDir() {
		outPath = filepath.Join(outPath, fileName)
	}

	// a new file only, so the mode is 0600 or narrower and nothing is
	// overwritten
	file, err := os.OpenFile(outPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, fs.ErrExist) {
		fmt.Fprintf(stderr, "%s exists; get never writes over a file\n", outPath)
		return 2
	}
	if err != nil {
		if madeDir != "" {
			os.Remove(madeDir)
		}
		fmt.Fprintln(stderr, err)
		return 1
	}
	err = func() error {
		body, err := reader.Get(ctx, found.Key)
		if err != nil {
			return err
		}
		defer body.Close()
		n, err := io.Copy(file, io.LimitReader(body, settings.MaxZipByteCount+1))
		if err != nil {
			return err
		}
		if n != found.ByteCount {
			return fmt.Errorf("read %d bytes of %s, which lists %d", n, found.Key, found.ByteCount)
		}
		return file.Sync()
	}()
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(outPath)
		if madeDir != "" {
			os.Remove(madeDir)
		}
		fmt.Fprintln(stderr, err)
		return 1
	}

	if absPath, err := filepath.Abs(outPath); err == nil {
		outPath = absPath
	}
	if err := json.NewEncoder(stdout).Encode(&feedbackLogFetched{feedbackLogListing: *found, Path: outPath}); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

// Every feedback zip whose key starts with keyPrefix, in key order, paged.
// Fails past settings.MaxListObjectCount objects rather than return part.
func listFeedbackLogs(ctx context.Context, reader feedbackLogReader, keyPrefix string, settings *feedbackLogsSettings) ([]*feedbackLogListing, error) {
	listings := []*feedbackLogListing{}
	objectCount := 0
	startAfter := ""
	for {
		objects, more, err := reader.ListModifiedPage(ctx, keyPrefix, startAfter, settings.ListPageObjectCount)
		if err != nil {
			return nil, err
		}
		objectCount += len(objects)
		if settings.MaxListObjectCount < objectCount {
			return nil, fmt.Errorf("more than %d objects under %s", settings.MaxListObjectCount, keyPrefix)
		}
		for _, object := range objects {
			if feedbackId, ok := feedbackLogKeyId(object.Key); ok {
				listings = append(listings, &feedbackLogListing{
					Key:          object.Key,
					FeedbackId:   feedbackId,
					ByteCount:    object.Size,
					LastModified: object.LastModified.UTC(),
				})
			}
		}
		if !more || len(objects) == 0 {
			return listings, nil
		}
		startAfter = objects[len(objects)-1].Key
	}
}

// The feedback id a stored key names, ok=false when the key is not a feedback
// zip's: logs/feedback_<feedback_id>.zip, or the earlier
// logs/network_<network_id>/feedback_<feedback_id>.zip. Ids are in the
// canonical form the server writes.
func feedbackLogKeyId(key string) (server.Id, bool) {
	parseCanonicalId := func(text string) (server.Id, bool) {
		id, err := server.ParseId(text)
		return id, err == nil && id.String() == text
	}
	rest, ok := strings.CutPrefix(key, controller.FeedbackLogKeyPrefix+"/")
	if !ok {
		return server.Id{}, false
	}
	parts := strings.Split(rest, "/")
	switch len(parts) {
	case 1:
	case 2:
		networkIdText, ok := strings.CutPrefix(parts[0], "network_")
		if !ok {
			return server.Id{}, false
		}
		if _, ok := parseCanonicalId(networkIdText); !ok {
			return server.Id{}, false
		}
	default:
		return server.Id{}, false
	}
	name, ok := strings.CutPrefix(parts[len(parts)-1], "feedback_")
	if !ok {
		return server.Id{}, false
	}
	feedbackIdText, ok := strings.CutSuffix(name, ".zip")
	if !ok {
		return server.Id{}, false
	}
	return parseCanonicalId(feedbackIdText)
}
