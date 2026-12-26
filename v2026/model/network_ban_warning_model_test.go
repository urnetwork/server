package model

// Warn first, ban on repeat (network_ban_warning_model.go; owner 2026-12-20).
// A hosted proxy SMTP attempt used to ban its network at once
// (network_ban_model.go). Now the first attempt warns the network (a warning
// record, its email to the admin, the proxies list's notice) and does not ban
// it; a repeat after the warning's fix window, while the warning lasts, bans
// it; and an attempt after the warning ended warns again. Every time is the
// test's own: the attempts carry it, and nothing waits on a real clock.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// The test's clock: a fixed start, and every attempt at an offset from it.
var networkBanWarningTestStart = time.Date(2026, time.March, 1, 12, 30, 0, 0, time.UTC)

// The warning emails owed to the network, oldest first.
func networkBanWarningTestEmails(t testing.TB, ctx context.Context, networkId server.Id) (emails []*AccountMessage) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT message_id, user_auth, template_json::text
				FROM account_message_outbox
				WHERE network_id = $1 AND template_name = $2
				ORDER BY create_time, message_key
			`,
			networkId,
			NetworkSmtpWarningTemplateName,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				message := &AccountMessage{}
				server.Raise(result.Scan(&message.MessageId, &message.UserAuth, &message.TemplateJson))
				emails = append(emails, message)
			}
		})
	})
	return
}

func requireNetworkSmtpWarning(t testing.TB, warning *NetworkSmtpWarning, warnTime time.Time) {
	t.Helper()
	if warning == nil {
		t.Fatalf("no warning, want one at %s", warnTime)
	}
	if !warning.WarnTime.Equal(warnTime) ||
		!warning.RepeatBanStartTime.Equal(warnTime.Add(24*time.Hour)) ||
		!warning.RepeatBanEndTime.Equal(warnTime.Add(30*24*time.Hour)) {
		t.Fatalf("warning = %s, %s, %s; want %s and a day and 30 days after it", warning.WarnTime, warning.RepeatBanStartTime, warning.RepeatBanEndTime, warnTime)
	}
}

// (a) A network's first hosted proxy SMTP attempt warns it and does not ban
// it: the network keeps its hosted proxies and mints as before, the warning is
// recorded and reported, and one email is owed to the admin. Another attempt
// in the warning's fix window, from another of its proxies, changes nothing:
// no ban, no second warning or email. Another network is untouched.
func TestHostedProxySmtpFirstAttemptWarnsAndDoesNotBan(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		network := newProxyTrimTestNetwork(t, ctx, "smtpwarnfirst", 2, 0)
		other := newProxyTrimTestNetwork(t, ctx, "smtpwarnother", 1, 0)
		settings := DefaultNetworkBanWarningSettings()

		warnings := func() float64 {
			return testutil.ToFloat64(networkBanWarningsCounter.WithLabelValues(NetworkBanReasonHostedProxySmtp))
		}
		bans := func() float64 {
			return testutil.ToFloat64(networkBansCounter.WithLabelValues(NetworkBanReasonHostedProxySmtp))
		}
		warningsBefore, bansBefore := warnings(), bans()

		now := networkBanWarningTestStart
		networkId, attempt, found := RecordNetworkSmtpAttemptOfClient(ctx, network.proxies[0], now, settings)
		if NetworkBanned(ctx, network.networkId) {
			t.Fatal("the network's first hosted proxy smtp attempt banned it, want a warning only")
		}
		connect.AssertEqual(t, found, true)
		connect.AssertEqual(t, networkId, network.networkId)
		connect.AssertEqual(t, attempt.Outcome, NetworkSmtpAttemptWarned)
		connect.AssertEqual(t, attempt.Banned, false)
		requireNetworkSmtpWarning(t, attempt.Warning, now)
		connect.AssertEqual(t, warnings(), warningsBefore+1)
		connect.AssertEqual(t, bans(), bansBefore)

		// the network keeps working: its proxies stay, and it mints a new one
		connect.AssertEqual(t, len(proxyTrimTestActive(t, ctx, network.proxies)), 2)
		proxyTrimTestCreateClient(t, network.session, true)

		// the proxies list reports the warning while it lasts
		requireNetworkSmtpWarning(t, GetNetworkSmtpWarning(ctx, network.networkId, now.Add(time.Hour), settings), now)
		connect.AssertEqual(t, GetNetworkSmtpWarning(ctx, other.networkId, now.Add(time.Hour), settings) == nil, true)

		// one email to the admin's sign-in address, with the warning's times
		emails := networkBanWarningTestEmails(t, ctx, network.networkId)
		connect.AssertEqual(t, len(emails), 1)
		connect.AssertEqual(t, emails[0].UserAuth, strings.ToLower(network.networkId.String()+"@bringyour.com"))
		var emailed NetworkSmtpWarning
		connect.AssertEqual(t, json.Unmarshal([]byte(emails[0].TemplateJson), &emailed), nil)
		requireNetworkSmtpWarning(t, &emailed, now)

		// the same incident, from another proxy, a minute and nearly a day
		// later: nothing more
		for _, offset := range []time.Duration{time.Minute, 24*time.Hour - time.Second} {
			_, attempt, _ = RecordNetworkSmtpAttemptOfClient(ctx, network.proxies[1], now.Add(offset), settings)
			if NetworkBanned(ctx, network.networkId) {
				t.Fatalf("an attempt %s after the warning, in its fix window, banned the network", offset)
			}
			connect.AssertEqual(t, attempt.Outcome, NetworkSmtpAttemptFixWindow)
			requireNetworkSmtpWarning(t, attempt.Warning, now)
		}
		connect.AssertEqual(t, len(networkBanWarningTestEmails(t, ctx, network.networkId)), 1)
		connect.AssertEqual(t, warnings(), warningsBefore+1)
		connect.AssertEqual(t, bans(), bansBefore)
		connect.AssertEqual(t, len(proxyTrimTestActive(t, ctx, network.proxies)), 2)

		connect.AssertEqual(t, NetworkBanned(ctx, other.networkId), false)
		connect.AssertEqual(t, len(networkBanWarningTestEmails(t, ctx, other.networkId)), 0)
	})
}

// (b) A repeat within 30 days of the warning, after its fix window, bans the
// network as before: the ban is recorded and the network's hosted proxies are
// removed. The first network repeats just as its fix window ends, the second
// just before its warning ends.
func TestHostedProxySmtpRepeatWithinThirtyDaysBans(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		settings := DefaultNetworkBanWarningSettings()
		now := networkBanWarningTestStart

		for i, repeatOffset := range []time.Duration{24 * time.Hour, 30*24*time.Hour - time.Second} {
			network := newProxyTrimTestNetwork(t, ctx, fmt.Sprintf("smtpwarnrepeat%d", i), 2, 0)

			_, attempt, _ := RecordNetworkSmtpAttemptOfClient(ctx, network.proxies[0], now, settings)
			if NetworkBanned(ctx, network.networkId) {
				t.Fatalf("network %d: the first hosted proxy smtp attempt banned it, want a warning only", i)
			}
			connect.AssertEqual(t, attempt.Outcome, NetworkSmtpAttemptWarned)

			_, attempt, _ = RecordNetworkSmtpAttemptOfClient(ctx, network.proxies[1], now.Add(repeatOffset), settings)
			if !NetworkBanned(ctx, network.networkId) {
				t.Fatalf("network %d: a repeat %s after the warning did not ban it", i, repeatOffset)
			}
			connect.AssertEqual(t, attempt.Outcome, NetworkSmtpAttemptBanned)
			connect.AssertEqual(t, attempt.Banned, true)
			requireNetworkSmtpWarning(t, attempt.Warning, now)
			count, reason := networkBanTestCount(t, ctx, network.networkId)
			connect.AssertEqual(t, count, 1)
			connect.AssertEqual(t, reason, NetworkBanReasonHostedProxySmtp)
			connect.AssertEqual(t, len(proxyTrimTestActive(t, ctx, network.proxies)), 0)

			// a banned network stays banned, and owes no more email
			_, attempt, _ = RecordNetworkSmtpAttemptOfClient(ctx, network.proxies[0], now.Add(40*24*time.Hour), settings)
			connect.AssertEqual(t, attempt.Outcome, NetworkSmtpAttemptBanned)
			connect.AssertEqual(t, attempt.Banned, false)
			connect.AssertEqual(t, NetworkBanned(ctx, network.networkId), true)
			connect.AssertEqual(t, len(networkBanWarningTestEmails(t, ctx, network.networkId)), 1)
		}
	})
}

// (c) An attempt 30 days or more after the warning warns again and does not
// ban: a new warning from that time, a new email, and the windows start over,
// so a repeat after the new warning's fix window bans.
func TestHostedProxySmtpAttemptAfterThirtyDaysWarnsAgain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		network := newProxyTrimTestNetwork(t, ctx, "smtpwarnagain", 1, 0)
		settings := DefaultNetworkBanWarningSettings()
		first := networkBanWarningTestStart

		_, attempt, _ := RecordNetworkSmtpAttemptOfClient(ctx, network.proxies[0], first, settings)
		if NetworkBanned(ctx, network.networkId) {
			t.Fatal("the first hosted proxy smtp attempt banned the network, want a warning only")
		}
		connect.AssertEqual(t, attempt.Outcome, NetworkSmtpAttemptWarned)

		// the warning ends 30 days after it: the list no longer reports it
		second := first.Add(30 * 24 * time.Hour)
		connect.AssertEqual(t, GetNetworkSmtpWarning(ctx, network.networkId, second.Add(-time.Second), settings) != nil, true)
		connect.AssertEqual(t, GetNetworkSmtpWarning(ctx, network.networkId, second, settings) == nil, true)

		_, attempt, _ = RecordNetworkSmtpAttemptOfClient(ctx, network.proxies[0], second, settings)
		if NetworkBanned(ctx, network.networkId) {
			t.Fatal("an attempt 30 days after the warning banned the network, want a new warning")
		}
		connect.AssertEqual(t, attempt.Outcome, NetworkSmtpAttemptWarned)
		requireNetworkSmtpWarning(t, attempt.Warning, second)
		requireNetworkSmtpWarning(t, GetNetworkSmtpWarning(ctx, network.networkId, second, settings), second)
		emails := networkBanWarningTestEmails(t, ctx, network.networkId)
		connect.AssertEqual(t, len(emails), 2)
		var emailed NetworkSmtpWarning
		connect.AssertEqual(t, json.Unmarshal([]byte(emails[1].TemplateJson), &emailed), nil)
		requireNetworkSmtpWarning(t, &emailed, second)
		connect.AssertEqual(t, len(proxyTrimTestActive(t, ctx, network.proxies)), 1)

		// the new warning's fix window, then its repeat
		_, attempt, _ = RecordNetworkSmtpAttemptOfClient(ctx, network.proxies[0], second.Add(time.Hour), settings)
		connect.AssertEqual(t, attempt.Outcome, NetworkSmtpAttemptFixWindow)
		connect.AssertEqual(t, NetworkBanned(ctx, network.networkId), false)
		_, attempt, _ = RecordNetworkSmtpAttemptOfClient(ctx, network.proxies[0], second.Add(25*time.Hour), settings)
		connect.AssertEqual(t, attempt.Outcome, NetworkSmtpAttemptBanned)
		connect.AssertEqual(t, NetworkBanned(ctx, network.networkId), true)
	})
}

// Attempts of one network at once, from many proxies: exactly one warns and
// owes the email, and none bans, however they interleave.
func TestHostedProxySmtpAttemptsAtOnceWarnOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		network := newProxyTrimTestNetwork(t, ctx, "smtpwarnatonce", 6, 0)
		settings := DefaultNetworkBanWarningSettings()
		now := networkBanWarningTestStart

		outcomes := make(chan NetworkSmtpAttemptOutcome, len(network.proxies))
		for _, clientId := range network.proxies {
			go func() {
				_, attempt, _ := RecordNetworkSmtpAttemptOfClient(ctx, clientId, now, settings)
				outcomes <- attempt.Outcome
			}()
		}
		counts := map[NetworkSmtpAttemptOutcome]int{}
		for range network.proxies {
			counts[<-outcomes] += 1
		}
		connect.AssertEqual(t, counts[NetworkSmtpAttemptWarned], 1)
		connect.AssertEqual(t, counts[NetworkSmtpAttemptFixWindow], len(network.proxies)-1)
		connect.AssertEqual(t, NetworkBanned(ctx, network.networkId), false)
		connect.AssertEqual(t, len(networkBanWarningTestEmails(t, ctx, network.networkId)), 1)
	})
}

// The proxies list (GET /network/proxies) reports a network's live warning as
// smtp_warning, with its three times, and nothing for a network with none.
func TestNetworkProxiesListReportsTheSmtpWarning(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		network := newProxyTrimTestNetwork(t, ctx, "smtpwarnlist", 1, 0)
		other := newProxyTrimTestNetwork(t, ctx, "smtpwarnlistother", 1, 0)
		settings := DefaultNetworkBanWarningSettings()

		result, err := GetNetworkProxies(network.session)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.SmtpWarning == nil, true)

		now := server.NowUtc()
		RecordNetworkSmtpAttemptOfClient(ctx, network.proxies[0], now, settings)

		result, err = GetNetworkProxies(network.session)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(result.Clients), 1)
		requireNetworkSmtpWarning(t, result.SmtpWarning, now)
		listJson, err := json.Marshal(result)
		connect.AssertEqual(t, err, nil)
		var list struct {
			SmtpWarning map[string]string `json:"smtp_warning"`
		}
		connect.AssertEqual(t, json.Unmarshal(listJson, &list), nil)
		for _, field := range []string{"warn_time", "repeat_ban_start_time", "repeat_ban_end_time"} {
			if list.SmtpWarning[field] == "" {
				t.Fatalf("smtp_warning lacks %s: %s", field, listJson)
			}
		}

		result, err = GetNetworkProxies(other.session)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.SmtpWarning == nil, true)
		listJson, err = json.Marshal(result)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, strings.Contains(string(listJson), "smtp_warning"), false)
	})
}
