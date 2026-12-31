// Which URL turns carry a provider's full test: a real download and the app's
// speed test, both after the turn's web check is decided. A turn that carries
// one adds no tunnel, contract or key of its own.
//
// The schedule reaches its cadence in stages (ProviderFullTestSettings.Stages).
// A stage covers the providers on offer, as the last score export published
// them, or every provider the URL probe admits. A provider is due while there
// is still room within the stage's cadence for every try it has (dueAge). The
// claim takes at most a minute's share of the stage, and a day carries at most
// a day's share of downloads, so an outage or a roll catches up at that pace,
// never in a wave.
//
// The URL lane's census advances the schedule every few minutes
// (AdvanceProviderFullTestPlan): it goes to the next stage once the stage has
// lasted long enough with nearly every provider tested in time, and it stops
// asking while the web checks fall behind, too many downloads fail, or the
// day's share is used. A provider that is overdue or was never tested keeps
// its place: nothing here decides who is offered.
//
// Every key is in Redis under one hash tag. The results themselves are in
// provider_egress_health_history. Losing the keys starts the schedule at its
// first stage and asks every provider once more, at the same limits. Without a
// current plan no turn is asked.
package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// One step of the schedule.
type ProviderFullTestStage struct {
	Name string
	// every provider the URL probe admits, not only those on offer
	All bool
	// every provider of the stage is tested once in this time
	Cadence time.Duration
	// the least time the stage runs before the next one, without its stops
	MinDuration time.Duration
}

type ProviderFullTestSettings struct {
	Stages []ProviderFullTestStage
	// the share of the stage's providers tested within its cadence, and since
	// its pass began, that lets the next stage begin
	AdvanceShare float64
	// no stage begins in one of these times. They are only for the schedule's
	// first way through its stages: in its last one the traffic no longer
	// grows. A hold that is over does nothing and can be removed
	Holds []ProviderFullTestHold
	// a provider asked this recently is not asked again: its turn may still
	// run, or its result may still be on the way
	RetryAge time.Duration
	// asked turns in a row without a figure, whatever the reason, that count as
	// the provider's full test. It bounds the turns of a provider that never
	// brings one, which would else take the minute's share from the others
	MaxTryCount int
	// the turns asked in a minute, as a multiple of the stage's even rate.
	// It leaves room for every try of a provider, and for the turns whose web
	// check fails, which carry nothing
	MinuteMultiple float64
	// the downloads of a day, as a multiple of the stage's even rate
	DayMultiple float64
	// the schedule is advanced at most this often
	AdvanceInterval time.Duration
	// a plan not renewed for this long asks no turn
	PlanTtl time.Duration
	// a stop lasts at least this long
	StopDuration time.Duration
	// stop above this share of overdue web checks
	MaxOverdueShare float64
	// stop above this share of failed downloads in the last half hour, once
	// that many ended
	MaxFailedShare   float64
	MinFailedSamples int
	// the age a full test may have, which the status reports the share of
	TargetAge time.Duration
	// a test older than this is forgotten
	Retention time.Duration
	// the members one Redis command reads or writes of the schedule's sets
	PageCount int
	// one Redis call of a claim or a result
	RedisTimeout time.Duration
}

type ProviderFullTestHold struct {
	From  time.Time
	Until time.Time
}

func DefaultProviderFullTestSettings() *ProviderFullTestSettings {
	return &ProviderFullTestSettings{
		Stages: []ProviderFullTestStage{
			// its first pass runs at up to MinuteMultiple times its even rate,
			// which is the next stage's: one between them would show nothing
			// this one did not
			{Name: "offer_24h", Cadence: 24 * time.Hour, MinDuration: 24 * time.Hour},
			{Name: "offer_8h", Cadence: 8 * time.Hour, MinDuration: 24 * time.Hour},
			{Name: "all_8h", All: true, Cadence: 8 * time.Hour},
		},
		AdvanceShare: 0.95,
		Holds: []ProviderFullTestHold{
			// an epoch closes
			{From: time.Date(2026, 12, 31, 22, 0, 0, 0, time.UTC), Until: time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)},
		},
		RetryAge:         20 * time.Minute,
		MaxTryCount:      3,
		MinuteMultiple:   3,
		DayMultiple:      1.25,
		AdvanceInterval:  5 * time.Minute,
		PlanTtl:          20 * time.Minute,
		StopDuration:     30 * time.Minute,
		MaxOverdueShare:  0.03,
		MaxFailedShare:   0.4,
		MinFailedSamples: 200,
		TargetAge:        8 * time.Hour,
		Retention:        7 * 24 * time.Hour,
		PageCount:        5000,
		RedisTimeout:     250 * time.Millisecond,
	}
}

// Why the schedule asks no turn. "" while it asks.
const (
	ProviderFullTestStopNone = ""
	// no complete score export has published the offer
	ProviderFullTestStopOffer    = "offer"
	ProviderFullTestStopOverdue  = "overdue"
	ProviderFullTestStopFailures = "failures"
	ProviderFullTestStopDay      = "day_limit"
)

var ProviderFullTestStops = []string{
	ProviderFullTestStopOffer,
	ProviderFullTestStopOverdue,
	ProviderFullTestStopFailures,
	ProviderFullTestStopDay,
}

const (
	providerFullTestOfferKey = "{provider_full_test}offer"
	// the next offer while it is written
	providerFullTestOfferNextKey = "{provider_full_test}offer_next"
	// client id by the unix second of its last full test, and of the last
	// turn asked to carry one
	providerFullTestTestedKey = "{provider_full_test}tested"
	providerFullTestAskedKey  = "{provider_full_test}asked"
	// client id by the unix second of its last figure
	providerFullTestFigureKey = "{provider_full_test}figure"
	// what a claim reads, with a ttl
	providerFullTestPlanKey = "{provider_full_test}plan"
	// ProviderFullTestStatus, the schedule's durable state
	providerFullTestStatusKey = "{provider_full_test}status"

	providerFullTestOfferReadyMember = "ready:v1"
	providerFullTestOutcomeBucket    = 10 * time.Minute
	providerFullTestOutcomeBuckets   = 3
)

func providerFullTestTriesKey(clientId server.Id) string {
	return fmt.Sprintf("{provider_full_test}tries:%s", clientId)
}

func providerFullTestMinuteKey(now time.Time) string {
	return fmt.Sprintf("{provider_full_test}minute:%d", now.Unix()/60)
}

func providerFullTestDayKey(now time.Time) string {
	return "{provider_full_test}day:" + now.UTC().Format(time.DateOnly)
}

func providerFullTestOutcomeKey(at time.Time) string {
	return fmt.Sprintf("{provider_full_test}outcomes:%d", at.Unix()/int64(providerFullTestOutcomeBucket/time.Second))
}

// The schedule as of UpdateTime, for its next advance and for the metrics.
type ProviderFullTestStatus struct {
	Stage          int       `json:"stage"`
	StageName      string    `json:"stage_name"`
	StageStartTime time.Time `json:"stage_start_time"`
	// since when the stage tests its providers without a fault, and how long
	// it ran and was stopped for overdue web checks since then, up to
	// UpdateTime
	PassStartTime   time.Time     `json:"pass_start_time"`
	RunDuration     time.Duration `json:"run_duration"`
	OverdueDuration time.Duration `json:"overdue_duration"`
	Stop            string        `json:"stop"`
	StopUntil       time.Time     `json:"stop_until"`
	UpdateTime      time.Time     `json:"update_time"`
	// the stage's providers, and of those the ones tested since the pass
	// began, within the stage's cadence, within TargetAge, and never
	ProviderCount    int `json:"provider_count"`
	WithinPass       int `json:"within_pass"`
	WithinCadence    int `json:"within_cadence"`
	WithinTargetAge  int `json:"within_target_age"`
	NeverTestedCount int `json:"never_tested_count"`
	// the ones with a figure within TargetAge. The others tested within it had
	// only turns without one
	FigureWithinTargetAge int `json:"figure_within_target_age"`
	// the age of the oldest last test among them
	OldestTestAge time.Duration `json:"oldest_test_age"`
	// downloads since the UTC day began, and the most it may take
	DayCount int64 `json:"day_count"`
	DayLimit int64 `json:"day_limit"`
}

// Marks the claimed turns that carry a full test. Runs after the claim
// commits; a failure leaves the turns without one.
//
// In one step for the batch: the providers of the plan that are due and were
// not asked lately, in the claim's order, up to what is left of the minute
// and the day.
func markProviderUrlProbeFullTestTurns(ctx context.Context, now time.Time, providers []ProviderUrlProbeDue, settings *ProviderFullTestSettings) {
	if len(providers) == 0 {
		return
	}
	args := []any{now.Unix(), int64(settings.RetryAge / time.Second)}
	for _, provider := range providers {
		args = append(args, provider.ClientId.String())
	}
	asked := map[string]bool{}
	redisCtx, cancel := context.WithTimeout(ctx, settings.RedisTimeout)
	defer cancel()
	err := server.RedisWithDeadline(redisCtx, func(r server.RedisClient) error {
		clientIds, err := r.Eval(redisCtx, providerFullTestAskScript, []string{
			providerFullTestPlanKey,
			providerFullTestTestedKey,
			providerFullTestAskedKey,
			providerFullTestOfferKey,
			providerFullTestMinuteKey(now),
			providerFullTestDayKey(now),
		}, args...).StringSlice()
		if err != nil {
			return err
		}
		for _, clientId := range clientIds {
			asked[clientId] = true
		}
		return nil
	})
	if err != nil {
		glog.Warningf("[egress]full test turns were not marked for %d claimed providers: %s\n", len(providers), err)
		return
	}
	for i := range providers {
		providers[i].FullTest = asked[providers[i].ClientId.String()]
	}
}

const providerFullTestAskScript = `
local plan = redis.call('HMGET', KEYS[1], 'due_seconds', 'offer_only', 'minute_limit', 'day_limit')
if not plan[1] then return {} end
local now, retry = tonumber(ARGV[1]), tonumber(ARGV[2])
local due = tonumber(plan[1])
local left = math.min(
	tonumber(plan[3]) - tonumber(redis.call('GET', KEYS[5]) or '0'),
	tonumber(plan[4]) - tonumber(redis.call('GET', KEYS[6]) or '0'))
local asked = {}
for i = 3, #ARGV do
	if left <= #asked then break end
	local id = ARGV[i]
	local testedAt, askedAt = redis.call('ZSCORE', KEYS[2], id), redis.call('ZSCORE', KEYS[3], id)
	if (not testedAt or tonumber(testedAt) <= now - due)
		and (not askedAt or tonumber(askedAt) <= now - retry)
		and (plan[2] == '0' or redis.call('SISMEMBER', KEYS[4], id) == 1) then
		asked[#asked + 1] = id
	end
end
if 0 < #asked then
	redis.call('INCRBY', KEYS[5], #asked)
	redis.call('EXPIRE', KEYS[5], 300)
	for _, id in ipairs(asked) do redis.call('ZADD', KEYS[3], now, id) end
end
return asked
`

// What an asked turn told about the provider's full test.
type providerFullTestResult string

const (
	providerFullTestMeasured providerFullTestResult = "measured"
	// the provider did not carry the download
	providerFullTestFailed providerFullTestResult = "failed"
	// the web check failed, so the full test was not tried
	providerFullTestNoWebCheck providerFullTestResult = "no_web_check"
	// the download was refused by its site or ended without a figure through no
	// proven fault of the provider
	providerFullTestNoFigure providerFullTestResult = "no_figure"
)

// Counts one result at measuredAt. A figure is the provider's full test. A
// turn without one is asked again, and the last of MaxTryCount such turns in a
// row is the full test: the provider has nothing to measure now. A web check
// that failed counts only for a turn that was asked.
func recordProviderFullTest(ctx context.Context, clientId server.Id, measuredAt time.Time, result providerFullTestResult, settings *ProviderFullTestSettings) error {
	redisCtx, cancel := context.WithTimeout(ctx, settings.RedisTimeout)
	defer cancel()
	return server.RedisWithDeadline(redisCtx, func(r server.RedisClient) error {
		return r.Eval(redisCtx, providerFullTestRecordScript, []string{
			providerFullTestTestedKey,
			providerFullTestAskedKey,
			providerFullTestTriesKey(clientId),
			providerFullTestOutcomeKey(measuredAt),
			providerFullTestDayKey(measuredAt),
			providerFullTestFigureKey,
		}, measuredAt.Unix(), clientId.String(), string(result), settings.MaxTryCount, int64(settings.RetryAge/time.Second)).Err()
	})
}

const providerFullTestRecordScript = `
local at, id, result = tonumber(ARGV[1]), ARGV[2], ARGV[3]
local function keepLast(key)
	local last = redis.call('ZSCORE', key, id)
	if not last or tonumber(last) < at then redis.call('ZADD', key, at, id) end
end
if result == 'no_web_check' then
	local askedAt = redis.call('ZSCORE', KEYS[2], id)
	if not askedAt or tonumber(askedAt) <= at - tonumber(ARGV[5]) then return 0 end
elseif result ~= 'no_figure' then
	redis.call('HINCRBY', KEYS[4], result, 1)
	redis.call('EXPIRE', KEYS[4], 7200)
	redis.call('INCR', KEYS[5])
	redis.call('EXPIRE', KEYS[5], 172800)
end
if result == 'measured' then
	keepLast(KEYS[6])
else
	local tries = redis.call('INCR', KEYS[3])
	redis.call('EXPIRE', KEYS[3], 86400)
	if tries < tonumber(ARGV[4]) then return 0 end
end
redis.call('DEL', KEYS[3])
keepLast(KEYS[1])
return 1
`

// Replaces the providers on offer with those of a complete score export, for
// the export's ttl. The new ones are written in pages beside the old ones,
// which a claim reads until all are there.
func publishProviderFullTestOffer(ctx context.Context, clientIds []server.Id, ttl time.Duration, settings *ProviderFullTestSettings) (returnErr error) {
	members := make([]any, 0, len(clientIds)+1)
	members = append(members, providerFullTestOfferReadyMember)
	for _, clientId := range clientIds {
		members = append(members, clientId.String())
	}
	server.Redis(ctx, func(r server.RedisClient) {
		returnErr = func() error {
			// left by a writer that ended early
			if err := r.Unlink(ctx, providerFullTestOfferNextKey).Err(); err != nil {
				return err
			}
			for page := range slices.Chunk(members, settings.PageCount) {
				if err := r.SAdd(ctx, providerFullTestOfferNextKey, page...).Err(); err != nil {
					return err
				}
				if err := r.Expire(ctx, providerFullTestOfferNextKey, ttl).Err(); err != nil {
					return err
				}
			}
			_, err := r.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				// a rename over a key frees it at once, an unlink in the background
				pipe.Unlink(ctx, providerFullTestOfferKey)
				pipe.Rename(ctx, providerFullTestOfferNextKey, providerFullTestOfferKey)
				return nil
			})
			return err
		}()
	})
	return
}

// The schedule as it was last advanced, false when it never was.
func GetProviderFullTestStatus(ctx context.Context) (status ProviderFullTestStatus, ok bool, returnErr error) {
	server.Redis(ctx, func(r server.RedisClient) {
		statusJson, err := r.Get(ctx, providerFullTestStatusKey).Bytes()
		if errors.Is(err, redis.Nil) {
			return
		}
		if err != nil {
			returnErr = err
			return
		}
		returnErr = json.Unmarshal(statusJson, &status)
		ok = returnErr == nil
	})
	return
}

// Advances the schedule from the URL lane's census, at most once in
// AdvanceInterval, and renews the plan the claims read.
func AdvanceProviderFullTestPlan(ctx context.Context, now time.Time, fleet ProviderUrlProbeFleet) error {
	return advanceProviderFullTestPlan(ctx, now.UTC(), fleet, DefaultProviderFullTestSettings())
}

func advanceProviderFullTestPlan(ctx context.Context, now time.Time, fleet ProviderUrlProbeFleet, settings *ProviderFullTestSettings) error {
	status, ok, err := GetProviderFullTestStatus(ctx)
	if err != nil {
		return err
	}
	if !ok {
		status = ProviderFullTestStatus{UpdateTime: now}
		status.startStage(0, now)
	} else if now.Sub(status.UpdateTime) < settings.AdvanceInterval {
		return nil
	}
	status.Stage = max(0, min(status.Stage, len(settings.Stages)-1))

	inputs, err := readProviderFullTestInputs(ctx, now, settings)
	if err != nil {
		return err
	}
	inputs.overdueShare = float64(fleet.Overdue) / float64(max(1, fleet.Eligible))
	if settings.Stages[status.Stage].All || settings.nextStageAll(status.Stage) {
		inputs.allClientIds = getProviderUrlProbeEligibleClientIds(ctx)
	}
	status = nextProviderFullTestStatus(status, now, inputs, settings)
	return writeProviderFullTestPlan(ctx, now, status, settings)
}

// The age of the last full test from which a provider is asked again. Its
// turns are a renewal spacing apart, so all MaxTryCount tries of it end within
// the cadence.
func (self *ProviderFullTestSettings) dueAge(stage ProviderFullTestStage) time.Duration {
	return stage.Cadence - time.Duration(self.MaxTryCount)*ProviderUrlProbeRenewalSpacing
}

func (self *ProviderFullTestSettings) nextStageAll(stage int) bool {
	return stage+1 < len(self.Stages) && self.Stages[stage+1].All
}

// What one advance reads.
type providerFullTestInputs struct {
	// the last full test of each client
	clientIdTestTimes map[server.Id]time.Time
	// the last figure of each client
	clientIdFigureTimes map[server.Id]time.Time
	offerClientIds      []server.Id
	offerReady          bool
	allClientIds        []server.Id
	overdueShare        float64
	measuredCount       int
	failedCount         int
	dayCount            int64
}

func (self *providerFullTestInputs) stageClientIds(stage ProviderFullTestStage) []server.Id {
	if stage.All {
		return self.allClientIds
	}
	return self.offerClientIds
}

// Reads a set of client ids by unix time into clientIdTimes, in pages, and
// counts the entries that cannot be read.
func scanProviderFullTestTimes(ctx context.Context, r server.RedisClient, key string, clientIdTimes map[server.Id]time.Time, settings *ProviderFullTestSettings) (malformedCount int, returnErr error) {
	for cursor := uint64(0); ; {
		// each member and its score
		page, nextCursor, err := r.ZScan(ctx, key, cursor, "", int64(settings.PageCount)).Result()
		if err != nil {
			return 0, err
		}
		for i := 0; i+1 < len(page); i += 2 {
			clientId, err := server.ParseId(page[i])
			if err != nil {
				malformedCount += 1
				continue
			}
			unixSeconds, err := strconv.ParseFloat(page[i+1], 64)
			if err != nil {
				malformedCount += 1
				continue
			}
			clientIdTimes[clientId] = time.Unix(int64(unixSeconds), 0).UTC()
		}
		if nextCursor == 0 {
			return
		}
		cursor = nextCursor
	}
}

func readProviderFullTestInputs(ctx context.Context, now time.Time, settings *ProviderFullTestSettings) (inputs *providerFullTestInputs, returnErr error) {
	inputs = &providerFullTestInputs{
		clientIdTestTimes:   map[server.Id]time.Time{},
		clientIdFigureTimes: map[server.Id]time.Time{},
	}
	server.Redis(ctx, func(r server.RedisClient) {
		returnErr = func() error {
			expired := strconv.FormatInt(now.Add(-settings.Retention).Unix(), 10)
			for _, key := range []string{providerFullTestTestedKey, providerFullTestAskedKey, providerFullTestFigureKey} {
				if err := r.ZRemRangeByScore(ctx, key, "-inf", expired).Err(); err != nil {
					return err
				}
			}
			for _, last := range []struct {
				key           string
				clientIdTimes map[server.Id]time.Time
			}{
				{providerFullTestTestedKey, inputs.clientIdTestTimes},
				{providerFullTestFigureKey, inputs.clientIdFigureTimes},
			} {
				if malformedCount, err := scanProviderFullTestTimes(ctx, r, last.key, last.clientIdTimes, settings); err != nil {
					return err
				} else if 0 < malformedCount {
					return fmt.Errorf("%d entries of %s cannot be read", malformedCount, last.key)
				}
			}
			// a scan may return a member twice
			offerClientIds := map[server.Id]bool{}
			for cursor := uint64(0); ; {
				page, nextCursor, err := r.SScan(ctx, providerFullTestOfferKey, cursor, "", int64(settings.PageCount)).Result()
				if err != nil {
					return err
				}
				for _, member := range page {
					if member == providerFullTestOfferReadyMember {
						inputs.offerReady = true
						continue
					}
					clientId, err := server.ParseId(member)
					if err != nil {
						return err
					}
					offerClientIds[clientId] = true
				}
				if nextCursor == 0 {
					break
				}
				cursor = nextCursor
			}
			inputs.offerClientIds = slices.Collect(maps.Keys(offerClientIds))
			for i := range providerFullTestOutcomeBuckets {
				outcomes, err := r.HGetAll(ctx, providerFullTestOutcomeKey(now.Add(-time.Duration(i)*providerFullTestOutcomeBucket))).Result()
				if err != nil {
					return err
				}
				measured, _ := strconv.Atoi(outcomes[string(providerFullTestMeasured)])
				failed, _ := strconv.Atoi(outcomes[string(providerFullTestFailed)])
				inputs.measuredCount += measured
				inputs.failedCount += failed
			}
			dayCount, err := r.Get(ctx, providerFullTestDayKey(now)).Int64()
			if err != nil && !errors.Is(err, redis.Nil) {
				return err
			}
			inputs.dayCount = dayCount
			return nil
		}()
	})
	return
}

func getProviderUrlProbeEligibleClientIds(ctx context.Context) (clientIds []server.Id) {
	server.Db(ctx, func(conn server.PgConn) {
		clientIds = []server.Id{}
		rows, err := conn.Query(ctx, `SELECT client_id FROM provider_egress_probe_cycle WHERE eligible`)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var clientId server.Id
				server.Raise(rows.Scan(&clientId))
				clientIds = append(clientIds, clientId)
			}
		})
	})
	return
}

func (self *ProviderFullTestStatus) startStage(stage int, now time.Time) {
	self.Stage = stage
	self.StageStartTime = now
	self.startPass(now)
}

func (self *ProviderFullTestStatus) startPass(now time.Time) {
	self.PassStartTime = now
	self.RunDuration, self.OverdueDuration = 0, 0
}

// The next status: a stop while a reason holds, and for StopDuration after;
// otherwise the next stage once this one may end.
//
// A stage ends after a full pass: its providers were tested since the pass
// began, and it ran at least MinDuration. A stop for web checks that fall
// behind, or for a day's used share, stops that time and no more, since both
// come and go whatever the tests do. A stage that overdue web checks stopped
// for longer than it ran does not end: then the tests don't fit beside them,
// whatever holds them up. Failed downloads and a missing offer are faults, and
// start the pass over.
func nextProviderFullTestStatus(status ProviderFullTestStatus, now time.Time, inputs *providerFullTestInputs, settings *ProviderFullTestSettings) ProviderFullTestStatus {
	// up to now the last status held
	elapsed := max(0, now.Sub(status.UpdateTime))
	switch status.Stop {
	case ProviderFullTestStopNone:
		// a plan nobody renewed asked for nothing after PlanTtl
		status.RunDuration += min(elapsed, settings.PlanTtl)
	case ProviderFullTestStopOverdue:
		status.OverdueDuration += elapsed
	}
	status.UpdateTime = now
	status.DayCount = inputs.dayCount
	status.count(now, inputs, settings)

	if reason, until := providerFullTestStop(status, now, inputs, settings); reason != ProviderFullTestStopNone {
		status.Stop = reason
		status.StopUntil = until
	} else if !now.Before(status.StopUntil) {
		status.Stop = ProviderFullTestStopNone
		status.StopUntil = time.Time{}
	}
	if status.Stop != ProviderFullTestStopNone {
		if status.Stop == ProviderFullTestStopFailures || status.Stop == ProviderFullTestStopOffer {
			status.startPass(now)
			status.count(now, inputs, settings)
		}
		return status
	}

	stage := settings.Stages[status.Stage]
	held := false
	for _, hold := range settings.Holds {
		held = held || !now.Before(hold.From) && now.Before(hold.Until)
	}
	if status.Stage+1 < len(settings.Stages) &&
		!held &&
		stage.MinDuration <= status.RunDuration &&
		status.OverdueDuration <= status.RunDuration &&
		0 < status.ProviderCount &&
		settings.AdvanceShare*float64(status.ProviderCount) <= float64(min(status.WithinPass, status.WithinCadence)) {
		status.startStage(status.Stage+1, now)
		status.count(now, inputs, settings)
	}
	return status
}

// Counts the stage's providers by the age of their last full test.
func (self *ProviderFullTestStatus) count(now time.Time, inputs *providerFullTestInputs, settings *ProviderFullTestSettings) {
	stage := settings.Stages[self.Stage]
	clientIds := inputs.stageClientIds(stage)
	self.StageName = stage.Name
	self.ProviderCount = len(clientIds)
	self.WithinPass, self.WithinCadence, self.WithinTargetAge, self.NeverTestedCount, self.FigureWithinTargetAge, self.OldestTestAge = 0, 0, 0, 0, 0, 0
	for _, clientId := range clientIds {
		if figureTime, ok := inputs.clientIdFigureTimes[clientId]; ok && now.Sub(figureTime) <= settings.TargetAge {
			self.FigureWithinTargetAge += 1
		}
		testTime, ok := inputs.clientIdTestTimes[clientId]
		if !ok {
			self.NeverTestedCount += 1
			continue
		}
		age := max(0, now.Sub(testTime))
		if !testTime.Before(self.PassStartTime) {
			self.WithinPass += 1
		}
		if age <= stage.Cadence {
			self.WithinCadence += 1
		}
		if age <= settings.TargetAge {
			self.WithinTargetAge += 1
		}
		self.OldestTestAge = max(self.OldestTestAge, age)
	}
	self.DayLimit = providerFullTestLimit(self.ProviderCount, stage, 24*time.Hour, settings.DayMultiple)
}

// A multiple of the stage's even rate in a duration.
func providerFullTestLimit(providerCount int, stage ProviderFullTestStage, duration time.Duration, multiple float64) int64 {
	return int64(math.Ceil(multiple * float64(providerCount) * float64(duration) / float64(stage.Cadence)))
}

func providerFullTestStop(status ProviderFullTestStatus, now time.Time, inputs *providerFullTestInputs, settings *ProviderFullTestSettings) (reason string, until time.Time) {
	until = now.Add(settings.StopDuration)
	endedCount := inputs.measuredCount + inputs.failedCount
	switch {
	case !settings.Stages[status.Stage].All && !inputs.offerReady:
		return ProviderFullTestStopOffer, now
	// a fault is named before what only waits
	case settings.MinFailedSamples <= endedCount && settings.MaxFailedShare*float64(endedCount) < float64(inputs.failedCount):
		return ProviderFullTestStopFailures, until
	case settings.MaxOverdueShare < inputs.overdueShare:
		return ProviderFullTestStopOverdue, until
	case 0 < status.DayLimit && status.DayLimit <= status.DayCount:
		return ProviderFullTestStopDay, now.Truncate(24 * time.Hour).Add(24 * time.Hour)
	default:
		return ProviderFullTestStopNone, time.Time{}
	}
}

// Writes the status, and the plan of a schedule that asks; a stopped one has
// no plan.
func writeProviderFullTestPlan(ctx context.Context, now time.Time, status ProviderFullTestStatus, settings *ProviderFullTestSettings) (returnErr error) {
	statusJson, err := json.Marshal(status)
	if err != nil {
		return err
	}
	stage := settings.Stages[status.Stage]
	offerOnly := 1
	if stage.All {
		offerOnly = 0
	}
	server.Redis(ctx, func(r server.RedisClient) {
		_, returnErr = r.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.Set(ctx, providerFullTestStatusKey, statusJson, 0)
			pipe.Del(ctx, providerFullTestPlanKey)
			if status.Stop == ProviderFullTestStopNone {
				pipe.HSet(ctx, providerFullTestPlanKey, map[string]any{
					"due_seconds":  int64(settings.dueAge(stage) / time.Second),
					"offer_only":   offerOnly,
					"minute_limit": providerFullTestLimit(status.ProviderCount, stage, time.Minute, settings.MinuteMultiple),
					"day_limit":    status.DayLimit,
				})
				pipe.Expire(ctx, providerFullTestPlanKey, settings.PlanTtl)
			}
			return nil
		})
	})
	return
}
