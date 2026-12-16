package perf

// The burst: the first minutes after session_creation_enabled turned on in
// production (postmortem 2026-12-08-sessions-switch-on). No credential carried
// a session, so almost every mint became a session mint: a refresh or a client
// registration under a token without a session starts that token's lineage
// session, and a hosted proxy's window clients derive their device
// credential's lineage. In production that ran at 600-750 mints a second
// (proxy 420-510, api 120-180, taskworker 50-85) and took Main's database to
// 99% CPU, through the client row updates and the first checks that missed
// their revocation records.
//
// The phase builds untagged credentials with session creation off, turns it
// on, and drives the burst's shape open-loop for SESSION_PERF_BURST_SECONDS
// (default 30):
//   - burst_child, 450/s: hosted window clients minted from untagged device
//     credentials (model.AuthNetworkClientFromParent);
//   - burst_auth, 170/s: auth-client under untagged network credentials
//     (model.AuthNetworkClient);
//   - burst_refresh, 33/s: refreshes of untagged client tokens
//     (session.RenewSessionCredential);
//   - burst_open, 5/s: hosted device opens, which bootstrap the proxies'
//     sessions (session.MintHostedSession);
//   - burst_signin, 10/s: password sign-ins (session.MintNetworkSession).
//
// Each credential minted gets one first check, connect's lease recheck
// (session.ValidateByJwtState). A query tracer counts every SQL statement the
// process issues during the burst, the client row's session binding updates
// among them, and the revocation record's check counter gives the first
// checks the record answered and those that missed it and ran the SQL
// fallback. SESSION_PERF_RATES overrides a load's rate by its name. The phase
// runs only when SESSION_PERF_PHASES names it.

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

type burstReport struct {
	DurationSeconds float64       `json:"duration_seconds"`
	Networks        int           `json:"networks"`
	Loads           []*loadResult `json:"loads"`
	Mints           int64         `json:"mints"`
	MintErrors      int64         `json:"mint_errors"`
	FirstChecks     int64         `json:"first_checks"`
	CheckErrors     int64         `json:"check_errors"`
	// SQL statements of the whole process during the burst
	Statements        int64   `json:"statements"`
	StatementsPerMint float64 `json:"statements_per_mint"`
	// UPDATE network_client SET session_id: the client row's session binding
	BindingUpdates        int64   `json:"binding_updates"`
	BindingUpdatesPerMint float64 `json:"binding_updates_per_mint"`
	// INSERT INTO network_client
	ClientInserts int64 `json:"client_inserts"`
	// the revocation record's first checks
	RecordValid      float64 `json:"record_valid"`
	RecordMiss       float64 `json:"record_miss"`
	FallbacksPerMint float64 `json:"fallbacks_per_mint"`
	// the SQL state queries (each fallback runs one)
	StateQueries float64      `json:"state_queries"`
	Ops          []*opSummary `json:"ops"`
	Cost         *clusterCost `json:"cost"`
}

// Counts the statements of the traced pools, by kind.
type burstStatementTrace struct {
	statements     atomic.Int64
	bindingUpdates atomic.Int64
	clientInserts  atomic.Int64
}

func (self *burstStatementTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	self.statements.Add(1)
	if strings.Contains(data.SQL, "UPDATE network_client SET session_id=$3") {
		self.bindingUpdates.Add(1)
	}
	if strings.Contains(data.SQL, "INSERT INTO network_client (") {
		self.clientInserts.Add(1)
	}
	return ctx
}

func (self *burstStatementTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

// The sum of a counter family's series whose labels include match.
func burstCounterSum(name string, match map[string]string) float64 {
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		return 0
	}
	sum := 0.0
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, pair := range metric.GetLabel() {
				labels[pair.GetName()] = pair.GetValue()
			}
			matched := true
			for key, value := range match {
				if labels[key] != value {
					matched = false
					break
				}
			}
			if matched && metric.GetCounter() != nil {
				sum += metric.GetCounter().GetValue()
			}
		}
	}
	return sum
}

// An untagged credential of the burst and the network it belongs to.
type burstCredential struct {
	network    *perfNetwork
	credential *credential
	clientId   server.Id
}

func (self *harness) runBurstPhase() {
	seconds := 30.0
	if value := os.Getenv("SESSION_PERF_BURST_SECONDS"); value != "" {
		parsed, err := strconv.ParseFloat(value, 64)
		self.must(err, "parse SESSION_PERF_BURST_SECONDS")
		seconds = parsed
	}
	rate := func(name string, defaultRate float64) float64 {
		if value, ok := self.config.profile.rates[name]; ok {
			return value
		}
		return defaultRate
	}
	childRate := rate("burst_child", 450)
	authRate := rate("burst_auth", 170)
	refreshRate := rate("burst_refresh", 33)
	openRate := rate("burst_open", 5)
	signinRate := rate("burst_signin", 10)
	report := &burstReport{DurationSeconds: seconds}

	// The installed base, built with session creation off: every credential
	// untagged, as in production before the switch.
	creationOff := session.Testing_SetSessionCreationEnabled(false)
	const networks = 64
	report.Networks = networks
	networkTokens := make([]*burstCredential, networks)
	for index := range networks {
		network := self.newNetwork("burst")
		claims := session.NewByJwt(network.id, network.user, network.name, false, false)
		networkTokens[index] = &burstCredential{network: network, credential: &credential{claims: claims}}
	}
	// refreshed once each, as each client refreshes once in the window
	refreshCount := int(refreshRate*seconds) + 64
	refreshTokens := make([]*burstCredential, refreshCount)
	// setup errors from the workers fail the phase on the test goroutine
	var setupErr atomic.Pointer[error]
	setupFailed := func(err error) bool {
		if err != nil {
			setupErr.CompareAndSwap(nil, &err)
			return true
		}
		return false
	}
	runParallel(refreshCount, 16, func(index int) {
		owner := networkTokens[index%networks]
		clientSession := self.credentialSession(owner.credential)
		defer clientSession.Cancel()
		minted, clientId, _, err := self.authClient(clientSession, false)
		if setupFailed(err) {
			return
		}
		refreshTokens[index] = &burstCredential{network: owner.network, credential: minted, clientId: clientId}
	})
	if err := setupErr.Load(); err != nil {
		self.must(*err, "untagged client")
	}
	// hosted proxies, each with its device credential as the device holds it
	const proxiesPerNetwork = 2
	proxies := make([]*burstCredential, networks*proxiesPerNetwork)
	runParallel(len(proxies), 16, func(index int) {
		network := networkTokens[index%networks].network
		apiKey := self.apiKeySession(network)
		defer apiKey.Cancel()
		created, clientId, _, err := self.authClient(apiKey, true)
		if setupFailed(err) {
			return
		}
		device, err := self.hostedMint(network, *created.claims.DeviceId, clientId)
		if setupFailed(err) {
			return
		}
		if device.claims.SessionId != nil {
			setupFailed(errBurstTagged)
			return
		}
		proxies[index] = &burstCredential{network: network, credential: device, clientId: clientId}
	})
	if err := setupErr.Load(); err != nil {
		self.must(*err, "untagged hosted proxy")
	}
	creationOff()
	self.logf("burst: %d networks, %d untagged client tokens, %d untagged hosted proxies", networks, refreshCount, len(proxies))

	var mints, mintErrors, checks, checkErrors atomic.Int64
	var refreshNext atomic.Int64
	check := func(minted *credential, err error) {
		if err != nil {
			mintErrors.Add(1)
			return
		}
		mints.Add(1)
		checks.Add(1)
		if err := self.leaseCheck(minted.claims); err != nil {
			checkErrors.Add(1)
		}
	}
	timed := func(op string, fn func() (*credential, error)) {
		start := time.Now()
		minted, err := fn()
		self.ops.observe(op, start, err)
		check(minted, err)
	}
	loads := []*load{
		{name: "burst_child", rate: childRate, workers: 64, op: func(ctx context.Context) {
			parent := proxies[rand.IntN(len(proxies))]
			timed("burst.child", func() (*credential, error) {
				minted, _, err := self.childMint(parent.credential)
				return minted, err
			})
		}},
		{name: "burst_auth", rate: authRate, workers: 32, op: func(ctx context.Context) {
			owner := networkTokens[rand.IntN(networks)]
			timed("burst.auth_client", func() (*credential, error) {
				clientSession := self.credentialSession(owner.credential)
				defer clientSession.Cancel()
				minted, _, _, err := self.authClient(clientSession, false)
				return minted, err
			})
		}},
		{name: "burst_refresh", rate: refreshRate, workers: 8, op: func(ctx context.Context) {
			index := int(refreshNext.Add(1)-1) % len(refreshTokens)
			token := refreshTokens[index]
			timed("burst.refresh", func() (*credential, error) {
				return self.refresh(token.credential, token.network)
			})
		}},
		{name: "burst_open", rate: openRate, workers: 4, op: func(ctx context.Context) {
			proxy := proxies[rand.IntN(len(proxies))]
			timed("burst.hosted_open", func() (*credential, error) {
				return self.hostedMint(proxy.network, *proxy.credential.claims.DeviceId, proxy.clientId)
			})
		}},
		{name: "burst_signin", rate: signinRate, workers: 4, op: func(ctx context.Context) {
			owner := networkTokens[rand.IntN(networks)]
			timed("burst.signin", func() (*credential, error) {
				return self.signIn(owner.network)
			})
		}},
	}

	recordLabels := map[string]string{"outcome": "record_valid"}
	missLabels := map[string]string{"outcome": "record_miss"}
	validBefore := burstCounterSum("urnetwork_jwt_state_record_checks_total", recordLabels)
	missBefore := burstCounterSum("urnetwork_jwt_state_record_checks_total", missLabels)
	stateBefore := burstCounterSum("urnetwork_jwt_state_queries_total", nil)

	// the switch
	trace := &burstStatementTrace{}
	scope, err := server.NewTestPgQueryScope(self.ctx, trace)
	self.must(err, "trace the burst's statements")
	before, err := self.admin.snapshot(self.ctx)
	self.must(err, "snapshot")
	burstStart := time.Now()
	running := startRecordedLoads(self.ctx, loads, self.ops)
	time.Sleep(time.Duration(seconds * float64(time.Second)))
	report.Loads = running.finish()
	after, err := self.admin.snapshot(self.ctx)
	self.must(err, "snapshot")
	self.must(scope.Close(), "end the statement trace")
	report.Cost = self.costSince(after, before)

	report.Mints = mints.Load()
	report.MintErrors = mintErrors.Load()
	report.FirstChecks = checks.Load()
	report.CheckErrors = checkErrors.Load()
	report.Statements = trace.statements.Load()
	report.BindingUpdates = trace.bindingUpdates.Load()
	report.ClientInserts = trace.clientInserts.Load()
	report.RecordValid = burstCounterSum("urnetwork_jwt_state_record_checks_total", recordLabels) - validBefore
	report.RecordMiss = burstCounterSum("urnetwork_jwt_state_record_checks_total", missLabels) - missBefore
	report.StateQueries = burstCounterSum("urnetwork_jwt_state_queries_total", nil) - stateBefore
	if 0 < report.Mints {
		report.StatementsPerMint = float64(report.Statements) / float64(report.Mints)
		report.BindingUpdatesPerMint = float64(report.BindingUpdates) / float64(report.Mints)
		report.FallbacksPerMint = report.RecordMiss / float64(report.Mints)
	}
	for _, op := range []string{"burst.child", "burst.auth_client", "burst.refresh", "burst.hosted_open", "burst.signin"} {
		report.Ops = append(report.Ops, self.ops.summary(op, burstStart, time.Now(), nil))
	}
	self.report.Burst = report
	self.logf("burst: %s; %d mints (%d errors), %.1f statements/mint, %.3f binding updates/mint, first checks %.0f record / %.0f miss (%.3f fallbacks/mint), %.0f state queries", describeLoads(report.Loads), report.Mints, report.MintErrors, report.StatementsPerMint, report.BindingUpdatesPerMint, report.RecordValid, report.RecordMiss, report.FallbacksPerMint, report.StateQueries)
}

var errBurstTagged = burstError("an untagged fixture carries a session")

type burstError string

func (self burstError) Error() string { return string(self) }

// The burst's section of report.md.
func (self *burstReport) markdown(out *strings.Builder) {
	write := func(format string, args ...any) { fmt.Fprintf(out, format, args...) }
	write("\n## Switch-on burst (%.0f s, %d networks)\n\n", self.DurationSeconds, self.Networks)
	write("The first minutes after session creation turns on, from untagged credentials (postmortem 2026-12-08-sessions-switch-on). Each minted credential gets one first check, connect's lease recheck.\n\n")
	write("| Measure | Value |\n|---|---|\n")
	write("| mints (errors) | %d (%d) |\n", self.Mints, self.MintErrors)
	write("| SQL statements per mint, whole process | %.2f |\n", self.StatementsPerMint)
	write("| client row session binding updates per mint | %.3f (%d) |\n", self.BindingUpdatesPerMint, self.BindingUpdates)
	write("| client rows inserted | %d |\n", self.ClientInserts)
	write("| first checks (errors) | %d (%d) |\n", self.FirstChecks, self.CheckErrors)
	write("| first checks the record answered | %.0f |\n", self.RecordValid)
	write("| first checks that missed and ran the SQL fallback | %.0f (%.3f per mint) |\n", self.RecordMiss, self.FallbacksPerMint)
	write("| SQL state queries | %.0f |\n", self.StateQueries)
	if self.Cost != nil && 0 < self.Mints {
		write("| Redis commands per mint (with its check) | %.1f |\n", float64(self.Cost.TotalCommands)/float64(self.Mints))
	}
	write("\n| Load | Target/s | Achieved/s | Dropped |\n|---|---|---|---|\n")
	for _, load := range self.Loads {
		write("| %s | %.1f | %.1f | %d |\n", load.Name, load.Target, load.Achieved, load.Dropped)
	}
	write("\n| Mint | Count | p50 ms | p99 ms | Errors |\n|---|---|---|---|---|\n")
	for _, op := range self.Ops {
		if op == nil {
			continue
		}
		write("| %s | %d | %s | %s | %d |\n", op.Op, op.Count, ms(op.P50Ms), ms(op.P99Ms), op.errorCount())
	}
}
