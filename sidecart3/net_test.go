//go:build sidecar_localstack

// T3's Nets on the private test stores and the local stack's MinIO (sidecar/local), which these tests
// fail rather than skip without: sidecar-t3.sh's nightly cadence runs them, and its suites cadence when
// the stack answers.

package sidecart3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/fault"

	"github.com/urnetwork/server"
)

// The private stores, a database of the test's own, and no migrations: nothing here reads server's
// schema.
func testEnv() *server.TestEnv {
	return &server.TestEnv{ApplyDbMigrations: false}
}

// A key no other run shares.
func runKey(prefix string) string {
	return prefix + strings.ToLower(sidecar.NewId().String())
}

// A toy row, one builder for both tiers: an actor creates an object, is refused a second create by its
// condition, reads the object back, and round-trips a Redis key.
func toyBuilder(net *sidecartest.Net) *fault.Schedule {
	key := runKey("toy/")
	redisKey := "{" + runKey("t3toy_") + "}k"
	return &fault.Schedule{
		Id:    "toy",
		Tiers: []fault.Tier{fault.TierT2, fault.TierT3},
		Steps: []*fault.Step{
			{Actor: "writerA", Action: func(ctx context.Context, net *sidecartest.Net) error {
				cluster, err := net.Host().Blobs.FirstCluster()
				if err != nil {
					return err
				}
				if _, err := cluster.PutIfNoneMatch(ctx, key, []byte("toy"), nil); err != nil {
					return err
				}
				if _, err := cluster.PutIfNoneMatch(ctx, key, []byte("toy"), nil); !errors.Is(err, sidecar.ErrBlobPrecondition) {
					return fmt.Errorf("a second create answered %v", err)
				}
				object, err := cluster.Get(ctx, key)
				if err != nil {
					return err
				}
				defer object.Body.Close()
				body, err := io.ReadAll(object.Body)
				if err != nil {
					return err
				}
				if string(body) != "toy" {
					return fmt.Errorf("read back %q", body)
				}
				redis := net.Host().Redis
				if err := redis.Set(ctx, redisKey, []byte("v"), time.Minute); err != nil {
					return err
				}
				value, found, err := redis.Get(ctx, redisKey)
				if err != nil || !found || string(value) != "v" {
					return fmt.Errorf("Redis read back %q, %t, %v", value, found, err)
				}
				return nil
			}},
		},
	}
}

// One builder passes on T2's fakes and on T3's stores (Q-TEST-1's check, passing).
func TestT3OneBuilderPassesOnBothTiers(t *testing.T) {
	testEnv().Run(t, func(tb testing.TB) {
		divergence := Diverge(t, toyBuilder, nil)
		if divergence.Diverged() || divergence.Err() != nil {
			t.Errorf("%v", divergence.Err())
		}
	})
}

// A row that reads an object's age against the schedule's clock passes on T2, whose fake stamps objects
// with that clock, and fails on T3, whose MinIO keeps real time until TEST-M2-07 translates it: the
// divergence check names it a divergence.
func TestT3ARowFailingOnlyAtT3FailsTheDivergenceCheck(t *testing.T) {
	builder := func(net *sidecartest.Net) *fault.Schedule {
		key := runKey("age/")
		return &fault.Schedule{
			Id:    "age",
			Tiers: []fault.Tier{fault.TierT2, fault.TierT3},
			Steps: []*fault.Step{
				{Actor: "writerA", Action: func(ctx context.Context, net *sidecartest.Net) error {
					cluster, err := net.Host().Blobs.FirstCluster()
					if err != nil {
						return err
					}
					if _, err := cluster.PutIfNoneMatch(ctx, key, []byte("age"), nil); err != nil {
						return err
					}
					info, err := cluster.Head(ctx, key)
					if err != nil {
						return err
					}
					if !info.LastModified.Equal(net.Clock().Now()) {
						return fmt.Errorf("LastModified %s is not the schedule's %s", info.LastModified, net.Clock().Now())
					}
					return nil
				}},
			},
		}
	}
	testEnv().Run(t, func(tb testing.TB) {
		var divergence *Divergence
		recorder := record(t, func(tb testing.TB) {
			divergence = Diverge(tb, builder, nil)
		})
		if divergence == nil || !divergence.Diverged() {
			t.Fatalf("no divergence: %s", recorder.text())
		}
		if !strings.Contains(recorder.text(), "diverged: it passed on T2's fakes and failed on T3's stores") {
			t.Errorf("the check said %s", recorder.text())
		}
	})
}

// §22.8's unknown rule on a real store: ApplyThenDrop sends the PUT and loses its answer, so the object
// is there and its writer holds an unknown outcome; FailBeforeApply sends nothing.
func TestT3ApplyThenDropOnARealPutLeavesTheObject(t *testing.T) {
	testEnv().Run(t, func(tb testing.TB) {
		net := NewNet(t, nil)
		defer net.Close()
		cluster, err := net.Host().Blobs.FirstCluster()
		if err != nil {
			t.Fatal(err)
		}
		ctx := net.Actors().Actor(net.Context(), "writerA").Context()
		dropped := runKey("dropped/")
		fired, err := net.Faults().Add(&sidecartest.FaultPlan{Op: sidecartest.FaultOpPut, KeyPrefix: dropped, Result: sidecartest.ApplyThenDrop})
		if err != nil {
			t.Fatal(err)
		}
		var unknown *sidecar.BlobUnknownError
		if _, err := cluster.PutIfNoneMatch(ctx, dropped, []byte("applied"), nil); !errors.As(err, &unknown) {
			t.Fatalf("the writer saw %v", err)
		}
		select {
		case <-fired:
		default:
			t.Error("the plan did not fire")
		}
		object, err := cluster.Get(sidecartest.InspectContext(ctx), dropped)
		if err != nil {
			t.Fatalf("the dropped PUT left no object: %v", err)
		}
		body, err := io.ReadAll(object.Body)
		object.Body.Close()
		if err != nil || string(body) != "applied" {
			t.Errorf("the object holds %q, %v", body, err)
		}

		failed := runKey("failed/")
		if _, err := net.Faults().Add(&sidecartest.FaultPlan{Op: sidecartest.FaultOpPut, KeyPrefix: failed, Result: sidecartest.FailBeforeApply}); err != nil {
			t.Fatal(err)
		}
		if _, err := cluster.PutIfNoneMatch(ctx, failed, []byte("never"), nil); !errors.As(err, &unknown) {
			t.Errorf("the writer saw %v", err)
		}
		if _, err := cluster.Head(sidecartest.InspectContext(ctx), failed); !errors.Is(err, sidecar.ErrBlobNotFound) {
			t.Errorf("a PUT that never left reads %v", err)
		}
		if unfired := net.Faults().Unfired(); len(unfired) != 0 {
			t.Errorf("never fired: %v", unfired)
		}
	})
}

// The rest of the blob plans: a DELETE whose answer is lost has deleted, a LIST and a GET that fail
// before they leave read nothing, and a held key refuses.
func TestT3BlobPlansReachEveryRequest(t *testing.T) {
	testEnv().Run(t, func(tb testing.TB) {
		net := NewNet(t, nil)
		defer net.Close()
		cluster, err := net.Host().Blobs.FirstCluster()
		if err != nil {
			t.Fatal(err)
		}
		ctx := net.Actors().Actor(net.Context(), "writerA").Context()
		inspect := sidecartest.InspectContext(ctx)
		prefix := runKey("plans/")
		deleted := prefix + "/deleted"
		if _, err := cluster.PutIfNoneMatch(ctx, deleted, []byte("x"), nil); err != nil {
			t.Fatal(err)
		}
		for _, plan := range []*sidecartest.FaultPlan{
			{Op: sidecartest.FaultOpDelete, KeyPrefix: deleted, Result: sidecartest.ApplyThenDrop},
			{Op: sidecartest.FaultOpList, KeyPrefix: prefix, Result: sidecartest.FailBeforeApply},
			{Op: sidecartest.FaultOpGet, KeyPrefix: prefix + "/read", Result: sidecartest.FailBeforeApply},
			{Op: sidecartest.FaultOpPut, KeyPrefix: prefix + "/held", Result: sidecartest.Held},
		} {
			if _, err := net.Faults().Add(plan); err != nil {
				t.Fatal(err)
			}
		}
		var unknown *sidecar.BlobUnknownError
		if err := cluster.Delete(ctx, deleted); !errors.As(err, &unknown) {
			t.Errorf("a DELETE whose answer was lost read %v", err)
		}
		if _, err := cluster.Head(inspect, deleted); !errors.Is(err, sidecar.ErrBlobNotFound) {
			t.Errorf("the DELETE did not apply: %v", err)
		}
		if _, _, err := cluster.List(ctx, prefix, "", 10); !errors.Is(err, errTransport) {
			t.Errorf("a LIST that never left read %v", err)
		}
		if _, err := cluster.Get(ctx, prefix+"/read"); !errors.Is(err, errTransport) || errors.As(err, &unknown) {
			t.Errorf("a GET that never left read %v", err)
		}
		if _, err := cluster.PutIfNoneMatch(ctx, prefix+"/held", []byte("x"), nil); !errors.Is(err, sidecar.ErrBlobHeld) {
			t.Errorf("a held key read %v", err)
		}
		if unfired := net.Faults().Unfired(); len(unfired) != 0 {
			t.Errorf("never fired: %v", unfired)
		}
	})
}

// §22.8's pg-commit fault on server.Tx: a lost commit answer leaves the row committed while its caller
// sees an error, and a commit that never left leaves none. A commit outside any actor takes no plan.
func TestT3PgCommitDropLeavesACommittedRow(t *testing.T) {
	testEnv().Run(t, func(tb testing.TB) {
		net := NewNet(t, nil)
		defer net.Close()
		ctx := t.Context()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `CREATE TABLE sidecart3_commit_probe (probe text PRIMARY KEY)`))
		})
		if _, err := net.Faults().Add(&sidecartest.FaultPlan{Op: sidecartest.FaultOpPgCommit, Result: sidecartest.ApplyThenDrop}); err != nil {
			t.Fatal(err)
		}
		if _, err := net.Faults().Add(&sidecartest.FaultPlan{Op: sidecartest.FaultOpPgCommit, Nth: 2, Result: sidecartest.FailBeforeApply}); err != nil {
			t.Fatal(err)
		}
		actorCtx := net.Actors().Actor(net.Context(), "writerA").Context()
		insert := func(probe string) (raised any) {
			defer func() {
				raised = recover()
			}()
			server.Tx(actorCtx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(actorCtx, `INSERT INTO sidecart3_commit_probe (probe) VALUES ($1)`, probe))
			})
			return nil
		}
		if raised := insert("dropped"); raised == nil {
			t.Error("the lost commit answer reached its caller as a success")
		} else if err, ok := raised.(error); !ok || !errors.Is(err, errTransport) {
			t.Errorf("the caller saw %v", raised)
		}
		if raised := insert("failed"); raised == nil {
			t.Error("the failed commit reached its caller as a success")
		}
		probes := map[string]bool{}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `SELECT probe FROM sidecart3_commit_probe`)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var probe string
					server.Raise(result.Scan(&probe))
					probes[probe] = true
				}
			})
		})
		if !probes["dropped"] {
			t.Error("the dropped commit left no row")
		}
		if probes["failed"] {
			t.Error("the commit that never left left a row")
		}
		if unfired := net.Faults().Unfired(); len(unfired) != 0 {
			t.Errorf("never fired: %v", unfired)
		}
	})
}

// §22.8's redis plans reach server's Redis: a lost answer leaves the write, a failed call leaves none.
func TestT3RedisPlansReachTheRealStore(t *testing.T) {
	testEnv().Run(t, func(tb testing.TB) {
		net := NewNet(t, nil)
		defer net.Close()
		redis := net.Host().Redis
		ctx := net.Actors().Actor(net.Context(), "writerA").Context()
		dropped := "{" + runKey("t3drop_") + "}k"
		failed := "{" + runKey("t3fail_") + "}k"
		for _, plan := range []*sidecartest.FaultPlan{
			{Op: sidecartest.FaultOpRedis, KeyPrefix: dropped, Result: sidecartest.ApplyThenDrop},
			{Op: sidecartest.FaultOpRedis, KeyPrefix: failed, Result: sidecartest.FailBeforeApply},
		} {
			if _, err := net.Faults().Add(plan); err != nil {
				t.Fatal(err)
			}
		}
		if err := redis.Set(ctx, dropped, []byte("v"), time.Minute); !errors.Is(err, errTransport) {
			t.Errorf("a lost answer read %v", err)
		}
		if err := redis.Set(ctx, failed, []byte("v"), time.Minute); !errors.Is(err, errTransport) {
			t.Errorf("a failed call read %v", err)
		}
		inspect := sidecartest.InspectContext(ctx)
		if _, found, err := redis.Get(inspect, dropped); err != nil || !found {
			t.Errorf("the lost answer's write is not there: %t, %v", found, err)
		}
		if _, found, err := redis.Get(inspect, failed); err != nil || found {
			t.Errorf("the failed call wrote: %t, %v", found, err)
		}
	})
}

// §22.8's http plans on a client of server's api: a lost answer leaves the handler run, a failed request
// reaches no handler.
func TestT3HttpPlansReachTheApi(t *testing.T) {
	testEnv().Run(t, func(tb testing.TB) {
		net := NewNet(t, nil)
		defer net.Close()
		served := atomic.Int64{}
		api := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			served.Add(1)
			writer.Write([]byte("ok"))
		}))
		defer api.Close()
		client := &http.Client{Transport: FaultTransport(net, nil)}
		for _, plan := range []*sidecartest.FaultPlan{
			{Op: sidecartest.FaultOpHttp, KeyPrefix: "/toy/drop", Result: sidecartest.ApplyThenDrop},
			{Op: sidecartest.FaultOpHttp, KeyPrefix: "/toy/fail", Result: sidecartest.FailBeforeApply},
		} {
			if _, err := net.Faults().Add(plan); err != nil {
				t.Fatal(err)
			}
		}
		post := func(path string) error {
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, api.URL+path, strings.NewReader("body"))
			if err != nil {
				return err
			}
			response, err := client.Do(request)
			if err != nil {
				return err
			}
			io.Copy(io.Discard, response.Body)
			return response.Body.Close()
		}
		if err := post("/toy/drop"); !errors.Is(err, errTransport) {
			t.Errorf("a lost answer read %v", err)
		}
		if served.Load() != 1 {
			t.Errorf("the dropped request was served %d times", served.Load())
		}
		if err := post("/toy/fail"); !errors.Is(err, errTransport) {
			t.Errorf("a failed request read %v", err)
		}
		if err := post("/toy/pass"); err != nil {
			t.Errorf("an unplanned request: %v", err)
		}
		if served.Load() != 2 {
			t.Errorf("served %d requests, want the dropped and the unplanned", served.Load())
		}
	})
}

// What T3 cannot do is refused, not faked: a Delay at the schedule's Add; an instance's sidecars
// (sidecartest's TestInstance, several networks on one instance as ur daemon hosts them), which the sidecar
// tier does not carry, so they still enroll through the FakeApi and run their clients on the fake contract
// issuer and ControlId sink; and a link's conditions, which server's exchange takes none of. A Net's own
// sidecars run on its sidecar tier instead (sidecar_tier_test.go).
func TestT3RefusesWhatItsStoresCannotDo(t *testing.T) {
	testEnv().Run(t, func(tb testing.TB) {
		func() {
			net := NewNet(t, nil)
			defer net.Close()
			if _, err := net.Faults().Add(&sidecartest.FaultPlan{Op: sidecartest.FaultOpPut, Result: sidecartest.Delay}); !errors.Is(err, errPlanNeedsAFake) {
				t.Errorf("a Delay was armed on T3: %v", err)
			}
		}()
		withInstance := func(net *sidecartest.Net) *fault.Schedule {
			return &fault.Schedule{
				Id:    "instance",
				Tiers: []fault.Tier{fault.TierT2, fault.TierT3},
				Steps: []*fault.Step{
					{Actor: "daemonM", Action: func(ctx context.Context, net *sidecartest.Net) error {
						instance, err := net.StartInstance("m", nil)
						if err != nil {
							return err
						}
						// the Net does not close an instance
						defer instance.Close()
						_, err = instance.AddSidecarIn(net.DefaultNetworkId(), nil)
						return err
					}},
				},
			}
		}
		result := runOn(t, withInstance, NetSettings(t, nil))
		if result.Err == nil || !strings.Contains(result.Err.Error(), refusePlatformFakes) {
			t.Errorf("a row with an instance's sidecar ran on T3: %s", result)
		}
		withPartition := func(net *sidecartest.Net) *fault.Schedule {
			return &fault.Schedule{
				Id:    "partition",
				Tiers: []fault.Tier{fault.TierT2, fault.TierT3},
				Steps: []*fault.Step{
					{Actor: "daemonM", Action: func(ctx context.Context, net *sidecartest.Net) error {
						net.SetLink(connect.NewId(), connect.NewId(), &sidecartest.LinkConditions{Partition: true})
						return nil
					}},
				},
			}
		}
		result = runOn(t, withPartition, NetSettings(t, nil))
		if result.Err == nil || !strings.Contains(result.Err.Error(), "cannot apply") {
			t.Errorf("a row partitioning a link ran on T3: %s", result)
		}
	})
}

// A failed attempt fails once: nothing builds or runs it again (R-TEST-9).
func TestT3AFailedAttemptIsNotRetried(t *testing.T) {
	testEnv().Run(t, func(tb testing.TB) {
		builds := atomic.Int64{}
		failing := func(net *sidecartest.Net) *fault.Schedule {
			builds.Add(1)
			return &fault.Schedule{
				Id:    "fails",
				Tiers: []fault.Tier{fault.TierT2, fault.TierT3},
				Steps: []*fault.Step{
					{Actor: "writerA", Action: func(ctx context.Context, net *sidecartest.Net) error {
						return errors.New("the toy row fails")
					}},
				},
			}
		}
		recorder := record(t, func(tb testing.TB) {
			Run(tb, failing, nil)
		})
		if !strings.Contains(recorder.text(), "the toy row fails") {
			t.Errorf("the failure read %s", recorder.text())
		}
		if builds.Load() != 1 {
			t.Errorf("the row was built %d times", builds.Load())
		}
	})
}

// Which rows TestT3Rows takes, as i/n: every nth from the ith, so n runs with i from 1 to n hold each row once. A
// machine takes hours over all of them in one process. Unset takes them all, as sidecar-t3.sh does without ROWS_PARTS.
const t3RowsPartEnv = "SIDECAR_T3_ROWS_PART"

// The registrations of part, t3RowsPartEnv's form.
func t3RowsPart(registrations []*fault.Registration, part string) ([]*fault.Registration, error) {
	if part == "" {
		return registrations, nil
	}
	indexText, countText, _ := strings.Cut(part, "/")
	index, indexErr := strconv.Atoi(indexText)
	count, countErr := strconv.Atoi(countText)
	if indexErr != nil || countErr != nil || index < 1 || count < index || len(registrations) < count {
		return nil, fmt.Errorf("%s=%q is no part i/n of %d rows", t3RowsPartEnv, part, len(registrations))
	}
	taken := []*fault.Registration{}
	for i := index - 1; i < len(registrations); i += count {
		taken = append(taken, registrations[i])
	}
	return taken, nil
}

// Every row is in exactly one part, and what is no part takes none.
func TestT3RowsPartsHoldEachRowOnce(t *testing.T) {
	registrations := fault.Registered()
	const count = 7
	seen := map[*fault.Registration]int{}
	for index := range count {
		part, err := t3RowsPart(registrations, fmt.Sprintf("%d/%d", index+1, count))
		if err != nil {
			t.Fatal(err)
		}
		for _, registration := range part {
			seen[registration] += 1
		}
	}
	for _, registration := range registrations {
		if seen[registration] != 1 {
			t.Errorf("%s is in %d parts", registration, seen[registration])
		}
	}
	for _, part := range []string{"0/7", "8/7", "1", "a/b", "1/0", "1/100000"} {
		if taken, err := t3RowsPart(registrations, part); err == nil {
			t.Errorf("%q took %d rows", part, len(taken))
		}
	}
}

// The cases registered on T3 that server/controller runs there: their windows' contracts come from server's controller
// through a platform only that package's tests hold (sidecartest.BridgeNetPlatform), and a Net of this package refuses a
// client on sidecartest's own (NetSettings.RefusePlatformFakes).
var t3RowsElsewhere = []struct {
	row, caseName string
	// the test that runs the case on T3, and its file from this package
	testName, file string
}{
	{row: "FS-38", testName: "TestFs38OnT3", file: "../controller/connect_bridge_m4_test.go"},
	{row: "FS-38", caseName: "shares", testName: "TestFs38ShareOnT3", file: "../controller/connect_bridge_m6_test.go"},
	{row: "FS-56", testName: "TestFs56OnT3", file: "../controller/connect_bridge_m4_test.go"},
}

// What TestT3Rows runs: every case registered on T3 but those that run elsewhere.
func t3RowRegistrations() []*fault.Registration {
	registrations := []*fault.Registration{}
	for _, registration := range fault.Registered() {
		elsewhere := false
		for _, other := range t3RowsElsewhere {
			elsewhere = elsewhere || other.row == registration.Row && other.caseName == registration.Case
		}
		if !elsewhere && slices.Contains(registration.Tiers, fault.TierT3) {
			registrations = append(registrations, registration)
		}
	}
	return registrations
}

// A case TestT3Rows leaves out is registered on T3, the test named for it is in the package that runs it, and
// sidecar-t3.sh's rows run it there.
func TestT3RowsElsewhereHaveATest(t *testing.T) {
	script, err := os.ReadFile("../sidecar-t3.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, other := range t3RowsElsewhere {
		if fault.Lookup(other.row, other.caseName, fault.TierT3) == nil {
			t.Errorf("%s %q is not registered on T3", other.row, other.caseName)
		}
		source, err := os.ReadFile(other.file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(source), "func "+other.testName+"(") {
			t.Errorf("%s has no %s, which runs %s %q on T3", other.file, other.testName, other.row, other.caseName)
		}
		step := regexp.MustCompile(`(?m)^ +go_t3 \./` + filepath.Base(filepath.Dir(other.file)) + ` .*\b` + other.testName + `\b`)
		if !step.Match(script) {
			t.Errorf("sidecar-t3.sh does not run %s, which runs %s %q on T3", other.testName, other.row, other.caseName)
		}
	}
}

// Every FS row registered on T3 that this package runs, under §22.8's rules with the nightly seeds (sidecar-t3.sh's
// rows).
func TestT3Rows(t *testing.T) {
	registrations := t3RowRegistrations()
	if len(registrations) == 0 {
		t.Fatal("no FS row registered on T3")
	}
	registrations, err := t3RowsPart(registrations, os.Getenv(t3RowsPartEnv))
	if err != nil {
		t.Fatal(err)
	}
	// a row's clients run on server's exchange, which needs the schema
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		for _, registration := range registrations {
			RunRow(tb, registration.Row, registration.Case, nil)
		}
	})
}
