// Every open session processes each change of the system catalog and checks its
// cached plans against it. A statement that creates a table, even a temporary
// one, is cheap by itself and costs CPU in every open session when it runs in a
// loop: the client location pass once created temporary tables for every one of
// its pages.
package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The functions that change the catalog in the running services, and how often
// they do. A new entry needs a rate that stays low. Work that repeats
// per page, per client or per request passes its rows with JoinRows instead.
var catalogChangePlaces = map[string]string{
	"db.go CreateTempTableInTx":                 "the helper",
	"db.go CreateTempTableInTxAllowDuplicates":  "the helper",
	"db.go CreateTempJoinTableInTx":             "the helper",
	"db_migrations.go outside of functions":     "once, in a migration",
	"core/db.go CreateTempTable":                "the helper of an operator's transaction",
	"core/db.go CreateTempTableAllowDuplicates": "the helper of an operator's transaction",
	"core/db.go CreateTempJoinTable":            "the helper of an operator's transaction",

	"model/network_client_location_model.go UpdateClientLocations":                                 "once per refresh of the provider list",
	"model/network_client_location_reliability_multiplier.go RefreshCountryReliabilityMultipliers": "once per refresh of the multipliers",
	"model/network_client_proxy_model.go GetProxyClients":                                          "no caller",
	"model/operator_block_points.go CommitOperatorBlockPoints":                                     "once per award",
	"task/task.go GetFinishedTasks":                                                                "once per post step that runs as a task of its own",
	"task/task.go getTasks":                                                                        "once per read of many tasks",

	"model/network_client_reliability_partition_model.go createClientReliabilityPartition":            "once per new partition",
	"model/network_client_reliability_partition_model.go dropClientReliabilityPartition":              "once per expired partition",
	"model/network_client_reliability_partition_model.go buildClientReliabilitySecondaryIndex":        "once per new partition",
	"model/network_client_reliability_partition_model.go FinalizeClientReliabilityPartitionMigration": "once, in the move to partitions or of an index",
	"model/network_client_reliability_partition_model.go MigrateClientReliabilityToPartitions":        "once, in the move to partitions or of an index",
	"model/network_client_reliability_partition_model.go UpgradeClientReliabilitySecondaryIndex":      "once, in the move to partitions or of an index",
	"model/network_client_reliability_partition_model.go attemptClientReliabilityPartitionSwap":       "once, in the move to partitions or of an index",
	"model/network_client_reliability_partition_model.go createClientReliabilityStagingTable":         "once, in the move to partitions or of an index",
	"model/network_client_reliability_partition_model.go dropClientReliabilityCopyProgress":           "once, in the move to partitions or of an index",
	"model/network_client_reliability_partition_model.go ensureClientReliabilityCopyProgress":         "once, in the move to partitions or of an index",
	"model/network_ping_model.go createNetworkPingTablePartition":                                     "once per new partition",
	"model/network_ping_model.go MaintainNetworkPingPartitions":                                       "once per expired partition",
}

// Files whose catalog statements an operator runs once, for a move or a restore.
var catalogChangeOperatorFiles = []string{
	"model/provider_egress_health_history_cutover.go",
	"usagearchive/restore.go",
	"usagearchive/review_export.go",
}

// Packages that no service runs, or that only name such statements in messages
// and compare them with the catalog.
var catalogChangeSkippedDirectories = []string{"bringyourctl", "connect/sim-latency", "monitor", "stmonitor", "third_party", "tools"}

// The start of a statement that changes the catalog.
var catalogChangeStatement = regexp.MustCompile(`(?:^|;)\s*(?:(?:CREATE|ALTER|DROP)\s+(?:OR\s+REPLACE\s+)?(?:TEMP|TEMPORARY|UNLOGGED|TABLE|UNIQUE|INDEX|MATERIALIZED|VIEW|FUNCTION|TRIGGER|TYPE|SEQUENCE|STATISTICS)\b|(?:TRUNCATE|ANALYZE|REINDEX)\s)`)

var catalogChangeTemporaryStatement = regexp.MustCompile(`(?:^|;)\s*CREATE\s+(?:TEMP|TEMPORARY)\b`)

// The root package's helpers, and an operator's transaction's own (core/db.go).
var catalogChangeHelper = regexp.MustCompile(`^CreateTemp\w*(?:InTx|Table)\w*$`)

// One statement or helper call that changes the catalog.
type catalogChange struct {
	functionName string
	temporary    bool
	inLoop       bool
}

// The catalog changes in a Go source. src is as parser.ParseFile takes it.
func catalogChanges(t *testing.T, fileName string, src any) []catalogChange {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), fileName, src, 0)
	if err != nil {
		t.Fatal(err)
	}
	changes := []catalogChange{}
	for _, declaration := range file.Decls {
		functionName := "outside of functions"
		if function, ok := declaration.(*ast.FuncDecl); ok {
			functionName = function.Name.Name
		}
		// the open nodes above the current one
		path := []ast.Node{}
		ast.Inspect(declaration, func(node ast.Node) bool {
			if node == nil {
				path = path[:len(path)-1]
				return true
			}
			change := catalogChange{functionName: functionName, inLoop: slices.ContainsFunc(path, func(node ast.Node) bool {
				switch node.(type) {
				case *ast.ForStmt, *ast.RangeStmt:
					return true
				}
				return false
			})}
			path = append(path, node)
			switch v := node.(type) {
			case *ast.BasicLit:
				if v.Kind != token.STRING {
					break
				}
				text, err := strconv.Unquote(v.Value)
				if err != nil {
					t.Fatal(err)
				}
				if catalogChangeStatement.MatchString(text) {
					change.temporary = catalogChangeTemporaryStatement.MatchString(text)
					changes = append(changes, change)
				}
			case *ast.CallExpr:
				callee := v.Fun
				switch index := callee.(type) {
				case *ast.IndexExpr:
					callee = index.X
				case *ast.IndexListExpr:
					callee = index.X
				}
				var name string
				switch callee := callee.(type) {
				case *ast.Ident:
					name = callee.Name
				case *ast.SelectorExpr:
					name = callee.Sel.Name
				}
				if catalogChangeHelper.MatchString(name) {
					change.temporary = true
					changes = append(changes, change)
				}
			}
			return true
		})
	}
	return changes
}

// A new place that changes the catalog must be named above with its rate, and
// none may create a temporary table inside a loop. The root package holds the
// schema, its moves and the partition upkeep, so of its own statements only
// those with a temporary table count.
func TestCatalogChangesOnlyInNamedPlaces(t *testing.T) {
	seen := map[string]bool{}
	fileCount := 0
	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		path = filepath.ToSlash(path)
		if entry.IsDir() {
			if path != "." && (strings.HasPrefix(entry.Name(), ".") || entry.Name() == "testdata" || slices.Contains(catalogChangeSkippedDirectories, path)) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		fileCount += 1
		for _, change := range catalogChanges(t, path, nil) {
			place := path + " " + change.functionName
			if change.temporary && change.inLoop {
				t.Errorf("%s creates a temporary table in a loop; pass the rows with JoinRows", place)
			}
			if !change.temporary && !strings.Contains(path, "/") {
				continue
			}
			if _, ok := catalogChangePlaces[place]; ok {
				seen[place] = true
			} else if change.temporary || !slices.Contains(catalogChangeOperatorFiles, path) {
				t.Errorf("%s changes the catalog, which every open session pays for; pass rows with JoinRows, or name the place and its rate in catalogChangePlaces", place)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if fileCount < 1000 {
		t.Fatalf("read only %d files", fileCount)
	}
	for place := range catalogChangePlaces {
		if !seen[place] {
			t.Errorf("%s changes the catalog no more; remove it from catalogChangePlaces", place)
		}
	}
}

// The check sees a helper call and a statement, sees whether they are in a loop,
// and passes over a message that names a statement.
func TestCatalogChangesFindsStatementsAndHelperCalls(t *testing.T) {
	source := "package synthetic\n\n" +
		"const outside = `\n\tCREATE TEMP TABLE a (id uuid)`\n" +
		"func page() { server.CreateTempTableInTx(ctx, tx, \"b(id uuid)\", ids...) }\n" +
		"func pages() { for range 2 { tx(func() { tx.Exec(ctx, `SELECT 1; CREATE TEMPORARY TABLE c AS SELECT 1`) }) } }\n" +
		"func typed() { for _, v := range vs { CreateTempJoinTableInTx[Id, Id](ctx, tx, \"d(a uuid -> b uuid)\", v) } }\n" +
		"func operator() { for _, id := range ids { tx.CreateTempTableAllowDuplicates(ctx, \"g(id uuid)\", id) } }\n" +
		"func analyze() { tx.Exec(ctx, `ANALYZE e`) }\n" +
		"func message() { log(\"DROP TABLES by hand, or CREATE TABLE f first\", \"analyze f\", \"run ANALYZE f\") }\n"
	want := []catalogChange{
		{functionName: "outside of functions", temporary: true},
		{functionName: "page", temporary: true},
		{functionName: "pages", temporary: true, inLoop: true},
		{functionName: "typed", temporary: true, inLoop: true},
		{functionName: "operator", temporary: true, inLoop: true},
		{functionName: "analyze"},
	}
	if changes := catalogChanges(t, "synthetic.go", source); !slices.Equal(changes, want) {
		t.Fatalf("found %+v, want %+v", changes, want)
	}
}
