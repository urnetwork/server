package controller

import (
	"archive/zip"
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Log file storage is off unless ops sets `feedback_log_bucket` in the vault
// `minio.yml` (see LoadFeedbackLogStore). While it is off the upload body is
// drained and discarded, and only per-upload metadata is kept
// (`model.CreateFeedbackLogUpload`, which is also the rate limiter). While it
// is on the body is written to that minio bucket, not the db or aws s3, keyed
// logs/feedback_<feedback_id>.zip, and expires after FeedbackLogRetention.
// Either way the metadata row and the rate limit are the same, and a
// feedback's log file is uploaded once: its retries are answered as done once
// an upload of it finished (UploadLogFile). Apps upload logs only when the
// user sends feedback with logs. bringyourctl feedback-logs lists and fetches
// the stored files, read only.
//
// What is stored is a scrubbed copy, never the body as uploaded
// (scrubFeedbackLog): every identifier hashed and every address scrubbed as in
// this process's own logs, the device owner's host and account masked, and every
// secret that a line names masked by the scrub that the sdk's masks run
// (connect.ScrubLogSecretsFunc).
// Apps since the sdk's masked upload send tokens already; every earlier app
// sends its glog files as written, and the server keeps them 7 days, so the
// copy is made here (owner 2026-12-08: "Make no logs true - logs should not
// include unhashed ids. We need to update this everywhere.").
const LogFileMaxByteCount = int64(100 * 1024 * 1024)

// The object-key namespace of stored log files in the feedback log bucket.
const FeedbackLogKeyPrefix = "logs"

// How long a stored log file is kept. The retention is a code-owned minio ILM
// rule (ApplyFeedbackLogRetention), the same as for the stats sample streams,
// and the upload reaper (blob_reaper.go), which removes the expired files
// itself because MinIO applies ILM only while its data scanner runs.
const FeedbackLogRetention = 7 * 24 * time.Hour

// the sdk uploads one zip of its log files (sdk `DeviceLocal.UploadLogs`)
const feedbackLogContentType = "application/zip"

// The object key of the log file stored for a feedback: the feedback's id
// alone. The feedback's row (account_feedback) links it to its network for
// support, so nothing in the bucket names a network (owner, 2026-12-08: "By
// feedback id only"). Keys stored before named the network
// (logs/network_<network_id>/feedback_<feedback_id>.zip); bringyourctl
// feedback-logs still finds them, and the retention rule over logs/ expires
// them with the rest.
func FeedbackLogKey(feedbackId server.Id) string {
	return fmt.Sprintf(
		"%s/feedback_%s.zip",
		FeedbackLogKeyPrefix,
		feedbackId.String(),
	)
}

// Returns the store that keeps uploaded log files, or ok=false when log
// storage is off. It is on only when the vault `minio.yml` names a
// `feedback_log_bucket` and a minio authority: the store uses the blob store's
// minio endpoint and credentials, in that bucket. A local blob backend never
// stores log files.
func LoadFeedbackLogStore() (store server.BlobStore, ok bool) {
	config, present := server.LoadBlobStoreConfig()
	if !present || config.Local || config.FeedbackLogBucket == "" {
		return nil, false
	}
	logConfig := *config
	logConfig.Bucket = config.FeedbackLogBucket
	logConfig.Prefix = FeedbackLogKeyPrefix
	store, err := server.NewBlobStore(&logConfig)
	if err != nil {
		glog.Infof("[log]feedback log store disabled: %s\n", err)
		return nil, false
	}
	return store, true
}

// Expires every stored log file after FeedbackLogRetention.
func feedbackLogLifecycleRules(store server.BlobStore) []server.BlobLifecycleRule {
	return []server.BlobLifecycleRule{
		{
			KeyPrefix: store.Prefix() + "/",
			TTL:       FeedbackLogRetention,
		},
	}
}

// Installs the log file retention on the feedback log bucket (minio ILM; see
// `server.BlobStore.SetLifecycle`), like `stats.ApplyStreamRetention` does for
// the sample streams. Call once at taskworker init. Best-effort: it logs and
// never fails, and does nothing while log storage is off.
func ApplyFeedbackLogRetention(ctx context.Context) {
	store, ok := LoadFeedbackLogStore()
	if !ok {
		glog.Infof("[log]feedback log retention: log storage is off\n")
		return
	}
	if err := store.SetLifecycle(ctx, feedbackLogLifecycleRules(store)); err != nil {
		glog.Infof("[log]feedback log retention apply err=%s (not enforced by this process)\n", err)
		return
	}
	glog.Infof("[log]feedback log retention %s set -> %s/%s\n", FeedbackLogRetention, store.Authority(), store.Bucket())
}

type FeedbackLogScrubSettings struct {
	// Bytes. The most log text one upload is scrubbed for, its zip's entries
	// inflated, and so the bound on one upload's work: seconds of scrubbing,
	// where 512 MiB of 1 MiB lines took minutes (2026-12-09 review). An upload
	// with more is not stored: the sdk sends at most 96 MiB of log files (sdk
	// uploadLogsMaxByteCount), which its masking can lengthen a little where a
	// token is longer than what it replaced, so more is not an honest log
	// upload, and nothing past the bound could be stored scrubbed. Zero or less
	// stores no upload that has text.
	MaxTextByteCount int64
	// Bytes. The longest line scrubbed, the services' own bound on a line held
	// for its newline (server LogScrubSettings.MaxLineSize). A longer line is
	// stored as a marker in its place; glog cuts its lines near 15 KiB. Below
	// 16, bufio's least buffer, 16.
	MaxLineByteCount int
	// The most entries an upload's zip holds, read from its end records
	// before its central directory is parsed: parsing allocates for every
	// record, so a body of a million records took 2.3 s and 565 MiB (2026-12-09
	// review). An sdk upload holds the glog files of each process directory
	// (4 kept at each start, and one more per 16 MiB a long run writes), the
	// files that say why a process ended, and at most 64 files of other
	// processes (sdk uploadLogsMaxOpenFileCount): about a hundred at most, so
	// this is ten times that. Zero or less refuses every zip with an entry.
	MaxEntryCount int
	// Bytes. The most an upload's central directory holds, read from its end
	// records, which bounds what parsing it reads. An sdk entry's record is its
	// fixed part, a name under 100 bytes and a timestamp extra (sdk
	// uploadLogsEntryByteCount bounds both of an entry's headers at 1 KiB), so
	// this is 1 KiB for each of MaxEntryCount. Zero or less refuses every zip
	// with an entry.
	MaxDirectoryByteCount int64
}

func DefaultFeedbackLogScrubSettings() *FeedbackLogScrubSettings {
	return &FeedbackLogScrubSettings{
		MaxTextByteCount:      100 * 1024 * 1024,
		MaxLineByteCount:      64 * 1024,
		MaxEntryCount:         1024,
		MaxDirectoryByteCount: 1024 * 1024,
	}
}

// An upload whose log text runs past FeedbackLogScrubSettings.MaxTextByteCount.
var errFeedbackLogTextTooLarge = errors.New("feedback log text exceeds the scrub bound")

// An upload that is not a zip: the sdk uploads one zip of log files, and a
// body of any other form, compressed text among them, could not be scrubbed.
// A zip whose end records do not end its central directory is not one either.
var errFeedbackLogNotZip = errors.New("feedback log is not a zip")

// An upload whose zip holds more entries, or a bigger central directory, than
// FeedbackLogScrubSettings allow.
var errFeedbackLogTooManyEntries = errors.New("feedback log holds too many entries")

// The zip format's end records (APPNOTE.TXT 4.3.14 to 4.3.16): their
// signatures, their fixed lengths, and the values of the end record's fields
// that defer to the zip64 end record.
const (
	zipDirectoryEndSignature       = 0x06054b50
	zipDirectoryEndLength          = 22
	zipDirectory64LocatorSignature = 0x07064b50
	zipDirectory64LocatorLength    = 20
	zipDirectory64EndSignature     = 0x06064b50
	zipDirectory64EndLength        = 56
	zipDirectory64EntryCount       = 0xffff
	zipDirectory64Uint32           = 0xffffffff
)

// The marker a line longer than FeedbackLogScrubSettings.MaxLineByteCount is
// stored as.
const feedbackLogLongLineMarker = "[scrubbed: line too long]\n"

// Writes the uploaded log file at sourcePath to destinationPath scrubbed, at
// now: each line's secrets, such as a sign-in code, and each private key over its
// lines as tokens of this upload (connect.ScrubLogSecretsFunc,
// connect.LogPrivateKeyScrubber), its device owner masked (connect.ScrubDeviceLogLine: the host
// in glog's header, log paths, the account folder), its identifiers and
// addresses scrubbed as this process's own logs scrub them
// (server.ScrubLogLine), and every domain but URnetwork's own, the sites the
// person looked up, replaced by a token of this upload (owner, 2026-12-08:
// "Mask them everywhere"). The zip is rewritten entry by entry, each named
// without the host and account glog put in a file name. A body that is not a
// zip, that cannot be read whole, or that holds more text than the settings
// bound is an error, as is ctx ending first, and the caller stores nothing.
func scrubFeedbackLogWithCtx(ctx context.Context, sourcePath string, destinationPath string, now time.Time, settings *FeedbackLogScrubSettings) (returnErr error) {
	source, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	defer source.Close()
	sourceInfo, err := source.Stat()
	if err != nil {
		return err
	}
	maxEntryCount := max(0, settings.MaxEntryCount)

	// Reads the zip's end records as archive/zip finds them (reader.go
	// readDirectoryEnd), before it parses the central directory. zip.NewReader
	// reads directory headers until one is malformed, past any count the end
	// records state, so its work is bounded only where they bound the
	// directory: the entry count and the directory's bytes must be within the
	// settings, and the directory must end where the end records begin, with
	// only the end records and their comment after it, as zip writers lay a
	// zip out. Parsing then starts at the directory and stops at the end
	// record, within the directory's bytes and the last window's.
	checkDirectory := func(size int64) error {
		var tail []byte
		endOffset := int64(-1)
		// the windows archive/zip looks for the end record in
		for _, windowLength := range []int64{1024, 65 * 1024} {
			windowLength = min(windowLength, size)
			tail = make([]byte, windowLength)
			if _, err := source.ReadAt(tail, size-windowLength); err != nil && err != io.EOF {
				return err
			}
			// the last end record, if its comment fits in the window
			for i := len(tail) - zipDirectoryEndLength; 0 <= i; i -= 1 {
				if binary.LittleEndian.Uint32(tail[i:]) == zipDirectoryEndSignature {
					if i+zipDirectoryEndLength+int(binary.LittleEndian.Uint16(tail[i+20:])) <= len(tail) {
						endOffset = size - windowLength + int64(i)
					}
					break
				}
			}
			if 0 <= endOffset || windowLength == size {
				break
			}
		}
		if endOffset < 0 {
			return errFeedbackLogNotZip
		}
		end := tail[endOffset-(size-int64(len(tail))):]
		entryCount := uint64(binary.LittleEndian.Uint16(end[10:]))
		directoryByteCount := uint64(binary.LittleEndian.Uint32(end[12:]))
		directoryOffset := uint64(binary.LittleEndian.Uint32(end[16:]))
		directoryEndOffset := uint64(endOffset)

		if entryCount == zipDirectory64EntryCount || directoryByteCount == zipDirectory64Uint32 || directoryOffset == zipDirectory64Uint32 {
			// a zip64 locator right before the end record names the zip64
			// end record, whose values replace these; without one, these hold
			locator := make([]byte, zipDirectory64LocatorLength)
			locatorOffset := endOffset - zipDirectory64LocatorLength
			if 0 <= locatorOffset {
				if _, err := source.ReadAt(locator, locatorOffset); err != nil {
					return err
				}
			}
			if 0 <= locatorOffset && binary.LittleEndian.Uint32(locator) == zipDirectory64LocatorSignature &&
				binary.LittleEndian.Uint32(locator[4:]) == 0 && binary.LittleEndian.Uint32(locator[16:]) == 1 {
				zip64EndOffset := binary.LittleEndian.Uint64(locator[8:])
				// right before its locator: extensible data after the record
				// could hold headers that parsing reads past the directory
				if uint64(locatorOffset) < zipDirectory64EndLength || zip64EndOffset != uint64(locatorOffset)-zipDirectory64EndLength {
					return errFeedbackLogNotZip
				}
				record := make([]byte, zipDirectory64EndLength)
				if _, err := source.ReadAt(record, int64(zip64EndOffset)); err != nil {
					return err
				}
				if binary.LittleEndian.Uint32(record) != zipDirectory64EndSignature {
					return errFeedbackLogNotZip
				}
				entryCount = binary.LittleEndian.Uint64(record[32:])
				directoryByteCount = binary.LittleEndian.Uint64(record[40:])
				directoryOffset = binary.LittleEndian.Uint64(record[48:])
				directoryEndOffset = zip64EndOffset
			}
		}

		if uint64(maxEntryCount) < entryCount || uint64(max(0, settings.MaxDirectoryByteCount)) < directoryByteCount {
			return errFeedbackLogTooManyEntries
		}
		if directoryEndOffset < directoryOffset || directoryEndOffset-directoryOffset != directoryByteCount {
			return errFeedbackLogNotZip
		}
		return nil
	}
	if err := checkDirectory(sourceInfo.Size()); err != nil {
		return err
	}

	// a body zip.NewReader rejects is never scrubbed as text: a compressed
	// body would pass through it whole
	zipReader, err := zip.NewReader(source, sourceInfo.Size())
	if err != nil {
		return errFeedbackLogNotZip
	}
	// headers past the count the end records state, which parsing reads
	if maxEntryCount < len(zipReader.File) {
		return errFeedbackLogTooManyEntries
	}

	// The key of this upload's domain and secret tokens: random, and never
	// stored or logged, so a token says only that two lines of one upload name
	// the same domain or secret. A key that cannot be made is an error, and
	// nothing is stored.
	uploadKey := make([]byte, 32)
	if _, err := rand.Read(uploadKey); err != nil {
		return fmt.Errorf("feedback log token key: %w", err)
	}
	uploadToken := func(prefix string, value []byte) []byte {
		mac := hmac.New(sha256.New, uploadKey)
		mac.Write([]byte(prefix))
		mac.Write(value)
		return []byte(prefix + hex.EncodeToString(mac.Sum(nil))[:12] + ">")
	}
	domainToken := func(domain []byte) []byte { return uploadToken("<domain:", domain) }
	secretToken := func(secret []byte) []byte { return uploadToken("<secret:", secret) }
	hasher := server.ProcessLogIdHasher()
	domainSettings := connect.DefaultLogDomainSettings()
	// the secrets first, as the sdk masks them: the other scrubs could change a
	// part of one, and its name would no longer be before it
	scrubLine := func(privateKey *connect.LogPrivateKeyScrubber, line []byte) []byte {
		line = connect.ScrubLogSecretsFunc(privateKey.ScrubLineBytes(line), secretToken)
		line = server.ScrubLogLine(hasher, connect.ScrubDeviceLogLine(line), now)
		return connect.ScrubLogDomainsFunc(line, domainSettings, domainToken)
	}

	destination, err := os.Create(destinationPath)
	if err != nil {
		return err
	}
	defer func() {
		if err := destination.Close(); returnErr == nil {
			returnErr = err
		}
	}()

	remainingByteCount := settings.MaxTextByteCount
	// one reader for every entry, its buffer the longest line
	reader := bufio.NewReaderSize(nil, settings.MaxLineByteCount)
	scrubText := func(r io.Reader, w io.Writer) error {
		reader.Reset(r)
		privateKey := &connect.LogPrivateKeyScrubber{}
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			line, err := reader.ReadSlice('\n')
			remainingByteCount -= int64(len(line))
			if remainingByteCount < 0 {
				return errFeedbackLogTextTooLarge
			}
			if errors.Is(err, bufio.ErrBufferFull) {
				// too long to scrub whole: the line is dropped for a marker,
				// and the bound holds while it is read, so a line that never
				// ends inflates no further than the bound
				for errors.Is(err, bufio.ErrBufferFull) {
					if err := ctx.Err(); err != nil {
						return err
					}
					line, err = reader.ReadSlice('\n')
					remainingByteCount -= int64(len(line))
					if remainingByteCount < 0 {
						return errFeedbackLogTextTooLarge
					}
				}
				if _, err := io.WriteString(w, feedbackLogLongLineMarker); err != nil {
					return err
				}
			} else if 0 < len(line) {
				if _, err := w.Write(scrubLine(privateKey, line)); err != nil {
					return err
				}
			}
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}

	zipWriter := zip.NewWriter(destination)
	for _, file := range zipReader.File {
		name := string(server.ScrubLogLine(hasher, []byte(connect.ScrubGlogFileName(file.Name)), now))
		header := &zip.FileHeader{
			Name:     name,
			Method:   zip.Deflate,
			Modified: file.Modified,
		}
		if file.FileInfo().IsDir() {
			header.Method = zip.Store
			if _, err := zipWriter.CreateHeader(header); err != nil {
				return err
			}
			continue
		}
		w, err := zipWriter.CreateHeader(header)
		if err != nil {
			return err
		}
		entry, err := file.Open()
		if err != nil {
			return err
		}
		err = scrubText(entry, w)
		entry.Close()
		if err != nil {
			return err
		}
	}
	return zipWriter.Close()
}

// scrubFeedbackLogWithCtx with no deadline.
func scrubFeedbackLog(sourcePath string, destinationPath string, now time.Time, settings *FeedbackLogScrubSettings) error {
	return scrubFeedbackLogWithCtx(context.Background(), sourcePath, destinationPath, now, settings)
}

type UploadLogFileArgs struct {
	// OriginalFilename string
	FeedbackId  *server.Id
	ContentType string
	NetworkId   server.Id
	UserId      server.Id
	ClientId    *server.Id
	Now         time.Time
}

type UploadLogFileError struct {
	Message string `json:"message"`
}

type UploadLogFileResult struct {
	Error *UploadLogFileError `json:"error,omitempty"`
}

func UploadLogFile(
	session *session.ClientSession,
	body io.ReadCloser,
	uploadFile UploadLogFileArgs,
) (*UploadLogFileResult, error) {

	defer body.Close()

	feedback, err := model.GetFeedbackById(uploadFile.FeedbackId, session)
	if err != nil {
		return nil, err
	}
	if feedback == nil {
		return nil, fmt.Errorf("%d Feedback not found.", 404)
	}

	if feedback.NetworkId != session.ByJwt.NetworkId {
		return nil, fmt.Errorf("%d Feedback does not belong to your network.", 403)
	}

	// An upload is keyed by its feedback. A retry of an upload that finished
	// (the app sends it again when the answer was lost, or from its other
	// process) is answered as the upload was, unread. Before the key it met
	// the rate bucket the upload itself had spent and was answered rate
	// limited, and a retry after the bucket uploaded again. A copy that runs
	// while another runs shares its row (CreateFeedbackLogUpload) and stores
	// the same file again; a network keeps one row per rate bucket.
	if model.FeedbackLogUploaded(session.Ctx, feedback.NetworkId, feedback.FeedbackId) {
		return &UploadLogFileResult{}, nil
	}

	feedbackLogUploadId, allowed := model.CreateFeedbackLogUpload(
		session.Ctx,
		model.CreateFeedbackLogUploadArgs{
			FeedbackId:   feedback.FeedbackId,
			NetworkId:    session.ByJwt.NetworkId,
			UserId:       session.ByJwt.UserId,
			ClientId:     session.ByJwt.ClientId,
			ContentType:  uploadFile.ContentType,
			Now:          uploadFile.Now,
			MaxByteCount: LogFileMaxByteCount,
		},
	)
	if !allowed {
		return &UploadLogFileResult{
			Error: &UploadLogFileError{
				Message: fmt.Sprintf("Rate limited. One log upload per network per %s.", model.FeedbackLogUploadRatePeriod),
			},
		}, nil
	}

	// what the client is told when the upload is not stored
	refusal := fmt.Sprintf("Log file exceeds the maximum upload size %dmb.", LogFileMaxByteCount/(1024*1024))
	scrubSettings := DefaultFeedbackLogScrubSettings()

	// stages the upload body in a temporary file, because the store uploads
	// from a file, and puts it at key when the body fits the size cap. An
	// oversize body is never stored, nor is a body that is not a zip.
	// complete is false when the body was cut off by an error, exceeded the
	// cap, was not a zip, or could not be stored.
	storeLogFile := func(store server.BlobStore, key string) (byteCount int64, complete bool, err error) {
		temporary, err := os.CreateTemp("", "urnetwork-feedback-log-*.zip")
		if err != nil {
			glog.Infof("[log]feedback log stage err=%s\n", err)
			return 0, false, fmt.Errorf("%d Log file storage is unavailable.", 503)
		}
		temporaryPath := temporary.Name()
		defer os.Remove(temporaryPath)

		byteCount, err = io.Copy(temporary, io.LimitReader(body, LogFileMaxByteCount+1))
		if closeErr := temporary.Close(); err == nil && closeErr != nil {
			glog.Infof("[log]feedback log stage err=%s\n", closeErr)
			return byteCount, false, fmt.Errorf("%d Log file storage is unavailable.", 503)
		}
		if err != nil {
			// the body was cut off
			return byteCount, false, err
		}
		if LogFileMaxByteCount < byteCount {
			return byteCount, false, nil
		}

		// only the scrubbed copy is stored
		scrubbed, err := os.CreateTemp("", "urnetwork-feedback-log-scrubbed-*.zip")
		if err != nil {
			glog.Infof("[log]feedback log scrub stage err=%s\n", err)
			return byteCount, false, fmt.Errorf("%d Log file storage is unavailable.", 503)
		}
		scrubbedPath := scrubbed.Name()
		scrubbed.Close()
		defer os.Remove(scrubbedPath)
		if err := scrubFeedbackLogWithCtx(session.Ctx, temporaryPath, scrubbedPath, server.NowUtc(), scrubSettings); err != nil {
			if errors.Is(err, errFeedbackLogTextTooLarge) {
				return byteCount, false, nil
			}
			if errors.Is(err, errFeedbackLogTooManyEntries) {
				refusal = fmt.Sprintf("Log file holds more than %d files.", scrubSettings.MaxEntryCount)
				return byteCount, false, nil
			}
			if errors.Is(err, errFeedbackLogNotZip) {
				refusal = "Log file is not a zip."
				return byteCount, false, nil
			}
			glog.Infof("[log]feedback log scrub err=%s\n", err)
			return byteCount, false, fmt.Errorf("%d Log file storage is unavailable.", 503)
		}

		if err := store.Put(session.Ctx, key, scrubbedPath, feedbackLogContentType); err != nil {
			glog.Infof("[log]feedback log store err=%s\n", err)
			return byteCount, false, fmt.Errorf("%d Log file storage is unavailable.", 503)
		}
		return byteCount, true, nil
	}

	var byteCount int64
	var complete bool
	if store, ok := LoadFeedbackLogStore(); ok {
		byteCount, complete, err = storeLogFile(
			store,
			FeedbackLogKey(feedback.FeedbackId),
		)
	} else {
		byteCount, err = io.Copy(io.Discard, io.LimitReader(body, LogFileMaxByteCount+1))
		complete = err == nil && byteCount <= LogFileMaxByteCount
	}
	model.FinishFeedbackLogUpload(session.Ctx, feedbackLogUploadId, byteCount, complete)
	if err != nil {
		return nil, err
	}
	if !complete {
		return &UploadLogFileResult{
			Error: &UploadLogFileError{
				Message: refusal,
			},
		}, nil
	}

	return &UploadLogFileResult{}, nil
}
