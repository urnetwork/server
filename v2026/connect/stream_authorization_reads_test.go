// How often a resident reads its streams' permissions, and what it counts. The
// real worker and the real read run on a fixed clock over records kept in
// memory, so these tests need neither PostgreSQL nor Redis.
package connect

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	clientconnect "github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Names the reader of a command's context.
type streamReaderKey struct{}

// The records a reader sees: its own, or shared with other readers. Safe for
// concurrent use.
type streamReaderRecords struct {
	stateLock sync.Mutex
	values    map[string]string
	// the authorized connection of each client
	clientGenerations map[server.Id]server.Id
	// the streams whose reads fail, and those whose withdrawal cannot be written
	failedReadStreamIds   map[server.Id]bool
	failedRetireStreamIds map[server.Id]bool
	// the streams whose reads get no reply within their limit
	stuckReadStreamIds map[server.Id]bool
	streamReadTimes    map[server.Id][]time.Time
	// the script cache, as a node keeps one: the text of each script sent as
	// EVAL, by its SHA1 digest (server.RedisScript sends EVALSHA first)
	scripts map[string]string
}

func newStreamReaderRecords() *streamReaderRecords {
	return &streamReaderRecords{
		scripts:               map[string]string{},
		values:                map[string]string{},
		clientGenerations:     map[server.Id]server.Id{},
		failedReadStreamIds:   map[server.Id]bool{},
		failedRetireStreamIds: map[server.Id]bool{},
		stuckReadStreamIds:    map[server.Id]bool{},
		streamReadTimes:       map[server.Id][]time.Time{},
	}
}

func streamRecordKey(streamId server.Id, suffix string) string {
	return fmt.Sprintf("{sa_%s}%s", streamId, suffix)
}

// One stream as the tests set it up: two clients and the binding of their
// connections.
type streamRecordFixture struct {
	streamId    server.Id
	clientIds   [2]server.Id
	generations [2]server.Id
	generation  server.Id
}

func newStreamRecordFixture() *streamRecordFixture {
	return &streamRecordFixture{
		streamId:    server.NewId(),
		clientIds:   [2]server.Id{server.NewId(), server.NewId()},
		generations: [2]server.Id{server.NewId(), server.NewId()},
		generation:  server.NewId(),
	}
}

func (self *streamRecordFixture) hop() model.StreamHop {
	return model.NewStreamHop(nil, &self.clientIds[1], self.streamId)
}

func (self *streamRecordFixture) participants() string {
	encoded, err := json.Marshal(self.clientIds[:])
	server.Raise(err)
	return string(encoded)
}

func (self *streamRecordFixture) binding() string {
	endpoints := []map[string]any{}
	for i, clientId := range self.clientIds {
		endpoints = append(endpoints, map[string]any{"client_id": clientId, "generation": self.generations[i]})
	}
	encoded, err := json.Marshal(map[string]any{"generation": self.generation, "endpoints": endpoints, "legacy": false})
	server.Raise(err)
	return string(encoded)
}

// Nothing stored, and no connection.
func (self *streamReaderRecords) setMissing(stream *streamRecordFixture) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, suffix := range []string{"b", "p", "r"} {
		delete(self.values, streamRecordKey(stream.streamId, suffix))
	}
	for _, clientId := range stream.clientIds {
		delete(self.clientGenerations, clientId)
	}
}

// Participants that hold no authority.
func (self *streamReaderRecords) setNotBound(stream *streamRecordFixture) {
	self.setMissing(stream)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.values[streamRecordKey(stream.streamId, "p")] = stream.participants()
}

// Bound, and both connections authorized.
func (self *streamReaderRecords) setLive(stream *streamRecordFixture) {
	self.setNotBound(stream)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.values[streamRecordKey(stream.streamId, "b")] = stream.binding()
	for i, clientId := range stream.clientIds {
		self.clientGenerations[clientId] = stream.generations[i]
	}
}

// Bound and fenced, with both connections authorized again.
func (self *streamReaderRecords) setWithdrawn(stream *streamRecordFixture) {
	self.setLive(stream)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.values[streamRecordKey(stream.streamId, "r")] = "1"
}

// The fence alone, as a stream that ended before it was bound leaves it.
func (self *streamReaderRecords) setFenceOnly(stream *streamRecordFixture) {
	self.setMissing(stream)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.values[streamRecordKey(stream.streamId, "r")] = "1"
}

// One of the stream's clients loses its authority; the next read withdraws the
// stream.
func (self *streamReaderRecords) disconnect(stream *streamRecordFixture) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.clientGenerations, stream.clientIds[0])
}

func (self *streamReaderRecords) update(update func()) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	update()
}

func (self *streamReaderRecords) readTimes(stream *streamRecordFixture) []time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.streamReadTimes[stream.streamId])
}

func (self *streamReaderRecords) process(ctx context.Context, cmd redis.Cmder) error {
	args := cmd.Args()
	switch typed := cmd.(type) {
	case *redis.SliceCmd:
		streamId, stuck, err := self.beginRead(args[1].(string))
		if err != nil {
			return err
		}
		if stuck {
			<-ctx.Done()
			return ctx.Err()
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		values := []any{}
		for _, suffix := range []string{"b", "p", "r"} {
			if value, ok := self.values[streamRecordKey(streamId, suffix)]; ok {
				values = append(values, value)
			} else {
				values = append(values, nil)
			}
		}
		typed.SetVal(values)
		return nil
	case *redis.Cmd:
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		script, key := args[1].(string), args[3].(string)
		switch cmd.Name() {
		case "eval":
			digest := sha1.Sum([]byte(script))
			self.scripts[hex.EncodeToString(digest[:])] = script
		case "evalsha":
			// a digest never sent as text is not cached, and runs nothing
			text, ok := self.scripts[script]
			if !ok {
				return streamRecordsRedisError("NOSCRIPT No matching script. Please use EVAL.")
			}
			script = text
		}
		switch {
		case strings.Contains(script, "ZREVRANGEBYSCORE"):
			clientId := server.RequireParseId(strings.TrimSuffix(strings.TrimPrefix(key, "{ca_"), "}z"))
			generation, ok := self.clientGenerations[clientId]
			if wanted := args[5].(string); !ok || wanted != "" && wanted != generation.String() {
				typed.SetVal("")
				return nil
			}
			encoded, err := json.Marshal(session.ConnectionAuthority{
				ClientId: clientId, Generation: generation, LeaseVersion: 1, Deadline: time.Now().Add(time.Minute).UnixMilli(),
			})
			typed.SetVal(string(encoded))
			return err
		case strings.Contains(script, "redis.call('SET', KEYS[3], 1, 'PX', ttl)"):
			streamId := streamIdOfRecordKey(key)
			if self.failedRetireStreamIds[streamId] {
				return errors.New("synthetic withdrawal failure")
			}
			self.values[streamRecordKey(streamId, "r")] = "1"
			typed.SetVal("OK")
			return nil
		}
	}
	return fmt.Errorf("the records have no command %v", args)
}

// A refusal in Redis's own error type, as a node answers.
type streamRecordsRedisError string

func (self streamRecordsRedisError) Error() string { return string(self) }
func (self streamRecordsRedisError) RedisError()   {}

func streamIdOfRecordKey(key string) server.Id {
	return server.RequireParseId(strings.TrimSuffix(strings.TrimPrefix(key, "{sa_"), "}b"))
}

// Notes the read of a stream's records, and whether it fails or gets no reply.
func (self *streamReaderRecords) beginRead(key string) (streamId server.Id, stuck bool, err error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	streamId = streamIdOfRecordKey(key)
	self.streamReadTimes[streamId] = append(self.streamReadTimes[streamId], time.Now())
	if self.failedReadStreamIds[streamId] {
		return streamId, false, errors.New("synthetic stream read failure")
	}
	return streamId, self.stuckReadStreamIds[streamId], nil
}

// Takes the authentication pool's commands to the records of the reader their
// context names. Nothing is dialed.
type streamRecordsHook struct{}

func (self streamRecordsHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (self streamRecordsHook) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(context.Context, []redis.Cmder) error {
		return errors.New("the records have no pipelines")
	}
}

func (self streamRecordsHook) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		records, ok := ctx.Value(streamReaderKey{}).(*streamReaderRecords)
		if !ok {
			return fmt.Errorf("the command %v has no reader", cmd.Args())
		}
		return records.process(ctx, cmd)
	}
}

// Puts the records behind the authentication pool until the test ends. Called
// outside a bubble, so the client and the message pool are too.
func useStreamRecords(t testing.TB) {
	t.Helper()
	clientconnect.MessagePoolReturn(clientconnect.MessagePoolGet(1))
	_, pop := server.Testing_StallAuthRedisDials(1)
	t.Cleanup(pop)
	if err := server.RedisAuth(context.Background(), func(_ context.Context, r server.RedisClient) error {
		r.AddHook(streamRecordsHook{})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// One frame a worker sent, as text that two workers can be compared by.
type streamAuthorizationFrame struct {
	time time.Time
	text string
}

// One resident's stream authorization worker in a bubble. Its client is closed,
// so every frame is noted and then refused. The hops it removes from its
// client's hop set are noted, and its list changes only as the test sends it.
type streamAuthorizationWorker struct {
	records   *streamReaderRecords
	snapshots chan []model.StreamHop
	stop      func()

	stateLock   sync.Mutex
	frames      []streamAuthorizationFrame
	hopRemovals map[server.Id][]time.Time
}

// Starts run as the worker of a new resident on sweep, reading records.
func startStreamAuthorizationWorker(t testing.TB, sweep *bubbleTimerSweep, records *streamReaderRecords, run func(*Resident, <-chan []model.StreamHop)) *streamAuthorizationWorker {
	t.Helper()
	worker := &streamAuthorizationWorker{records: records, snapshots: make(chan []model.StreamHop)}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), streamReaderKey{}, records))
	settings := clientconnect.DefaultClientSettings()
	settings.ControlPingTimeout = 0
	settings.EncryptionSettings.Mode = clientconnect.EncryptionModeOff
	settings.Log = clientconnect.NewNoopLogger()
	client := clientconnect.NewClient(ctx, clientconnect.ControlId, clientconnect.NewNoContractClientOob(), settings)
	if err := client.CloseAndWait(ctx); err != nil {
		t.Fatal(err)
	}
	resident := &Resident{ctx: ctx, client: client, clientId: server.NewId(), exchange: &Exchange{timerSweep: sweep.sweep}}
	worker.hopRemovals = map[server.Id][]time.Time{}
	resident.removeLapsedStreamHopForTest = func(hop model.StreamHop) {
		worker.stateLock.Lock()
		defer worker.stateLock.Unlock()
		worker.hopRemovals[hop.StreamId()] = append(worker.hopRemovals[hop.StreamId()], time.Now())
	}
	resident.beforeListenerFrameSendForTest = func(frame *protocol.Frame) {
		worker.stateLock.Lock()
		defer worker.stateLock.Unlock()
		message, err := clientconnect.FromFrame(frame)
		if err != nil {
			worker.frames = append(worker.frames, streamAuthorizationFrame{time.Now(), err.Error()})
			return
		}
		worker.frames = append(worker.frames, streamAuthorizationFrame{time.Now(), describeStreamAuthorizationMessage(message)})
	}
	done := make(chan struct{})
	go func() { defer close(done); run(resident, worker.snapshots) }()
	worker.stop = func() {
		cancel()
		<-done
	}
	return worker
}

// Delivers a list and waits until the worker has dealt with it.
func (self *streamAuthorizationWorker) list(streams ...*streamRecordFixture) {
	snapshot := []model.StreamHop{}
	for _, stream := range streams {
		snapshot = append(snapshot, stream.hop())
	}
	self.snapshots <- snapshot
	synctest.Wait()
}

func (self *streamAuthorizationWorker) sentFrames() []streamAuthorizationFrame {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.frames)
}

// When the worker removed the stream's hop from its client's hop set.
func (self *streamAuthorizationWorker) hopRemovalTimes(stream *streamRecordFixture) []time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.hopRemovals[stream.streamId])
}

// A message's every field the worker sets, with the streams of a reset in the
// order of their ids: the worker visits its list in the order of a map.
func describeStreamAuthorizationMessage(message any) string {
	open := func(v *protocol.StreamOpen) string {
		return fmt.Sprintf("open %x source=%x destination=%x generation=%x lease=%d deadline=%d intermediaries=%v",
			v.StreamId, v.SourceId, v.DestinationId, v.AuthorizationGeneration, v.AuthorizationLeaseMillis,
			v.AuthorizationDeadlineUnixMillis, v.GetPathHasIntermediaries())
	}
	switch v := message.(type) {
	case *protocol.StreamOpen:
		return open(v)
	case *protocol.StreamReset:
		streams := slices.Clone(v.Streams)
		slices.SortFunc(streams, func(a, b *protocol.StreamOpen) int { return bytes.Compare(a.StreamId, b.StreamId) })
		texts := []string{}
		for _, stream := range streams {
			texts = append(texts, open(stream))
		}
		return "reset [" + strings.Join(texts, "; ") + "]"
	case *protocol.StreamClose:
		return fmt.Sprintf("close %x generation=%x", v.StreamId, v.AuthorizationGeneration)
	case *protocol.StreamAuthorization:
		return fmt.Sprintf("authorization %x generation=%x retired=%v", v.StreamId, v.AuthorizationGeneration, v.Retired)
	}
	return fmt.Sprintf("unexpected %T", message)
}

// The frames in the order of their times, then their text.
func sortStreamAuthorizationFrames(frames []streamAuthorizationFrame) []streamAuthorizationFrame {
	sorted := slices.Clone(frames)
	slices.SortFunc(sorted, func(a, b streamAuthorizationFrame) int {
		return cmp.Or(a.time.Compare(b.time), cmp.Compare(a.text, b.text))
	})
	return sorted
}

// How much each counter of reads grew while run ran.
func countStreamAuthorizationReads(run func()) (counts [len(streamAuthorizationReadCounters)]float64) {
	for outcome, counter := range streamAuthorizationReadCounters {
		counts[outcome] = -testutil.ToFloat64(counter)
	}
	run()
	for outcome, counter := range streamAuthorizationReadCounters {
		counts[outcome] += testutil.ToFloat64(counter)
	}
	return
}

// Every read is counted once, under what it found. The five counters exist
// before the first read, so a rate that starts at zero is a true zero.
func TestResidentStreamAuthorizationReadsAreCountedByOutcome(t *testing.T) {
	useStreamRecords(t)
	for outcome, label := range map[model.StreamAuthorizationOutcome]string{
		model.StreamAuthorizationOutcomeError: "error", model.StreamAuthorizationOutcomeMissing: "missing",
		model.StreamAuthorizationOutcomeNotBound: "not_bound", model.StreamAuthorizationOutcomeWithdrawn: "withdrawn",
		model.StreamAuthorizationOutcomeLive: "live",
	} {
		if streamAuthorizationReadCounters[outcome] != streamAuthorizationReads.WithLabelValues(label) {
			t.Errorf("outcome %d does not count as %s", outcome, label)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		sweep := newBubbleTimerSweep()
		defer sweep.close()
		worker := startStreamAuthorizationWorker(t, sweep, newStreamReaderRecords(), (*Resident).runStreamAuthorizations)
		defer worker.stop()
		// an empty first list, so the failed read below does not hold it back
		worker.list()
		counts := countStreamAuthorizationReads(func() {
			for outcome, set := range map[model.StreamAuthorizationOutcome]func(*streamRecordFixture){
				model.StreamAuthorizationOutcomeError: func(stream *streamRecordFixture) {
					worker.records.update(func() { worker.records.failedReadStreamIds[stream.streamId] = true })
				},
				model.StreamAuthorizationOutcomeMissing:   worker.records.setMissing,
				model.StreamAuthorizationOutcomeNotBound:  worker.records.setNotBound,
				model.StreamAuthorizationOutcomeWithdrawn: worker.records.setWithdrawn,
				model.StreamAuthorizationOutcomeLive:      worker.records.setLive,
			} {
				// one stream of the first outcome, two of the next, and so on
				for range int(outcome) + 1 {
					stream := newStreamRecordFixture()
					set(stream)
					worker.list(stream)
				}
			}
		})
		for outcome, count := range counts {
			if count != float64(outcome+1) {
				t.Errorf("outcome %d counted %v reads, want %d", outcome, count, outcome+1)
			}
		}
	})
}
