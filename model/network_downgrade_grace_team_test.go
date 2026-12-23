//go:build sidecar_pending

package model

// storage-grace-team: FS-51's storage legs, a lapsed Team's fall to Community (owner decision 816's answer 18, "Teams
// follow answer 13"; DESIGN.md §20.7's team, warn, mail, limit and renew rows, §19.4's downgrade grace, §20.9's
// billing mail). A Team whose every period lapsed falls to Community as any lapse does: the grace pass starts a lapse's
// 90 days from its NetworkDowngradeTime, its last period's grant's end, which already holds its one-day billing grace;
// warns its Owners and then its Billing admins, who can renew, at their sign-in addresses in §7.8's order and bound, at
// 30, 7 and 1 days before the end, one message per address and lead, never its other members or its owner of record,
// which has no sign-in (D-TEAM-2); and while the grace lasts its hosted mail repos take a lapse's mail up to the
// storage limit the Team had while paying (answer 22), storage_overage_max while its storage overage is priced and its
// `storage` while it is not, a row's larger storage past either, never Pro's caps. Paying inside the grace restores the
// Team whole, and at the end, every warning sent, the pass queues the deletion of its hosted copies. The pass's own
// tests (network_downgrade_grace_pass_test.go) hold the same rules for a personal Pro network; these hold them for a
// Team, through the helpers those tests define.
//
// These hold the rules before entry 23, which a binary without the compute ledger keeps: under entry 23 a fallen Team's
// hosted copies stay on its balance, charged and reserved, and no grace starts (DESIGN-SECOND-PASS.md §48.11's "A fall
// from a paid plan", Q-TIER-36; network_storage_plan_model_test.go holds that).
//
// The pass reads the tier and the fall at the database's clock, so each Team's last period ends, its day of grace
// included, an hour before real now, and the pass's own now moves ahead of it. Under -tags sidecar_pending through
// .stack/server-test.sh, since network_quota_state is MG2's and network_team and the Team grants MG6's.

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// The hosted bytes a fallen Team keeps.
const testTeamGraceHostedByteCount = int64(4096)

// The market's reason for a Team whose payment failed (controller.MarketEndReason), which reads as a lapse.
const testTeamGraceEndReasonPaymentFailed = "payment_failed"

// The fields of a grace warning after a failed payment, sorted: the kind, the lead, the hosted count, the deletion day,
// the tier it fell from and that the payment failed, and no repo's name, which api cannot read.
var testTeamGraceWarningFields = []string{"deletion_time", "from_tier", "hosted_byte_count", "kind", "lead_days", "payment_failed"}

// The settings and pro.yml numbers every Team grace test reads: fresh grace snapshots, the rules before entry 23,
// Team's numbers, the escrow order on so a Team's period writes its grant and its line, and a network name search in
// memory for team-create.
func testingTeamGraceSetup(t testing.TB, ctx context.Context) {
	t.Helper()
	testingGraceSettings(t)
	t.Cleanup(Testing_SetNetworkStoragePlanRules(false))
	t.Cleanup(testingSetTeamProConfig())
	t.Cleanup(Testing_SetEscrowDrawOrder(true))
	_, restore := Testing_InMemoryNetworkNameSearch(ctx)
	t.Cleanup(restore)
}

// Makes the Team fall to Community: its last period's grant, its one-day billing grace included, ended an hour ago,
// and it keeps a hosted log, the pass tests' head row through api's own advance, and hosted bytes. Answers its
// NetworkDowngradeTime, which is that grant's end.
func testingFallenTeam(t testing.TB, ctx context.Context, networkId server.Id) time.Time {
	t.Helper()
	periodEnd := server.NowUtc().Add(-time.Hour).Add(-ProGrantGrace)
	grant := testingAddTeamGrant(t, ctx, networkId, periodEnd.AddDate(0, -1, 0), periodEnd)
	connect.AssertEqual(t, grant.EndTime.Equal(periodEnd.Add(ProGrantGrace)), true)
	testingGraceHostedLog(t, ctx, networkId)
	connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, networkId, testTeamGraceHostedByteCount), nil)
	connect.AssertEqual(t, NetworkTierOfFresh(ctx, networkId), NetworkTierFree)
	downgradeTime, fromTier, ok := NetworkDowngradeTime(ctx, networkId)
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, fromTier, NetworkTierTeam)
	// the grace counts from the grant's end, after its billing grace (§20.7's team row, §20.5)
	connect.AssertEqual(t, downgradeTime.Equal(grant.EndTime), true)
	return downgradeTime
}

// The grace warnings the network's outbox holds, sent or not: each lead's addresses, sorted, each once.
func testingTeamGraceWarningAddresses(t testing.TB, ctx context.Context, networkId server.Id) map[int][]string {
	t.Helper()
	type warningRow struct {
		userAuth     string
		templateJson string
	}
	warningRows := []*warningRow{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT user_auth, template_json::text
				FROM account_message_outbox
				WHERE network_id = $1 AND template_name = $2
			`,
			networkId,
			StorageGraceWarningTemplateName,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				row := &warningRow{}
				server.Raise(result.Scan(&row.userAuth, &row.templateJson))
				warningRows = append(warningRows, row)
			}
		})
	})
	leadAddresses := map[int][]string{}
	for _, row := range warningRows {
		warning := &StorageGraceWarning{}
		if err := json.Unmarshal([]byte(row.templateJson), warning); err != nil {
			t.Fatalf("the warning to %s does not decode: %v: %s", row.userAuth, err, row.templateJson)
		}
		if slices.Contains(leadAddresses[warning.LeadDays], row.userAuth) {
			t.Fatalf("the %d-day warning went to %s twice", warning.LeadDays, row.userAuth)
		}
		leadAddresses[warning.LeadDays] = append(leadAddresses[warning.LeadDays], row.userAuth)
	}
	for lead := range leadAddresses {
		slices.Sort(leadAddresses[lead])
	}
	return leadAddresses
}

// Holds that the lead's warning to each address is in the outbox under its key, for the network, saying a Team's
// lapse, its failed payment, the lead, the hosted count and the deletion day, and nothing else.
func requireTeamGraceWarnings(
	t testing.TB,
	ctx context.Context,
	networkId server.Id,
	downgradeTime time.Time,
	leadDays int,
	endTime time.Time,
	addresses []string,
) {
	t.Helper()
	for _, address := range addresses {
		message := GetAccountMessageByKey(ctx, StorageGraceWarningTemplateName, StorageGraceWarningKey(networkId, downgradeTime, leadDays, address))
		if message == nil {
			t.Fatalf("no %d-day warning to %s under its key", leadDays, address)
		}
		connect.AssertEqual(t, message.UserAuth, address)
		if message.NetworkId == nil || *message.NetworkId != networkId {
			t.Fatalf("the %d-day warning to %s is for the network %v", leadDays, address, message.NetworkId)
		}
		fields := map[string]any{}
		if err := json.Unmarshal([]byte(message.TemplateJson), &fields); err != nil {
			t.Fatalf("the %d-day warning to %s does not decode: %v", leadDays, address, err)
		}
		connect.AssertEqual(t, slices.Sorted(maps.Keys(fields)), testTeamGraceWarningFields)
		warning := &StorageGraceWarning{}
		if err := json.Unmarshal([]byte(message.TemplateJson), warning); err != nil {
			t.Fatalf("the %d-day warning to %s does not decode: %v", leadDays, address, err)
		}
		connect.AssertEqual(t, warning.Kind, NetworkDowngradeGraceKindLapse)
		connect.AssertEqual(t, warning.LeadDays, leadDays)
		connect.AssertEqual(t, warning.HostedByteCount, testTeamGraceHostedByteCount)
		connect.AssertEqual(t, warning.FromTier, string(NetworkTierTeam))
		connect.AssertEqual(t, warning.PaymentFailed, true)
		if !warning.DeletionTime.Equal(endTime) {
			t.Fatalf("the %d-day warning to %s names the deletion at %s, want %s", leadDays, address, warning.DeletionTime, endTime)
		}
	}
}

// FS-51's warnings for a lapsed Team. The pass starts a lapse's 90 days from the Team's NetworkDowngradeTime, its failed
// payment read as a lapse, and its Owners' devices read the kind and end in its limits. At 30, 7 and 1 days before the
// end it sends one warning to each sign-in address of its Owners, the second Owner though it joined after the Billing
// admin, and then of its Billing admins, read at each lead, so a Billing admin who joins after the first hears the
// next; never to its Admin, Network admin, IT admin, Auditor or Member, its pending Billing admin, or its owner of
// record, and a Billing admin who signs in by phone alone takes no place. Each warning says Team, the hosted count and
// the deletion day and names no repo; a rerun sends none again; the end never moves; and at the end, every lead sent
// and the last given its day, mode on queues the deletion of the Team's hosted copies.
func TestDowngradeGraceTeamRecipients(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingTeamGraceSetup(t, ctx)

		owner := newKeyNoticePerson(t, ctx, newKeyNoticeEmail("grace-owner"))
		owner.addGoogleSignIn(t, ctx, newKeyNoticeEmail("grace-owner-google"))
		team := newKeyNoticeTeam(t, ctx, owner)
		billingAdmin := newKeyNoticePerson(t, ctx, newKeyNoticeEmail("grace-billing"))
		team.join(t, billingAdmin, NetworkMemberRoleBillingAdmin)
		secondOwner := newKeyNoticePerson(t, ctx, newKeyNoticeEmail("grace-second-owner"))
		team.join(t, secondOwner, NetworkMemberRoleOwner)
		team.join(t, newKeyNoticePerson(t, ctx, "+1 415-555-0151"), NetworkMemberRoleBillingAdmin)
		unwarned := []*keyNoticePerson{}
		for _, role := range []NetworkMemberRole{
			NetworkMemberRoleAdmin,
			NetworkMemberRoleNetworkAdmin,
			NetworkMemberRoleItAdmin,
			NetworkMemberRoleAuditor,
			NetworkMemberRoleMember,
		} {
			person := newKeyNoticePerson(t, ctx, newKeyNoticeEmail("grace-"+string(role)))
			team.join(t, person, role)
			unwarned = append(unwarned, person)
		}
		pending := newKeyNoticePerson(t, ctx, newKeyNoticeEmail("grace-pending-billing"))
		addTestSignInMember(t, ctx, team.networkId, pending.userId, NetworkMemberRoleBillingAdmin, true)
		unwarned = append(unwarned, pending)
		want := noticeEmailsInOrder(owner, secondOwner, billingAdmin)
		server.Tx(ctx, func(tx server.PgTx) {
			requireRecipientOrder(t, securityNoticeBillingRecipientsInTx(ctx, tx, team.networkId), want)
		})

		// the fall: a lapse's 90 days from the grant's end, the kind set from the market's failed payment
		downgradeTime := testingFallenTeam(t, ctx, team.networkId)
		end := downgradeTime.Add(90 * testGraceDay)
		deps := &testingGraceDeps{reason: testTeamGraceEndReasonPaymentFailed, mode: server.SidecarDowngradeGraceWarn}
		step := testingGraceStep(ctx, server.NowUtc(), team.networkId, deps)
		connect.AssertEqual(t, step.started, 1)
		connect.AssertEqual(t, step.kind, 1)
		row := testingGraceRow(t, ctx, team.networkId)
		connect.AssertEqual(t, row.kind, NetworkDowngradeGraceKindLapse)
		if !row.endTime.Equal(end) {
			t.Fatalf("the grace ends %s, want 90 days after the fall, %s", row.endTime, end)
		}
		// what its Owners' devices count the days from
		limits := NetworkQuotaLimits(ctx, team.networkId)
		connect.AssertEqual(t, limits.Tier, string(NetworkTierFree))
		connect.AssertEqual(t, limits.GraceKind, NetworkDowngradeGraceKindLapse)
		connect.AssertEqual(t, limits.GraceEndTime != nil && limits.GraceEndTime.Equal(end), true)
		connect.AssertEqual(t, limits.StoredByteCount, testTeamGraceHostedByteCount)

		// nothing before the 30-day lead
		step = testingGraceStep(ctx, end.Add(-31*testGraceDay), team.networkId, deps)
		connect.AssertEqual(t, step.warned, 0)
		connect.AssertEqual(t, len(testingTeamGraceWarningAddresses(t, ctx, team.networkId)), 0)

		// the 30-day lead: one warning to each address of the Owners and the Billing admin
		at := end.Add(-30 * testGraceDay).Add(time.Hour)
		step = testingGraceStep(ctx, at, team.networkId, deps)
		connect.AssertEqual(t, step.warned, 1)
		connect.AssertEqual(t, step.moved, 0)
		connect.AssertEqual(t, testingTeamGraceWarningAddresses(t, ctx, team.networkId), map[int][]string{30: sortedNoticeEmails(want)})
		requireTeamGraceWarnings(t, ctx, team.networkId, downgradeTime, 30, end, want)
		// a rerun sends none again
		step = testingGraceStep(ctx, at.Add(time.Hour), team.networkId, deps)
		connect.AssertEqual(t, step.warned, 0)
		connect.AssertEqual(t, modelOutboxMessageCount(ctx, team.networkId, StorageGraceWarningTemplateName), len(want))

		// a Billing admin who joins now hears the next leads
		lateBillingAdmin := newKeyNoticePerson(t, ctx, newKeyNoticeEmail("grace-late-billing"))
		team.join(t, lateBillingAdmin, NetworkMemberRoleBillingAdmin)
		wantLater := noticeEmailsInOrder(owner, secondOwner, billingAdmin, lateBillingAdmin)
		step = testingGraceStep(ctx, end.Add(-7*testGraceDay), team.networkId, deps)
		connect.AssertEqual(t, step.warned, 1)
		requireTeamGraceWarnings(t, ctx, team.networkId, downgradeTime, 7, end, wantLater)
		step = testingGraceStep(ctx, end.Add(-testGraceDay), team.networkId, deps)
		connect.AssertEqual(t, step.warned, 1)
		requireTeamGraceWarnings(t, ctx, team.networkId, downgradeTime, 1, end, wantLater)
		leadAddresses := testingTeamGraceWarningAddresses(t, ctx, team.networkId)
		connect.AssertEqual(t, leadAddresses, map[int][]string{
			30: sortedNoticeEmails(want),
			7:  sortedNoticeEmails(wantLater),
			1:  sortedNoticeEmails(wantLater),
		})
		for _, person := range unwarned {
			for lead, addresses := range leadAddresses {
				for _, email := range person.emails {
					if slices.Contains(addresses, email) {
						t.Fatalf("the %d-day warning went to %s, of a member with no billing role", lead, email)
					}
				}
			}
		}
		// every lead went on time, so the end never moved
		connect.AssertEqual(t, testingGraceRow(t, ctx, team.networkId).endTime.Equal(end), true)

		// at the end, mode on queues the deletion of the hosted copies once, not a minute before
		queuedGraces := []*NetworkDowngradeGrace{}
		onDeps := deps.deps()
		onDeps.Mode = func() server.SidecarDowngradeGraceMode {
			return server.SidecarDowngradeGraceOn
		}
		onDeps.QueueDelete = func(ctx context.Context, tx server.PgTx, networkId server.Id, grace *NetworkDowngradeGrace) error {
			queuedGraces = append(queuedGraces, grace)
			return nil
		}
		step = runDowngradeGraceStep(ctx, end.Add(-time.Minute), team.networkId, DefaultDowngradeGraceSettings(), onDeps)
		connect.AssertEqual(t, step.queued, 0)
		connect.AssertEqual(t, len(queuedGraces), 0)
		step = runDowngradeGraceStep(ctx, end, team.networkId, DefaultDowngradeGraceSettings(), onDeps)
		connect.AssertEqual(t, step.queued, 1)
		connect.AssertEqual(t, len(queuedGraces), 1)
		queued := queuedGraces[0]
		connect.AssertEqual(t, queued.NetworkId, team.networkId)
		connect.AssertEqual(t, queued.Kind, NetworkDowngradeGraceKindLapse)
		connect.AssertEqual(t, queued.FromTier, NetworkTierTeam)
		connect.AssertEqual(t, queued.EndTime.Equal(end), true)
		connect.AssertEqual(t, queued.DowngradeTime.Equal(downgradeTime), true)
		connect.AssertEqual(t, queued.StoredByteCount, testTeamGraceHostedByteCount)
		// and no warning past the three
		connect.AssertEqual(t, modelOutboxMessageCount(ctx, team.networkId, StorageGraceWarningTemplateName), len(want)+2*len(wantLater))
	})
}

// Past §7.8's people bound a lapsed Team's grace warning is cut as its other billing notices are (QD-1218): both
// Owners, the one that joined last included, and every Billing admin but the last to join, each at both its addresses,
// and the last Billing admin at neither.
func TestDowngradeGraceTeamRecipientsKeepTheirBound(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingTeamGraceSetup(t, ctx)
		team := newPastBoundNoticeTeam(t, ctx, NetworkMemberRoleBillingAdmin)
		want, cut := team.reached()

		downgradeTime := testingFallenTeam(t, ctx, team.networkId)
		end := downgradeTime.Add(90 * testGraceDay)
		deps := &testingGraceDeps{reason: testTeamGraceEndReasonPaymentFailed, mode: server.SidecarDowngradeGraceWarn}
		testingGraceStep(ctx, server.NowUtc(), team.networkId, deps)
		step := testingGraceStep(ctx, end.Add(-30*testGraceDay), team.networkId, deps)
		connect.AssertEqual(t, step.warned, 1)
		addresses := testingTeamGraceWarningAddresses(t, ctx, team.networkId)[30]
		connect.AssertEqual(t, addresses, sortedNoticeEmails(want))
		requireNoticeCut(t, addresses, cut)
	})
}

// A lapsed Team none of whose Owners or Billing admins has a sign-in email address is mailed no warning, though its
// Admin has an address (§20.9's billing mail: such a Team gets none), so no lead counts as sent and the pass never
// queues the deletion of its hosted copies: an unsent warning never deletes (D-OPS-23). The network reads overdue for
// its warnings, and its Owners' devices still read the grace from its limits.
func TestDowngradeGraceTeamWithNoAddressIsNeverDeleted(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingTeamGraceSetup(t, ctx)
		team := newKeyNoticeTeam(t, ctx, newKeyNoticePerson(t, ctx, "+1 415-555-0152"))
		team.join(t, newKeyNoticePerson(t, ctx, newKeyNoticeEmail("grace-unaddressed-admin")), NetworkMemberRoleAdmin)
		server.Tx(ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, len(securityNoticeBillingRecipientsInTx(ctx, tx, team.networkId)), 0)
		})

		downgradeTime := testingFallenTeam(t, ctx, team.networkId)
		end := downgradeTime.Add(90 * testGraceDay)
		deps := &testingGraceDeps{reason: testTeamGraceEndReasonPaymentFailed, mode: server.SidecarDowngradeGraceOn}
		testingGraceStep(ctx, server.NowUtc(), team.networkId, deps)
		for _, at := range []time.Time{end.Add(-30 * testGraceDay), end.Add(-7 * testGraceDay), end.Add(-testGraceDay)} {
			step := testingGraceStep(ctx, at, team.networkId, deps)
			connect.AssertEqual(t, step.warned, 0)
		}
		connect.AssertEqual(t, modelOutboxMessageCount(ctx, team.networkId, StorageGraceWarningTemplateName), 0)
		connect.AssertEqual(t, testingGraceWarnedLead(t, ctx, team.networkId), 0)

		step := testingGraceStep(ctx, end.Add(testGraceDay), team.networkId, deps)
		connect.AssertEqual(t, step.queued, 0)
		connect.AssertEqual(t, step.overdue, downgradeGraceOverdueWarnings)
		connect.AssertEqual(t, len(deps.deletes), 0)
		limits := NetworkQuotaLimits(ctx, team.networkId)
		connect.AssertEqual(t, limits.GraceKind, NetworkDowngradeGraceKindLapse)
		connect.AssertEqual(t, limits.GraceEndTime != nil && limits.GraceEndTime.Equal(end), true)
	})
}

// FS-51's mail for a lapsed Team (§20.7's mail and limit rows; answers 14 and 22; D-QUOTA-19, D-MAIL-20). From the
// pass's start of its grace the over-limit list names the Team read-only, {storage, 0, count, upgrade}, whatever
// enforce_sidecar_limits says, and its mail deposits pass while the hosted count is under the storage limit the Team had
// while paying, refused at it as at that limit: Team's `storage` while its storage overage is unpriced, so a count past
// Pro's caps still takes mail; storage_overage_max while it is priced; and a row's larger storage past either. The room
// is the same while the kind is not known yet, read as a lapse, and once the market's failed payment set it. A Team that
// cancelled is a chosen downgrade: 30 days, its mail refused like any payload under its Team limit too.
func TestDowngradeGraceTeamMailRoom(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingTeamGraceSetup(t, ctx)
		// a fresh snapshot of the rows that reloads only when the row below is written, as the rows' own tests keep it
		t.Cleanup(Testing_SetNetworkSidecarLimitSettings(&NetworkSidecarLimitSettings{
			SnapshotTtl:   time.Hour,
			ReloadTimeout: 30 * time.Second,
		}))
		t.Cleanup(Testing_SetSidecarLimits(NetworkTierPro, map[string]int64{"storage": 2000}))
		t.Cleanup(Testing_SetSidecarLimits(NetworkTierTeam, map[string]int64{"storage": 5000}))
		teamConfig := &Pro().Team
		overageMax, overagePrice := teamConfig.StorageOverageMax, teamConfig.overageStorageGibMonthUsd
		t.Cleanup(func() {
			teamConfig.StorageOverageMax, teamConfig.overageStorageGibMonthUsd = overageMax, overagePrice
		})
		teamConfig.StorageOverageMax = 9000
		teamConfig.overageStorageGibMonthUsd = 0

		networkId := testingCreateTeamNetwork(t, ctx)
		downgradeTime := testingFallenTeam(t, ctx, networkId)
		end := downgradeTime.Add(90 * testGraceDay)

		// The Team's grace at count, read with the switch off and on alike: read-only either way, answering its mail
		// refusal.
		mailRefusal := func(count int64) *sidecar.QuotaRefusal {
			t.Helper()
			connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, networkId, count), nil)
			var mailRefusals []*sidecar.QuotaRefusal
			for _, enforced := range []bool{false, true} {
				restore := Testing_SetEnforceSidecarLimits(enforced)
				grace := testingOverLimit(t, ctx).GraceNetworks[connect.Id(networkId)]
				restore()
				if grace == nil {
					t.Fatalf("enforced %t: the lapsed Team is not on the over-limit list", enforced)
				}
				connect.AssertEqual(t, grace.EndTime.Equal(end), true)
				connect.AssertEqual(t, *grace.Refusal, sidecar.QuotaRefusal{LimitKey: "storage", Limit: 0, Used: count, Upgrade: true})
				mailRefusals = append(mailRefusals, grace.MailRefusal)
			}
			connect.AssertEqual(t, mailRefusals[0], mailRefusals[1])
			return mailRefusals[0]
		}
		refusedAt := func(limit int64) *sidecar.QuotaRefusal {
			return &sidecar.QuotaRefusal{LimitKey: "storage", Limit: limit, Used: limit, Upgrade: true}
		}
		requirePaidLimit := func(limit int64) {
			t.Helper()
			grace, err := GetNetworkDowngradeGrace(ctx, networkId)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, grace.FromTier, NetworkTierTeam)
			connect.AssertEqual(t, grace.PaidStorageLimitByteCount, limit)
		}

		// the grace starts before the market says why: a lapse's end, the kind unknown and read as a lapse
		deps := &testingGraceDeps{reason: DowngradeGraceEndReasonUnknown, mode: server.SidecarDowngradeGraceObserve}
		step := testingGraceStep(ctx, server.NowUtc(), networkId, deps)
		connect.AssertEqual(t, step.started, 1)
		connect.AssertEqual(t, testingGraceRow(t, ctx, networkId).kind, "")
		connect.AssertEqual(t, testingOverLimit(t, ctx).GraceNetworks[connect.Id(networkId)].Kind, "")
		// unpriced: Team's storage, 5000, past Pro's 2000
		connect.AssertEqual(t, mailRefusal(3000) == nil, true)
		connect.AssertEqual(t, mailRefusal(4999) == nil, true)
		connect.AssertEqual(t, mailRefusal(5000), refusedAt(5000))
		requirePaidLimit(5000)

		// the market's failed payment sets the kind a lapse, the end kept and the room the same
		deps.reason = testTeamGraceEndReasonPaymentFailed
		step = testingGraceStep(ctx, server.NowUtc(), networkId, deps)
		connect.AssertEqual(t, step.kind, 1)
		connect.AssertEqual(t, testingGraceRow(t, ctx, networkId).kind, NetworkDowngradeGraceKindLapse)
		connect.AssertEqual(t, testingOverLimit(t, ctx).GraceNetworks[connect.Id(networkId)].Kind, NetworkDowngradeGraceKindLapse)
		connect.AssertEqual(t, mailRefusal(3000) == nil, true)
		connect.AssertEqual(t, mailRefusal(5000), refusedAt(5000))

		// priced: storage_overage_max, 9000
		teamConfig.overageStorageGibMonthUsd = 0.05
		connect.AssertEqual(t, mailRefusal(5000) == nil, true)
		connect.AssertEqual(t, mailRefusal(8999) == nil, true)
		connect.AssertEqual(t, mailRefusal(9000), refusedAt(9000))
		requirePaidLimit(9000)

		// a row's larger storage, 12000, priced or not
		connect.AssertEqual(t, SetNetworkSidecarLimit(ctx, networkId, "storage", 12000, "ops: storage-grace-team fixture"), nil)
		for _, price := range []float64{0.05, 0} {
			teamConfig.overageStorageGibMonthUsd = price
			connect.AssertEqual(t, mailRefusal(9000) == nil, true)
			connect.AssertEqual(t, mailRefusal(11999) == nil, true)
			connect.AssertEqual(t, mailRefusal(12000), refusedAt(12000))
			requirePaidLimit(12000)
		}

		// a Team that cancelled: a chosen downgrade's 30 days, and no mail under its Team limit either
		cancelled := testingCreateTeamNetwork(t, ctx)
		cancelledDowngradeTime := testingFallenTeam(t, ctx, cancelled)
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, cancelled, 3000), nil)
		cancelledDeps := &testingGraceDeps{reason: DowngradeGraceEndReasonCustomerCancel, mode: server.SidecarDowngradeGraceObserve}
		testingGraceStep(ctx, server.NowUtc(), cancelled, cancelledDeps)
		grace := testingOverLimit(t, ctx).GraceNetworks[connect.Id(cancelled)]
		if grace == nil {
			t.Fatal("the cancelled Team is not on the over-limit list")
		}
		connect.AssertEqual(t, grace.Kind, NetworkDowngradeGraceKindChosen)
		connect.AssertEqual(t, grace.EndTime.Equal(cancelledDowngradeTime.Add(30*testGraceDay)), true)
		connect.AssertEqual(t, *grace.Refusal, sidecar.QuotaRefusal{LimitKey: "storage", Limit: 0, Used: 3000, Upgrade: true})
		connect.AssertEqual(t, grace.MailRefusal, grace.Refusal)
	})
}

// Renewal inside a grace restores the Team's paid limits and keeps its hosted bytes (FS-51 and §20.7's renew row).
// The payment clears the grace and its warning metadata in its own transaction. Later passes send no more warnings
// and queue no deletion for that grace.
func TestDowngradeGraceTeamRenewalInsideTheGraceRestoresIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingTeamGraceSetup(t, ctx)
		owner := newKeyNoticePerson(t, ctx, newKeyNoticeEmail("grace-renewing-owner"))
		team := newKeyNoticeTeam(t, ctx, owner)

		downgradeTime := testingFallenTeam(t, ctx, team.networkId)
		end := downgradeTime.Add(90 * testGraceDay)
		deps := &testingGraceDeps{reason: testTeamGraceEndReasonPaymentFailed, mode: server.SidecarDowngradeGraceOn}
		testingGraceStep(ctx, server.NowUtc(), team.networkId, deps)
		step := testingGraceStep(ctx, end.Add(-30*testGraceDay), team.networkId, deps)
		connect.AssertEqual(t, step.warned, 1)
		row := testingGraceRow(t, ctx, team.networkId)
		connect.AssertEqual(t, row.warnedLeadDays != nil && *row.warnedLeadDays == 30, true)
		connect.AssertEqual(t, row.warnedTime != nil, true)
		_, listed := testingOverLimit(t, ctx).GraceNetworks[connect.Id(team.networkId)]
		connect.AssertEqual(t, listed, true)

		// The renewal clears the stored grace before the next pass.
		start, periodEnd := testingTeamPeriod()
		testingAddTeamGrant(t, ctx, team.networkId, start, periodEnd)
		row = testingGraceRow(t, ctx, team.networkId)
		connect.AssertEqual(t, row, downgradeGraceRow{
			exists:          true,
			storedByteCount: testTeamGraceHostedByteCount,
		})
		connect.AssertEqual(t, NetworkTierOfFresh(ctx, team.networkId), NetworkTierTeam)
		_, listed = testingOverLimit(t, ctx).GraceNetworks[connect.Id(team.networkId)]
		connect.AssertEqual(t, listed, false)
		limits := NetworkQuotaLimits(ctx, team.networkId)
		connect.AssertEqual(t, limits.Tier, string(NetworkTierTeam))
		connect.AssertEqual(t, limits.GraceKind, "")
		connect.AssertEqual(t, limits.GraceEndTime == nil, true)
		connect.AssertEqual(t, limits.StoredByteCount, testTeamGraceHostedByteCount)

		step = testingGraceStep(ctx, end.Add(-29*testGraceDay), team.networkId, deps)
		connect.AssertEqual(t, step, downgradeGraceStepResult{})

		// past the old leads and end: nothing more
		sent := modelOutboxMessageCount(ctx, team.networkId, StorageGraceWarningTemplateName)
		for _, at := range []time.Time{end.Add(-7 * testGraceDay), end.Add(-testGraceDay), end.Add(testGraceDay)} {
			step = testingGraceStep(ctx, at, team.networkId, deps)
			connect.AssertEqual(t, step, downgradeGraceStepResult{})
		}
		connect.AssertEqual(t, modelOutboxMessageCount(ctx, team.networkId, StorageGraceWarningTemplateName), sent)
		connect.AssertEqual(t, len(deps.deletes), 0)
		connect.AssertEqual(t, testingGraceRow(t, ctx, team.networkId).endTime == nil, true)
	})
}
