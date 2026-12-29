// What a read of a stream's permission reports it found, and how long a
// withdrawn answer holds. The records are kept in memory behind the
// authentication pool, on a fixed clock, so these tests need neither
// PostgreSQL nor Redis. The stand-in does what the scripts do;
// stream_fence_lifetime_test.go runs the scripts themselves.
package model

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The commands the stand-in knows.
const (
	streamTestRead      = "read"
	streamTestAuthority = "authority"
	streamTestBind      = "bind"
	streamTestRetire    = "retire"
	streamTestPublish   = "publish"
	// a connection's lease publishing or retiring its authority
	streamTestPublishAuthority = "publish authority"
	streamTestRetireAuthority  = "retire authority"
)

// One stored record and the millisecond it expires at.
type streamTestRecord struct {
	value          string
	deadlineMillis int64
}

// One connection's authority, as its script stores it.
type streamTestConnection struct {
	raw            string
	deadlineMillis int64
}

// Stands in for Redis. It answers the commands that read and write streams'
// permissions and refuses every other one, so nothing is dialed. Only before
// and after are called without the lock.
type streamTestRedis struct {
	stateLock sync.Mutex
	records   map[string]streamTestRecord
	// client id -> generation -> its authority
	clientConnections map[server.Id]map[string]streamTestConnection
	// client id -> the generations retired, which are never published again
	retiredConnections map[server.Id]map[string]bool
	commandCounts      map[string]int
	// the script cache, as a node keeps one: the text of each script sent as
	// EVAL, by its SHA1 digest (server.RedisScript sends EVALSHA first)
	scripts sync.Map

	// runs before a command takes effect; an error fails the command
	before func(command string) error
	// runs after a command took effect; an error loses its reply
	after func(command string) error
}

// Puts a stand-in behind the authentication pool until the test ends.
func newStreamTestRedis(t testing.TB) *streamTestRedis {
	t.Helper()
	_, pop := server.Testing_StallAuthRedisDials(1)
	t.Cleanup(pop)
	standIn := &streamTestRedis{
		records:            map[string]streamTestRecord{},
		clientConnections:  map[server.Id]map[string]streamTestConnection{},
		retiredConnections: map[server.Id]map[string]bool{},
		commandCounts:      map[string]int{},
	}
	if err := server.RedisAuth(context.Background(), func(_ context.Context, r server.RedisClient) error {
		r.AddHook(standIn)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return standIn
}

func (self *streamTestRedis) DialHook(next redis.DialHook) redis.DialHook { return next }

func (self *streamTestRedis) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(context.Context, []redis.Cmder) error {
		return errors.New("the stand-in has no pipelines")
	}
}

// The next hook would dial, so it is never called.
func (self *streamTestRedis) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "evalsha" {
			// a digest never sent as text is not cached, and runs nothing
			if _, ok := self.scripts.Load(cmd.Args()[1].(string)); !ok {
				return streamTestRedisError("NOSCRIPT No matching script. Please use EVAL.")
			}
		}
		command, run := self.command(cmd)
		if run == nil {
			return fmt.Errorf("the stand-in has no command %v", cmd.Args())
		}
		if self.before != nil {
			if err := self.before(command); err != nil {
				return err
			}
		}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.commandCounts[command] += 1
			run()
		}()
		if self.after != nil {
			return self.after(command)
		}
		return nil
	}
}

// A refusal in Redis's own error type, as a node answers.
type streamTestRedisError string

func (self streamTestRedisError) Error() string { return string(self) }
func (self streamTestRedisError) RedisError()   {}

// The command and what it does, which the caller runs under the lock.
func (self *streamTestRedis) command(cmd redis.Cmder) (string, func()) {
	args := cmd.Args()
	switch typed := cmd.(type) {
	case *redis.SliceCmd:
		if cmd.Name() != "mget" {
			return "", nil
		}
		return streamTestRead, func() {
			values := []any{}
			for _, key := range args[1:] {
				if record, ok := self.record(key.(string)); ok {
					values = append(values, record.value)
				} else {
					values = append(values, nil)
				}
			}
			typed.SetVal(values)
		}
	case *redis.Cmd:
		script, keyCount := args[1].(string), args[2].(int)
		switch cmd.Name() {
		case "eval":
			digest := sha1.Sum([]byte(script))
			self.scripts.Store(hex.EncodeToString(digest[:]), script)
		case "evalsha":
			text, ok := self.scripts.Load(script)
			if !ok {
				return "", nil
			}
			script = text.(string)
		default:
			return "", nil
		}
		keys := []string{}
		for _, key := range args[3 : 3+keyCount] {
			keys = append(keys, key.(string))
		}
		values := args[3+keyCount:]
		switch {
		case strings.Contains(script, "ZREVRANGEBYSCORE"):
			return streamTestAuthority, func() {
				typed.SetVal(self.connectionAuthority(keys[0], values[0].(string), values[1].(int64)))
			}
		case strings.Contains(script, "redis.call('SET', KEYS[1], ARGV[1], 'NX', 'PX'"):
			return streamTestBind, func() { typed.SetVal(self.bind(keys[0], keys[1], keys[2], values[0].(string))) }
		case strings.Contains(script, "redis.call('SET', KEYS[3], 1, 'PX', ttl)"):
			return streamTestRetire, func() {
				self.retire(keys[0], keys[1], keys[2])
				typed.SetVal("OK")
			}
		case strings.Contains(script, "redis.call('PEXPIREAT', KEYS[1], deadline)"):
			return streamTestPublish, func() {
				typed.SetVal(self.publish(keys[0], keys[1], keys[2], string(values[0].([]byte)), values[1].(int64)))
			}
		case strings.Contains(script, "if redis.call('ZSCORE',KEYS[3],ARGV[2]) then return 0 end"):
			return streamTestPublishAuthority, func() {
				typed.SetVal(self.publishAuthority(keys[0], values[1].(string), values[2].(int64), values[3].(string)))
			}
		case strings.Contains(script, "redis.call('ZADD',KEYS[3],tonumber(ARGV[3]),ARGV[1])"):
			return streamTestRetireAuthority, func() {
				self.retireAuthority(keys[0], values[0].(string))
				typed.SetVal(int64(1))
			}
		}
	}
	return "", nil
}

// The record at key, unless it has expired. The lock is held.
func (self *streamTestRedis) record(key string) (streamTestRecord, bool) {
	record, ok := self.records[key]
	if ok && record.deadlineMillis < time.Now().UnixMilli() {
		delete(self.records, key)
		return streamTestRecord{}, false
	}
	return record, ok
}

// As PTTL: -2 without the record. The lock is held.
func (self *streamTestRedis) remainingMillis(key string) int64 {
	record, ok := self.record(key)
	if !ok {
		return -2
	}
	return record.deadlineMillis - time.Now().UnixMilli()
}

// The lock is held.
func (self *streamTestRedis) connectionAuthority(key string, generation string, nowMillis int64) string {
	clientId := server.RequireParseId(strings.TrimSuffix(strings.TrimPrefix(key, "{ca_"), "}z"))
	connections := self.clientConnections[clientId]
	if generation == "" {
		latestMillis := nowMillis
		for candidate, connection := range connections {
			if latestMillis < connection.deadlineMillis || generation != "" && latestMillis == connection.deadlineMillis && generation < candidate {
				generation, latestMillis = candidate, connection.deadlineMillis
			}
		}
	}
	return connections[generation].raw
}

// The lock is held.
func (self *streamTestRedis) bind(bindingKey string, participantsKey string, fenceKey string, encoded string) string {
	if _, fenced := self.record(fenceKey); fenced {
		return ""
	}
	remainingMillis := self.remainingMillis(participantsKey)
	if remainingMillis < 0 {
		return ""
	}
	if _, bound := self.record(bindingKey); !bound {
		self.records[bindingKey] = streamTestRecord{encoded, time.Now().UnixMilli() + max(28800000, remainingMillis)}
	}
	record, _ := self.record(bindingKey)
	return record.value
}

// The lock is held.
func (self *streamTestRedis) retire(bindingKey string, participantsKey string, fenceKey string) {
	remainingMillis := max(28800000, self.remainingMillis(bindingKey), self.remainingMillis(participantsKey), self.remainingMillis(fenceKey))
	self.records[fenceKey] = streamTestRecord{"1", time.Now().UnixMilli() + remainingMillis}
}

// The lock is held.
func (self *streamTestRedis) publish(participantsKey string, bindingKey string, fenceKey string, encoded string, deadlineMillis int64) int64 {
	nowMillis := time.Now().UnixMilli()
	if deadlineMillis <= nowMillis {
		return 0
	}
	if remainingMillis := self.remainingMillis(participantsKey); 0 < remainingMillis {
		deadlineMillis = max(deadlineMillis, nowMillis+remainingMillis)
	}
	self.records[participantsKey] = streamTestRecord{encoded, deadlineMillis}
	for _, key := range []string{bindingKey, fenceKey} {
		if remainingMillis := self.remainingMillis(key); 0 <= remainingMillis && nowMillis+remainingMillis < deadlineMillis {
			record := self.records[key]
			record.deadlineMillis = deadlineMillis
			self.records[key] = record
		}
	}
	return 1
}

// The client of a connection authority key, {ca_<client>}<suffix>.
func streamTestAuthorityClient(key string) server.Id {
	return server.RequireParseId(key[len("{ca_"):strings.Index(key, "}")])
}

// As the connection authority's publication: a retired generation publishes
// nothing, nor does a deadline already past. The lock is held.
func (self *streamTestRedis) publishAuthority(key string, generation string, deadlineMillis int64, raw string) int64 {
	clientId := streamTestAuthorityClient(key)
	if self.retiredConnections[clientId][generation] || deadlineMillis <= time.Now().UnixMilli() {
		return 0
	}
	if self.clientConnections[clientId] == nil {
		self.clientConnections[clientId] = map[string]streamTestConnection{}
	}
	self.clientConnections[clientId][generation] = streamTestConnection{raw, deadlineMillis}
	return 1
}

// As the connection authority's retirement, for good. The lock is held.
func (self *streamTestRedis) retireAuthority(key string, generation string) {
	clientId := streamTestAuthorityClient(key)
	delete(self.clientConnections[clientId], generation)
	if self.retiredConnections[clientId] == nil {
		self.retiredConnections[clientId] = map[string]bool{}
	}
	self.retiredConnections[clientId][generation] = true
}

func (self *streamTestRedis) set(key string, value string, ttl time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.records[key] = streamTestRecord{value, time.Now().Add(ttl).UnixMilli()}
}

func (self *streamTestRedis) remove(keys ...string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, key := range keys {
		delete(self.records, key)
	}
}

func (self *streamTestRedis) get(key string) (streamTestRecord, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.record(key)
}

func (self *streamTestRedis) connect(clientId server.Id, generation server.Id, raw string, deadline time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.clientConnections[clientId] == nil {
		self.clientConnections[clientId] = map[string]streamTestConnection{}
	}
	self.clientConnections[clientId][generation.String()] = streamTestConnection{raw, deadline.UnixMilli()}
}

func (self *streamTestRedis) disconnect(clientId server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.clientConnections, clientId)
}

func (self *streamTestRedis) commandCount(command string) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.commandCounts[command]
}

// The stored form of a connection's authority.
func encodeTestConnectionAuthority(clientId server.Id, generation server.Id, version uint32, sessionId *server.Id, deadline time.Time) string {
	encoded, err := json.Marshal(session.ConnectionAuthority{
		ClientId: clientId, Generation: generation, NetworkId: server.NewId(), SessionId: sessionId,
		LeaseVersion: version, Deadline: deadline.UnixMilli(),
	})
	server.Raise(err)
	return string(encoded)
}

// AuthorizeStream before it reported an outcome, kept word for word.
func authorizeStreamBeforeOutcome(ctx context.Context, streamId server.Id, now time.Time) (result StreamAuthorization, err error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var raw, participants string
	var retired bool
	err = server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
		values, err := r.MGet(ctx, streamAuthorityKey(streamId, "b"), streamAuthorityKey(streamId, "p"), streamAuthorityKey(streamId, "r")).Result()
		if err != nil {
			return err
		}
		if values[0] != nil {
			raw = values[0].(string)
		}
		if values[1] != nil {
			participants = values[1].(string)
		}
		retired = values[2] != nil
		return nil
	})
	if err != nil {
		return
	}
	if raw == "" && participants == "" {
		return
	}
	binding := streamAuthorizationBinding{}
	if raw != "" {
		if err = json.Unmarshal([]byte(raw), &binding); err != nil {
			return
		}
		result.Generation = binding.Generation
		if retired {
			return
		}
	}
	if raw == "" {
		var ids []server.Id
		if err = json.Unmarshal([]byte(participants), &ids); err != nil {
			return
		}
		if len(ids) < 2 || len(ids) > 64 {
			return
		}
		binding.Generation = server.NewId()
		legacy := false
		tagged := false
		for _, id := range ids {
			authority, readErr := session.ReadConnectionAuthority(ctx, id, nil, now)
			if readErr != nil {
				return result, readErr
			}
			if authority == nil {
				return
			}
			legacy = legacy || authority.LeaseVersion < 1
			tagged = tagged || authority.SessionId != nil
			binding.Endpoints = append(binding.Endpoints, streamEndpointAuthorization{id, authority.Generation})
		}
		if legacy && tagged {
			return
		}
		binding.Legacy = legacy
		encoded, _ := json.Marshal(binding)
		err = server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
			var err error
			raw, err = r.Eval(ctx, `
				if redis.call('EXISTS', KEYS[3]) == 1 then return '' end
				local ttl = redis.call('PTTL', KEYS[2])
				if ttl < 0 then return '' end
				redis.call('SET', KEYS[1], ARGV[1], 'NX', 'PX', math.max(28800000, ttl))
				return redis.call('GET', KEYS[1])
			`, []string{streamAuthorityKey(streamId, "b"), streamAuthorityKey(streamId, "p"), streamAuthorityKey(streamId, "r")}, string(encoded)).Text()
			return err
		})
		if err != nil || raw == "" {
			return
		}
		if err = json.Unmarshal([]byte(raw), &binding); err != nil {
			return
		}
	}
	result.Generation = binding.Generation
	result.Legacy = binding.Legacy
	if participants == "" {
		return retireStreamAuthorizationBeforeOutcome(ctx, streamId, result)
	}
	for _, endpoint := range binding.Endpoints {
		authority, readErr := session.ReadConnectionAuthority(ctx, endpoint.ClientId, &endpoint.Generation, now)
		if readErr != nil {
			return result, readErr
		}
		if authority == nil {
			return retireStreamAuthorizationBeforeOutcome(ctx, streamId, result)
		}
		if !binding.Legacy && authority.LeaseVersion < 1 {
			return retireStreamAuthorizationBeforeOutcome(ctx, streamId, result)
		}
	}
	result.Allowed = true
	result.HasIntermediaries = len(binding.Endpoints) > 2
	if !binding.Legacy {
		result.LeaseMillis = uint32(session.AuthorizationLeaseDuration / time.Millisecond)
		result.DeadlineUnixMillis = now.Add(session.AuthorizationLeaseDuration).UnixMilli()
	}
	return
}

// retireStreamAuthorization before it reported an outcome, kept word for word.
func retireStreamAuthorizationBeforeOutcome(ctx context.Context, streamId server.Id, result StreamAuthorization) (StreamAuthorization, error) {
	result.Allowed = false
	err := server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
		return r.Eval(ctx, `
			local ttl = math.max(28800000, redis.call('PTTL', KEYS[1]), redis.call('PTTL', KEYS[2]), redis.call('PTTL', KEYS[3]))
			return redis.call('SET', KEYS[3], 1, 'PX', ttl)
		`, []string{streamAuthorityKey(streamId, "b"), streamAuthorityKey(streamId, "p"), streamAuthorityKey(streamId, "r")}).Err()
	})
	return result, err
}

// One generated state of a stream: its three records, its participants'
// connections, and one fault.
type streamOutcomeCase struct {
	binding      string
	participants string
	fence        bool
	ttls         [3]time.Duration

	failCommand string
	failIndex   int
	loseReply   bool
	// another reader sets the fence between this read and its binding
	fenceBeforeBind bool
}

// Writes the case's connections, which the two readers share, and returns its
// records. Every choice comes from r, so a failing seed reproduces.
func generateStreamOutcomeCase(r *rand.Rand, standIn *streamTestRedis) streamOutcomeCase {
	now := time.Now()
	generated := streamOutcomeCase{}
	count := 2 + r.IntN(3)
	binding := streamAuthorizationBinding{Generation: server.NewId(), Legacy: r.IntN(3) == 0}
	ids := []server.Id{}
	for range count {
		clientId, boundGeneration := server.NewId(), server.NewId()
		ids = append(ids, clientId)
		binding.Endpoints = append(binding.Endpoints, streamEndpointAuthorization{clientId, boundGeneration})
		version := uint32(1)
		if r.IntN(6) == 0 {
			version = 0
		}
		var sessionId *server.Id
		if r.IntN(2) == 0 {
			id := server.NewId()
			sessionId = &id
		}
		valid, past := now.Add(time.Minute), now.Add(-time.Second)
		switch choice := r.IntN(20); {
		case choice < 13:
			standIn.connect(clientId, boundGeneration, encodeTestConnectionAuthority(clientId, boundGeneration, version, sessionId, valid), valid)
		case choice < 14:
			standIn.connect(clientId, boundGeneration, encodeTestConnectionAuthority(clientId, boundGeneration, version, sessionId, past), past)
		case choice < 16:
			// only a newer connection
			generation := server.NewId()
			standIn.connect(clientId, generation, encodeTestConnectionAuthority(clientId, generation, version, sessionId, valid), valid)
		case choice < 17:
			// the bound connection and a newer one
			generation := server.NewId()
			standIn.connect(clientId, boundGeneration, encodeTestConnectionAuthority(clientId, boundGeneration, version, sessionId, valid), valid)
			standIn.connect(clientId, generation, encodeTestConnectionAuthority(clientId, generation, version, sessionId, valid.Add(time.Second)), valid.Add(time.Second))
		case choice < 18:
			standIn.connect(clientId, boundGeneration, "{", valid)
		case choice < 19:
			// the authority of another client
			standIn.connect(clientId, boundGeneration, encodeTestConnectionAuthority(server.NewId(), boundGeneration, version, sessionId, valid), valid)
		}
	}
	switch choice := r.IntN(20); {
	case choice < 10:
		encoded, _ := json.Marshal(binding)
		generated.binding = string(encoded)
	case choice < 11:
		generated.binding = "{"
	case choice < 12:
		encoded, _ := json.Marshal(streamAuthorizationBinding{Generation: server.NewId()})
		generated.binding = string(encoded)
	}
	switch choice := r.IntN(20); {
	case choice < 13:
		encoded, _ := json.Marshal(ids)
		generated.participants = string(encoded)
	case choice < 14:
		generated.participants = "["
	case choice < 15:
		encoded, _ := json.Marshal(ids[:1])
		generated.participants = string(encoded)
	case choice < 16:
		tooMany := []server.Id{}
		for range 65 {
			tooMany = append(tooMany, server.NewId())
		}
		encoded, _ := json.Marshal(tooMany)
		generated.participants = string(encoded)
	}
	generated.fence = r.IntN(5) < 2
	for i := range generated.ttls {
		generated.ttls[i] = time.Duration(1+r.IntN(8*3600*1000)) * time.Millisecond
	}
	if r.IntN(3) == 0 {
		generated.failCommand = []string{streamTestRead, streamTestAuthority, streamTestBind, streamTestRetire}[r.IntN(4)]
		generated.failIndex = r.IntN(3)
		generated.loseReply = r.IntN(2) == 0
	}
	generated.fenceBeforeBind = r.IntN(8) == 0
	return generated
}

// One reader's answer over its own copy of a case's records.
type streamOutcomeAnswer struct {
	result    StreamAuthorization
	err       error
	retireRan bool
	records   [3]streamTestRecord
	stored    [3]bool
}

func (self *streamOutcomeCase) read(standIn *streamTestRedis, authorize func(context.Context, server.Id, time.Time) (StreamAuthorization, error)) (answer streamOutcomeAnswer) {
	streamId := server.NewId()
	keys := [3]string{streamAuthorityKey(streamId, "b"), streamAuthorityKey(streamId, "p"), streamAuthorityKey(streamId, "r")}
	if self.binding != "" {
		standIn.set(keys[0], self.binding, self.ttls[0])
	}
	if self.participants != "" {
		standIn.set(keys[1], self.participants, self.ttls[1])
	}
	if self.fence {
		standIn.set(keys[2], "1", self.ttls[2])
	}
	calls := 0
	fault := func(command string) error {
		if command != self.failCommand {
			return nil
		}
		calls += 1
		if calls != self.failIndex+1 {
			return nil
		}
		return fmt.Errorf("synthetic %s failure", command)
	}
	standIn.before = func(command string) error {
		if command == streamTestBind && self.fenceBeforeBind {
			standIn.set(keys[2], "1", self.ttls[2])
		}
		if !self.loseReply {
			return fault(command)
		}
		return nil
	}
	standIn.after = func(command string) error {
		if self.loseReply {
			return fault(command)
		}
		return nil
	}
	retiresBefore := standIn.commandCount(streamTestRetire)
	answer.result, answer.err = authorize(context.Background(), streamId, server.NowUtc())
	standIn.before, standIn.after = nil, nil
	answer.retireRan = retiresBefore < standIn.commandCount(streamTestRetire)
	for i, key := range keys {
		answer.records[i], answer.stored[i] = standIn.get(key)
	}
	standIn.remove(keys[:]...)
	return
}

// A read answers exactly as it did before it reported an outcome, and leaves
// the same records, over generated records, connections and faults. Its
// outcome follows from what was stored: only a read that found the fence or
// set it says withdrawn, and a read that failed says nothing.
func TestStreamAuthorizationOutcomeChangesNoAnswer(t *testing.T) {
	standIn := newStreamTestRedis(t)
	synctest.Test(t, func(t *testing.T) {
		// deterministic so a failing case reproduces; never shapes traffic
		r := rand.New(rand.NewPCG(2026, 1204))
		outcomeCounts := map[StreamAuthorizationOutcome]int{}
		for i := range 20000 {
			generated := generateStreamOutcomeCase(r, standIn)
			before := generated.read(standIn, authorizeStreamBeforeOutcome)
			after := generated.read(standIn, AuthorizeStream)
			describe := func() string {
				return fmt.Sprintf("case %d %+v\nbefore %+v\nafter  %+v", i, generated, before, after)
			}
			if fmt.Sprint(before.err) != fmt.Sprint(after.err) {
				t.Fatal("the error changed:", describe())
			}
			want, got := before.result, after.result
			outcome := got.Outcome
			got.Outcome = want.Outcome
			if generated.binding == "" {
				// each reader that binds the stream makes a generation of its own
				if (want.Generation == server.Id{}) != (got.Generation == server.Id{}) {
					t.Fatal("the generation changed:", describe())
				}
				want.Generation, got.Generation = server.Id{}, server.Id{}
			}
			if want != got {
				t.Fatal("the answer changed:", describe())
			}
			for j := range before.records {
				if before.stored[j] != after.stored[j] || before.records[j].deadlineMillis != after.records[j].deadlineMillis {
					t.Fatal("a stored record changed:", describe())
				}
				if before.records[j].value != after.records[j].value && (j != 0 || generated.binding != "") {
					t.Fatal("a stored value changed:", describe())
				}
			}
			wantOutcome := StreamAuthorizationOutcomeNotBound
			switch {
			case after.err != nil:
				wantOutcome = StreamAuthorizationOutcomeError
			case after.result.Allowed:
				wantOutcome = StreamAuthorizationOutcomeLive
			case generated.fence || after.retireRan:
				wantOutcome = StreamAuthorizationOutcomeWithdrawn
			case generated.binding == "" && generated.participants == "":
				wantOutcome = StreamAuthorizationOutcomeMissing
			}
			if outcome != wantOutcome {
				t.Fatalf("the outcome is %d, want %d: %s", outcome, wantOutcome, describe())
			}
			if outcome == StreamAuthorizationOutcomeWithdrawn && !after.stored[2] {
				t.Fatal("a withdrawn answer left no fence:", describe())
			}
			outcomeCounts[outcome] += 1
		}
		for _, outcome := range []StreamAuthorizationOutcome{
			StreamAuthorizationOutcomeError, StreamAuthorizationOutcomeMissing, StreamAuthorizationOutcomeNotBound,
			StreamAuthorizationOutcomeWithdrawn, StreamAuthorizationOutcomeLive,
		} {
			if outcomeCounts[outcome] < 200 {
				t.Errorf("only %d of the cases had outcome %d", outcomeCounts[outcome], outcome)
			}
		}
	})
}

// A fence outlives the records it closes, so once a read says withdrawn every
// later read does, until nothing of the stream is left. Streams are published,
// read, removed and left alone for up to nine hours at a time, and their
// clients connect and leave, in a generated order.
func TestWithdrawnStreamStaysWithdrawnUntilItsRecordsAreGone(t *testing.T) {
	standIn := newStreamTestRedis(t)
	synctest.Test(t, func(t *testing.T) {
		// deterministic so a failing walk reproduces; never shapes traffic
		r := rand.New(rand.NewPCG(1204, 3))
		withdrawnReads, goneFences, liveAgain := 0, 0, 0
		for walk := range 400 {
			streamId, clientIds := server.NewId(), []server.Id{server.NewId(), server.NewId()}
			key := newStreamKey(clientIds[0], clientIds[1], nil)
			binding, participants, fence := streamAuthorityKey(streamId, "b"), streamAuthorityKey(streamId, "p"), streamAuthorityKey(streamId, "r")
			withdrawn, gone := false, false
			steps := []string{}
			for range 120 {
				step := ""
				switch choice := r.IntN(12); {
				case choice < 2:
					step = "publish"
					server.Raise(storeStreamParticipantsUntil(context.Background(), streamId, key, time.Now().Add(8*time.Hour).UnixMilli()))
				case choice < 4:
					clientId, generation, deadline := clientIds[r.IntN(2)], server.NewId(), time.Now().Add(90*time.Second)
					step = "connect"
					standIn.connect(clientId, generation, encodeTestConnectionAuthority(clientId, generation, 1, nil, deadline), deadline)
				case choice < 5:
					step = "disconnect"
					standIn.disconnect(clientIds[r.IntN(2)])
				case choice < 6:
					// as removeFromStreams ends a stream
					step = "remove"
					standIn.remove(participants)
					standIn.set(fence, "1", 8*time.Hour)
				case choice < 9:
					wait := []time.Duration{time.Millisecond, 30 * time.Second, 10 * time.Minute, 3 * time.Hour, 8*time.Hour - time.Millisecond, 8 * time.Hour, 9 * time.Hour}[r.IntN(7)]
					step = "wait " + wait.String()
					time.Sleep(wait)
				default:
					answer, err := AuthorizeStream(context.Background(), streamId, server.NowUtc())
					if err != nil {
						t.Fatal(err)
					}
					step = fmt.Sprintf("read %d", answer.Outcome)
					if withdrawn && answer.Outcome != StreamAuthorizationOutcomeWithdrawn {
						t.Fatalf("walk %d: a withdrawn stream reads %d: %v", walk, answer.Outcome, append(steps, step))
					}
					if answer.Outcome == StreamAuthorizationOutcomeWithdrawn {
						withdrawn = true
						withdrawnReads += 1
					}
					if gone && answer.Outcome == StreamAuthorizationOutcomeLive {
						liveAgain += 1
					}
				}
				steps = append(steps, step)
				fenceRecord, fenced := standIn.get(fence)
				for _, closed := range []string{binding, participants} {
					record, stored := standIn.get(closed)
					if fenced && stored && fenceRecord.deadlineMillis < record.deadlineMillis {
						t.Fatalf("walk %d: the fence ends before a record it closes: %v", walk, steps)
					}
					if withdrawn && !fenced && stored {
						t.Fatalf("walk %d: a record outlived its fence: %v", walk, steps)
					}
				}
				if withdrawn && !fenced {
					withdrawn, gone = false, true
					goneFences += 1
				}
			}
		}
		// the walks reach every state the rule is about, the one after the
		// records are gone included
		if withdrawnReads < 1000 || goneFences < 100 || liveAgain < 10 {
			t.Fatalf("the walks read %d withdrawn streams, saw %d fences end and %d streams allowed after it", withdrawnReads, goneFences, liveAgain)
		}
	})
}

// What a read says when Redis lost some of a withdrawn stream's records while
// its clients' first connections are authorized. Only the loss of the fence
// lets a read say anything but withdrawn, and then it allows the stream again:
// the answer a resident that remembers the withdrawal does not repeat
// (connect/stream_authorization.go).
func TestWithdrawnStreamAfterALostRecord(t *testing.T) {
	standIn := newStreamTestRedis(t)
	synctest.Test(t, func(t *testing.T) {
		const binding, participants, fence = 1, 2, 4
		for lost, want := range map[int]StreamAuthorizationOutcome{
			0:                              StreamAuthorizationOutcomeWithdrawn,
			binding:                        StreamAuthorizationOutcomeWithdrawn,
			participants:                   StreamAuthorizationOutcomeWithdrawn,
			binding | participants:         StreamAuthorizationOutcomeWithdrawn,
			fence:                          StreamAuthorizationOutcomeLive,
			fence | binding:                StreamAuthorizationOutcomeLive,
			fence | participants:           StreamAuthorizationOutcomeWithdrawn,
			fence | binding | participants: StreamAuthorizationOutcomeMissing,
		} {
			streamId, clientIds := server.NewId(), []server.Id{server.NewId(), server.NewId()}
			generations := []server.Id{server.NewId(), server.NewId()}
			connect := func(i int) {
				deadline := time.Now().Add(90 * time.Second)
				standIn.connect(clientIds[i], generations[i], encodeTestConnectionAuthority(clientIds[i], generations[i], 1, nil, deadline), deadline)
			}
			read := func() StreamAuthorization {
				t.Helper()
				answer, err := AuthorizeStream(context.Background(), streamId, server.NowUtc())
				if err != nil {
					t.Fatal(err)
				}
				return answer
			}
			server.Raise(storeStreamParticipants(context.Background(), streamId, newStreamKey(clientIds[0], clientIds[1], nil)))
			connect(0)
			connect(1)
			if answer := read(); answer.Outcome != StreamAuthorizationOutcomeLive {
				t.Fatalf("a new stream reads %d", answer.Outcome)
			}
			// one client's authority lapses, then the same connection renews it
			standIn.disconnect(clientIds[0])
			if answer := read(); answer.Outcome != StreamAuthorizationOutcomeWithdrawn {
				t.Fatalf("a stream whose client lost its authority reads %d", answer.Outcome)
			}
			connect(0)
			if answer := read(); answer.Outcome != StreamAuthorizationOutcomeWithdrawn {
				t.Fatalf("a renewed connection revived its stream: %d", answer.Outcome)
			}
			for bit, suffix := range map[int]string{binding: "b", participants: "p", fence: "r"} {
				if lost&bit != 0 {
					standIn.remove(streamAuthorityKey(streamId, suffix))
				}
			}
			if answer := read(); answer.Outcome != want {
				t.Errorf("after losing records %03b the read says %d, want %d", lost, answer.Outcome, want)
			}
		}
	})
}
