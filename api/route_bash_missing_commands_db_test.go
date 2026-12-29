//go:build sidecar_pending

package api

// POST /bash/missing-commands through the router the api serves, on Postgres and Redis: the server's half of SHL-11
// (sidecar DESIGN-COMPUTE §61.4).

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
)

// Words that no row, key, log line or answer holds by chance.
const (
	bashMissingCommandsTestCanary = "canary-7b2e-acme-payroll"
	bashMissingCommandsTestToken  = "token-canary-93fd"
)

func (self *routeAccessDbFixture) reportMissingCommands(address string, authorization string, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/bash/missing-commands", strings.NewReader(body))
	r.RemoteAddr = address
	r.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	w := httptest.NewRecorder()
	self.router.ServeHTTP(w, r)
	return w
}

// Today's tally, as "name=times/reports", also when the day turned while the test ran.
func missingCommandsTestTally(ctx context.Context) string {
	now := server.NowUtc()
	parts := []string{}
	for _, tally := range model.GetMissingCommandTallies(ctx, now.AddDate(0, 0, -1), now) {
		parts = append(parts, fmt.Sprintf("%s=%d/%d", tally.Name, tally.MissingCount, tally.ReportCount))
	}
	return strings.Join(parts, " ")
}

// The tables with a row that holds one of the words, and the Redis keys that hold one in their name or value.
func storesHolding(t testing.TB, ctx context.Context, words []string) []string {
	t.Helper()
	found := []string{}
	server.Db(ctx, func(conn server.PgConn) {
		tables := []string{}
		result, err := conn.Query(ctx, `
			SELECT c.oid::regclass::text
			FROM pg_class c
			INNER JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = current_schema() AND c.relkind IN ('r', 'p') AND NOT c.relispartition
			ORDER BY 1
		`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var table string
				server.Raise(result.Scan(&table))
				tables = append(tables, table)
			}
		})
		if len(tables) < 100 {
			t.Fatalf("read %d tables", len(tables))
		}
		for _, table := range tables {
			for _, word := range words {
				var held bool
				server.Raise(conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+table+` stored WHERE strpos(stored::text, $1) <> 0)`, word).Scan(&held))
				if held {
					found = append(found, table+" holds "+word)
				}
			}
		}
	})
	server.Redis(ctx, func(r server.RedisClient) {
		keys, err := r.Keys(ctx, "*").Result()
		server.Raise(err)
		if len(keys) == 0 {
			t.Fatal("read no Redis key, not even the rate limit's")
		}
		for _, key := range keys {
			// "" for one that expired meanwhile
			value, _ := r.Dump(ctx, key).Result()
			for _, word := range words {
				if strings.Contains(key, word) || strings.Contains(value, word) {
					found = append(found, "redis "+key+" holds "+word)
				}
			}
		}
	})
	return found
}

// Two reports of a day add up. A name that isn't on the public list counts as other, and neither it, a token sent by
// mistake nor the caller's address is anywhere in the database, in Redis, in a log line at any verbosity or in an
// answer, also when the report is refused.
func TestBashMissingCommandsKeepsKnownNamesAlone(t *testing.T) {
	logDir := t.TempDir()
	restore := func(name string) func() {
		value := flag.Lookup(name).Value.String()
		return func() { flag.Set(name, value) }
	}
	defer restore("logtostderr")()
	defer restore("v")()
	if err := glog.SetLogDir(logDir); err != nil {
		t.Fatal(err)
	}
	flag.Set("logtostderr", "false")

	const callerIp = "198.51.100.77"
	words := []string{bashMissingCommandsTestCanary, bashMissingCommandsTestToken, callerIp}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)
		flag.Set("v", "4")
		report := func(authorization string, body string, wantStatus int) {
			t.Helper()
			w := self.reportMissingCommands(callerIp+":4000", authorization, body)
			answer := fmt.Sprintf("%d %v %s", w.Code, w.Header(), w.Body.String())
			if w.Code != wantStatus || wantStatus == http.StatusOK && strings.TrimSpace(w.Body.String()) != "{}" {
				t.Fatalf("answered %s, want %d", answer, wantStatus)
			}
			for _, word := range words {
				if strings.Contains(answer, word) {
					t.Fatalf("an answer holds %s", word)
				}
			}
		}
		report("", `{"commands": [{"name": "ffmpeg", "count": 3}, {"name": "./`+bashMissingCommandsTestCanary+`.sh", "count": 2}], "other": 12}`, http.StatusOK)
		report("Bearer "+bashMissingCommandsTestToken, `{"commands": [{"name": "ffmpeg", "count": 1}, {"name": "jq", "count": 5000}]}`, http.StatusOK)
		report("", `{}`, http.StatusOK)

		// refused whole, the known name beside the fault included
		for _, body := range []string{
			`{"commands": [{"name": "make", "count": 1}, {"name": "` + bashMissingCommandsTestCanary + `", "count": 0}]}`,
			`{"commands": [{"name": "make", "count": 1}], "path": "/home/` + bashMissingCommandsTestCanary + `"}`,
			`{"commands": [{"name": "make", "count": 1, "args": ["` + bashMissingCommandsTestCanary + `"]}]}`,
			`{"commands": [{"name": "make", "count": 1}, {"name": "` + bashMissingCommandsTestCanary,
			`{"commands": "` + bashMissingCommandsTestCanary + `"}`,
			`null`,
			``,
		} {
			report("", body, http.StatusBadRequest)
		}
		commands := []controller.MissingCommandCount{}
		for i := range 101 {
			commands = append(commands, controller.MissingCommandCount{Name: fmt.Sprintf("%s-%d", bashMissingCommandsTestCanary, i), Count: 1})
		}
		tooMany, err := json.Marshal(&controller.MissingCommandsArgs{Commands: commands})
		server.Raise(err)
		report("", string(tooMany), http.StatusBadRequest)
		report("", `{"commands": [{"name": "`+strings.Repeat(bashMissingCommandsTestCanary, 1000)+`", "count": 1}]}`, http.StatusRequestEntityTooLarge)

		flag.Set("v", "0")
		if got := missingCommandsTestTally(ctx); got != "jq=1000/1 other=14/1 ffmpeg=4/2" {
			t.Fatalf("the tally holds %q", got)
		}
		if found := storesHolding(t, ctx, words); len(found) != 0 {
			t.Fatalf("kept of the reports:\n%s", strings.Join(found, "\n"))
		}
	})

	glog.Flush()
	entries, err := os.ReadDir(logDir)
	if err != nil {
		t.Fatal(err)
	}
	logByteCount := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(logDir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		logByteCount += len(data)
		for _, line := range strings.Split(string(data), "\n") {
			for _, word := range words {
				if strings.Contains(line, word) {
					t.Errorf("%s holds %s: %s", entry.Name(), word, line)
				}
			}
		}
	}
	if logByteCount == 0 {
		t.Fatal("no log was read")
	}
}

// The default limit, through the route: an address's reports past it are refused with 429 and add nothing, a token
// lifts it for nobody, and another address goes on.
func TestBashMissingCommandsIsRateLimitedPerAddress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)
		settings := controller.DefaultMissingCommandsSettings()
		const body = `{"commands": [{"name": "ffmpeg", "count": 1}]}`
		for i := range settings.AddressLimit {
			if w := self.reportMissingCommands("198.51.100.77:4000", "", body); w.Code != http.StatusOK {
				t.Fatalf("report %d answered %d %s", i+1, w.Code, w.Body.String())
			}
		}
		for _, authorization := range []string{"", self.root()} {
			if w := self.reportMissingCommands("198.51.100.77:4001", authorization, body); w.Code != http.StatusTooManyRequests {
				t.Fatalf("past the limit answered %d", w.Code)
			}
		}
		if w := self.reportMissingCommands("203.0.113.9:4000", "", body); w.Code != http.StatusOK {
			t.Fatalf("another address answered %d", w.Code)
		}
		if got, want := missingCommandsTestTally(ctx), fmt.Sprintf("ffmpeg=%d/%d", settings.AddressLimit+1, settings.AddressLimit+1); got != want {
			t.Fatalf("the tally holds %q, want %q", got, want)
		}
	})
}
