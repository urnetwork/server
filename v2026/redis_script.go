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
// RedisPipelinedScripts.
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
