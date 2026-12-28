package server

// A Redis of a service's own (redis_instance.go): what its vault file must hold, that a call is rerun only where that is
// asked for, and what the server says it keeps. Every value is synthetic, and nothing connects but the last test, to the test's own
// server.

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// Points the process at a vault that holds data as name, or nothing where data is empty.
func redisInstanceFileVault(t *testing.T, name string, data string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "vault")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if data != "" {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("WARP_VAULT_HOME", root)
	t.Setenv("WARP_ENV", "synthetic")
}

// A file that names one server opens without a dial; one that is absent, short, a cluster or of no address says which
// file and what, and never the password.
func TestOpenRedisInstanceFile(t *testing.T) {
	const name = "redis-second.yml"
	for _, c := range []struct {
		title string
		data  string
		says  string
	}{
		{title: "one server", data: "authority: second.example:6379\npassword: planted\ndb: 2\ncluster: false\n"},
		{title: "absent", says: "holds no " + name},
		{title: "a cluster", data: "authority: second.example:6379\npassword: planted\ndb: 0\ncluster: true\n", says: "not a cluster"},
		{title: "no port", data: "authority: second.example\npassword: planted\ndb: 0\ncluster: false\n", says: "host:port"},
		{title: "no db", data: "authority: second.example:6379\npassword: planted\ncluster: false\n", says: "must hold authority"},
		{title: "no yaml", data: "\t- planted", says: "must hold authority"},
	} {
		t.Run(c.title, func(t *testing.T) {
			redisInstanceFileVault(t, name, c.data)
			instance, err := OpenRedisInstance(name, nil)
			if c.says != "" {
				if err == nil || !strings.Contains(err.Error(), c.says) || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), "planted") {
					t.Fatalf("answered %v, want %q", err, c.says)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer instance.Close()
			options := instance.client.(*redis.Client).Options()
			if options.Addr != "second.example:6379" || options.Password != "planted" || options.DB != 2 || options.MaxRetries != 0 {
				t.Fatalf("connects with %s, db %d, %d retries", options.Addr, options.DB, options.MaxRetries)
			}
		})
	}
}

// Do reruns a call whose connection failed, up to its bound, and no other error; DoOnce reruns none.
func TestRedisInstanceReruns(t *testing.T) {
	settings := DefaultRedisInstanceSettings()
	settings.AttemptPause = 0
	instance := newRedisInstance(nil, settings)
	lost, refused := errors.New("read tcp: connection reset by peer"), errors.New("WRONGTYPE")
	for _, c := range []struct {
		title string
		do    func(ctx context.Context, callback func(client RedisClient) error) error
		err   error
		calls int
	}{
		{title: "a lost connection", do: instance.Do, err: lost, calls: 3},
		{title: "a refusal", do: instance.Do, err: refused, calls: 1},
		{title: "once", do: instance.DoOnce, err: lost, calls: 1},
	} {
		calls := 0
		err := c.do(t.Context(), func(client RedisClient) error {
			calls += 1
			return c.err
		})
		if !errors.Is(err, c.err) || calls != c.calls {
			t.Errorf("%s: %d calls, %v", c.title, calls, err)
		}
	}
	calls := 0
	if err := instance.Do(t.Context(), func(client RedisClient) error {
		calls += 1
		if calls == 1 {
			return lost
		}
		return nil
	}); err != nil || calls != 2 {
		t.Errorf("a call that succeeds the second time: %d calls, %v", calls, err)
	}
}

// Answers CONFIG GET from settings, reaching no server.
type redisConfigHook struct {
	settings map[string]string
}

func (self *redisConfigHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (self *redisConfigHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func (self *redisConfigHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		reply, ok := cmd.(*redis.MapStringStringCmd)
		if !ok {
			return errors.New("not a CONFIG GET")
		}
		values := map[string]string{}
		name, _ := cmd.Args()[2].(string)
		if value, ok := self.settings[name]; ok {
			values[name] = value
		}
		reply.SetVal(values)
		return nil
	}
}

// A server keeps nothing only with no snapshot rule and no append-only file; one that doesn't say is an error.
func TestRedisPersistence(t *testing.T) {
	for _, c := range []struct {
		title      string
		settings   map[string]string
		snapshots  bool
		appendOnly bool
		refused    bool
	}{
		{title: "nothing kept", settings: map[string]string{"save": "", "appendonly": "no"}},
		{title: "snapshots", settings: map[string]string{"save": "3600 1", "appendonly": "no"}, snapshots: true},
		{title: "an append-only file", settings: map[string]string{"save": "", "appendonly": "yes"}, appendOnly: true},
		{title: "no answer", settings: map[string]string{"save": ""}, refused: true},
	} {
		// the hook answers every command, so a dial is a fault, and the name is resolved nowhere
		client := redis.NewClient(&redis.Options{Addr: "second.example:6379", Dialer: func(ctx context.Context, network string, addr string) (net.Conn, error) {
			t.Errorf("%s: dialed %s", c.title, addr)
			return nil, errors.New("nothing is dialed here")
		}})
		client.AddHook(&redisConfigHook{settings: c.settings})
		instance := newRedisInstance(client, DefaultRedisInstanceSettings())
		snapshots, appendOnly, err := instance.Persistence(t.Context())
		instance.Close()
		if (err != nil) != c.refused || snapshots != c.snapshots || appendOnly != c.appendOnly {
			t.Errorf("%s: snapshots %t, append-only %t, %v", c.title, snapshots, appendOnly, err)
		}
	}
}

// An instance opened from its own vault file keeps its keys apart from the platform's, and one opened again after a
// close finds them.
func TestRedisInstanceIsApartFromThePlatform(t *testing.T) {
	env := DefaultTestEnv()
	env.RedisInstanceDbs = 1
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		const fileName = "redis-instance-example.yml"
		contents, release := Testing_LeaseRedisDb(ctx, t.Name())
		defer release()
		defer Vault.PushSimpleResource(fileName, contents)()
		open := func() *RedisInstance {
			instance, err := OpenRedisInstance(fileName, nil)
			if err != nil {
				t.Fatal(err)
			}
			return instance
		}
		instance := open()
		defer func() { instance.Close() }()

		write := func(client RedisClient, value string) error {
			return client.Set(ctx, "{example}key", value, time.Minute).Err()
		}
		read := func(client RedisClient, want string) error {
			value, err := client.Get(ctx, "{example}key").Result()
			if err != nil && !errors.Is(err, redis.Nil) {
				return err
			}
			if value != want {
				t.Fatalf("read %q, want %q", value, want)
			}
			return nil
		}
		Raise(instance.Do(ctx, func(client RedisClient) error { return write(client, "instance") }))
		Redis(ctx, func(client RedisClient) { Raise(read(client, "")) })
		Redis(ctx, func(client RedisClient) { Raise(write(client, "platform")) })
		Raise(instance.DoOnce(ctx, func(client RedisClient) error { return read(client, "instance") }))
		instance.Close()
		instance = open()
		Raise(instance.Do(ctx, func(client RedisClient) error { return read(client, "instance") }))
		Redis(ctx, func(client RedisClient) { Raise(read(client, "platform")) })
	})
}
