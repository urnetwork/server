// The attribution review's reads in contract id order (usagearchive
// review_plan.go, review_verify.go) against the migrated schema: each reads
// the sweep index (payment_id, contract_id) in its order, never sorting a
// payment's sweeps by a contract id's text.
package model

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/usagearchive"
)

// The statements sent with a context that carries this recorder, with their
// arguments, in the order sent. Safe for concurrent use.
type reviewTestStatements struct {
	stateLock  sync.Mutex
	statements []reviewTestStatement
}

type reviewTestStatement struct {
	sql  string
	args []any
}

type reviewTestStatementsKey struct{}

func (self *reviewTestStatements) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if recorder, _ := ctx.Value(reviewTestStatementsKey{}).(*reviewTestStatements); recorder == self {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.statements = append(self.statements, reviewTestStatement{sql: data.SQL, args: slices.Clone(data.Args)})
	}
	return ctx
}

func (self *reviewTestStatements) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

// One node of a plan as EXPLAIN (FORMAT JSON) prints it, with the nodes under
// it.
type reviewTestPlanNode struct {
	NodeType string               `json:"Node Type"`
	SortKey  []string             `json:"Sort Key"`
	Plans    []reviewTestPlanNode `json:"Plans"`
}

// Visits the node and every node under it, depth first.
func (self reviewTestPlanNode) walk(visit func(node reviewTestPlanNode)) {
	visit(self)
	for _, child := range self.Plans {
		child.walk(visit)
	}
}

// The review's reads of a payment's tied contracts by id: the plan's first and
// last contract of each payment, and the verification's next contract after
// the last batch. Each selected contract_id::text, an output column that keeps
// the name contract_id, and ordered by contract_id, a bare name that binds to
// the output column before the table's. So each sorted the payment's sweeps by
// their text, which no index gives, where one entry of the sweep index
// (payment_id, contract_id) answers: the defect that left the usage archive
// export's batch boundary sorting the rest of a week (2026-12-13). Every
// statement that the plan, the export and the verification send is explained
// with its own arguments, and none sorts by a value cast to text.
func TestReviewReadsSortNoContractIdAsText(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newReviewTestFixture(t, ctx, true)
		paymentIds := fixture.paymentIds()
		dir := filepath.Join(t.TempDir(), "review")
		settings := reviewTestSettings()

		statements := &reviewTestStatements{}
		observed := context.WithValue(ctx, reviewTestStatementsKey{}, statements)
		scope, err := server.NewTestPgQueryScope(ctx, statements)
		if err != nil {
			t.Fatal(err)
		}
		func() {
			defer func() {
				if err := scope.Close(); err != nil {
					t.Error(err)
				}
			}()
			withReviewTestConn(ctx, func(conn *pgx.Conn) {
				if _, err := usagearchive.PlanReview(observed, conn, paymentIds, "", settings, io.Discard); err != nil {
					t.Errorf("the plan: %v", err)
				}
			})
			if report, err := exportReviewTest(t, observed, dir, paymentIds, settings); err != nil || !report.Done {
				t.Errorf("the export: %+v, %v", report, err)
			}
			withReviewTestConn(ctx, func(conn *pgx.Conn) {
				verification, _, err := usagearchive.VerifyReview(observed, conn, dir, "test", false, true, settings)
				if err != nil || !verification.Ok || !verification.MainChecked {
					t.Errorf("the verification: %+v, %v", verification, err)
				}
			})
		}()
		if t.Failed() {
			return
		}

		statements.stateLock.Lock()
		sent := slices.Clone(statements.statements)
		statements.stateLock.Unlock()
		explained := map[string]bool{}
		// the plan's ends of each payment, and the verification's next contract
		ends := 0
		for _, statement := range sent {
			sql := strings.TrimSpace(statement.sql)
			words := strings.Fields(sql)
			if explained[sql] || len(words) == 0 || (strings.ToUpper(words[0]) != "SELECT" && strings.ToUpper(words[0]) != "WITH") {
				continue
			}
			explained[sql] = true
			if strings.Contains(sql, "transfer_escrow_sweep") && strings.Contains(sql, "LIMIT 1") {
				ends++
			}
			var output []byte
			withReviewTestConn(ctx, func(conn *pgx.Conn) {
				err = conn.QueryRow(ctx, "EXPLAIN (FORMAT JSON) "+sql, statement.args...).Scan(&output)
			})
			if err != nil {
				t.Fatalf("explain %s: %v", sql, err)
			}
			var plans []struct {
				Plan reviewTestPlanNode `json:"Plan"`
			}
			if err := json.Unmarshal(output, &plans); err != nil || len(plans) != 1 {
				t.Fatalf("the plan of %s: %s, %v", sql, output, err)
			}
			plans[0].Plan.walk(func(node reviewTestPlanNode) {
				for _, key := range node.SortKey {
					if strings.Contains(key, "::text") {
						t.Errorf("a %s by %s in\n%s", node.NodeType, key, strings.Join(strings.Fields(sql), " "))
					}
				}
			})
		}
		if ends < 2 {
			t.Fatalf("explained %d reads of a payment's sweeps in id order of the %d statements sent, want the plan's and the verification's", ends, len(sent))
		}
	})
}
