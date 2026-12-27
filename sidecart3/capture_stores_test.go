//go:build sidecar_localstack

// CC3 on T3 (capture_stores.go) and the M2 stored-state asserts (sidecartest's privacy_stored.go) on real stores: the
// local stack's MinIO, the private Redis and the test's Postgres with server's migrations, the pending groups' among
// them under sidecar_pending. Like net_test.go these fail rather than skip without the stack. The cases that plant a
// sidecar table's row, which only the pending groups create, are in capture_stores_pending_test.go.

package sidecart3

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// The private stores with server's schema, the pending sidecar groups' tables included under sidecar_pending.
func captureTestEnv() *server.TestEnv {
	return &server.TestEnv{ApplyDbMigrations: true}
}

// A T3 Net with its stores captured, closed at the test's end.
func newCapturedNet(t *testing.T, settings *CaptureStoresSettings) (*sidecartest.Net, *CaptureStoresReport, context.Context) {
	t.Helper()
	net := NewNet(t, nil)
	t.Cleanup(net.Close)
	report, err := CaptureStores(net, settings)
	if err != nil {
		t.Fatal(err)
	}
	return net, report, net.Actors().Actor(net.Context(), "writerA").Context()
}

// Whether the scan found the needle labeled label in class.
func caughtIn(findings []*sidecartest.PrivacyFinding, label string, class sidecartest.PrivacyClass) bool {
	return slices.ContainsFunc(findings, func(finding *sidecartest.PrivacyFinding) bool {
		return finding.Needle == label && finding.Class == class
	})
}

// DUMP's payload of a long list is compressed, so a canary among its elements is not in it as written, and the read
// by type is what catches it; so does a hash field's value, a set's member, a sorted set's member and a stream
// entry's field.
func TestT3CaptureStoresReadsWhatDumpHides(t *testing.T) {
	captureTestEnv().Run(t, func(tb testing.TB) {
		net, report, ctx := newCapturedNet(t, nil)
		capture := net.Capture()
		var client server.RedisClient
		server.Redis(ctx, func(redisClient server.RedisClient) {
			client = redisClient
		})
		tag := runKey("t3dump_")
		listed := capture.CanaryText("list element")
		elements := []any{}
		for index := range 400 {
			elements = append(elements, fmt.Sprintf("padding padding padding padding %d", index%7))
		}
		elements = append(elements, listed)
		if err := client.RPush(ctx, "{"+tag+"}list", elements...).Err(); err != nil {
			t.Fatal(err)
		}
		dump, err := client.Dump(ctx, "{"+tag+"}list").Result()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(dump, listed) {
			t.Logf("DUMP holds the element as written, so this run's payload was not compressed")
		}
		hashed := capture.CanaryText("hash value")
		if err := client.HSet(ctx, "{"+tag+"}hash", "field", hashed).Err(); err != nil {
			t.Fatal(err)
		}
		member := capture.CanaryText("set member")
		if err := client.SAdd(ctx, "{"+tag+"}set", member).Err(); err != nil {
			t.Fatal(err)
		}
		scored := capture.CanaryText("sorted member")
		if err := client.ZAdd(ctx, "{"+tag+"}zset", redis.Z{Score: 1, Member: scored}).Err(); err != nil {
			t.Fatal(err)
		}
		streamed := capture.CanaryText("stream field")
		if err := client.XAdd(ctx, &redis.XAddArgs{Stream: "{" + tag + "}stream", Values: map[string]any{"field": streamed}}).Err(); err != nil {
			t.Fatal(err)
		}
		findings := capture.Scan()
		for _, label := range []string{"list element", "hash value", "set member", "sorted member", "stream field"} {
			if !caughtIn(findings, label, sidecartest.PrivacyClassRedis) {
				t.Errorf("the %s was not caught: %v", label, findings)
			}
		}
		if errs := report.Errors(); len(errs) != 0 {
			t.Errorf("stores not read: %v", errs)
		}
	})
}

// A table that cannot be read fails the scan, never passes it on nothing: the table's item ends its stream with the
// store's refusal, which the scan reports, and the report lists it.
func TestT3CaptureStoresUnreadTableFailsTheScan(t *testing.T) {
	captureTestEnv().Run(t, func(tb testing.TB) {
		settings := DefaultCaptureStoresSettings()
		// a name the column map's pattern allows, of a relation that is a view the reader cannot page by ctid
		settings.ExtraPostgresTables = []string{"pg_stat_activity"}
		net, report, _ := newCapturedNet(t, settings)
		findings := net.Capture().Scan()
		failed := slices.ContainsFunc(findings, func(finding *sidecartest.PrivacyFinding) bool {
			return finding.Class == sidecartest.PrivacyClassPostgres && finding.Source == "postgres pg_stat_activity"
		})
		if !failed {
			t.Errorf("an unreadable table passed the scan: %v", findings)
		}
		if len(report.Errors()) == 0 {
			t.Errorf("the report lists no unread table")
		}
	})
}

// Every object is read, never a sample: with a LIST of 50 keys a page, a canary in the 160th object of a cluster is
// caught.
func TestT3CaptureStoresReadsEveryObject(t *testing.T) {
	captureTestEnv().Run(t, func(tb testing.TB) {
		settings := DefaultCaptureStoresSettings()
		settings.ListPageCount = 50
		net, report, ctx := newCapturedNet(t, settings)
		capture := net.Capture()
		cluster, err := net.Host().Blobs.SegmentCluster()
		if err != nil {
			t.Fatal(err)
		}
		for index := range 160 {
			body := []byte("an ordinary segment")
			if index == 159 {
				body = capture.Canary("the last object")
			}
			if _, err := cluster.PutIfNoneMatch(ctx, fmt.Sprintf("seg/r/%04d", index), body, nil); err != nil {
				t.Fatal(err)
			}
		}
		if findings := capture.Scan(); !caughtIn(findings, "the last object", sidecartest.PrivacyClassObject) {
			t.Errorf("the last object's canary was not caught: %v", findings)
		}
		if objects, _, _ := report.Counts(); objects != 160 {
			t.Errorf("read %d objects", objects)
		}
	})
}

// §22.7's first stored-state assert on T3's stores: a generation and its deliveries, a reader's, a Delegation's and a
// recovery key's, stored as gkm stores them pass, and a key in the clear in a delivery's place fails, naming its object.
func TestT3StoredKeysAreSealed(t *testing.T) {
	captureTestEnv().Run(t, func(tb testing.TB) {
		net, _, ctx := newCapturedNet(t, nil)
		cluster, err := net.Host().Blobs.FirstCluster()
		if err != nil {
			t.Fatal(err)
		}
		objects, err := sidecartest.NewStoredKeyObjects()
		if err != nil {
			t.Fatal(err)
		}
		put := func(key string, body []byte) {
			if _, err := cluster.PutIfNoneMatch(ctx, key, body, nil); err != nil {
				t.Fatal(err)
			}
		}
		for _, object := range objects.All() {
			put(object.Key, object.Body)
		}
		findings, err := sidecartest.CheckStoredKeys(ctx, net.Host().Blobs, nil)
		if err != nil || len(findings) != 0 {
			t.Fatalf("honest objects: %q, %v", findings, err)
		}
		// another group's delivery to a recovery key, which gkm stores as its ciphertext alone
		others, err := sidecartest.NewStoredKeyObjects()
		if err != nil {
			t.Fatal(err)
		}
		put(others.RecoveryWrap.Key, bytes.Repeat([]byte{0x5a}, 32))
		findings, err = sidecartest.CheckStoredKeys(ctx, net.Host().Blobs, nil)
		if err != nil || len(findings) != 1 || !strings.Contains(findings[0], others.RecoveryWrap.Key) {
			t.Errorf("a key in the clear: %q, %v", findings, err)
		}
	})
}

// evs and gkm touch no Postgres: on T3 the host's Tasks writes server's Postgres, and evs's call of it through a host
// StoredWriters gave evs fails the assert, while taskworker's passes.
func TestT3APlantedPostgresTouchFromEvsFails(t *testing.T) {
	captureTestEnv().Run(t, func(tb testing.TB) {
		net, _, ctx := newCapturedNet(t, nil)
		writers := sidecartest.NewStoredWriters(nil)
		if err := writers.Host("taskworker", net.Host()).Tasks.Schedule(ctx, &sidecar.TaskRequest{Name: "t3.capture.taskworker", OnceKey: runKey("once")}); err != nil {
			t.Fatal(err)
		}
		if findings := writers.Check(); len(findings) != 0 {
			t.Fatalf("taskworker's: %q", findings)
		}
		if err := writers.Host("evs", net.Host()).Tasks.Schedule(ctx, &sidecar.TaskRequest{Name: "t3.capture.evs", OnceKey: runKey("once")}); err != nil {
			t.Fatal(err)
		}
		findings := writers.Check()
		if len(findings) != 1 || !strings.Contains(findings[0], "evs touched Postgres: Tasks.Schedule t3.capture.evs") {
			t.Errorf("findings %q", findings)
		}
		if err := writers.Host("gkm", net.Host()).Redis.Set(ctx, "{"+runKey("t3nofam_")+"}k", []byte("v"), time.Minute); err != nil {
			t.Fatal(err)
		}
		if findings := writers.Check(); len(findings) != 2 {
			t.Errorf("a write to an unlisted family on T3's Redis: %q", findings)
		}
	})
}

// §22.7's self-test on T3: each CC3 class's leak, sidecartest's for objects and Redis and this package's for
// Postgres, put through its real path on a T3 Net, is caught by CaptureStores. It runs under sidecar_leaktest alone,
// which links the leaks, as test.sh's leak leg builds.
func TestT3EveryStoreClassCatchesItsLeak(t *testing.T) {
	if !sidecartest.LeaksLinked {
		t.Skip("the leaks link only under sidecar_leaktest, which the leak leg builds")
	}
	captureTestEnv().Run(t, func(tb testing.TB) {
		leaks := sidecartest.LeakClasses()
		for _, class := range []sidecartest.PrivacyClass{sidecartest.PrivacyClassObject, sidecartest.PrivacyClassRedis, sidecartest.PrivacyClassPostgres} {
			leak := leaks[class]
			if leak == nil {
				t.Errorf("%s has no leak", class)
				continue
			}
			func() {
				// one Net at a time: each arms the process's pg-commit hook while it is open
				net := NewNet(t, nil)
				defer net.Close()
				if _, err := CaptureStores(net, nil); err != nil {
					t.Fatal(err)
				}
				text := net.Capture().CanaryText("leak")
				leak.Put(t, net, []byte(text))
				if !caughtIn(net.Capture().Scan(), "leak", class) {
					t.Errorf("%s did not catch its leak on T3", class)
				}
			}()
		}
	})
}
