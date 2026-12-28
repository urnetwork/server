package model

// The day our copy of a network's files goes after its plan's end, and the mails that tell it (owner decision 1504;
// DESIGN-COMPUTE.md §48.11's "After a plan's end"). network_plan_end.go says since when nothing pays; this file fixes
// the day and tells it, and network_plan_end_delete.go says when the deletion may begin.
//
//	day       the UTC midnight at or after unpaid_time plus 90 days, 30 where the market itself says that the person
//	          ended the plan (GetNetworkDowngradeGraceSettings's two lengths; whatever isn't known is 90). It only ever
//	          moves later. Everything here belongs to one unpaid_time: a plan or credit that pays ends it, and when
//	          nothing pays again the days and the mails start over
//	mails     on the day the plan ended, then 30, 14, 7 and 1 days before (14, 7 and 1 of 30), to the network's Owners
//	          and Billing admins, one lead after the other: the next is written only once every one of them was sent the
//	          last. Each reads the day when it is sent and moves it out where less than its lead is left, so a mail is
//	          never wrong and always gives the whole time it names (LoadNetworkPlanEndNotice)
//	sent      only what the account message outbox says was sent, copied here before it forgets
//	held      while a person can't be told: no address, one that sent our mail back, or a mail that was given up, which
//	          is written again a day later. Also while the content can't be counted, and while a move goes on in either
//	          direction or a payment is on its way (network_payment_under_way.go), which both keep the day MoveDays away:
//	          nobody is asked to pay who did, and a payment that fails after all leaves time for another
//	market    asked again before each mail of a network that has 30 days, the last of them a day before the deletion.
//	          Any other answer than the person's own cancellation, or none by the time the mail is due, makes it 90 days
//	nothing   for a network that has nothing with us but its settings: no mail, and no day shown
//
// Nothing is told or shown as a day while no app can bring a log home (NetworkLogLocalSettings.MoveHome), since the mail
// offers it, and nothing for a network whose log is home, whose leftovers have the downgrade grace's days. sidecar.yml's
// downgrade_grace mode is read before each network: observe counts and fixes days but tells none, warn tells them.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/onboarding"
)

// Errors.
var (
	// Refused: this binary doesn't link the day's tables.
	ErrNetworkPlanEndNoticeUnavailable = errors.New("network plan end: this binary does not link network_plan_end_deletion")
	// A mail that is owed no longer: a plan or credit pays, the log is home, or the day was told already.
	ErrNetworkPlanEndNoticeNotOwed = errors.New("network plan end: the notice is not owed")
	// This process has nothing that counts what a network has with us.
	ErrNetworkPlanEndContentUnavailable = errors.New("network plan end: this process can't count a network's content")
)

// What counts a network's content, which taskworker sets at init (taskworker/downgrade_grace_jobs.go), since model imports
// no taskworker.
type NetworkPlanEndContent func(ctx context.Context, networkId server.Id) (int64, error)

var networkPlanEndContent atomic.Pointer[NetworkPlanEndContent]

func SetNetworkPlanEndContent(content NetworkPlanEndContent) {
	networkPlanEndContent.Store(&content)
}

// Counts through what was set: NetworkPlanEndNoticeDeps.ContentBytes of the hourly pass.
func NetworkPlanEndContentBytes(ctx context.Context, networkId server.Id) (int64, error) {
	content := networkPlanEndContent.Load()
	if content == nil {
		return 0, ErrNetworkPlanEndContentUnavailable
	}
	return (*content)(ctx, networkId)
}

// The account message template of a notice, which controller.StoragePlanEndTemplate renders.
const StoragePlanEndTemplateName = "storage_plan_end"

const planEndDayLength = 24 * time.Hour

type NetworkPlanEndNoticeSettings struct {
	// The days before the day on which it is told again, after the first mail: where the plan ran out, and where the
	// person ended it.
	LeadDays       []int
	ChosenLeadDays []int
	// How long before its lead a mail is written, so that one that goes out within it doesn't move the day.
	NoticeMargin time.Duration
	// After how long a mail that was given up is written again.
	RetryInterval time.Duration
	// How old the count of the content may be when a mail is written, and how often a network with none is looked at.
	LookInterval time.Duration
	// How far off a move, or a payment on its way, keeps the day while it goes on, and how long a device may be silent
	// before its move no longer counts as going on.
	MoveDays      int
	MoveLostAfter time.Duration
	// How long past its day a deletion that never began may still begin. Later, the day is told again, LateDays away, so
	// that opening a brake deletes nothing by a day that people saw pass.
	LateAfter time.Duration
	LateDays  int
	// The networks one page takes, and how long one run may take.
	PageSize int
	MaxTime  time.Duration
}

func DefaultNetworkPlanEndNoticeSettings() *NetworkPlanEndNoticeSettings {
	return &NetworkPlanEndNoticeSettings{
		LeadDays:       []int{30, 14, 7, 1},
		ChosenLeadDays: []int{14, 7, 1},
		NoticeMargin:   planEndDayLength,
		RetryInterval:  planEndDayLength,
		LookInterval:   planEndDayLength,
		MoveDays:       14,
		MoveLostAfter:  DefaultNetworkStorageMoveSettings().LostAfter,
		LateAfter:      14 * planEndDayLength,
		LateDays:       7,
		PageSize:       200,
		MaxTime:        4 * time.Minute,
	}
}

// How long the files stay, in whole days.
func networkPlanEndDays(chosen bool) int {
	settings := GetNetworkDowngradeGraceSettings()
	if chosen {
		return int(settings.ChosenGrace / planEndDayLength)
	}
	return int(settings.LapseGrace / planEndDayLength)
}

// The leads of a network's mails, the longest first: the whole time, then the days before the day.
func (self *NetworkPlanEndNoticeSettings) leads(chosen bool) []int {
	days := networkPlanEndDays(chosen)
	before := self.LeadDays
	if chosen {
		before = self.ChosenLeadDays
	}
	leads := []int{days}
	for _, lead := range before {
		if 0 < lead && lead < days {
			leads = append(leads, lead)
		}
	}
	slices.Sort(leads)
	slices.Reverse(leads)
	return slices.Compact(leads)
}

// Whether leadDays is the first mail's, the one that tells that the plan ended.
func NetworkPlanEndFirstLead(leadDays int, chosen bool) bool {
	return networkPlanEndDays(chosen) <= leadDays
}

// The UTC midnight at or after t.
func networkPlanEndDay(t time.Time) time.Time {
	day := t.UTC().Truncate(planEndDayLength)
	if day.Before(t) {
		day = day.Add(planEndDayLength)
	}
	return day
}

func planEndLead(leadDays int) time.Duration {
	return time.Duration(leadDays) * planEndDayLength
}

// Why a network's deletion is held.
const (
	NetworkPlanEndHeldNoAddress  = "no_address"
	NetworkPlanEndHeldBounced    = "bounced"
	NetworkPlanEndHeldSendFailed = "send_failed"
	NetworkPlanEndHeldUnread     = "unread"
	NetworkPlanEndHeldMoving     = "moving"
	NetworkPlanEndHeldPayment    = "payment"
)

var NetworkPlanEndHeldReasons = []string{
	NetworkPlanEndHeldNoAddress, NetworkPlanEndHeldBounced, NetworkPlanEndHeldSendFailed, NetworkPlanEndHeldUnread, NetworkPlanEndHeldMoving, NetworkPlanEndHeldPayment,
}

// A network's network_plan_end_deletion row.
type NetworkPlanEndDeletion struct {
	NetworkId server.Id
	// When the plan ended, and since when nothing pays, which names the row's round.
	EndTime    time.Time
	UnpaidTime time.Time
	// Whether the person ended the plan, which has 30 days.
	Chosen     bool
	DeleteTime time.Time
	// What of the network is with us beside its settings, and when it was last counted.
	ByteCount int64
	LookTime  *time.Time
	// The shortest lead that everyone was sent, and when the last of its mails went out.
	ToldLeadDays *int
	ToldTime     *time.Time
	HeldTime     *time.Time
	HeldReason   string
	// When the first repo was taken, and when the last was gone.
	StartTime   *time.Time
	DeletedTime *time.Time
}

// The lead whose mail comes next, false once the shortest was sent.
func (self *NetworkPlanEndDeletion) nextLead(settings *NetworkPlanEndNoticeSettings) (int, bool) {
	for _, lead := range settings.leads(self.Chosen) {
		if self.ToldLeadDays == nil || lead < *self.ToldLeadDays {
			return lead, true
		}
	}
	return 0, false
}

// Whether the day has come and everyone was told in time: the shortest lead was sent, and had its whole time since.
func (self *NetworkPlanEndDeletion) due(now time.Time, settings *NetworkPlanEndNoticeSettings) bool {
	_, more := self.nextLead(settings)
	return !more && self.ToldTime != nil && !now.Before(self.ToldTime.Add(planEndLead(*self.ToldLeadDays))) &&
		!now.Before(self.DeleteTime) && self.HeldReason == ""
}

// What a mail says.
type NetworkPlanEndNotice struct {
	NetworkId  server.Id
	UnpaidTime time.Time
	LeadDays   int
	EndTime    time.Time
	DeleteTime time.Time
	Chosen     bool
	ByteCount  int64
}

// What the pass needs from outside model.
type NetworkPlanEndNoticeDeps struct {
	// Why the network's last plan ended, as its market says now.
	ReadEndReason func(ctx context.Context, networkId server.Id) (string, error)
	// Counts what of the network is with us beside its settings, an error where its log or a repo doesn't read. nil, or
	// ErrNetworkPlanEndContentUnavailable, in a process that can't, where every network whose count is needed waits.
	ContentBytes func(ctx context.Context, networkId server.Id) (int64, error)
	// The mail of one notice to one address, its key left to the pass. nil writes none.
	Message func(notice *NetworkPlanEndNotice, userAuth string) *AccountMessageArgs
	// sidecar.yml's mode, read before each network; nil reads as observe.
	Mode     func() server.SidecarDowngradeGraceMode
	Settings *NetworkPlanEndNoticeSettings
	// How long a market has.
	PlanEnd *NetworkPlanEndSettings
}

func (self *NetworkPlanEndNoticeDeps) mode() server.SidecarDowngradeGraceMode {
	if self.Mode == nil {
		return server.SidecarDowngradeGraceObserve
	}
	return self.Mode()
}

type NetworkPlanEndNoticeResult struct {
	LookedCount int
	// networks whose mails were written, whose lead was told, and which can't go on
	WrittenCount int
	ToldCount    int
	WaitingCount int
	FailedCount  int
}

// Whether this binary links the day, its mails and what they are read from.
func NetworkPlanEndNoticeLinked() bool {
	return server.SidecarPlanEndNoticeLinked() && NetworkPlanEndLinked()
}

// Whether days are fixed and told at all: a person's own app can bring a log home, and entry 23's plan rules are on.
func networkPlanEndNoticesOn() bool {
	return NetworkPlanEndNoticeLinked() && networkStoragePlanRulesOn && GetNetworkLogLocalSettings().MoveHome
}

// Whether the row fallen of network_plan_end counts days at now, a statement's argument, as SQL: nothing pays for what
// the network stores, read from the plans and the credit themselves, and its log isn't home.
func networkPlanEndCountsSql(now string) string {
	return `(fallen.unpaid_time IS NOT NULL AND ` + networkStorageUnpaidSql(`fallen.network_id`, now) +
		` AND NOT ` + networkLogMovedSql(`fallen.network_id`) + `)`
}

// Whether the storage of the row fallen's network moves in either direction, as SQL. heardAfter is a statement's argument,
// the time after which a device's word of its move still counts.
func networkPlanEndMovingSql(heardAfter string) string {
	return `(` + networkLogArrivingSql(`fallen.network_id`) + ` OR EXISTS (
		SELECT 1
		FROM network_storage_move move
		WHERE move.network_id = fallen.network_id AND move.state IN ('moving', 'paused', 'failed') AND ` + heardAfter + ` < move.heard_time
	))`
}

// What stands of a network whose days count.
type networkPlanEnd struct {
	NetworkPlanEndDeletion
	// network_plan_end's chosen, nil while the market hasn't said
	reasonChosen *bool
	// a network_plan_end_deletion row of this round stands
	fixed bool
	// network_quota_state's count of everything the network stores with us
	storedByteCount int64
	moving          bool
	// a payment is on its way, and an invoice that may be paid any moment is open
	paying    bool
	invoicing bool
}

// What is read of a row at now beside its columns, as SQL, both statement's arguments.
func networkPlanEndStates(now string, heardAfter string) string {
	return networkPlanEndMovingSql(heardAfter) + `, ` + networkPaymentUnderWaySql(`fallen.network_id`, now) + `, ` + networkInvoiceOpenSql(`fallen.network_id`, now)
}

const networkPlanEndColumns = `
	fallen.network_id, fallen.plan_end_time, fallen.unpaid_time, fallen.chosen,
	deletion.network_id IS NOT NULL, deletion.chosen, deletion.delete_time, deletion.byte_count, deletion.look_time,
	deletion.told_lead_days, deletion.told_time, deletion.held_time, deletion.held_reason, deletion.start_time, deletion.deleted_time,
	COALESCE((SELECT state.stored_byte_count FROM network_quota_state state WHERE state.network_id = fallen.network_id), 0)`

const networkPlanEndFrom = `
	FROM network_plan_end fallen
	LEFT JOIN network_plan_end_deletion deletion ON
		deletion.network_id = fallen.network_id AND deletion.unpaid_time = fallen.unpaid_time`

func scanNetworkPlanEnds(result server.PgResult, err error) (plans []*networkPlanEnd) {
	utc := func(times ...*time.Time) {
		for _, t := range times {
			if t != nil {
				*t = t.UTC()
			}
		}
	}
	server.WithPgResult(result, err, func() {
		for result.Next() {
			plan := &networkPlanEnd{}
			var chosen *bool
			var deleteTime *time.Time
			var byteCount *int64
			var heldReason *string
			server.Raise(result.Scan(
				&plan.NetworkId, &plan.EndTime, &plan.UnpaidTime, &plan.reasonChosen,
				&plan.fixed, &chosen, &deleteTime, &byteCount, &plan.LookTime,
				&plan.ToldLeadDays, &plan.ToldTime, &plan.HeldTime, &heldReason, &plan.StartTime, &plan.DeletedTime,
				&plan.storedByteCount, &plan.moving, &plan.paying, &plan.invoicing,
			))
			utc(&plan.EndTime, &plan.UnpaidTime, plan.LookTime, plan.ToldTime, plan.HeldTime, plan.StartTime, plan.DeletedTime)
			if plan.fixed {
				plan.Chosen, plan.DeleteTime, plan.ByteCount = *chosen, deleteTime.UTC(), *byteCount
			}
			if heldReason != nil {
				plan.HeldReason = *heldReason
			}
			plans = append(plans, plan)
		}
	})
	return
}

// The network as it stands at now, nil where no days count. With lock its network_plan_end row is locked until tx ends,
// which every writer of either table here does first.
func loadNetworkPlanEndIn(ctx context.Context, query server.PgCanQuery, networkId server.Id, now time.Time, settings *NetworkPlanEndNoticeSettings, lock bool) *networkPlanEnd {
	return loadNetworkPlanEndWhere(ctx, query, networkId, now, settings, networkPlanEndCountsSql(`$2`), lock)
}

// The network as it stands at now where nothing pays and its log moved home, but no grace started, so its own store has not
// proven that it holds everything (network_storage_home.go). No days count for it. nil for every other network.
func loadNetworkPlanEndUnproven(ctx context.Context, query server.PgCanQuery, networkId server.Id, now time.Time, settings *NetworkPlanEndNoticeSettings) *networkPlanEnd {
	return loadNetworkPlanEndWhere(ctx, query, networkId, now, settings, `(fallen.unpaid_time IS NOT NULL AND `+
		networkStorageUnpaidSql(`fallen.network_id`, `$2`)+` AND `+networkLogMovedSql(`fallen.network_id`)+` AND NOT EXISTS (
			SELECT 1
			FROM network_quota_state grace
			WHERE grace.network_id = fallen.network_id AND grace.grace_end_time IS NOT NULL
		))`, false)
}

func loadNetworkPlanEndWhere(ctx context.Context, query server.PgCanQuery, networkId server.Id, now time.Time, settings *NetworkPlanEndNoticeSettings, where string, lock bool) *networkPlanEnd {
	statement := `SELECT ` + networkPlanEndColumns + `, ` + networkPlanEndStates(`$2`, `$3`) + networkPlanEndFrom + `
		WHERE fallen.network_id = $1 AND ` + where
	if lock {
		statement += ` FOR UPDATE OF fallen`
	}
	result, err := query.Query(ctx, statement, networkId, now.UTC(), now.UTC().Add(-settings.MoveLostAfter))
	if plans := scanNetworkPlanEnds(result, err); 0 < len(plans) {
		return plans[0]
	}
	return nil
}

// One run at now: the rows of rounds that ended removed, then each network whose days count brought one step on, each in
// a transaction of its own. A stopped run leaves nothing half done, and the next goes on.
func RunNetworkPlanEndNotices(ctx context.Context, now time.Time, deps *NetworkPlanEndNoticeDeps) (result NetworkPlanEndNoticeResult, returnErr error) {
	if !NetworkPlanEndNoticeLinked() {
		return result, ErrNetworkPlanEndNoticeUnavailable
	}
	run := &networkPlanEndNoticeRun{now: now.UTC().Truncate(time.Microsecond), deps: deps, settings: deps.Settings}
	if run.settings == nil {
		run.settings = DefaultNetworkPlanEndNoticeSettings()
	}
	removeEndedNetworkPlanEndRounds(ctx)
	removeEndedNetworkCheckouts(ctx, run.now)
	if !networkPlanEndNoticesOn() {
		return result, nil
	}
	runCtx, cancel := context.WithTimeout(ctx, run.settings.MaxTime)
	defer cancel()
	var after *server.Id
	for runCtx.Err() == nil {
		networkIds := listNetworkPlanEndsToTell(runCtx, run.now, after, run.settings.PageSize)
		for _, networkId := range networkIds {
			if runCtx.Err() != nil {
				break
			}
			result.LookedCount += 1
			if r := server.HandleError(func() {
				run.step(runCtx, networkId, &result)
			}); r != nil {
				result.FailedCount += 1
				glog.Errorf("[quota][plan end]%s's notice did not run, the next run does it: %v\n", networkId, r)
			}
		}
		if len(networkIds) < run.settings.PageSize {
			break
		}
		after = &networkIds[len(networkIds)-1]
	}
	if ctx.Err() == nil {
		setNetworkPlanEndGauges(ctx, run.now, run.settings)
	}
	return result, nil
}

// Removes what belongs to a round that ended: a plan or credit paid, or nothing is left with us.
func removeEndedNetworkPlanEndRounds(ctx context.Context) {
	for _, table := range []string{"network_plan_end_notice", "network_plan_end_deletion"} {
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				DELETE FROM `+table+` past
				WHERE NOT EXISTS (
					SELECT 1
					FROM network_plan_end fallen
					WHERE fallen.network_id = past.network_id AND fallen.unpaid_time = past.unpaid_time
				)
			`))
		})
	}
}

func listNetworkPlanEndsToTell(ctx context.Context, now time.Time, after *server.Id, limit int) (networkIds []server.Id) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT fallen.network_id
			`+networkPlanEndFrom+`
			WHERE ($2::uuid IS NULL OR $2 < fallen.network_id) AND deletion.start_time IS NULL AND `+networkPlanEndCountsSql(`$1`)+`
			ORDER BY fallen.network_id
			LIMIT $3
		`, now, after, limit)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				networkIds = append(networkIds, networkId)
			}
		})
	})
	return
}

type networkPlanEndNoticeRun struct {
	now      time.Time
	deps     *NetworkPlanEndNoticeDeps
	settings *NetworkPlanEndNoticeSettings
}

// One mail that was written, as this side keeps it: by the outbox's key, never the address.
type networkPlanEndMail struct {
	messageKey string
	queueTime  time.Time
	sentTime   *time.Time
	failTime   *time.Time
}

// The outbox key of one mail of a lead to one address, by when it was written.
func networkPlanEndMailKey(networkId server.Id, unpaidTime time.Time, leadDays int, queueTime time.Time, userAuth string) string {
	return fmt.Sprintf("plan_end:%s:%d:%d:%d:%s", networkId, unpaidTime.UnixMicro(), leadDays, queueTime.UnixMicro(), strings.ToLower(userAuth))
}

// Brings the network one step on: what is asked of the market and counted comes first, outside any transaction, and what
// it means is decided again under the network's lock.
func (self *networkPlanEndNoticeRun) step(ctx context.Context, networkId server.Id, result *NetworkPlanEndNoticeResult) {
	var plan *networkPlanEnd
	begun := false
	server.Tx(ctx, func(tx server.PgTx) {
		plan = loadNetworkPlanEndIn(ctx, tx, networkId, self.now, self.settings, false)
		if plan != nil && plan.fixed {
			lead, more := plan.nextLead(self.settings)
			begun = more && 0 < len(networkPlanEndMailsInTx(ctx, tx, plan, lead))
		}
	})
	if plan == nil || plan.StartTime != nil {
		return
	}
	if !plan.fixed && plan.reasonChosen == nil {
		// RunNetworkPlanEndPass asks within a day
		result.WaitingCount += 1
		return
	}
	lead, more := plan.nextLead(self.settings)
	// no market is asked again and nothing counted for a mail that the mode doesn't let out
	sends := self.deps.mode().Sends()
	writes := !plan.fixed || (sends && more && !begun && self.leadDue(plan, lead))

	// whether 30 days still stand
	chosen := plan.Chosen
	if !plan.fixed {
		chosen = *plan.reasonChosen
	}
	if chosen && writes {
		until := plan.UnpaidTime.Add(DefaultDowngradeGraceSettings().KindReadMax)
		if plan.fixed {
			until = plan.DeleteTime.Add(-planEndLead(lead))
		}
		answer, known := self.askChosen(ctx, networkId)
		if !known && self.now.Before(until) {
			result.WaitingCount += 1
			return
		}
		chosen = known && answer
	}

	// what is there, which the mail names
	looks := plan.LookTime == nil || !self.now.Before(plan.LookTime.Add(self.settings.LookInterval))
	looks = looks && (writes || plan.ByteCount <= 0 || plan.HeldReason == NetworkPlanEndHeldUnread)
	byteCount, unread := plan.ByteCount, plan.HeldReason == NetworkPlanEndHeldUnread
	if looks {
		if self.deps.ContentBytes == nil {
			result.WaitingCount += 1
			return
		}
		count, err := self.deps.ContentBytes(ctx, networkId)
		if errors.Is(err, ErrNetworkPlanEndContentUnavailable) {
			result.WaitingCount += 1
			return
		}
		if unread = err != nil; unread {
			if ctx.Err() != nil {
				return
			}
			glog.Infof("[quota][plan end]%s's content does not count, so nobody is told a day: %v\n", networkId, err)
			if !plan.fixed {
				byteCount = plan.storedByteCount
			}
		} else {
			byteCount = count
		}
	}
	// read again, and nothing goes out under a mode that opened since: its market wasn't asked
	sends = sends && self.deps.mode().Sends()

	written, told := false, false
	server.Tx(ctx, func(tx server.PgTx) {
		written, told = false, false
		current := loadNetworkPlanEndIn(ctx, tx, networkId, self.now, self.settings, true)
		if current == nil || current.StartTime != nil || !current.UnpaidTime.Equal(plan.UnpaidTime) || current.fixed != plan.fixed {
			// paid, moved or another round since it was read
			return
		}
		self.fixInTx(ctx, tx, current, chosen)
		if looks {
			current.ByteCount = byteCount
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE network_plan_end_deletion SET byte_count = $2, look_time = $3 WHERE network_id = $1
			`, networkId, byteCount, self.now))
		}
		held := ""
		switch {
		case current.moving, current.paying:
			if held = NetworkPlanEndHeldMoving; !current.moving {
				held = NetworkPlanEndHeldPayment
			}
			moveNetworkPlanEndDayInTx(ctx, tx, current, networkPlanEndDay(self.now.Add(planEndLead(self.settings.MoveDays))), self.now, self.settings)
		case unread:
			held = NetworkPlanEndHeldUnread
		case current.ByteCount <= 0:
		case !sends || self.deps.Message == nil:
			// what is held for a person who can't be told stays held while nobody is told
			if held = current.HeldReason; held == NetworkPlanEndHeldUnread || held == NetworkPlanEndHeldMoving || held == NetworkPlanEndHeldPayment {
				held = ""
			}
		default:
			held, written, told = self.tellInTx(ctx, tx, current)
		}
		if held != current.HeldReason {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE network_plan_end_deletion
				SET held_reason = NULLIF($2, ''), held_time = CASE WHEN $2 = '' THEN NULL ELSE COALESCE(held_time, $3) END
				WHERE network_id = $1
			`, networkId, held, self.now))
		}
	})
	if written {
		result.WrittenCount += 1
	}
	if told {
		result.ToldCount += 1
	}
}

// Whether the mails of lead are to be written at now: the first at once, the others NoticeMargin before their lead.
func (self *networkPlanEndNoticeRun) leadDue(plan *networkPlanEnd, lead int) bool {
	return plan.ToldLeadDays == nil || !self.now.Before(plan.DeleteTime.Add(-planEndLead(lead)-self.settings.NoticeMargin))
}

// Whether the market says now that the person ended the plan, known false while it says nothing.
func (self *networkPlanEndNoticeRun) askChosen(ctx context.Context, networkId server.Id) (chosen bool, known bool) {
	if self.deps.ReadEndReason == nil {
		return false, false
	}
	planEndSettings := self.deps.PlanEnd
	if planEndSettings == nil {
		planEndSettings = DefaultNetworkPlanEndSettings()
	}
	reason, err := readPlanEndReason(ctx, networkId, planEndSettings, self.deps.ReadEndReason)
	if err != nil {
		glog.Infof("[quota][plan end]%s's market did not say again why the plan ended: %s\n", networkId, err)
		return false, false
	}
	kind, known := DowngradeGraceKindOfEndReason(DefaultDowngradeGraceSettings(), reason)
	return known && kind == NetworkDowngradeGraceKindChosen, known
}

// Writes the network's row where it has none in this round, and moves the day out to 90 days where 30 no longer stand.
func (self *networkPlanEndNoticeRun) fixInTx(ctx context.Context, tx server.PgTx, plan *networkPlanEnd, chosen bool) {
	if !chosen && plan.reasonChosen != nil && *plan.reasonChosen {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_plan_end SET chosen = false WHERE network_id = $1`, plan.NetworkId))
	}
	day := networkPlanEndDay(plan.UnpaidTime.Add(planEndLead(networkPlanEndDays(chosen))))
	if !plan.fixed {
		plan.fixed, plan.Chosen, plan.DeleteTime = true, chosen, day
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO network_plan_end_deletion (network_id, unpaid_time, chosen, delete_time, byte_count)
			VALUES ($1, $2, $3, $4, 0)
			ON CONFLICT (network_id) DO UPDATE SET
				unpaid_time = EXCLUDED.unpaid_time, chosen = EXCLUDED.chosen, delete_time = EXCLUDED.delete_time, byte_count = 0,
				look_time = NULL, told_lead_days = NULL, told_time = NULL, held_time = NULL, held_reason = NULL,
				start_time = NULL, deleted_time = NULL
		`, plan.NetworkId, plan.UnpaidTime, chosen, day))
		return
	}
	if plan.Chosen && !chosen {
		plan.Chosen = false
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_plan_end_deletion SET chosen = false WHERE network_id = $1`, plan.NetworkId))
		moveNetworkPlanEndDayInTx(ctx, tx, plan, day, self.now, self.settings)
	}
}

// Moves the day to day where that is later, never nearer. What was told for a day that near is told again for this one.
func moveNetworkPlanEndDayInTx(ctx context.Context, tx server.PgTx, plan *networkPlanEnd, day time.Time, now time.Time, settings *NetworkPlanEndNoticeSettings) {
	if !plan.DeleteTime.Before(day) {
		return
	}
	plan.DeleteTime = day
	if plan.ToldLeadDays != nil {
		left := int(day.Sub(now) / planEndDayLength)
		leads := settings.leads(plan.Chosen)
		told := leads[0]
		for _, lead := range leads {
			if left < lead {
				told = lead
			}
		}
		if *plan.ToldLeadDays < told {
			plan.ToldLeadDays = &told
			server.RaisePgResult(tx.Exec(ctx, `
				DELETE FROM network_plan_end_notice WHERE network_id = $1 AND lead_days < $2
			`, plan.NetworkId, told))
		}
	}
	server.RaisePgResult(tx.Exec(ctx, `
		UPDATE network_plan_end_deletion SET delete_time = $2, told_lead_days = $3 WHERE network_id = $1
	`, plan.NetworkId, day, plan.ToldLeadDays))
}

// The mails of lead in the network's round.
func networkPlanEndMailsInTx(ctx context.Context, tx server.PgTx, plan *networkPlanEnd, lead int) (mails []*networkPlanEndMail) {
	result, err := tx.Query(ctx, `
		SELECT message_key, queue_time, sent_time, fail_time
		FROM network_plan_end_notice
		WHERE network_id = $1 AND unpaid_time = $2 AND lead_days = $3
	`, plan.NetworkId, plan.UnpaidTime, lead)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			mail := &networkPlanEndMail{}
			server.Raise(result.Scan(&mail.messageKey, &mail.queueTime, &mail.sentTime, &mail.failTime))
			mails = append(mails, mail)
		}
	})
	return
}

// Copies what became of the network's mails from the outbox, which keeps a finished message for some days alone. One that
// it doesn't have and that was never seen sent counts as given up.
func (self *networkPlanEndNoticeRun) copyMailOutcomesInTx(ctx context.Context, tx server.PgTx, plan *networkPlanEnd) {
	server.RaisePgResult(tx.Exec(ctx, `
		UPDATE network_plan_end_notice notice
		SET
			sent_time = outcome.sent_time,
			fail_time = CASE WHEN outcome.kept THEN outcome.abandon_time ELSE $2::timestamp END
		FROM (
			SELECT
				written.message_key,
				message.message_key IS NOT NULL AS kept,
				message.sent_time,
				message.abandon_time
			FROM network_plan_end_notice written
			LEFT JOIN account_message_outbox message ON message.message_key = written.message_key
			WHERE written.network_id = $1 AND written.sent_time IS NULL AND written.fail_time IS NULL
		) outcome
		WHERE
			notice.network_id = $1 AND notice.message_key = outcome.message_key AND
			(NOT outcome.kept OR outcome.sent_time IS NOT NULL OR outcome.abandon_time IS NOT NULL)
	`, plan.NetworkId, self.now))
}

// Tells the next lead: writes the mails that are missing or were given up long enough ago, and answers why the deletion is
// held, "" where nothing stands in its way. told is true once everyone was sent it.
func (self *networkPlanEndNoticeRun) tellInTx(ctx context.Context, tx server.PgTx, plan *networkPlanEnd) (held string, written bool, told bool) {
	self.copyMailOutcomesInTx(ctx, tx, plan)
	lead, more := plan.nextLead(self.settings)
	if !more {
		return "", false, false
	}
	mails := networkPlanEndMailsInTx(ctx, tx, plan, lead)
	if len(mails) == 0 && !self.leadDue(plan, lead) {
		return "", false, false
	}
	recipients := securityNoticeBillingRecipientsInTx(ctx, tx, plan.NetworkId)
	if len(recipients) == 0 {
		return NetworkPlanEndHeldNoAddress, false, false
	}
	returned := returnedMailAddressesInTx(ctx, tx, recipients)

	messages := []*AccountMessageArgs{}
	var lastSentTime time.Time
	sentCount := 0
	for _, userAuth := range recipients {
		if returned[strings.ToLower(userAuth)] {
			held = NetworkPlanEndHeldBounced
			continue
		}
		index := slices.IndexFunc(mails, func(mail *networkPlanEndMail) bool {
			key := networkPlanEndMailKey(plan.NetworkId, plan.UnpaidTime, lead, mail.queueTime, userAuth)
			return mail.messageKey == AccountMessageKey(StoragePlanEndTemplateName, key)
		})
		if 0 <= index {
			mail := mails[index]
			if mail.sentTime != nil {
				sentCount += 1
				if lastSentTime.Before(*mail.sentTime) {
					lastSentTime = *mail.sentTime
				}
				continue
			}
			if mail.failTime == nil {
				// on its way
				continue
			}
			if held == "" {
				held = NetworkPlanEndHeldSendFailed
			}
			if self.now.Before(mail.failTime.Add(self.settings.RetryInterval)) {
				continue
			}
			server.RaisePgResult(tx.Exec(ctx, `
				DELETE FROM network_plan_end_notice WHERE network_id = $1 AND message_key = $2
			`, plan.NetworkId, mail.messageKey))
		}
		messages = append(messages, self.writeInTx(ctx, tx, plan, lead, userAuth))
	}
	AddAccountMessagesInTx(ctx, tx, messages)
	written = 0 < len(messages)
	if held != "" || sentCount < len(recipients) {
		return held, written, false
	}
	server.RaisePgResult(tx.Exec(ctx, `
		UPDATE network_plan_end_deletion SET told_lead_days = $2, told_time = $3 WHERE network_id = $1
	`, plan.NetworkId, lead, lastSentTime))
	glog.Infof("[quota][plan end]%s was told, %d days before, that its files go on %s\n", plan.NetworkId, lead, plan.DeleteTime.Format(time.DateOnly))
	return "", written, true
}

// Keeps one mail of lead to userAuth, and answers its message.
func (self *networkPlanEndNoticeRun) writeInTx(ctx context.Context, tx server.PgTx, plan *networkPlanEnd, lead int, userAuth string) *AccountMessageArgs {
	message := self.deps.Message(plan.notice(lead), userAuth)
	message.Key = networkPlanEndMailKey(plan.NetworkId, plan.UnpaidTime, lead, self.now, userAuth)
	message.NetworkId, message.UserAuth = &plan.NetworkId, userAuth
	server.RaisePgResult(tx.Exec(ctx, `
		INSERT INTO network_plan_end_notice (network_id, message_key, unpaid_time, lead_days, queue_time)
		VALUES ($1, $2, $3, $4, $5)
	`, plan.NetworkId, AccountMessageKey(message.TemplateName, message.Key), plan.UnpaidTime, lead, self.now))
	return message
}

func (self *networkPlanEnd) notice(lead int) *NetworkPlanEndNotice {
	return &NetworkPlanEndNotice{
		NetworkId:  self.NetworkId,
		UnpaidTime: self.UnpaidTime,
		LeadDays:   lead,
		EndTime:    self.EndTime,
		DeleteTime: self.DeleteTime,
		Chosen:     self.Chosen,
		ByteCount:  self.contentByteCount(),
	}
}

// What the network has with us beside its settings, as far as it is known: the last count, or everything it stores now
// where that is less, since a person may have deleted some of it.
func (self *networkPlanEnd) contentByteCount() int64 {
	return max(0, min(self.ByteCount, self.storedByteCount))
}

// Which of the addresses, in lower case, sent our mail back. The one bounce that our servers hear of is that of a mail
// that a campaign sent, which stops the marketing to its network: one that the person of the address owns, or the Team that
// theirs became, which keeps what was known of it under an owner of record with no address (NetworkOfOwnSignInSql).
func returnedMailAddressesInTx(ctx context.Context, tx server.PgTx, userAuths []string) map[string]bool {
	addresses := []string{}
	for _, userAuth := range userAuths {
		addresses = append(addresses, strings.ToLower(userAuth))
	}
	returned := map[string]bool{}
	result, err := tx.Query(ctx, `
		SELECT network_user.user_auth
		FROM network_user
		INNER JOIN LATERAL (
			SELECT network.network_id FROM network WHERE network.admin_user_id = network_user.user_id
			UNION
			SELECT `+NetworkOfOwnSignInSql("network_user.user_id")+`
		) own_network ON true
		INNER JOIN account_preferences ON account_preferences.network_id = own_network.network_id
		WHERE
			network_user.user_auth = ANY($1::varchar[]) AND
			account_preferences.marketing_suppressed_at IS NOT NULL AND
			account_preferences.marketing_suppressed_reason = $2
	`, addresses, onboarding.ExitBounced)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var address string
			server.Raise(result.Scan(&address))
			returned[strings.ToLower(address)] = true
		}
	})
	return returned
}

// The network of its own that the person who signs in with the address has, nil for none.
func GetNetworkIdOfSignInAddress(ctx context.Context, userAuth string) (networkId *server.Id) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT network.network_id
			FROM network_user
			INNER JOIN network ON network.admin_user_id = network_user.user_id
			WHERE network_user.user_auth = lower($1)
			ORDER BY network.network_id
			LIMIT 1
		`, userAuth)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&networkId))
			}
		})
	})
	return
}

// What the mail of leadDays in the round of unpaidTime says as it is sent at now, the day moved out first where less than
// the lead is left. ErrNetworkPlanEndNoticeNotOwed where it isn't owed any more.
func LoadNetworkPlanEndNotice(ctx context.Context, networkId server.Id, unpaidTime time.Time, leadDays int, now time.Time, mode server.SidecarDowngradeGraceMode, settings *NetworkPlanEndNoticeSettings) (notice *NetworkPlanEndNotice, returnErr error) {
	if !networkPlanEndNoticesOn() || !mode.Sends() {
		return nil, ErrNetworkPlanEndNoticeNotOwed
	}
	if settings == nil {
		settings = DefaultNetworkPlanEndNoticeSettings()
	}
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			notice = nil
			plan := loadNetworkPlanEndIn(ctx, tx, networkId, now, settings, true)
			if plan == nil || !plan.fixed || plan.StartTime != nil || !plan.UnpaidTime.Equal(unpaidTime) {
				return
			}
			if lead, more := plan.nextLead(settings); !more || lead != leadDays {
				return
			}
			if day := networkPlanEndDay(now.Add(planEndLead(leadDays))); plan.DeleteTime.Before(day) {
				plan.DeleteTime = day
				server.RaisePgResult(tx.Exec(ctx, `
					UPDATE network_plan_end_deletion SET delete_time = $2 WHERE network_id = $1
				`, networkId, day))
			}
			notice = plan.notice(leadDays)
		})
	}); r != nil {
		return nil, errors.New("network plan end: the notice did not read")
	}
	if notice == nil {
		return nil, ErrNetworkPlanEndNoticeNotOwed
	}
	return notice, nil
}

// Where a network stands, for the gauges and the operator's count.
const (
	// not looked at since its plan's end
	NetworkPlanEndStandingNew = "new"
	// nothing with us but its settings
	NetworkPlanEndStandingEmpty = "empty"
	// its day is to come
	NetworkPlanEndStandingKept = "kept"
	// nobody could be told, a payment is on its way, or it doesn't read
	NetworkPlanEndStandingHeld   = "held"
	NetworkPlanEndStandingMoving = "moving"
	// its day has come and everyone was told: the deletion takes it as soon as it may
	NetworkPlanEndStandingDue      = "due"
	NetworkPlanEndStandingDeleting = "deleting"
	NetworkPlanEndStandingDeleted  = "deleted"
)

var NetworkPlanEndStandings = []string{
	NetworkPlanEndStandingNew, NetworkPlanEndStandingEmpty, NetworkPlanEndStandingKept, NetworkPlanEndStandingHeld,
	NetworkPlanEndStandingMoving, NetworkPlanEndStandingDue, NetworkPlanEndStandingDeleting, NetworkPlanEndStandingDeleted,
}

type NetworkPlanEndStanding struct {
	NetworkPlanEndDeletion
	Standing string
	// what of the network is with us; everything it stores where it wasn't looked at
	ContentByteCount int64
}

func (self *networkPlanEnd) standing(now time.Time, settings *NetworkPlanEndNoticeSettings) *NetworkPlanEndStanding {
	standing := &NetworkPlanEndStanding{NetworkPlanEndDeletion: self.NetworkPlanEndDeletion, ContentByteCount: self.contentByteCount()}
	switch {
	case !self.fixed:
		standing.Standing, standing.ContentByteCount = NetworkPlanEndStandingNew, self.storedByteCount
	case self.DeletedTime != nil:
		standing.Standing, standing.ContentByteCount = NetworkPlanEndStandingDeleted, 0
	case self.StartTime != nil:
		standing.Standing = NetworkPlanEndStandingDeleting
	case self.moving:
		standing.Standing = NetworkPlanEndStandingMoving
	case self.HeldReason != "", self.paying:
		standing.Standing = NetworkPlanEndStandingHeld
	case standing.ContentByteCount == 0:
		standing.Standing = NetworkPlanEndStandingEmpty
	case self.due(now, settings):
		standing.Standing = NetworkPlanEndStandingDue
	default:
		standing.Standing = NetworkPlanEndStandingKept
	}
	return standing
}

// Up to limit networks whose days count at now, in network order after after, each with where it stands. Reads alone.
func ListNetworkPlanEndStandings(ctx context.Context, now time.Time, after *server.Id, limit int, settings *NetworkPlanEndNoticeSettings) (standings []*NetworkPlanEndStanding, returnErr error) {
	if !NetworkPlanEndNoticeLinked() {
		return nil, ErrNetworkPlanEndNoticeUnavailable
	}
	if settings == nil {
		settings = DefaultNetworkPlanEndNoticeSettings()
	}
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `
				SELECT `+networkPlanEndColumns+`, `+networkPlanEndStates(`$1`, `$2`)+networkPlanEndFrom+`
				WHERE ($3::uuid IS NULL OR $3 < fallen.network_id) AND `+networkPlanEndCountsSql(`$1`)+`
				ORDER BY fallen.network_id
				LIMIT $4
			`, now.UTC(), now.UTC().Add(-settings.MoveLostAfter), after, max(limit, 1))
			for _, plan := range scanNetworkPlanEnds(result, err) {
				standings = append(standings, plan.standing(now, settings))
			}
		})
	}); r != nil {
		return nil, errors.New("network plan end: where the networks stand did not read")
	}
	return standings, nil
}

var (
	networkPlanEndNetworksGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Name:      "plan_end_networks",
		Help:      "Networks with storage that nothing pays for since their plan's end, by where they stand",
	}, []string{"standing"})
	networkPlanEndBytesGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Name:      "plan_end_bytes",
		Help:      "What those networks have with us beside their settings, by where they stand",
	}, []string{"standing"})
	networkPlanEndHeldGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Name:      "plan_end_held_networks",
		Help:      "Networks whose deletion after their plan's end is held, by reason",
	}, []string{"reason"})
)

func init() {
	prometheus.MustRegister(networkPlanEndNetworksGauge, networkPlanEndBytesGauge, networkPlanEndHeldGauge)
}

func setNetworkPlanEndGauges(ctx context.Context, now time.Time, settings *NetworkPlanEndNoticeSettings) {
	networks, byteCounts, held := map[string]int64{}, map[string]int64{}, map[string]int64{}
	var after *server.Id
	for {
		standings, err := ListNetworkPlanEndStandings(ctx, now, after, settings.PageSize, settings)
		if err != nil {
			glog.Infof("[quota][plan end]%s\n", err)
			return
		}
		for _, standing := range standings {
			networks[standing.Standing] += 1
			byteCounts[standing.Standing] += standing.ContentByteCount
			if standing.HeldReason != "" {
				held[standing.HeldReason] += 1
			}
			after = &standing.NetworkId
		}
		if len(standings) < settings.PageSize {
			break
		}
	}
	for _, standing := range NetworkPlanEndStandings {
		networkPlanEndNetworksGauge.WithLabelValues(standing).Set(float64(networks[standing]))
		networkPlanEndBytesGauge.WithLabelValues(standing).Set(float64(byteCounts[standing]))
	}
	for _, reason := range NetworkPlanEndHeldReasons {
		networkPlanEndHeldGauge.WithLabelValues(reason).Set(float64(held[reason]))
	}
}
