package server

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// A synthetic node with a script cache, reached only through its dialer (net.Pipe).
// A script increments a counter of its first key and replies with the count;
// a script whose text has "refuse" in it replies with an error. EVAL stores the
// script; EVALSHA of a script not stored replies NOSCRIPT and runs nothing.
type scriptRedisPeer struct {
	stop        chan struct{}
	workers     sync.WaitGroup
	stateLock   sync.Mutex
	connections []net.Conn
	closing     bool
	scripts     map[string]string
	counts      map[string]int64
	commands    map[string]int64
	runs        atomic.Int64
}

func newScriptRedisPeer(t *testing.T) *scriptRedisPeer {
	t.Helper()
	p := &scriptRedisPeer{
		stop:     make(chan struct{}),
		scripts:  map[string]string{},
		counts:   map[string]int64{},
		commands: map[string]int64{},
	}
	t.Cleanup(p.close)
	return p
}

func (p *scriptRedisPeer) close() {
	func() {
		p.stateLock.Lock()
		defer p.stateLock.Unlock()
		if !p.closing {
			p.closing = true
			close(p.stop)
			for _, c := range p.connections {
				c.Close()
			}
		}
	}()
	p.workers.Wait()
}

func (p *scriptRedisPeer) commandCount(command string) int64 {
	p.stateLock.Lock()
	defer p.stateLock.Unlock()
	return p.commands[command]
}

func (p *scriptRedisPeer) count(key string) int64 {
	p.stateLock.Lock()
	defer p.stateLock.Unlock()
	return p.counts[key]
}

func (p *scriptRedisPeer) reply(args []string) string {
	p.stateLock.Lock()
	defer p.stateLock.Unlock()
	command := strings.ToLower(args[0])
	p.commands[command] += 1
	run := func(text string, keys []string) string {
		p.runs.Add(1)
		if strings.Contains(text, "refuse") {
			return "-ERR synthetic refusal\r\n"
		}
		p.counts[keys[0]] += 1
		return fmt.Sprintf(":%d\r\n", p.counts[keys[0]])
	}
	keys := func() []string {
		n, _ := strconv.Atoi(args[2])
		return args[3 : 3+n]
	}
	switch command {
	case "hello":
		return "*0\r\n"
	case "eval":
		digest := sha1.Sum([]byte(args[1]))
		p.scripts[hex.EncodeToString(digest[:])] = args[1]
		return run(args[1], keys())
	case "evalsha":
		text, ok := p.scripts[args[1]]
		if !ok {
			return "-NOSCRIPT No matching script. Please use EVAL.\r\n"
		}
		return run(text, keys())
	}
	return "+OK\r\n"
}

func (p *scriptRedisPeer) dial(context.Context, string, string) (net.Conn, error) {
	var peer, client net.Conn
	closing := func() bool {
		p.stateLock.Lock()
		defer p.stateLock.Unlock()
		if p.closing {
			return true
		}
		peer, client = net.Pipe()
		p.connections = append(p.connections, peer, client)
		p.workers.Add(1)
		return false
	}()
	if closing {
		return nil, net.ErrClosed
	}
	go func() {
		defer p.workers.Done()
		defer peer.Close()
		r := bufio.NewReader(peer)
		for {
			line, err := r.ReadString('\n')
			if err != nil || !strings.HasPrefix(line, "*") {
				return
			}
			n, err := strconv.Atoi(strings.TrimSpace(line[1:]))
			if err != nil || n < 1 || n > 64 {
				return
			}
			args := make([]string, n)
			for i := range args {
				head, err := r.ReadString('\n')
				if err != nil || !strings.HasPrefix(head, "$") {
					return
				}
				length, err := strconv.Atoi(strings.TrimSpace(head[1:]))
				if err != nil || length < 0 || length > 65536 {
					return
				}
				buf := make([]byte, length+2)
				if _, err := io.ReadFull(r, buf); err != nil {
					return
				}
				args[i] = string(buf[:length])
			}
			if _, err := io.WriteString(peer, p.reply(args)); err != nil {
				return
			}
		}
	}()
	return client, nil
}

func newScriptTestClient(t *testing.T, p *scriptRedisPeer) *redis.Client {
	client := redis.NewClient(&redis.Options{Addr: "192.0.2.1:6379", Protocol: 2, DisableIdentity: true, MaxRetries: -1,
		ReadTimeout: time.Second, WriteTimeout: time.Second, PoolTimeout: time.Second, DialTimeout: time.Second, PoolSize: 4, Dialer: p.dial})
	t.Cleanup(func() { client.Close() })
	return client
}

// A node without the script gets EVALSHA, then the text once, and the script
// runs once; a node with it gets only EVALSHA. NOSCRIPT never reaches the caller.
func TestRedisScriptRunSendsTheTextOnlyAfterNoScript(t *testing.T) {
	peer := newScriptRedisPeer(t)
	client := newScriptTestClient(t, peer)
	script := NewRedisScript("test", "return redis.call('INCR', KEYS[1])")
	ctx := t.Context()

	for i := range 5 {
		count, err := script.Run(ctx, client, []string{"k"}).Int64()
		if err != nil || count != int64(i+1) {
			t.Fatalf("[%d]count=%d err=%v", i, count, err)
		}
	}
	if peer.commandCount("evalsha") != 5 || peer.commandCount("eval") != 1 || peer.runs.Load() != 5 || peer.count("k") != 5 {
		t.Fatalf("evalsha=%d eval=%d runs=%d count=%d", peer.commandCount("evalsha"), peer.commandCount("eval"), peer.runs.Load(), peer.count("k"))
	}
}

// The script's own error is the reply, after NOSCRIPT as before it, and is not
// sent again.
func TestRedisScriptRunReturnsTheScriptsError(t *testing.T) {
	peer := newScriptRedisPeer(t)
	client := newScriptTestClient(t, peer)
	script := NewRedisScript("test", "return redis.error_reply('refuse')")
	ctx := t.Context()
	for i := range 3 {
		err := script.Run(ctx, client, []string{"k"}).Err()
		if err == nil || err.Error() != "ERR synthetic refusal" {
			t.Fatalf("[%d]err=%v", i, err)
		}
	}
	if peer.commandCount("evalsha") != 3 || peer.commandCount("eval") != 1 || peer.runs.Load() != 3 {
		t.Fatalf("evalsha=%d eval=%d runs=%d", peer.commandCount("evalsha"), peer.commandCount("eval"), peer.runs.Load())
	}
}

// In a pipeline the reply comes too late to send the call again, so Run sends
// the text, as before.
func TestRedisScriptRunInAPipelineSendsTheText(t *testing.T) {
	peer := newScriptRedisPeer(t)
	client := newScriptTestClient(t, peer)
	script := NewRedisScript("test", "return redis.call('INCR', KEYS[1])")
	ctx := t.Context()
	var cmd *redis.Cmd
	if _, err := client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		cmd = script.Run(ctx, pipe, []string{"k"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if count, err := cmd.Int64(); err != nil || count != 1 || peer.commandCount("evalsha") != 0 || peer.commandCount("eval") != 1 {
		t.Fatalf("count=%d err=%v evalsha=%d eval=%d", count, err, peer.commandCount("evalsha"), peer.commandCount("eval"))
	}
}

// A pipeline of calls: those that got NOSCRIPT are sent once more as text, the
// others are not; every call runs once and its command holds its reply.
func TestRedisPipelinedScriptsSendTheTextOnlyForNoScript(t *testing.T) {
	peer := newScriptRedisPeer(t)
	client := newScriptTestClient(t, peer)
	held := NewRedisScript("held", "return redis.call('INCR', KEYS[1]) -- held")
	cold := NewRedisScript("cold", "return redis.call('INCR', KEYS[1]) -- cold")
	refused := NewRedisScript("refused", "return redis.error_reply('refuse')")
	ctx := t.Context()
	if err := held.Run(ctx, client, []string{"warm-up"}).Err(); err != nil {
		t.Fatal(err)
	}

	calls := []RedisScriptCall{
		{Script: held, Keys: []string{"a"}},
		{Script: cold, Keys: []string{"b"}},
		{Script: held, Keys: []string{"a"}},
		{Script: cold, Keys: []string{"b"}},
		{Script: cold, Keys: []string{"c"}},
	}
	evals := peer.commandCount("eval")
	cmds, err := RedisPipelinedScripts(ctx, client, calls)
	if err != nil {
		t.Fatal(err)
	}
	want := []int64{1, 1, 2, 2, 1}
	for i, cmd := range cmds {
		if count, err := cmd.Int64(); err != nil || count != want[i] {
			t.Fatalf("[%d]count=%d err=%v", i, count, err)
		}
	}
	// the three cold calls, once each
	if n := peer.commandCount("eval") - evals; n != 3 {
		t.Fatalf("eval %d", n)
	}
	if peer.count("a") != 2 || peer.count("b") != 2 || peer.count("c") != 1 {
		t.Fatalf("a=%d b=%d c=%d", peer.count("a"), peer.count("b"), peer.count("c"))
	}

	// both held now: no text
	evals = peer.commandCount("eval")
	if _, err := RedisPipelinedScripts(ctx, client, calls); err != nil {
		t.Fatal(err)
	}
	if n := peer.commandCount("eval") - evals; n != 0 {
		t.Fatalf("eval %d", n)
	}

	// the first error in call order, as from Pipelined
	cmds, err = RedisPipelinedScripts(ctx, client, []RedisScriptCall{
		{Script: held, Keys: []string{"a"}},
		{Script: refused, Keys: []string{"d"}},
		{Script: held, Keys: []string{"a"}},
	})
	if err == nil || err.Error() != "ERR synthetic refusal" || cmds[0].Err() != nil || cmds[2].Err() != nil {
		t.Fatalf("err=%v", err)
	}
}

type scriptPipelineRefusalHook struct{}

func (self scriptPipelineRefusalHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (self scriptPipelineRefusalHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return next
}
func (self scriptPipelineRefusalHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		return errors.New("synthetic pipeline refusal")
	}
}

// An error of the pipeline itself, which no command holds, is returned, as from
// Pipelined, and nothing is sent again.
func TestRedisPipelinedScriptsReturnThePipelineError(t *testing.T) {
	peer := newScriptRedisPeer(t)
	client := newScriptTestClient(t, peer)
	client.AddHook(scriptPipelineRefusalHook{})
	script := NewRedisScript("test", "return redis.call('INCR', KEYS[1])")
	_, err := RedisPipelinedScripts(t.Context(), client, []RedisScriptCall{{Script: script, Keys: []string{"a"}}})
	if err == nil || err.Error() != "synthetic pipeline refusal" || peer.runs.Load() != 0 {
		t.Fatalf("err=%v runs=%d", err, peer.runs.Load())
	}
}

// Against Redis: a script the node does not hold runs once for each call, alone
// and in a pipeline, and NOSCRIPT never reaches the caller.
func TestRedisScriptRunsOnceForEachCall(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		// a text no node holds yet
		text := "return redis.call('INCR', KEYS[1]) -- " + NewId().String()
		script := NewRedisScript("test", text)
		key := "redis-script-test-" + NewId().String()
		Redis(ctx, func(client RedisClient) {
			defer client.Del(ctx, key)
			for i := range 3 {
				count, err := script.Run(ctx, client, []string{key}).Int64()
				if err != nil || count != int64(i+1) {
					t.Fatalf("[%d]count=%d err=%v", i, count, err)
				}
			}
			coldScript := NewRedisScript("test", text+" -- cold")
			calls := []RedisScriptCall{}
			for range 5 {
				calls = append(calls, RedisScriptCall{Script: coldScript, Keys: []string{key}})
			}
			for round := range 2 {
				cmds, err := RedisPipelinedScripts(ctx, client, calls)
				if err != nil {
					t.Fatal(err)
				}
				for i, cmd := range cmds {
					if count, err := cmd.Int64(); err != nil || count != int64(3+5*round+i+1) {
						t.Fatalf("[%d %d]count=%d err=%v", round, i, count, err)
					}
				}
			}
		})
	})
}

// A mixed pipeline: its script calls go by digest, those that got NOSCRIPT are
// sent once more as text, and the commands the caller queued hold the final
// replies, script calls and other commands alike. In steady state no text is sent.
func TestRedisPipelinedWithScriptsSendsTheTextOnlyForNoScript(t *testing.T) {
	peer := newScriptRedisPeer(t)
	client := newScriptTestClient(t, peer)
	held := NewRedisScript("held", "return redis.call('INCR', KEYS[1]) -- held")
	cold := NewRedisScript("cold", "return redis.call('INCR', KEYS[1]) -- cold")
	ctx := t.Context()
	if err := held.Run(ctx, client, []string{"warm-up"}).Err(); err != nil {
		t.Fatal(err)
	}

	for round, wantEval := range []int64{2, 0} {
		evals, evalShas := peer.commandCount("eval"), peer.commandCount("evalsha")
		var heldCmd, coldCmd, coldAgainCmd *redis.Cmd
		var setCmd *redis.StatusCmd
		cmds, err := RedisPipelinedWithScripts(ctx, client, func(pipe *RedisScriptPipeline) error {
			heldCmd = pipe.RunScript(ctx, held, []string{"a"})
			setCmd = pipe.Set(ctx, "plain", "value", 0)
			coldCmd = pipe.RunScript(ctx, cold, []string{"b"})
			coldAgainCmd = pipe.RunScript(ctx, cold, []string{"c"})
			return nil
		})
		if err != nil || len(cmds) != 4 {
			t.Fatalf("[%d]err=%v commands=%d", round, err, len(cmds))
		}
		for i, check := range []struct {
			cmd  *redis.Cmd
			want int64
		}{{heldCmd, int64(round + 1)}, {coldCmd, int64(round + 1)}, {coldAgainCmd, int64(round + 1)}} {
			if count, err := check.cmd.Int64(); err != nil || count != check.want {
				t.Fatalf("[%d %d]count=%d err=%v", round, i, count, err)
			}
		}
		if status, err := setCmd.Result(); err != nil || status != "OK" {
			t.Fatalf("[%d]set=%q err=%v", round, status, err)
		}
		if n := peer.commandCount("eval") - evals; n != wantEval {
			t.Fatalf("[%d]eval %d, want %d", round, n, wantEval)
		}
		if n := peer.commandCount("evalsha") - evalShas; n != 3 {
			t.Fatalf("[%d]evalsha %d, want 3", round, n)
		}
	}
	if peer.count("a") != 2 || peer.count("b") != 2 || peer.count("c") != 2 {
		t.Fatalf("a=%d b=%d c=%d", peer.count("a"), peer.count("b"), peer.count("c"))
	}
}

// A script's own error is the pipeline's error, after NOSCRIPT as without it,
// and an error from queuing sends nothing.
func TestRedisPipelinedWithScriptsReturnsTheFirstError(t *testing.T) {
	peer := newScriptRedisPeer(t)
	client := newScriptTestClient(t, peer)
	held := NewRedisScript("held", "return redis.call('INCR', KEYS[1]) -- held")
	refused := NewRedisScript("refused", "return redis.error_reply('refuse')")
	ctx := t.Context()
	for round := range 2 {
		var heldCmd *redis.Cmd
		_, err := RedisPipelinedWithScripts(ctx, client, func(pipe *RedisScriptPipeline) error {
			heldCmd = pipe.RunScript(ctx, held, []string{"a"})
			pipe.RunScript(ctx, refused, []string{"b"})
			return nil
		})
		if err == nil || err.Error() != "ERR synthetic refusal" || heldCmd.Err() != nil {
			t.Fatalf("[%d]err=%v held=%v", round, err, heldCmd.Err())
		}
	}
	runs := peer.runs.Load()
	queueErr := errors.New("synthetic queue refusal")
	if _, err := RedisPipelinedWithScripts(ctx, client, func(pipe *RedisScriptPipeline) error {
		pipe.RunScript(ctx, held, []string{"a"})
		return queueErr
	}); err != queueErr || peer.runs.Load() != runs {
		t.Fatalf("err=%v runs=%d, want %d", err, peer.runs.Load(), runs)
	}
}
