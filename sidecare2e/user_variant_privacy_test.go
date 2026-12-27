//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// What the services of a hosted, store or island world hold, read as an operator with every credential would: each row
// of Postgres, each key of Redis (the queued pushes among them) and each line the process logged. A case names what a
// person keeps to herself, and Check looks for it in all of them, in every encoding the capture knows.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar/sidecartest"
)

// What the servers of a variant's world may not hold: the case's own words, looked for in requests, stores and logs.
type userVariantPrivacy struct {
	Capture *sidecartest.PrivacyCapture
	logged  *userVariantLog
}

// Starts keeping what the process logs. Call it before the world, which starts the services that log.
func newUserVariantPrivacy(t testing.TB) *userVariantPrivacy {
	t.Helper()
	return &userVariantPrivacy{Capture: sidecartest.NewPrivacyCapture(), logged: keepUserVariantLog(t)}
}

// New text of Dana's that no server may hold. Where the case makes the shared close, that looks for it too, in the
// traffic beside the stores, and wants a device to have shown it. Call it once the world stands.
func (self *userVariantPrivacy) Canary(kind string) string {
	text := self.Capture.CanaryText(kind)
	if closing := caseCloseRunning.Load(); closing != nil {
		closing.Plant(closing.currentCapture(), kind, text)
	}
	return text
}

// Looks for each value the capture was told of in the stores and the log, and fails the case for each one it finds.
func (self *userVariantPrivacy) Check(ctx context.Context, t testing.TB) {
	t.Helper()
	rows, keys := self.addPostgres(ctx, t), self.addRedis(ctx, t)
	log := self.logged.Bytes()
	// an empty source would pass whatever the services did
	if rows == 0 || keys == 0 || len(log) == 0 {
		t.Fatalf("the check read %d rows, %d keys and %d log bytes", rows, keys, len(log))
	}
	self.Capture.Add(sidecartest.PrivacyClassLog, "process log", log)
	for _, finding := range self.Capture.Scan() {
		t.Errorf("a server holds what only a device may: %s", finding)
	}
}

// Every table's rows as jsonb text, where a bytea is hex.
func (self *userVariantPrivacy) addPostgres(ctx context.Context, t testing.TB) int {
	t.Helper()
	count := 0
	server.Db(ctx, func(conn server.PgConn) {
		tables := []string{}
		result, err := conn.Query(ctx, `SELECT quote_ident(schemaname) || '.' || quote_ident(tablename) FROM pg_tables
			WHERE schemaname NOT IN ('pg_catalog', 'information_schema') ORDER BY 1`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var table string
				server.Raise(result.Scan(&table))
				tables = append(tables, table)
			}
		})
		for _, table := range tables {
			var body bytes.Buffer
			result, err := conn.Query(ctx, "SELECT to_jsonb(held)::text FROM "+table+" AS held", pgx.QueryExecModeSimpleProtocol)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var row string
					server.Raise(result.Scan(&row))
					body.WriteString(row + "\n")
					count += 1
				}
			})
			if 0 < body.Len() {
				self.Capture.Add(sidecartest.PrivacyClassPostgres, "table "+table, body.Bytes())
			}
		}
	})
	return count
}

// Every key and its value.
func (self *userVariantPrivacy) addRedis(ctx context.Context, t testing.TB) int {
	t.Helper()
	count := 0
	server.Redis(ctx, func(client server.RedisClient) {
		count = 0
		each := func(ctx context.Context, node redis.Cmdable) error {
			keys := node.Scan(ctx, 0, "*", 1000).Iterator()
			for keys.Next(ctx) {
				value, err := readUserVariantKey(ctx, node, keys.Val())
				if err != nil {
					return fmt.Errorf("read a key: %w", err)
				}
				self.Capture.Add(sidecartest.PrivacyClassRedis, "redis "+keys.Val(), []byte(keys.Val()+"\n"+value))
				count += 1
			}
			return keys.Err()
		}
		if cluster, ok := client.(*redis.ClusterClient); ok {
			var countLock sync.Mutex
			server.Raise(cluster.ForEachMaster(ctx, func(ctx context.Context, node *redis.Client) error {
				countLock.Lock()
				defer countLock.Unlock()
				return each(ctx, node)
			}))
			return
		}
		server.Raise(each(ctx, client))
	})
	return count
}

// One key's whole value, whatever its type. A key that ended meanwhile is empty.
func readUserVariantKey(ctx context.Context, node redis.Cmdable, key string) (string, error) {
	kind, err := node.Type(ctx, key).Result()
	if err != nil {
		return "", err
	}
	var value any
	switch kind {
	case "none":
		return "", nil
	case "string":
		value, err = node.Get(ctx, key).Result()
	case "hash":
		value, err = node.HGetAll(ctx, key).Result()
	case "list":
		value, err = node.LRange(ctx, key, 0, -1).Result()
	case "set":
		value, err = node.SMembers(ctx, key).Result()
	case "zset":
		value, err = node.ZRange(ctx, key, 0, -1).Result()
	case "stream":
		value, err = node.XRange(ctx, key, "-", "+").Result()
	default:
		return "", fmt.Errorf("a %s has no reader here", kind)
	}
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	return fmt.Sprint(value), err
}

// What the process logged, which still goes where it went.
type userVariantLog struct {
	stateLock sync.Mutex
	logged    bytes.Buffer
}

// Takes the place of os.Stderr, where glog writes, until the test ends. The descriptor itself stays, so the runtime's
// own dump of a stuck test is never lost.
func keepUserVariantLog(t testing.TB) *userVariantLog {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	self := &userVariantLog{}
	previous := os.Stderr
	done := make(chan struct{})
	go func() {
		defer close(done)
		buffer := make([]byte, 64*1024)
		for {
			n, err := reader.Read(buffer)
			_, _ = previous.Write(buffer[:n])
			self.stateLock.Lock()
			self.logged.Write(buffer[:n])
			self.stateLock.Unlock()
			if err != nil {
				return
			}
		}
	}()
	os.Stderr = writer
	t.Cleanup(func() {
		os.Stderr = previous
		writer.Close()
		<-done
		reader.Close()
	})
	return self
}

// What was logged so far.
func (self *userVariantLog) Bytes() []byte {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return bytes.Clone(self.logged.Bytes())
}
