// The unique-exit sweep split (HOSTED-PROXY-UNIQUE-EXIT.md §13.3) through the
// production startup and the production worker: the lanes' tasks, their posts,
// their run-once keys and their bounds, not the model's walks called directly.
package taskworker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
	"github.com/urnetwork/server/v2026/taskworker/work"
)

// The candidate source, provider signals and sweep clock the lanes' tasks run
// against. Each network draws from its own providers in their order, honoring
// the exclusions, and each draw moves the sweep's clock by drawCost, so a
// run's walk time is the searches it made. Safe for concurrent use.
type uniqueExitLaneSource struct {
	stateLock          sync.Mutex
	now                time.Time
	drawCost           time.Duration
	networkProviderIds map[server.Id][]server.Id
	networkDraws       map[server.Id]int
	offlineClientIds   map[server.Id]bool
	excludedClientIds  map[server.Id]bool
}

func newUniqueExitLaneSource() *uniqueExitLaneSource {
	return &uniqueExitLaneSource{
		now:                server.NowUtc(),
		networkProviderIds: map[server.Id][]server.Id{},
		networkDraws:       map[server.Id]int{},
		offlineClientIds:   map[server.Id]bool{},
		excludedClientIds:  map[server.Id]bool{},
	}
}

// installs the source, the signals and the clock; returns the restore
func (self *uniqueExitLaneSource) install() func() {
	pick := func(set map[server.Id]bool, clientIds []server.Id) map[server.Id]bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		picked := map[server.Id]bool{}
		for _, clientId := range clientIds {
			if set[clientId] {
				picked[clientId] = true
			}
		}
		return picked
	}
	restores := []func(){
		model.Testing_SetUniqueExitSweepClock(func() time.Time {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return self.now
		}),
		model.Testing_SetUniqueExitCandidateSource(self.draw),
		model.Testing_SetUniqueExitProviderSignals(
			func(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
				return pick(self.offlineClientIds, clientIds), nil
			},
			func(ctx context.Context, clientIds []server.Id) (map[server.Id]bool, error) {
				return pick(self.excludedClientIds, clientIds), nil
			},
		),
	}
	return func() {
		for i := len(restores) - 1; 0 <= i; i -= 1 {
			restores[i]()
		}
	}
}

func (self *uniqueExitLaneSource) draw(
	clientSession *session.ClientSession,
	specs []*model.ProviderSpec,
	excludeClientIds []server.Id,
	count int,
	exitClass string,
) ([]*model.FindProvidersProvider, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	var networkId server.Id
	if clientSession != nil && clientSession.ByJwt != nil {
		networkId = clientSession.ByJwt.NetworkId
	}
	self.now = self.now.Add(self.drawCost)
	self.networkDraws[networkId] += 1
	excluded := map[server.Id]bool{}
	for _, clientId := range excludeClientIds {
		excluded[clientId] = true
	}
	providers := []*model.FindProvidersProvider{}
	for _, clientId := range self.networkProviderIds[networkId] {
		if excluded[clientId] {
			continue
		}
		providers = append(providers, &model.FindProvidersProvider{
			ClientId:                   clientId,
			EstimatedBytesPerSecond:    model.ByteCount(4_000_000),
			HasEstimatedBytesPerSecond: true,
		})
		if count <= len(providers) {
			break
		}
	}
	return providers, nil
}

func (self *uniqueExitLaneSource) setProviders(networkId server.Id, providerIds []server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.networkProviderIds[networkId] = providerIds
}

func (self *uniqueExitLaneSource) setSignals(offlineClientIds map[server.Id]bool, excludedClientIds map[server.Id]bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.offlineClientIds, self.excludedClientIds = offlineClientIds, excludedClientIds
}

func (self *uniqueExitLaneSource) setDrawCost(drawCost time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.drawCost = drawCost
}

func (self *uniqueExitLaneSource) drawsOf(networkId server.Id) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.networkDraws[networkId]
}

// A proxy's live exit as the walks read it.
type uniqueExitLaneAssignment struct {
	assignmentId     server.Id
	providerClientId server.Id
	assignedAt       time.Time
	state            string
	failingReason    string
}

func loadUniqueExitLaneAssignment(ctx context.Context, proxyId server.Id) *uniqueExitLaneAssignment {
	var assignment *uniqueExitLaneAssignment
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT assignment_id, provider_client_id, assigned_at, state, coalesce(failing_reason, '')
				FROM proxy_exit_assignment
				WHERE proxy_client_id = $1 AND state IN ('pending', 'active', 'replacing')
			`,
			proxyId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				assignment = &uniqueExitLaneAssignment{}
				server.Raise(result.Scan(
					&assignment.assignmentId,
					&assignment.providerClientId,
					&assignment.assignedAt,
					&assignment.state,
					&assignment.failingReason,
				))
			}
		})
	})
	return assignment
}

// for failure messages; "none" when the proxy has no live exit
func (self *uniqueExitLaneAssignment) String() string {
	if self == nil {
		return "none"
	}
	return fmt.Sprintf("assignment %s on provider %s, %s, failing %q", self.assignmentId, self.providerClientId, self.state, self.failingReason)
}

// The cause, pinned through the production startup and worker. One task used
// to walk every live exit and also search again for every held auto proxy
// whose wait was over, a search about 90 ms on Main: with about 23,200 held
// proxies due a pass took 31 to 41 minutes, and an exit that failed behind
// them waited that long to be reached. Here 10 held proxies, each search a
// minute by the sweep's clock, stand ahead of a failed exit and an offline
// one in the walk.
//
// Startup schedules both lanes, each under its own run-once key (one key would
// coalesce them into one task) and with the 10-minute bound. The health pass's
// first run moves the failed exit, marks the offline one, makes no search for
// a held proxy, and its post schedules the next run SweepInterval after the
// run ends, from the oldest. The held lane's run makes the held proxies'
// searches, stops at its walk time after 8 of them, and its post carries the
// cursor in the next run's args, which resumes after it and walks the last 2.
// On the single walk (25a774caa) startup scheduled one task, and its first run
// spent its walk time on 8 held proxies' searches and reached neither exit.
func TestUniqueExitLanesRunAsTheirOwnTasksBehindHeldProxies(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		controller.SetStConfig(&controller.StConfig{Enabled: false})
		defer controller.SetStConfig(nil)
		controller.SetVerifySettings(model.DefaultVerifySettings())
		defer controller.SetVerifySettings(nil)
		restores := []func(){
			model.Testing_SetProxyClientCreatesPerMinute(0, 0),
			model.Testing_SetUniqueExitKeySecret(bytes.Repeat([]byte{5}, 32)),
			model.Testing_SetUniqueExitSlotLike(func(ctx context.Context, clientIds []server.Id, settings *model.UniqueExitSettings) map[server.Id]bool {
				return map[server.Id]bool{}
			}),
		}
		defer func() {
			for i := len(restores) - 1; 0 <= i; i -= 1 {
				restores[i]()
			}
			model.Testing_ClearNetworkClientLimitCache()
		}()
		source := newUniqueExitLaneSource()
		defer source.install()()
		settings := model.GetUniqueExitSettings()

		proNetwork := func() (server.Id, *session.ClientSession) {
			networkId := server.NewId()
			userId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("upelanes%s", strings.ReplaceAll(networkId.String(), "-", "")), userId)
			userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
				NetworkId: networkId,
				UserId:    userId,
			})
			now := server.NowUtc()
			server.Tx(ctx, func(tx server.PgTx) {
				server.Raise(model.AddProTransferBalanceInTx(tx, ctx, networkId, model.ByteCount(1024*1024), now, now.Add(24*time.Hour)))
			})
			return networkId, userSession
		}
		// one provider per address, each probed twice with it
		providers := func(addresses ...string) []server.Id {
			now := server.NowUtc()
			providerIds := []server.Id{}
			for _, address := range addresses {
				providerId := server.NewId()
				model.SetProviderEgressLocation(ctx, &model.ProviderEgressLocation{
					ClientId:    providerId,
					LocationId:  server.NewId(),
					CountryCode: "us",
					ObservedAt:  now,
				})
				for i := range 2 {
					model.SetProviderEgressKey(ctx, providerId, netip.MustParseAddr(address), now.Add(time.Duration(i-2)*time.Minute))
				}
				providerIds = append(providerIds, providerId)
			}
			return providerIds
		}
		createProxy := func(userSession *session.ClientSession) server.Id {
			result, err := model.AuthNetworkClient(
				&model.AuthNetworkClientArgs{
					Description: "unique exit lanes",
					DeviceSpec:  "unique exit lanes",
					ProxyConfig: &model.ProxyConfig{
						UniqueExit: true,
						InitialDeviceState: &model.ExtendedProxyDeviceState{
							ProxyDeviceState: model.ProxyDeviceState{
								Location: &sdk.ConnectLocation{
									ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true},
								},
							},
						},
					},
				},
				userSession,
			)
			if err != nil || result == nil || result.Error != nil || result.ClientId == nil {
				t.Fatalf("create a unique-exit proxy: %v %+v", err, result)
			}
			return *result.ClientId
		}

		// 10 auto proxies lose their exits with no supply left and are held,
		// six minutes ago: each one's wait is over. They are the oldest in the
		// walk
		heldNetworkId, heldSession := proNetwork()
		heldProviderIds := providers(
			"203.0.113.11", "203.0.113.12", "203.0.113.13", "203.0.113.14", "203.0.113.15",
			"203.0.113.16", "203.0.113.17", "203.0.113.18", "203.0.113.19", "203.0.113.20",
		)
		source.setProviders(heldNetworkId, heldProviderIds)
		heldProxyIds := []server.Id{}
		for range len(heldProviderIds) {
			heldProxyIds = append(heldProxyIds, createProxy(heldSession))
		}
		excludedClientIds := map[server.Id]bool{}
		for _, providerId := range heldProviderIds {
			excludedClientIds[providerId] = true
		}
		source.setSignals(map[server.Id]bool{}, excludedClientIds)
		source.setProviders(heldNetworkId, nil)
		heldAt := server.NowUtc().Add(-6 * time.Minute)
		if held := model.SweepProxyExits(ctx, heldAt, settings, nil); held.HeldCount != len(heldProxyIds) {
			t.Fatalf("held %d of %d proxies", held.HeldCount, len(heldProxyIds))
		}
		heldAssignments := []*uniqueExitLaneAssignment{}
		for _, proxyId := range heldProxyIds {
			heldAssignments = append(heldAssignments, loadUniqueExitLaneAssignment(ctx, proxyId))
		}
		// the held exits in the walk's order, ties broken by the assignment id
		heldWalk := slices.Clone(heldAssignments)
		slices.SortFunc(heldWalk, func(a *uniqueExitLaneAssignment, b *uniqueExitLaneAssignment) int {
			if c := a.assignedAt.Compare(b.assignedAt); c != 0 {
				return c
			}
			return bytes.Compare(a.assignmentId.Bytes(), b.assignmentId.Bytes())
		})

		// behind them, an auto exit whose provider gets a bad verdict and one
		// whose provider goes offline
		failedNetworkId, failedSession := proNetwork()
		source.setProviders(failedNetworkId, providers("198.51.100.21", "198.51.100.22"))
		failedProxyId := createProxy(failedSession)
		failedFirst := loadUniqueExitLaneAssignment(ctx, failedProxyId)
		offlineNetworkId, offlineSession := proNetwork()
		source.setProviders(offlineNetworkId, providers("198.51.100.31", "198.51.100.32"))
		offlineProxyId := createProxy(offlineSession)
		offlineFirst := loadUniqueExitLaneAssignment(ctx, offlineProxyId)
		excludedClientIds[failedFirst.providerClientId] = true
		source.setSignals(map[server.Id]bool{offlineFirst.providerClientId: true}, excludedClientIds)
		source.setDrawCost(time.Minute)

		// startup, as the production taskworker starts; only the lanes run
		// below
		healthName := task.NewTaskTarget(work.SweepProxyExits).TargetFunctionName()
		heldName := task.NewTaskTarget(work.RetryHeldProxyExits).TargetFunctionName()
		laneNames := []string{healthName, heldName}
		server.Raise(initTaskScheduleForProfile(ctx, WorkloadProfileProduction))
		laneTasks := func(name string) []*task.Task {
			tasks := []*task.Task{}
			for _, pending := range task.GetTasks(ctx, task.ListPendingTasks(ctx)...) {
				if pending.FunctionName == name {
					tasks = append(tasks, pending)
				}
			}
			return tasks
		}
		runOnceKeys := map[string]bool{}
		for _, name := range laneNames {
			lane := laneTasks(name)
			if len(lane) != 1 {
				t.Errorf("startup scheduled %d tasks of %s, want 1", len(lane), name)
				continue
			}
			runOnceKeys[lane[0].RunOnceKey] = true
			if time.Duration(lane[0].RunMaxTimeSeconds)*time.Second != settings.SweepMaxTime {
				t.Errorf("%s is bounded by %ds, want %s", name, lane[0].RunMaxTimeSeconds, settings.SweepMaxTime)
			}
		}
		if len(runOnceKeys) != len(laneNames) {
			t.Errorf("the lanes run under %d run-once keys, want one each: %v", len(runOnceKeys), runOnceKeys)
		}

		worker, err := InitTaskWorkerForProfile(ctx, nil, WorkloadProfileProduction)
		server.Raise(err)
		defer worker.Close()
		// one run of a lane through the production worker, the other lane an
		// hour out; returns the run's bounds
		runLane := func(name string) (before time.Time, after time.Time) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM pending_task WHERE NOT (function_name = ANY($1))`, laneNames))
				server.RaisePgResult(tx.Exec(ctx, `UPDATE pending_task SET run_at = $2 WHERE function_name <> $1`, name, server.NowUtc().Add(time.Hour)))
				// cross the queue's eligibility block explicitly, with no sleep
				server.RaisePgResult(tx.Exec(ctx, `UPDATE pending_task SET run_at = $2 WHERE function_name = $1`, name, time.Unix(1, 0).UTC()))
			}, server.TxReadCommitted, server.OptNoRetry())
			before = server.NowUtc()
			finished, rescheduled, postRescheduled, err := worker.EvalTasks(len(laneNames))
			after = server.NowUtc()
			if err != nil || len(finished) != 1 || len(rescheduled) != 0 || len(postRescheduled) != 0 {
				t.Fatalf("one run of %s: finished %d, rescheduled %d, post rescheduled %d, err %v", name, len(finished), len(rescheduled), len(postRescheduled), err)
			}
			return
		}
		// the run its post scheduled, with the cursor it carries
		successor := func(name string, before time.Time, after time.Time) *model.ProxyExitSweepCursor {
			lane := laneTasks(name)
			if len(lane) != 1 {
				t.Fatalf("%s left %d tasks, want its next run", name, len(lane))
			}
			if lane[0].RunAt.Before(before.Add(settings.SweepInterval)) || after.Add(settings.SweepInterval).Before(lane[0].RunAt) {
				t.Errorf("%s runs next at %s, want SweepInterval after the run ended, within [%s, %s]", name, lane[0].RunAt, before.Add(settings.SweepInterval), after.Add(settings.SweepInterval))
			}
			var args struct {
				Cursor *model.ProxyExitSweepCursor `json:"cursor"`
			}
			server.Raise(json.Unmarshal([]byte(lane[0].ArgsJson), &args))
			return args.Cursor
		}

		// the health pass: one run reaches both exits behind the held proxies
		// and searches for none of them
		heldDrawsBefore := source.drawsOf(heldNetworkId)
		before, after := runLane(healthName)
		if draws := source.drawsOf(heldNetworkId) - heldDrawsBefore; draws != 0 {
			t.Errorf("the health pass searched for held proxies %d times", draws)
		}
		failedNow := loadUniqueExitLaneAssignment(ctx, failedProxyId)
		if failedNow == nil || failedNow.assignmentId == failedFirst.assignmentId || failedNow.providerClientId == failedFirst.providerClientId {
			t.Errorf("the exit with a bad verdict was not moved by the health pass's first run")
		}
		offlineNow := loadUniqueExitLaneAssignment(ctx, offlineProxyId)
		if offlineNow == nil || offlineNow.assignmentId != offlineFirst.assignmentId || offlineNow.failingReason != model.ProxyExitReasonOffline {
			t.Errorf("the offline exit was not marked by the health pass's first run: %s", offlineNow)
		}
		for i, proxyId := range heldProxyIds {
			heldNow := loadUniqueExitLaneAssignment(ctx, proxyId)
			if heldNow == nil || heldNow.assignmentId != heldAssignments[i].assignmentId || heldNow.state != heldAssignments[i].state {
				t.Errorf("the health pass changed held proxy %d: %s", i, heldNow)
			}
		}
		if cursor := successor(healthName, before, after); cursor != nil {
			t.Errorf("the health pass's next run resumes at %+v, want the oldest: one run walks every pending and active exit", cursor)
		}

		if len(laneTasks(heldName)) != 1 {
			t.Fatalf("no held lane is scheduled: the held proxies are never searched for again")
		}
		// the held lane: the held proxies' searches, a minute each, end its
		// first run at its walk time after 8, and the next run resumes after
		// the last one walked
		failedDrawsBefore := source.drawsOf(failedNetworkId)
		before, after = runLane(heldName)
		if draws := source.drawsOf(heldNetworkId) - heldDrawsBefore; draws != 8 {
			t.Errorf("the held lane's first run searched %d times, want 8 in its walk time", draws)
		}
		cursor := successor(heldName, before, after)
		eighth := heldWalk[7]
		if cursor == nil || cursor.AssignmentId != eighth.assignmentId || !cursor.AssignedAt.Equal(eighth.assignedAt) {
			t.Fatalf("the held lane's next run resumes at %+v, want after the eighth held proxy %s", cursor, eighth.assignmentId)
		}
		before, after = runLane(heldName)
		if draws := source.drawsOf(heldNetworkId) - heldDrawsBefore; draws != len(heldProxyIds) {
			t.Errorf("the held lane searched %d times in two runs, want each of the %d held proxies once", draws, len(heldProxyIds))
		}
		if cursor := successor(heldName, before, after); cursor != nil {
			t.Errorf("the held lane's third run resumes at %+v, want the oldest held exit", cursor)
		}
		if draws := source.drawsOf(failedNetworkId) - failedDrawsBefore; draws != 0 {
			t.Errorf("the held lane searched for a proxy that is not held %d times", draws)
		}
		for i, proxyId := range heldProxyIds {
			if state := model.GetProxyExits(ctx, []server.Id{proxyId})[proxyId].State; state != model.ProxyExitStateNoSupply {
				t.Errorf("held proxy %d reads %s, want %s", i, state, model.ProxyExitStateNoSupply)
			}
		}
	})
}
