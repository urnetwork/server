//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MAILDNS-15 (INTEGRATION.md section 7.17): no request, link, copied record, key or repair of one network names another.
// Dee, who owns the Team rival, gets nothing for acme's domain and cannot change a link acme's app made. Once acme has
// dropped the domain and rival has verified it, the records left at its DNS host still lead to acme's label, which
// rival's check calls wrong, and only then is rival offered its own names. acme's devices post no key under rival's.
//
// DESIGN-NAMES.md's S6, in which a released alias goes to a claimant whose mail there stays off, is not built. Today's
// rule is stricter and is what the last step holds: the name of a released alias is nobody's again.

package sidecare2e

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
)

// See the file's comment.
func TestE2eUserMaildns15(t *testing.T) {
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "MAILDNS-15", nil)
	run := newSafeQualification(t, "MAILDNS-15", "hosted", 3)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultUserMaildnsSettings()
		settings.CaseTimeout = 4*time.Minute + 30*time.Second
		settings.Blocks = []string{WorldBlockMxedge}
		world := newUserMaildnsWorld(t, closing, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), settings.CaseTimeout)
		defer cancel()
		host := world.connectHost()
		const domain = userMaildnsDomain

		acme := world.addTeam(ctx, t, "acme", nil, nil)
		acme.keepNote(ctx, t, closing, "Ana's laptop")
		rival := world.addTeam(ctx, t, "rival", nil, nil)
		acme.addDomain(ctx, t, domain, WorldDnsHostConnect)
		ana := acme.openApp(ctx, t, acme.team.Owner.Root, acme.laptop, nil)
		defer ana.close()
		dee := rival.openApp(ctx, t, rival.team.Owner.Root, rival.laptop, nil)
		defer dee.close()
		names := append(userMaildnsDelegated(domain), "MX "+domain)

		// 1. Dee's app gets no link and no record for acme's domain, however the request names its groups, and neither
		// network's request can name a variable: api takes them from its own rows.
		if view := ana.checkNow(ctx, t, domain); view.state("MX "+domain) != "missing no_record" {
			t.Fatalf("before the setup the app shows\n%s", view)
		}
		for _, groups := range [][]string{{"delegate", "mx"}, {"delegate"}, {"dmarc"}, {"managed"}} {
			if refused := dee.change(t, map[string]any{"domain": domain, "groups": groups}); refused.Ok || refused.ApplyUrl != "" || len(refused.Records) != 0 {
				t.Errorf("rival's app got %v for acme's domain: %+v", groups, refused)
			}
		}
		if refused := dee.change(t, map[string]any{"domain": domain, "manage": true}); refused.Ok || len(refused.Records) != 0 {
			t.Errorf("rival's app took over the policy of acme's domain: %+v", refused)
		}
		named := map[string]any{"domain": domain, "groups": []string{"delegate", "mx"}, "net": rival.label, "acme": "aaaaaaaaaaaaaaaaaaaaaaaaaa", "tok": "bbbbbbbbbbbbbbbbbbbbbbbbbb"}
		if status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/dns/connect", rival.team.Owner.Root, named); err != nil || status != http.StatusForbidden {
			t.Errorf("rival's own request for acme's domain answered %d %s, %v", status, body, err)
		}
		change := ana.connect(t, domain, "delegate", "mx")
		apply, err := url.Parse(change.ApplyUrl)
		if err != nil || apply.Query().Get("net") != acme.label {
			t.Fatalf("acme's link is %q: %v", change.ApplyUrl, err)
		}
		if status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/dns/connect", acme.team.Owner.Root, named); err != nil ||
			status == http.StatusOK && (strings.Contains(string(body), rival.label) || strings.Contains(string(body), "aaaaaaaaaaaaaaaaaaaaaaaaaa")) {
			t.Errorf("a request of acme's that names rival's label answered %d %s, %v", status, body, err)
		}
		run.pass(t, world.World, 0)

		// 2. acme's link with any of its variables changed to rival's, or with no signature, opens no consent screen.
		rivalToken, err := worldNetworkReportToken(ctx, rival.team.NetworkId, world.HostsSettings().DnsRoot)
		if err != nil {
			t.Fatal(err)
		}
		for _, forged := range []struct{ name, value string }{
			{"net", rival.label}, {"tok", rivalToken}, {"acme", "aaaaaaaaaaaaaaaaaaaaaaaaaa"}, {"domain", userMaildnsLabsDomain}, {"groupId", "delegate,mx,dmarc"},
		} {
			altered := *apply
			query := altered.Query()
			if query.Get(forged.name) == "" || query.Get(forged.name) == forged.value {
				t.Fatalf("the link's %s is %q", forged.name, query.Get(forged.name))
			}
			query.Set(forged.name, forged.value)
			altered.RawQuery = query.Encode()
			if consent, err := host.OpenApply(ctx, altered.String(), host.Account(domain)); !errors.Is(err, sidecartest.ErrFakeDnsHostSignature) || consent != nil {
				t.Errorf("the link with its %s changed opened %+v, %v", forged.name, consent, err)
			}
		}
		unsigned := *apply
		query := unsigned.Query()
		query.Set("net", rival.label)
		query.Del("sig")
		unsigned.RawQuery = query.Encode()
		if consent, err := host.OpenApply(ctx, unsigned.String(), host.Account(domain)); err == nil || consent != nil {
			t.Errorf("a link with no signature opened %+v", consent)
		}
		target := func(team *userMaildnsTeam) string {
			t.Helper()
			console := team.console(ctx, t)
			if len(console.CustomDomains) != 1 || console.CustomDomains[0].AcmeChallengeTarget == "" {
				t.Fatalf("the console shows the domains %+v", console.CustomDomains)
			}
			return console.CustomDomains[0].AcmeChallengeTarget
		}
		consent, err := host.OpenApply(ctx, change.ApplyUrl, host.Account(domain))
		if err != nil {
			t.Fatalf("the DNS host refused acme's own link: %v", err)
		}
		acmeTarget := target(acme)
		if foreign := acme.foreignNames(acmeTarget, consent.Screen.Added...); len(foreign) != 0 || len(consent.Screen.Added) != 7 {
			t.Errorf("acme's consent screen adds %v, of which %v are not acme's", consent.Screen.Added, foreign)
		}
		if err := consent.Approve(ctx); err != nil {
			t.Fatal(err)
		}
		mine := ana.checkNowAfter(ctx, t, settings.CacheLife, domain)
		if mine.Prompt != "hidden" || mine.state("MX "+domain) != "ok" {
			t.Fatalf("with acme's link applied the app shows\n%s", mine)
		}
		if foreign := acme.foreignNames(acmeTarget, mine.wants()...); len(foreign) != 0 {
			t.Errorf("acme's rows name %v", foreign)
		}
		run.pass(t, world.World, 1)

		// 3. acme drops the domain, which rival registers: nothing is offered until rival has proven it. Then the records
		// that still lead to acme's label read wrong in rival's app, and what it offers is rival's own.
		ana.removeDomain(t, domain)
		rival.takeDomain(ctx, t, domain, host, func() {
			if refused := dee.change(t, map[string]any{"domain": domain, "groups": []string{"delegate", "mx"}}); refused.Ok || refused.ApplyUrl != "" || len(refused.Records) != 0 {
				t.Errorf("before it proved the domain rival is offered %+v", refused)
			}
			if view := dee.view(ctx, t, domain); view.SidecarMailDomain != nil {
				t.Errorf("before it proved the domain rival's app lists\n%s", view)
			}
		})
		moved := dee.checkNowAfter(ctx, t, settings.CacheLife, domain)
		for _, name := range names {
			record := moved.records[name]
			wrong := record != nil && record.State == "wrong" && record.Reason == "unexpected_value" &&
				(strings.Contains(record.Have, acme.label) || strings.TrimSuffix(record.Have, ".") == strings.TrimSuffix(acmeTarget, "."))
			if strings.HasPrefix(name, "NS ") {
				// the delegated selectors lead to URnetwork's name servers, whosever the domain is, and name no network. They
				// answer for rival once it is shown the records.
				wrong = record != nil && !strings.Contains(record.Have, acme.label)
			}
			if !wrong {
				t.Errorf("rival's app shows %s, which still leads to acme's names, as %+v", name, record)
			}
		}
		rivalTarget := target(rival)
		if foreign := rival.foreignNames(rivalTarget, moved.wants()...); len(foreign) != 0 {
			t.Errorf("rival's rows want %v", foreign)
		}
		if view := ana.view(ctx, t, domain); view.SidecarMailDomain != nil {
			t.Errorf("acme's app still lists the domain rival verified:\n%s", view)
		}
		closing.Screens().Showed("Dee's phone", "mail records", moved.String())
		closing.Screens().Says("Dee's phone", "mail records", domain, "wrong")
		// neither a check nor a press of Fix changes the DNS host or acme's own zone
		edits := len(host.Edits())
		if fixes := dee.pressFix(ctx, t); slices.ContainsFunc(fixes, func(fix string) bool { return strings.Contains(fix, acme.apex) }) {
			t.Errorf("rival's Fix offers to change acme's records: %q", fixes)
		}
		dee.checkNow(ctx, t, domain)
		if len(host.Edits()) != edits {
			t.Error("rival's fix changed the DNS host by itself")
		}
		if values, _ := world.resolve(ctx, t, acme.apex, dns.TypeMX); !slices.Equal(values, []string{"10 mx." + acme.apex + "."}) {
			t.Errorf("after rival's fix acme's own MX record is %q", values)
		}
		// acme's old link is of a domain that is no longer its own, and is refused where rival's is taken
		change = dee.connect(t, domain, "delegate")
		apply, err = url.Parse(change.ApplyUrl)
		if err != nil || apply.Query().Get("net") != rival.label || apply.Query().Get("tok") != rivalToken {
			t.Fatalf("rival's link is %q: %v", change.ApplyUrl, err)
		}
		consent, err = host.OpenApply(ctx, change.ApplyUrl, host.Account(domain))
		if err != nil {
			t.Fatalf("the DNS host refused rival's own link: %v", err)
		}
		if foreign := rival.foreignNames(rivalTarget, consent.Screen.Added...); len(foreign) != 0 {
			t.Errorf("rival's consent screen adds %v, of which %v are not rival's", consent.Screen.Added, foreign)
		}
		if err := consent.Approve(ctx); err != nil {
			t.Fatal(err)
		}
		taken := dee.checkNowAfter(ctx, t, settings.CacheLife, domain)
		for _, name := range userMaildnsDelegated(domain) {
			if state := taken.state(name); state != "ok" && state != "by_design no_receiver" {
				t.Errorf("with rival's link applied its app shows %s as %q", name, state)
			}
		}
		if state := taken.state("MX " + domain); state != "wrong unexpected_value" {
			t.Errorf("the MX record rival left leads to acme's label and reads %q", state)
		}
		if t.Failed() {
			t.Logf("rival's app:\n%s\n%s", taken, strings.Join(world.recordLines(t, host, domain), "\n"))
		}

		// A device of acme's posts a key under rival's zone and under the domain that is rival's now: each is refused, and no
		// name server ever answers it.
		for _, foreign := range []string{rival.apex, domain} {
			selector, public := newUserMaildnsSelector(t)
			result, err := (&worldDkimPublisher{world: world.World, device: acme.laptop}).SmtpDkimKeys(ctx, &sidecar.SmtpDkimKeysArgs{
				Publish: []*sidecar.SmtpDkimKeyPublish{{Selector: selector, Domain: foreign, PublicKey: public}},
			})
			if err == nil || !strings.Contains(err.Error(), "answered 4") {
				t.Errorf("acme's device posted a DKIM key for %s: %+v, %v", foreign, result, err)
			}
			held := 0
			if err := server.HandleError(func() {
				server.Db(ctx, func(conn server.PgConn) {
					server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM smtp_dkim_key WHERE selector = $1`, selector).Scan(&held))
				})
			}); err != nil || held != 0 {
				t.Errorf("the refused key of %s has %d rows, %v", foreign, held, err)
			}
		}

		// 4. acme's alias, released and dead after its 90 days, is no other network's: neither rival's name nor its alias.
		for _, team := range []*userMaildnsTeam{acme, rival} {
			if err := world.VerifyNetwork(ctx, team.team.WorldNetwork, false, nil); err != nil {
				t.Fatal(err)
			}
		}
		alias := acme.team.networkName
		if status, claimed := acme.claimAlias(ctx, t, alias); claimed == nil || claimed.State != sidecar.DnsAliasStateLive {
			t.Fatalf("acme's claim of its alias answered %d %+v", status, claimed)
		}
		released := userTeamDomainCall[sidecar.DnsAliasAnswer](t, ctx, world.World, http.MethodPost, "/network/dns/alias-release", acme.team.Owner.Root, &sidecar.DnsAliasReleaseRequest{Name: alias})
		if released.State != sidecar.DnsAliasStateRetiring || released.TombstoneTime == nil {
			t.Fatalf("acme's release of its alias answered %+v", released)
		}
		renamed := userTeamDomainCall[controller.ChangeNetworkNameResult](t, ctx, world.World, http.MethodPost, "/account/change-name", acme.team.Owner.Root,
			&controller.ChangeNetworkNameArgs{NewName: worldTeamNetworkName("formeracme")})
		if renamed.Error != nil {
			t.Fatalf("acme's new name: %+v", renamed.Error)
		}
		// the hold every released name has for a day passes, and the alias's 90 days
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_name_reclaim WHERE old_name = $1`, alias))
		})
		if count, _, err := model.TombstoneRetiredDnsAliases(ctx, released.TombstoneTime.Add(time.Minute)); err != nil || count != 1 {
			t.Fatalf("the alias's 90 days ended %d aliases, %v", count, err)
		}
		if taken := userTeamDomainCall[controller.ChangeNetworkNameResult](t, ctx, world.World, http.MethodPost, "/account/change-name", rival.team.Owner.Root,
			&controller.ChangeNetworkNameArgs{NewName: alias}); taken.Error == nil {
			t.Errorf("rival took the name of acme's dead alias: %+v", taken)
		}
		if status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/dns/alias-claim", rival.team.Owner.Root, &sidecar.DnsAliasClaimRequest{Name: alias}); err != nil || status != http.StatusConflict {
			t.Errorf("rival's claim of acme's dead alias answered %d %s, %v", status, body, err)
		}
		world.flush()
		aliasName := alias + "." + strings.TrimSuffix(world.dnssec.root, ".")
		if values, _ := world.resolve(ctx, t, aliasName, dns.TypeMX); len(values) != 0 {
			t.Errorf("acme's dead alias takes mail at %q", values)
		}
		if view := dee.view(ctx, t, aliasName); view.SidecarMailDomain != nil {
			t.Errorf("rival's app lists acme's dead alias:\n%s", view)
		}
		run.pass(t, world.World, 2)

		closing.expect(
			acme.caseNetwork(map[string]sidecar.Id{"Ana's laptop": acme.laptop.Sidecar().Identity().SidecarId, "Ana's phone": ana.sidecarId()},
				"repo_create(directory) by Ana's laptop", "repo_create(mailcfg) by Ana's laptop", "repo_create(mailbox) by Ana's laptop",
				"repo_create by Ana's laptop", "repo_grant by Ana's laptop", "sidecar_admit by Ana's laptop"),
			rival.caseNetwork(map[string]sidecar.Id{"Dee's laptop": rival.laptop.Sidecar().Identity().SidecarId, "Dee's phone": dee.sidecarId()},
				"repo_create(directory) by Dee's laptop", "repo_create(mailcfg) by Dee's laptop", "repo_create(mailbox) by Dee's laptop",
				"sidecar_admit by Dee's laptop"),
		)
		closing.finish(ctx, t)
		run.report(t)
	})
}
