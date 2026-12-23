package server

// Lua scripts sent by their SHA1 digest (EVALSHA) instead of their text
// (CPUOPT10 data 6). The hot scripts are 0.2 to 6 KB, and EVAL sent the
// text, which Redis read and hashed, on every call.
//
// A node that does not hold a script answers NOSCRIPT without running it.
// The call is then sent once more as EVAL, with the text, which also stores the
// script on that node. NOSCRIPT is the only reply sent again, so one call never
// runs a script twice, and the caller never sees NOSCRIPT. A node holds the
// scripts it was sent until it restarts or its script cache drops them.

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
)

// Calls sent again as text after NOSCRIPT, by script.
var redisScriptTextFallbacks = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_redis_script_text_fallbacks_total",
	Help: "Redis script calls sent again as EVAL with the text after an EVALSHA got NOSCRIPT, by script",
}, []string{"script"})

func init() {
	prometheus.MustRegister(redisScriptTextFallbacks)
}

// A Lua script and its digest. Safe for concurrent use.
type RedisScript struct {
	name      string
	script    *redis.Script
	fallbacks prometheus.Counter
}

// name labels the script's counter; keep the set of names small and fixed.
func NewRedisScript(name string, text string) *RedisScript {
	return &RedisScript{
		name:      name,
		script:    redis.NewScript(text),
		fallbacks: redisScriptTextFallbacks.WithLabelValues(name),
	}
}

// The SHA1 digest of the text, in hex.
func (self *RedisScript) Hash() string {
	return self.script.Hash()
}

// Runs the script once through c: EVALSHA, then EVAL after NOSCRIPT. In a
// pipeline the reply comes only after the pipeline runs, too late to send the
// call again, so a pipeline gets EVAL with the text, as before; see
// RedisPipelinedScripts and RedisPipelinedWithScripts.
func (self *RedisScript) Run(ctx context.Context, c redis.Scripter, keys []string, args ...any) *redis.Cmd {
	if _, ok := c.(redis.Pipeliner); ok {
		return self.script.Eval(ctx, c, keys, args...)
	}
	cmd := self.script.EvalSha(ctx, c, keys, args...)
	if redis.HasErrorPrefix(cmd.Err(), "NOSCRIPT") {
		self.fallbacks.Inc()
		return self.script.Eval(ctx, c, keys, args...)
	}
	return cmd
}

// One call of a script in RedisPipelinedScripts.
type RedisScriptCall struct {
	Script *RedisScript
	Keys   []string
	Args   []any
}

// Runs the calls in one pipeline as EVALSHA, then those that got NOSCRIPT in
// a second pipeline as EVAL. A call that got NOSCRIPT runs after the others of
// the first pipeline. The commands hold each call's reply, in the order of
// calls. With no NOSCRIPT the error is the pipeline's, as from Pipelined;
// after one it is the first command's error in call order, else an error of
// a pipeline itself.
func RedisPipelinedScripts(ctx context.Context, c RedisClient, calls []RedisScriptCall) ([]*redis.Cmd, error) {
	cmds := make([]*redis.Cmd, len(calls))
	_, firstErr := c.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for i, call := range calls {
			cmds[i] = call.Script.script.EvalSha(ctx, pipe, call.Keys, call.Args...)
		}
		return nil
	})
	textIndexes := []int{}
	for i, cmd := range cmds {
		if redis.HasErrorPrefix(cmd.Err(), "NOSCRIPT") {
			textIndexes = append(textIndexes, i)
		}
	}
	if len(textIndexes) == 0 {
		return cmds, firstErr
	}
	_, secondErr := c.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for _, i := range textIndexes {
			calls[i].Script.fallbacks.Inc()
			cmds[i] = calls[i].Script.script.Eval(ctx, pipe, calls[i].Keys, calls[i].Args...)
		}
		return nil
	})
	for _, cmd := range cmds {
		if err := cmd.Err(); err != nil {
			return cmds, err
		}
	}
	if secondErr != nil {
		return cmds, secondErr
	}
	if firstErr != nil && !redis.HasErrorPrefix(firstErr, "NOSCRIPT") {
		return cmds, firstErr
	}
	return cmds, nil
}

// A pipeline whose script calls go by digest; RedisPipelinedWithScripts runs
// it. Other commands queue on the embedded pipeline as usual. Not safe for
// concurrent use.
type RedisScriptPipeline struct {
	redis.Pipeliner
	calls []redisQueuedScriptCall
}

// A script call queued by digest, kept to send it again as text.
type redisQueuedScriptCall struct {
	script *RedisScript
	keys   []string
	args   []any
	cmd    *redis.Cmd
}

// Queues one call as EVALSHA. Once RedisPipelinedWithScripts returns, the
// command holds the call's reply, after a NOSCRIPT as without one.
func (self *RedisScriptPipeline) RunScript(ctx context.Context, script *RedisScript, keys []string, args ...any) *redis.Cmd {
	cmd := script.script.EvalSha(ctx, self.Pipeliner, keys, args...)
	self.calls = append(self.calls, redisQueuedScriptCall{script: script, keys: keys, args: args, cmd: cmd})
	return cmd
}

// Runs queue's commands in one pipeline, its script calls as EVALSHA, then the
// calls that got NOSCRIPT in a second pipeline as EVAL. Each of those calls'
// commands then holds its EVAL's reply, so the caller reads the commands it
// queued, and the ones returned, as after Pipelined, and never sees NOSCRIPT.
// A call sent again runs after the calls queued after it, so the calls of one
// pipeline must not depend on each other's order. The error is as from
// RedisPipelinedScripts; an error from queue is returned and nothing is sent.
func RedisPipelinedWithScripts(ctx context.Context, c RedisClient, queue func(pipe *RedisScriptPipeline) error) ([]redis.Cmder, error) {
	pipe := &RedisScriptPipeline{Pipeliner: c.Pipeline()}
	if err := queue(pipe); err != nil {
		return nil, err
	}
	cmds, firstErr := pipe.Exec(ctx)
	textCalls := []redisQueuedScriptCall{}
	for _, call := range pipe.calls {
		if redis.HasErrorPrefix(call.cmd.Err(), "NOSCRIPT") {
			textCalls = append(textCalls, call)
		}
	}
	if len(textCalls) == 0 {
		return cmds, firstErr
	}
	textCmds := make([]*redis.Cmd, len(textCalls))
	_, secondErr := c.Pipelined(ctx, func(textPipe redis.Pipeliner) error {
		for i, call := range textCalls {
			call.script.fallbacks.Inc()
			textCmds[i] = call.script.script.Eval(ctx, textPipe, call.keys, call.args...)
		}
		return nil
	})
	for i, call := range textCalls {
		call.cmd.SetVal(textCmds[i].Val())
		call.cmd.SetErr(textCmds[i].Err())
	}
	for _, cmd := range cmds {
		if err := cmd.Err(); err != nil {
			return cmds, err
		}
	}
	if secondErr != nil {
		return cmds, secondErr
	}
	if firstErr != nil && !redis.HasErrorPrefix(firstErr, "NOSCRIPT") {
		return cmds, firstErr
	}
	return cmds, nil
}
