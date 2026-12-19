package model

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// A providing device's connection from address, located at location, with a
// latency and a speed row, as a live provider's is.
func closedConnectionSweepTestConnection(t testing.TB, ctx context.Context, handlerId server.Id, location *Location, address string, clientId *server.Id) (server.Id, server.Id) {
	t.Helper()
	if clientId == nil {
		id := server.NewId()
		Testing_CreateDevice(ctx, server.NewId(), server.NewId(), id, "", "")
		clientId = &id
	}
	connectionId, _, _, err := ConnectNetworkClientWithOptions(ctx, *clientId, address, handlerId, &ConnectNetworkClientOptions{Providing: true})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, SetConnectionLocation(ctx, connectionId, location.LocationId, &ConnectionLocationScores{}), nil)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client_latency (connection_id, latency_ms, sample_count) VALUES ($1, 10, 1)`, connectionId))
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client_speed (connection_id, bytes_per_second, sample_count) VALUES ($1, 1000, 1)`, connectionId))
	})
	return *clientId, connectionId
}

// The connection's rows in each dependent table.
func closedConnectionSweepTestRows(ctx context.Context, connectionId server.Id) (counts []int) {
	for _, table := range closedConnectionDependentTables {
		counts = append(counts, connectionRowCountForTest(ctx, table, connectionId))
	}
	return
}

// The closed-connection sweep (owner decision 65, 2026-12-13): a disconnect
// leaves its connection's location, latency and speed rows, which nothing
// reads, and the sweep deletes them. A run of one slice hands its cursor to
// the next, so a pass resumes across runs; a live connection's rows stay; and
// a pass with nothing left deletes nothing.
func TestClosedConnectionDependentsSweep(t *testing.T) {
	useSyntheticIpDb(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		handlerId := CreateNetworkClientHandler(ctx)
		japan := &Location{LocationType: LocationTypeCountry, Country: "Japan", CountryCode: "jp"}
		CreateLocation(ctx, japan)

		liveClientId, liveId := closedConnectionSweepTestConnection(t, ctx, handlerId, japan, "192.0.2.50:1000", nil)
		closedClientIds := []server.Id{}
		closedIds := []server.Id{}
		for _, address := range []string{"192.0.2.51:1000", "192.0.2.52:1000", "192.0.2.53:1000"} {
			clientId, connectionId := closedConnectionSweepTestConnection(t, ctx, handlerId, japan, address, nil)
			connect.AssertEqual(t, DisconnectNetworkClient(ctx, connectionId), nil)
			// the disconnect deletes the connection's row and leaves its others
			connect.AssertEqual(t, connectionRowCountForTest(ctx, "network_client_connection", connectionId), 0)
			connect.AssertEqual(t, closedConnectionSweepTestRows(ctx, connectionId), []int{1, 1, 1})
			closedClientIds = append(closedClientIds, clientId)
			closedIds = append(closedIds, connectionId)
		}

		// nothing reads a closed connection's rows: its device is located by
		// no connection, the live device by its own
		genesis := GetConnectionGenesisLocations(ctx, append(slicesCloneForTest(closedClientIds), liveClientId))
		for _, clientId := range closedClientIds {
			if genesis[clientId] != nil {
				t.Fatalf("a closed connection's location was read for its device: %+v", genesis[clientId])
			}
		}
		if genesis[liveClientId] == nil || genesis[liveClientId].CountryLocationId != japan.LocationId {
			t.Fatalf("the live device's location was not read: %+v", genesis[liveClientId])
		}

		// one slice a run: the pass resumes from each run's cursor
		settings := &ClosedConnectionDependentsSweepSettings{SliceSize: 1, RunBudget: 0, LockTimeout: time.Second}
		cursor := ClosedConnectionDependentsCursor{}
		deleted := map[string]int64{}
		runs := 0
		for {
			runs += 1
			if 1000 < runs {
				t.Fatal("the pass did not finish")
			}
			result := SweepClosedConnectionDependents(ctx, cursor, settings, server.NowUtc)
			for table, count := range result.DeletedCounts {
				deleted[table] += count
			}
			if result.PassDone {
				// the next run starts a pass, and its lag counts from this one's start
				connect.AssertEqual(t, result.Cursor.Table, 0)
				connect.AssertEqual(t, result.Cursor.After == nil, true)
				connect.AssertEqual(t, result.Cursor.PassStartTime.IsZero(), true)
				connect.AssertEqual(t, result.Cursor.LastPassStartTime.IsZero(), false)
				connect.AssertEqual(t, result.Lag, result.PassDuration)
				cursor = result.Cursor
				break
			}
			if result.Cursor.PassStartTime.IsZero() || result.Lag < 0 {
				t.Fatalf("a run mid-pass handed on %+v, lag %s", result.Cursor, result.Lag)
			}
			cursor = result.Cursor
		}
		if runs < 2 {
			t.Fatalf("a pass of single slices took %d runs", runs)
		}
		for _, table := range closedConnectionDependentTables {
			connect.AssertEqual(t, deleted[table], int64(len(closedIds)))
		}
		for _, connectionId := range closedIds {
			connect.AssertEqual(t, closedConnectionSweepTestRows(ctx, connectionId), []int{0, 0, 0})
		}
		connect.AssertEqual(t, closedConnectionSweepTestRows(ctx, liveId), []int{1, 1, 1})

		// a pass with nothing left deletes nothing, and its lag counts from the
		// last pass's start: no row can have waited longer
		again := SweepClosedConnectionDependents(ctx, cursor, DefaultClosedConnectionDependentsSweepSettings(), server.NowUtc)
		connect.AssertEqual(t, again.PassDone, true)
		if again.Lag < server.NowUtc().Sub(cursor.LastPassStartTime)-time.Minute || again.Lag <= again.PassDuration {
			t.Fatalf("the lag %s does not count from the last pass's start (this pass took %s)", again.Lag, again.PassDuration)
		}
		for _, table := range closedConnectionDependentTables {
			connect.AssertEqual(t, again.DeletedCounts[table], int64(0))
		}
		connect.AssertEqual(t, closedConnectionSweepTestRows(ctx, liveId), []int{1, 1, 1})
	})
}

// A device that reconnects before the sweep keeps nothing of its old
// connection: it is located by its new connection alone, though the old
// connection's rows are still there, and the sweep then deletes the old rows
// and keeps the new.
func TestReconnectBeforeTheSweepKeepsNothingOfTheOldConnection(t *testing.T) {
	useSyntheticIpDb(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		handlerId := CreateNetworkClientHandler(ctx)
		japan := &Location{LocationType: LocationTypeCountry, Country: "Japan", CountryCode: "jp"}
		CreateLocation(ctx, japan)
		brazil := &Location{LocationType: LocationTypeCountry, Country: "Brazil", CountryCode: "br"}
		CreateLocation(ctx, brazil)

		clientId, oldId := closedConnectionSweepTestConnection(t, ctx, handlerId, japan, "192.0.2.60:1000", nil)
		connect.AssertEqual(t, DisconnectNetworkClient(ctx, oldId), nil)
		_, newId := closedConnectionSweepTestConnection(t, ctx, handlerId, brazil, "192.0.2.61:1000", &clientId)

		// the old rows wait for the sweep, and are not the device's
		connect.AssertEqual(t, closedConnectionSweepTestRows(ctx, oldId), []int{1, 1, 1})
		genesis := GetConnectionGenesisLocations(ctx, []server.Id{clientId})[clientId]
		if genesis == nil || genesis.CountryLocationId != brazil.LocationId {
			t.Fatalf("the reconnected device is located at %+v, want its new connection's Brazil", genesis)
		}

		result := SweepClosedConnectionDependents(ctx, ClosedConnectionDependentsCursor{}, DefaultClosedConnectionDependentsSweepSettings(), server.NowUtc)
		connect.AssertEqual(t, result.PassDone, true)
		connect.AssertEqual(t, closedConnectionSweepTestRows(ctx, oldId), []int{0, 0, 0})
		connect.AssertEqual(t, closedConnectionSweepTestRows(ctx, newId), []int{1, 1, 1})
	})
}

// No reader takes a closed connection's location, latency or speed row for a
// live one: every production statement that reads one of the tables reaches
// it through network_client_connection, whose row a closing connection loses
// at once (deleteClosedConnectionsInTx), so the rows the sweep has not reached
// yet are read by none. A delete, and the deletion cleanup's testing counts,
// read nothing for a caller.
func TestEveryReaderOfAConnectionsRowsJoinsItsConnection(t *testing.T) {
	reads := regexp.MustCompile(`(?is)\b(from|join)\s+network_client_(location|latency|speed)\b`)
	deletes := regexp.MustCompile(`(?is)^\s*delete\s+from\s+network_client_(location|latency|speed)\b`)
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	readers := 0
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", "vendor", "node_modules", "testdata", "third_party":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.HasSuffix(path, "_testing.go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !bytes.Contains(data, []byte("network_client_")) {
			return nil
		}
		fileSet := token.NewFileSet()
		file, err := parser.ParseFile(fileSet, path, data, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(node ast.Node) bool {
			literal, ok := node.(*ast.BasicLit)
			if !ok || literal.Kind != token.STRING {
				return true
			}
			value, err := strconv.Unquote(literal.Value)
			if err != nil || !reads.MatchString(value) || deletes.MatchString(value) {
				return true
			}
			readers += 1
			if !strings.Contains(value, "network_client_connection") {
				t.Errorf("%s reads a connection's location, latency or speed rows without its connection's row", fileSet.Position(literal.Pos()))
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if readers == 0 {
		t.Fatal("found no reader of the tables")
	}
}

// The sweep's slices stay inside their page under custom and generic plans, as
// the orphan sweeps' do: a resumed slice reads its table from the cursor's key,
// never every earlier key; each row and its connection are probed by primary
// key; and the delete probes the keys it locked. A sweep every 30 seconds that
// scanned the tables would load Main as the per-disconnect deletes did.
func TestClosedConnectionDependentsSlicePlansStayInsidePage(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		const parents, orphans, limit = 20000, 100, 128
		conn := acquireContractLifecycleTestConnection(t, ctx)
		defer conn.Release()
		// closed rows, so the work journal's trigger appends nothing
		server.RaisePgResult(conn.Exec(ctx, `INSERT INTO network_client_connection(connection_id,client_id,connected,connect_time,connection_host,connection_service,connection_block)
			SELECT lpad(to_hex(n),32,'0')::uuid,lpad(to_hex(n),32,'0')::uuid,false,'2099-01-01','synthetic','synthetic','synthetic' FROM generate_series(0,$1::integer)n`, parents))
		server.RaisePgResult(conn.Exec(ctx, `INSERT INTO network_client_speed(connection_id,bytes_per_second)
			SELECT lpad(to_hex(n),32,'0')::uuid,1 FROM generate_series(0,$1::integer)n`, parents+orphans))
		server.RaisePgResult(conn.Exec(ctx, `ANALYZE network_client_connection; ANALYZE network_client_speed`))
		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			for _, page := range []struct {
				name    string
				first   bool
				id      int
				deletes int
			}{
				{name: "first", first: true}, {name: "middle", id: parents / 2},
				{name: "orphans", id: parents - 10, deletes: orphans}, {name: "terminal", id: parents + orphans},
			} {
				func() {
					tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
					server.Raise(err)
					defer func() {
						cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
						defer stop()
						_ = tx.Rollback(cleanup)
						_, _ = conn.Exec(cleanup, `DEALLOCATE closed_dependents_plan`)
					}()
					server.RaisePgResult(tx.Exec(ctx, `SET LOCAL jit=off; SET LOCAL statement_timeout='20s'; SET LOCAL plan_cache_mode=`+mode))
					query := fmt.Sprintf(closedConnectionDependentsSliceSql, "network_client_speed", "")
					arguments := fmt.Sprint(limit)
					if !page.first {
						query = fmt.Sprintf(closedConnectionDependentsSliceSql, "network_client_speed", closedConnectionDependentsResumedSliceBound)
						arguments = fmt.Sprintf("%d,'%s'", limit, orphanSweepTestId(page.id))
					}
					server.RaisePgResult(tx.Exec(ctx, `PREPARE closed_dependents_plan AS `+query))
					var raw []byte
					server.Raise(tx.QueryRow(ctx, `EXPLAIN(ANALYZE,BUFFERS,TIMING OFF,FORMAT JSON) EXECUTE closed_dependents_plan(`+arguments+`)`).Scan(&raw))
					var plans []struct{ Plan orphanSweepTestPlanNode }
					server.Raise(json.Unmarshal(raw, &plans))
					if len(plans) != 1 {
						t.Fatal("slice plan missing")
					}
					var dependentWork float64
					cursorRange, targetPoint, parentPoint, deletePoint := page.first, false, false, false
					var inspect func(orphanSweepTestPlanNode)
					inspect = func(node orphanSweepTestPlanNode) {
						if node.Relation != "" && node.NodeType != "ModifyTable" {
							if node.NodeType == "Seq Scan" || node.NodeType == "Parallel Seq Scan" {
								t.Fatalf("%s/%s scanned the whole of %s", mode, page.name, node.Relation)
							}
							work := (node.Rows + node.Removed + node.JoinRemoved + node.RecheckRemoved) * node.Loops
							condition := node.IndexCondition + " " + node.Recheck
							switch node.Relation {
							case "network_client_speed":
								dependentWork += work
								switch node.Alias {
								case "sweep_target":
									targetPoint = strings.Contains(condition, "connection_id =")
								case "sweep_delete":
									deletePoint = strings.Contains(condition, "connection_id = ANY")
								default:
									cursorRange = cursorRange || strings.Contains(condition, "connection_id >")
								}
							case "network_client_connection":
								if !strings.Contains(condition, "connection_id =") || 1 < node.Rows+node.Removed || limit < node.Loops {
									t.Fatalf("%s/%s lost the connection's primary-key probe: %+v", mode, page.name, node)
								}
								parentPoint = true
							}
						}
						for _, child := range node.Plans {
							inspect(child)
						}
					}
					inspect(plans[0].Plan)
					if 4*limit+16 < dependentWork || !cursorRange || !targetPoint || !parentPoint || !deletePoint {
						t.Fatalf("%s/%s exceeded its page: work=%.0f range=%t point=%t parent=%t delete=%t", mode, page.name, dependentWork, cursorRange, targetPoint, parentPoint, deletePoint)
					}
					// the analyzed run deleted the page's orphans and kept its live rows
					var remaining int
					server.Raise(tx.QueryRow(ctx, `SELECT count(*) FROM network_client_speed`).Scan(&remaining))
					connect.AssertEqual(t, remaining, parents+orphans+1-page.deletes)
					t.Logf("mode=%s page=%s work=%.0f", mode, page.name, dependentWork)
				}()
			}
		}
	})
}

func slicesCloneForTest(ids []server.Id) []server.Id {
	return append([]server.Id{}, ids...)
}
