// The score export sends its scripts by digest. A node without a script, after
// a flush or a restart, gets the text once, and the export still writes.
package model

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/urnetwork/server/v2026"
)

// A reply error the client reads as the node's own, as NOSCRIPT is.
type clientScoreScriptNodeError string

func (self clientScoreScriptNodeError) Error() string { return string(self) }
func (self clientScoreScriptNodeError) RedisError()   {}

// A synthetic node behind the client's hooks, so nothing is dialed. It keeps a
// script cache: EVAL stores the text, and EVALSHA of a digest it does not hold
// answers NOSCRIPT and runs nothing. Every script answers 1, as the export's
// scripts do when they write; GET finds nothing and SET answers OK.
type clientScoreScriptNode struct {
	scripts  map[string]bool
	commands map[string]int
	runs     int
}

func newClientScoreScriptNode() *clientScoreScriptNode {
	return &clientScoreScriptNode{scripts: map[string]bool{}, commands: map[string]int{}}
}

func (self *clientScoreScriptNode) flushScripts() {
	clear(self.scripts)
}

func (self *clientScoreScriptNode) countReset() {
	clear(self.commands)
	self.runs = 0
}

func (self *clientScoreScriptNode) process(cmd redis.Cmder) error {
	name := strings.ToLower(cmd.Name())
	self.commands[name] += 1
	args := cmd.Args()
	switch name {
	case "get":
		cmd.SetErr(redis.Nil)
	case "set":
		cmd.(*redis.StatusCmd).SetVal("OK")
	case "eval":
		digest := sha1.Sum([]byte(fmt.Sprint(args[1])))
		self.scripts[hex.EncodeToString(digest[:])] = true
		self.runs += 1
		cmd.(*redis.Cmd).SetVal(int64(1))
	case "evalsha":
		if !self.scripts[fmt.Sprint(args[1])] {
			cmd.SetErr(clientScoreScriptNodeError("NOSCRIPT No matching script. Please use EVAL."))
			break
		}
		self.runs += 1
		cmd.(*redis.Cmd).SetVal(int64(1))
	default:
		cmd.SetErr(fmt.Errorf("synthetic node: unexpected command %s", name))
	}
	return cmd.Err()
}

func (self *clientScoreScriptNode) DialHook(next redis.DialHook) redis.DialHook { return next }

func (self *clientScoreScriptNode) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		return self.process(cmd)
	}
}

// As a pipeline does, every command runs and the first error is returned.
func (self *clientScoreScriptNode) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		var firstErr error
		for _, cmd := range cmds {
			if err := self.process(cmd); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		return firstErr
	}
}

// One export with each of the writer's four scripts: a dirty owner, a fenced
// payload and its commit, each flushed as the fanout does, and a legacy
// payload with an absolute deadline.
func writeClientScoreDigestTestExport(ctx context.Context, r server.RedisClient, modernKey string, pageKey string, legacyKey string) error {
	publication := newClientScoreModernPublication(modernKey)
	return writeClientScoreRedisStream(ctx, r, time.Hour, func(emit func(clientScoreRedisSet) error) error {
		for _, set := range []clientScoreRedisSet{
			{key: publication.key, value: publication.dirty, modernPublication: publication, modernBegin: true},
			{flush: true},
			{key: pageKey, value: []byte("page"), modernPublication: publication},
			{key: legacyKey, value: []byte("legacy")},
			{flush: true},
			{key: publication.key, value: []byte("committed:" + publication.generation), modernPublication: publication},
		} {
			if err := emit(set); err != nil {
				return err
			}
		}
		return nil
	})
}

// Before, every export write carried its script's text (EVAL). Now a node that
// holds the scripts gets only their digests; a cold or flushed node gets each
// script's text once per call that met NOSCRIPT, and every call runs once.
func TestClientScoreExportSendsScriptsByDigest(t *testing.T) {
	node := newClientScoreScriptNode()
	client := redis.NewClient(&redis.Options{Addr: "192.0.2.1:6379", Protocol: 2, DisableIdentity: true, MaxRetries: -1,
		Dialer: func(context.Context, string, string) (net.Conn, error) {
			t.Error("score export digest test attempted a Redis dial")
			return nil, errors.New("score export digest test forbids dialing")
		}})
	client.AddHook(node)
	t.Cleanup(func() { client.Close() })
	ctx := context.WithValue(t.Context(), clientScoreExportExpiryContextKey{}, server.NowUtc().Add(time.Hour))
	const scriptCalls = 4
	for round, cold := range []bool{true, false, false, true} {
		if cold {
			// a node that restarted, or whose script cache was flushed
			node.flushScripts()
		}
		node.countReset()
		if err := writeClientScoreDigestTestExport(ctx, client, "synthetic-modern", "synthetic-page", "synthetic-legacy"); err != nil {
			t.Fatalf("[%d]cold=%t: %v", round, cold, err)
		}
		wantEval := 0
		if cold {
			wantEval = scriptCalls
		}
		if node.commands["evalsha"] != scriptCalls || node.commands["eval"] != wantEval || node.runs != scriptCalls {
			t.Fatalf("[%d]cold=%t: evalsha=%d eval=%d runs=%d, want evalsha=%d eval=%d runs=%d",
				round, cold, node.commands["evalsha"], node.commands["eval"], node.runs, scriptCalls, wantEval, scriptCalls)
		}
	}
}

// Counts the script commands the client sends, without changing them.
type clientScoreScriptCountHook struct {
	commands map[string]int
}

func (self *clientScoreScriptCountHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (self *clientScoreScriptCountHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		self.commands[cmd.Name()] += 1
		return next(ctx, cmd)
	}
}

func (self *clientScoreScriptCountHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			self.commands[cmd.Name()] += 1
		}
		return next(ctx, cmds)
	}
}

// Against Redis, after SCRIPT FLUSH: the real scripts run from their text once,
// then by digest alone, and every value and the commit land.
func TestClientScoreExportRunsByDigestAfterScriptFlush(t *testing.T) {
	env := server.DefaultTestEnv()
	env.ApplyDbMigrations = false
	env.Run(t, func(t testing.TB) {
		ctx := context.WithValue(t.Context(), clientScoreExportExpiryContextKey{}, server.NowUtc().Add(time.Hour))
		keys := newClientScoreTargetKeys(false, RankModeQuality, clientScoreTarget{id: server.NewId()})
		modernKey := keys.modern(server.Id{})
		pageKey := keys.facetSample(server.Id{}, ipFamilyFacetV4Only, 0)
		legacyKey := keys.counts(server.NewId())
		server.Redis(ctx, func(r server.RedisClient) {
			defer r.Del(ctx, modernKey, pageKey)
			defer r.Del(ctx, legacyKey)
			if err := r.ScriptFlush(ctx).Err(); err != nil {
				t.Fatal(err)
			}
			hook := &clientScoreScriptCountHook{commands: map[string]int{}}
			r.AddHook(hook)
			for round, wantEval := range []int{4, 0} {
				clear(hook.commands)
				if err := writeClientScoreDigestTestExport(ctx, r, modernKey, pageKey, legacyKey); err != nil {
					t.Fatalf("[%d]%v", round, err)
				}
				if hook.commands["evalsha"] != 4 || hook.commands["eval"] != wantEval {
					t.Fatalf("[%d]evalsha=%d eval=%d, want 4 and %d", round, hook.commands["evalsha"], hook.commands["eval"], wantEval)
				}
				for key, want := range map[string]string{pageKey: "page", legacyKey: "legacy"} {
					if value, err := r.Get(ctx, key).Result(); err != nil || value != want {
						t.Fatalf("[%d]%s=%q err=%v", round, key, value, err)
					}
				}
				if value, err := r.Get(ctx, modernKey).Result(); err != nil || !strings.HasPrefix(value, "committed:") {
					t.Fatalf("[%d]commit=%q err=%v", round, value, err)
				}
			}
		})
	})
}
