//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// NOTICE-3: what a reviewer may read of the launch campaigns by arm. The product's own scan decides who qualifies for
// the relaunch, its own steps write and hold out, and the report is the nightly rollup's stored rows. One reader of the relaunch
// then downloads a model to her phone and runs it there, and the report by arm says nothing of it.
//
// The aggregate count of local model use is not built: Q-OB-43's weekly opt-in row has no writer and no table. What a
// server does see of local model use, the anonymous downloads of a model's file, stands in for it here.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/reengagement"
	"github.com/urnetwork/sidecar"
)

const (
	noticePhoneSpec = "17.1 pixel 8 pro"
	noticeAppleSpec = "17.1 iPhone"
	// How long ago the measured cohort was written to: every window has closed since.
	noticeCohortDays = 100
	// An arm has this many readers.
	noticeArmSize = 10
	// What Sam asks his phone's own model, and what it says.
	noticeLocalPrompt = "When does the causeway by the old ferry dry out?"
	noticeLocalAnswer = "It dries an hour after four, by this phone's own reckoning."
	noticeLocalChat   = "the chat on Sam's phone"
)

// The rows of reengagement_results_daily, as a reviewer's readout reads them, and what the rollup says they leave out. A
// count the row's measured bits leave out is null.
type noticeReport struct {
	Rows        []map[string]any
	NotMeasured []*reengagement.NotMeasured
}

// The bit each outbound count of a row is held under.
var noticeReportMeasures = map[string]reengagement.ResultsMeasures{
	"reactivation_90d":      reengagement.MeasureReactivation90d,
	"teams_21d":             reengagement.MeasureTeams,
	"cli_two_devices_21d":   reengagement.MeasureCliTwoDevices,
	"teammates_invited_21d": reengagement.MeasureTeammatesInvited,
	"answers_machines":      reengagement.MeasureAnswers,
	"answers_domain":        reengagement.MeasureAnswers,
	"answers_agents":        reengagement.MeasureAnswers,
	"answers_files":         reengagement.MeasureAnswers,
	"answers_security":      reengagement.MeasureAnswers,
	"answers_other":         reengagement.MeasureAnswers,
	"answers_bill":          reengagement.MeasureBillAndLabs,
	"answers_labs":          reengagement.MeasureBillAndLabs,
	"burner_address_14d":    reengagement.MeasureBurnerAddress,
	"bot_released":          reengagement.MeasureBotReleased,
}

// One count of an arm over its rows. A count no row holds is unavailable, which is not zero.
type noticeCount struct {
	available bool
	count     int
}

// The sum of a measure over an arm's rows, on one platform or, where none is named, on all of them. An arm's rows
// either all hold a count or none does, which the answer says as not available.
func (self *noticeReport) count(t testing.TB, experimentId string, arm string, platform string, measure string) noticeCount {
	t.Helper()
	rowCount, nullCount, count := 0, 0, 0
	for _, row := range self.Rows {
		if row["experiment"] != experimentId || row["variant"] != arm || platform != "" && row["platform"] != platform {
			continue
		}
		value, held := row[measure]
		if !held {
			t.Fatalf("the report's rows have no %s: %v", measure, row)
		}
		rowCount++
		if number, ok := value.(float64); ok {
			count += int(number)
		} else {
			nullCount++
		}
	}
	if rowCount == 0 || nullCount != 0 && nullCount != rowCount {
		t.Fatalf("%s of %s/%s: %d of %d rows hold no count", measure, experimentId, arm, nullCount, rowCount)
	}
	return noticeCount{available: nullCount == 0, count: count}
}

// What the report says it leaves out, as measure:campaign:reason.
func (self *noticeReport) leavesOut() []string {
	names := []string{}
	for _, left := range self.NotMeasured {
		names = append(names, left.Measure+":"+left.Campaign+":"+left.Reason)
	}
	slices.Sort(names)
	return names
}

// The rows without the time they were computed at.
func (self *noticeReport) fixed() []map[string]any {
	rows := []map[string]any{}
	for _, row := range self.Rows {
		row = maps.Clone(row)
		delete(row, "computed_at")
		rows = append(rows, row)
	}
	return rows
}

// Runs the nightly rollup over the cohort's days and reads the outbound rows it stored of them.
func (self *noticeCampaign) report(from time.Time, to time.Time) *noticeReport {
	t := self.t
	t.Helper()
	rollup, err := controller.RunReengagementResultsRollup(self.ctx, from, to)
	if err != nil {
		t.Fatalf("the nightly rollup: %v", err)
	}
	report := &noticeReport{NotMeasured: rollup.NotMeasured}
	server.Db(self.ctx, func(conn server.PgConn) {
		report.Rows = []map[string]any{}
		result, err := conn.Query(self.ctx, `
			SELECT to_jsonb(reengagement_results_daily)::text
			FROM reengagement_results_daily
			WHERE cohort_day >= $1 AND cohort_day <= $2 AND stream = $3
			ORDER BY cohort_day, experiment, variant, platform, tier
		`, from, to, reengagement.StreamOutbound)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				stored, row := "", map[string]any{}
				server.Raise(result.Scan(&stored))
				server.Raise(json.Unmarshal([]byte(stored), &row))
				for _, reader := range self.readers {
					for _, held := range []string{reader.email, reader.networkId.String()} {
						if strings.Contains(stored, held) {
							t.Errorf("the report names a reader: %s", held)
						}
					}
				}
				measured, ok := row["measured"].(float64)
				if !ok {
					t.Errorf("the report's row says nothing of what it measured: %s", stored)
				}
				for name, measure := range noticeReportMeasures {
					if !reengagement.ResultsMeasures(measured).Has(measure) {
						row[name] = nil
					}
				}
				report.Rows = append(report.Rows, row)
			}
		})
	})
	return report
}

// A reader of the measured cohort: how many days after her campaign's first step she connected again.
type noticeCohortReader struct {
	arm       string
	platform  string
	connected []float64
}

// The bundled engine of the reader's phone, which answers any prompt.
type noticeLocalHost struct {
	*userLocalModelHost
}

// Answers any prompt with the same words and the same usage.
func (self *noticeLocalHost) Generate(handle int64, _ string, listener sdk.SidecarLocalInferenceListener) error {
	self.calls.Add(1)
	for _, event := range []*sidecar.InferEvent{
		{Kind: sidecar.InferEventText, Text: noticeLocalAnswer},
		{Kind: sidecar.InferEventUsage, Usage: &sidecar.InferUsage{InputTokens: 24, OutputTokens: 8}},
		{Kind: sidecar.InferEventEnd},
	} {
		data, err := json.Marshal(event)
		if err != nil {
			return err
		}
		listener.OnEvent(string(data))
	}
	return nil
}

// See the file's comment.
func TestE2eUserNotice3(t *testing.T) {
	requireUserSdkFixture(t)
	// The fault restarts the vault host: before the model is downloaded, before it runs, or after.
	run := qualifyUserReview(t, "NOTICE-3", 1)
	closing := newCaseClose(t, "NOTICE-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute+30*time.Second)
		defer cancel()
		scanDay := server.NowUtc().Truncate(24 * time.Hour).Add(2*time.Hour + 30*time.Minute)
		cohortDay := scanDay.AddDate(0, 0, -noticeCohortDays)
		// Bot has reached the App Store, and Google Play has it next month.
		campaign := openNoticeCampaign(t, ctx, []string{reengagement.TemplateTeamLaunch, reengagement.TemplateRelaunchBurner, reengagement.TemplateRelaunchBot}, []string{"en"},
			map[string]map[string]string{reengagement.TemplateRelaunchBot: {
				"ios": cohortDay.Format(time.DateOnly), "android": scanDay.AddDate(0, 1, 0).Format(time.DateOnly),
			}})
		device := func(reader *noticeReader, spec string) {
			model.Testing_CreateDevice(ctx, reader.networkId, server.NewId(), server.NewId(), "synthetic phone", spec)
		}
		opened := func(reader *noticeReader) bool {
			return model.GetNetworkReengagement(ctx, reader.networkId) != nil
		}
		relaunch := "outbound." + reengagement.OutboundCampaignRelaunch

		// 1. Who qualifies. One reader connected last 30 days ago, one 31, and one has no history. Each of the others would
		// qualify but for one thing.
		campaign.only(reengagement.TemplateRelaunchBurner)
		lapsed := func(name string, days int) *noticeReader {
			reader := campaign.reader(name, noticeRelaunchExperiment, noticeControlArm)
			if 0 < days {
				campaign.happened(reader, model.EventConnectDay, scanDay.AddDate(0, 0, -days))
			}
			return reader
		}
		at30, at31, noHistory := lapsed("thirty", 30), lapsed("thirtyone", 31), lapsed("nohistory", 0)
		bot, noNews := lapsed("bot", 40), lapsed("nonews", 40)
		// the one with no device, on which no platform is available
		lapsed("nodevice", 40)
		for _, reader := range []*noticeReader{at30, at31, noHistory, bot, noNews} {
			device(reader, noticePhoneSpec)
		}
		campaign.happened(bot, model.EventSignupLikelyBot, scanDay.AddDate(0, 0, -60))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE account_preferences SET product_updates = false WHERE network_id = $1`, noNews.networkId))
		})
		for _, scan := range []struct {
			day    int
			opens  *noticeReader
			reason string
		}{
			{day: 0, opens: at31, reason: "the reader last seen 31 days ago"},
			{day: 1, opens: at30, reason: "the other reader a day later"},
			{day: 60, reason: "nobody, however long the rest wait"},
		} {
			before := map[*noticeReader]bool{}
			for _, reader := range campaign.readers {
				before[reader] = opened(reader)
			}
			result, want := campaign.scan(scanDay.AddDate(0, 0, scan.day)), 0
			if scan.opens != nil {
				want = 1
			}
			if result.Opened[relaunch] != want {
				t.Errorf("day %d opened %v, want %s", scan.day, result.Opened, scan.reason)
			}
			for _, reader := range campaign.readers {
				if opened(reader) != (before[reader] || reader == scan.opens) {
					t.Errorf("day %d: %s qualified: %t, want %s", scan.day, reader.email, opened(reader), scan.reason)
				}
			}
		}

		// 2. A source that is gone, and one that is there with nothing in it. The Team launch wrote to ten readers and held
		// ten out: one of those it wrote to made a team and invited one person, and nobody installed the CLI.
		campaign.only(reengagement.TemplateTeamLaunch)
		cohortFrom, cohortTo := cohortDay.Truncate(24*time.Hour), cohortDay.Truncate(24*time.Hour).AddDate(0, 0, 2)
		start := func(reader *noticeReader, arm string) time.Time {
			t.Helper()
			row := model.GetNetworkReengagement(ctx, reader.networkId)
			if row == nil || row.Variant != arm || row.NextSendAt == nil {
				t.Fatalf("%s is not in the cohort's arm %s: %+v", reader.email, arm, row)
			}
			at := *row.NextSendAt
			if at.Before(cohortFrom) || !at.Before(cohortTo.AddDate(0, 0, 1)) {
				t.Fatalf("the first step of %s is on %s, outside the cohort's days", reader.email, at)
			}
			want := reengagement.ActionSend
			if arm == model.ExperimentVariantHoldout {
				want = reengagement.ActionVirtual
			}
			if result := campaign.step(reader); result.Action != want {
				t.Fatalf("the first step of %s in %s: %+v", reader.email, arm, result)
			}
			mailCount := 0
			if arm == noticeControlArm {
				mailCount = 1
			}
			if mails := campaign.brevo.mailsTo(reader.email); len(mails) != mailCount {
				t.Fatalf("%s in %s has %d mails, want %d", reader.email, arm, len(mails), mailCount)
			}
			return at
		}
		arms := []string{noticeControlArm, model.ExperimentVariantHoldout}
		teamReaders := map[string][]*noticeReader{}
		for _, arm := range arms {
			for i := range noticeArmSize {
				teamReaders[arm] = append(teamReaders[arm], campaign.reader(fmt.Sprintf("team-%s-%d", arm, i), noticeTeamExperiment, arm))
			}
		}
		if result := campaign.scan(cohortDay); result.Opened["outbound."+reengagement.OutboundCampaignTeam] != 2*noticeArmSize {
			t.Fatalf("the Team launch opened %v for %d readers", result.Opened, 2*noticeArmSize)
		}
		for _, arm := range arms {
			for i, reader := range teamReaders[arm] {
				at := start(reader, arm)
				if arm != noticeControlArm || i != 0 {
					continue
				}
				server.Tx(ctx, func(tx server.PgTx) {
					for seq, action := range []string{model.AdminEventActionTeamCreate, model.AdminEventActionMemberInviteCreate} {
						server.RaisePgResult(tx.Exec(ctx, `
							INSERT INTO network_admin_event (network_id, seq, event_time, actor_kind, action, target_kind, result, prev_sha256, chain_sha256)
							VALUES ($1, $2, $3, 'system', $4, 'network', 'ok', '\x00', '\x00')
						`, reader.networkId, seq+1, at.Add(time.Duration(48+seq)*time.Hour), action))
					}
				})
			}
		}
		requireCounts := func(what string, report *noticeReport, experimentId string, want map[string]map[string]noticeCount) {
			t.Helper()
			for arm, counts := range want {
				for measure, count := range counts {
					if got := report.count(t, experimentId, arm, "", measure); got != count {
						t.Errorf("%s: %s of %s is %+v, want %+v", what, measure, arm, got, count)
					}
				}
			}
		}
		zero, gone := noticeCount{available: true}, noticeCount{}
		some := func(count int) noticeCount { return noticeCount{available: true, count: count} }
		requireWhole := func(what string) {
			t.Helper()
			report := campaign.report(cohortFrom, cohortTo)
			requireCounts(what, report, noticeTeamExperiment, map[string]map[string]noticeCount{
				noticeControlArm:               {"exposures": some(noticeArmSize), "teams_21d": some(1), "teammates_invited_21d": some(1), "cli_two_devices_21d": zero},
				model.ExperimentVariantHoldout: {"exposures": some(noticeArmSize), "virtual_exposures": some(noticeArmSize), "teams_21d": zero, "teammates_invited_21d": zero, "cli_two_devices_21d": zero},
			})
			if left := report.leavesOut(); len(left) != 0 {
				t.Errorf("%s: with every source there the report leaves out %q", what, left)
			}
		}
		requireWhole("with every source")
		moveTeamEvents := func(from string, to string) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `ALTER TABLE `+from+` RENAME TO `+to))
			})
		}
		moveTeamEvents("network_admin_event", "network_admin_event_gone")
		withoutTeams := campaign.report(cohortFrom, cohortTo)
		moveTeamEvents("network_admin_event_gone", "network_admin_event")
		requireCounts("with no Team tables", withoutTeams, noticeTeamExperiment, map[string]map[string]noticeCount{
			noticeControlArm:               {"exposures": some(noticeArmSize), "teams_21d": gone, "teammates_invited_21d": gone, "cli_two_devices_21d": zero},
			model.ExperimentVariantHoldout: {"exposures": some(noticeArmSize), "teams_21d": gone, "teammates_invited_21d": gone, "cli_two_devices_21d": zero},
		})
		if left, want := withoutTeams.leavesOut(), []string{
			"teammates_invited_21d:" + reengagement.OutboundCampaignTeam + ":" + reengagement.NotMeasuredSourceAbsent,
			"teams_21d:" + reengagement.OutboundCampaignTeam + ":" + reengagement.NotMeasuredSourceAbsent,
		}; !slices.Equal(left, want) {
			t.Errorf("with no Team tables the report leaves out %q, want %q", left, want)
		}
		for _, left := range withoutTeams.NotMeasured {
			if left.Detail == "" {
				t.Errorf("the report leaves out %s and doesn't say why", left.Measure)
			}
		}
		requireWhole("with the source back")

		// 3. The relaunch wrote to ten readers and held ten out, half of each on Android, and one more reader is Sam, whose
		// phone this case holds. Some connected again within 7 days, some within 90, and some later.
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		mirror := newUserModelMirror(ctx, t, world)
		network, err := world.AddNetwork(ctx, "sam-notice-local", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		campaign.only(reengagement.TemplateRelaunchBurner)
		sam := campaign.adopt("sam", noticeRelaunchExperiment, network.NetworkId, network.OwnerUserId)
		device(sam, noticeAppleSpec)
		campaign.happened(sam, model.EventConnectDay, cohortDay.AddDate(0, 0, -40))
		samArm := campaign.experiments[noticeRelaunchExperiment].Assign(sam.networkId)
		cohort := map[*noticeReader]noticeCohortReader{}
		for i, planned := range []noticeCohortReader{
			{arm: noticeControlArm, platform: "ios", connected: []float64{6, 60}},
			{arm: noticeControlArm, platform: "ios", connected: []float64{60}},
			{arm: noticeControlArm, platform: "ios"},
			{arm: noticeControlArm, platform: "ios"},
			{arm: noticeControlArm, platform: "ios"},
			{arm: noticeControlArm, platform: "android", connected: []float64{6}},
			{arm: noticeControlArm, platform: "android", connected: []float64{89}},
			{arm: noticeControlArm, platform: "android", connected: []float64{91}},
			{arm: noticeControlArm, platform: "android"},
			{arm: noticeControlArm, platform: "android"},
			{arm: model.ExperimentVariantHoldout, platform: "ios", connected: []float64{60}},
			{arm: model.ExperimentVariantHoldout, platform: "ios"},
			{arm: model.ExperimentVariantHoldout, platform: "ios"},
			{arm: model.ExperimentVariantHoldout, platform: "ios"},
			{arm: model.ExperimentVariantHoldout, platform: "ios"},
			{arm: model.ExperimentVariantHoldout, platform: "android", connected: []float64{8}},
			{arm: model.ExperimentVariantHoldout, platform: "android", connected: []float64{91}},
			{arm: model.ExperimentVariantHoldout, platform: "android"},
			{arm: model.ExperimentVariantHoldout, platform: "android"},
			{arm: model.ExperimentVariantHoldout, platform: "android"},
		} {
			reader := campaign.reader(fmt.Sprintf("relaunch-%d", i), noticeRelaunchExperiment, planned.arm)
			spec := noticePhoneSpec
			if planned.platform == "ios" {
				spec = noticeAppleSpec
			}
			device(reader, spec)
			campaign.happened(reader, model.EventConnectDay, cohortDay.AddDate(0, 0, -40))
			cohort[reader] = planned
		}
		campaign.beforeToday(sam, func() {
			if result := campaign.scan(cohortDay); result.Opened[relaunch] != len(cohort)+1 {
				t.Fatalf("the relaunch opened %v for %d readers", result.Opened, len(cohort)+1)
			}
			start(sam, samArm)
		})
		quiet := (*noticeReader)(nil)
		quietAt := time.Time{}
		for reader, planned := range cohort {
			at := start(reader, planned.arm)
			for _, days := range planned.connected {
				campaign.happened(reader, model.EventConnectDay, at.Add(time.Duration(days*24*float64(time.Hour))))
			}
			if planned.arm == noticeControlArm && planned.platform == "android" && len(planned.connected) == 0 {
				quiet, quietAt = reader, at
			}
		}

		phoneDevice := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phoneDevice.close(t)
		phone := phoneDevice.app
		userFindAdmitPhone(ctx, t, network.Owner(), phone)
		vaultId := awaitWorldMemberVault(ctx, t, network.Owner().Follower(), network.Owner().MemberId)
		capture, screens := world.T3().Net().Capture(), closing.Screens()
		closing.Plant(capture, "local prompt", noticeLocalPrompt)
		closing.Plant(capture, "local answer", noticeLocalAnswer)
		if err := phone.Core().ConfigFollower().Client().CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		host := &noticeLocalHost{userLocalModelHost: &userLocalModelHost{index: mirror.index, memory: 8 * 1024 * 1024 * 1024}}
		phone.SetLocalInferenceHost(host)

		// Both windows by arm, and whether Bot has reached the reader's platform.
		requireRelaunch := func(what string, report *noticeReport, lateConnectCount int) {
			t.Helper()
			samCount := map[string]int{samArm: 1}
			want := map[string]map[string]noticeCount{
				noticeControlArm: {
					"exposures": some(noticeArmSize + samCount[noticeControlArm]), "virtual_exposures": zero,
					"reactivation_7d": some(2), "reactivation_90d": some(4 + lateConnectCount), "bot_released": some(5 + samCount[noticeControlArm]),
				},
				model.ExperimentVariantHoldout: {
					"exposures": some(noticeArmSize + samCount[model.ExperimentVariantHoldout]), "virtual_exposures": some(noticeArmSize + samCount[model.ExperimentVariantHoldout]),
					"reactivation_7d": zero, "reactivation_90d": some(2), "bot_released": some(5 + samCount[model.ExperimentVariantHoldout]),
				},
			}
			for arm := range want {
				want[arm]["burner_address_14d"], want[arm]["teams_21d"] = gone, gone
				if ios, android := report.count(t, noticeRelaunchExperiment, arm, "ios", "bot_released"), report.count(t, noticeRelaunchExperiment, arm, "android", "bot_released"); ios.count == 0 || android != zero {
					t.Errorf("%s: Bot reached %+v readers of %s on iOS and %+v on Android, where it is not out", what, ios, arm, android)
				}
			}
			requireCounts(what, report, noticeRelaunchExperiment, want)
			if left, wantLeft := report.leavesOut(), []string{
				"burner_address_14d:" + reengagement.OutboundCampaignRelaunch + ":" + reengagement.NotMeasuredSourceAbsent,
				reengagement.MeasureNameLocalModelRuns + ":" + reengagement.OutboundCampaignRelaunch + ":" + reengagement.NotMeasuredNeverPerArm,
			}; !slices.Equal(left, wantLeft) {
				t.Errorf("%s: the report leaves out %q, want %q", what, left, wantLeft)
			}
			for _, row := range report.Rows {
				for name := range row {
					if strings.Contains(name, "model") || strings.Contains(name, "local") || strings.Contains(name, "run") {
						t.Errorf("%s: the report has the column %s by arm", what, name)
					}
				}
			}
		}
		before := campaign.report(cohortFrom, cohortTo)
		requireRelaunch("before the local run", before, 0)

		available := mirror.index.ChunkCount()
		if pull := userModelPull(t, ctx, phone.Models(), mirror.attempt(available), available, false); pull.State != sidecar.InferPullDone {
			t.Fatalf("Sam's phone did not download the model: %+v", pull)
		}
		// the answer to a push of the chat's own record is lost, and the report learns nothing of the second try either
		kept := run.disturb(t, world, userLostPush(1, vaultId))
		chat := openUserModelPhoneChat(ctx, t, phone, "sam-local", userLocalModel)
		shown := chat.view.AddListener(userModelHarnessListener(func(line string) {
			event := &sidecar.HarnessEvent{}
			if err := json.Unmarshal([]byte(line), event); err != nil {
				t.Errorf("the app was given an event that does not decode: %v", err)
			} else if message := event.Message(); message != nil {
				screens.Showed("phone", noticeLocalChat, message.Text())
			}
		}))
		defer shown.Close()
		for range 2 {
			if err := chat.view.Prompt(chat.agent, noticeLocalPrompt); err != nil {
				t.Fatal(err)
			}
			if settled := chat.await(ctx, t, sidecar.HarnessEventAgentSettled); settled.StopReason != sidecar.HarnessStopEnded {
				t.Fatalf("Sam's local turn: %s", settled.line)
			}
		}
		if err := chat.view.Close(chat.agent); err != nil {
			t.Fatal(err)
		}
		record, err := phone.Core().Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := flushCaseRecord(ctx, record); err != nil {
			t.Fatal(err)
		}
		kept()
		// The count of downloads moved, and says nothing of whose they were.
		if mirror.indexes.Load() == 0 || host.loads.Load() == 0 || host.calls.Load() != 2 || mirror.credentials.Load() != 0 || mirror.inferenceRequests.Load() != 0 {
			t.Fatalf("local model use: %d index reads, %d loads, %d turns, %d credentials and %d requests to a remote model",
				mirror.indexes.Load(), host.loads.Load(), host.calls.Load(), mirror.credentials.Load(), mirror.inferenceRequests.Load())
		}
		after := campaign.report(cohortFrom, cohortTo)
		requireRelaunch("after the local run", after, 0)
		if !reflect.DeepEqual(after.fixed(), before.fixed()) || !reflect.DeepEqual(after.NotMeasured, before.NotMeasured) {
			t.Errorf("local model use changed the report by arm:\n%v\nwas\n%v", after.fixed(), before.fixed())
		}
		// The same report does move with what it counts: one more reader of the arm connects within 90 days.
		campaign.happened(quiet, model.EventConnectDay, quietAt.AddDate(0, 0, 88))
		requireRelaunch("after one more connection", campaign.report(cohortFrom, cohortTo), 1)
		campaign.brevo.requireNothingStrange(t)

		screens.Says("phone", noticeLocalChat, noticeLocalPrompt, noticeLocalAnswer)
		closing.expect(&caseNetwork{
			network: network.T3Network, client: network.Owner().Follower().Client(),
			deviceNames: map[sidecar.Id]string{network.Owner().Sidecar().Identity().SidecarId: "laptop", phone.Core().Identity().SidecarId: "phone"},
			draws:       map[string]int64{sidecar.QuotaMeterEvs: 1},
			statements:  []string{"sidecar_admit by laptop", "repo_create(agents) by phone", "repo_create(agent) by phone"},
		})
		closing.finish(ctx, t)
	})
	run.finish(t)
}
