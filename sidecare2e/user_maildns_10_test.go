//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MAILDNS-10: the platform's database comes back older than the selectors a laptop posted.

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/dnshost"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
)

const (
	// Between the two starts of Dana's laptop its selectors end after this long, not after 90 days, and it keeps what it
	// retired this long.
	maildns10Rotate = time.Minute
	maildns10Keep   = 45 * time.Second
	// How long the restore step waits for each name server's diff. The world has one edge behind both, which posts one.
	maildns10DiffWait = 5 * time.Second
	// The part of a token's life after which the laptop refreshes it where it was off past its refresh: none to speak of,
	// since the settings refuse none.
	maildns10Due = 1e-9
	// The site Dana's burner is for.
	maildns10Site = "https://kiln.example"
)

// MAILDNS-10 (INTEGRATION.md section 7.14). Postgres comes back at its dump's age, without the two selectors Dana's
// laptop posted since. The restore lists them, her laptop is told, finds them gone and posts them again, and nothing it
// sends in between is signed under a key nobody can find.
func TestE2eUserMaildns10(t *testing.T) {
	run := newUserVariantRun(t, "MAILDNS-10", "hosted")
	closing := newCaseClose(t, "MAILDNS-10", nil)
	requireUserSdkFixture(t)
	closing.leaveOut("the shop's MX counts each message in the step that sends it", sidecartest.CaseCheckOnce)
	closing.leaveOut("mail to the shop moves no money", sidecartest.CaseCheckMoney)
	closing.leaveOut("a selector's post is in no device's record", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		database := newLife5Database(t)
		defer database.close()
		fix := newMaildnsFix(t, run, closing, nil, WorldBlockSmtpedge, WorldBlockMxedge)
		fix.refusesContracts(t, 3)
		defer fix.world.Close()
		defer fix.space.Close()
		ctx, cancel := fix.world.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		story := openMaildns10(ctx, t, fix, database, false)
		dana, shop := story.dana, fix.world.dnssec.sender
		phone := dana.openPhone(ctx, t, nil)
		defer phone.close(t)
		danaId := dana.network.NetworkId

		// 1. The dump, and then new selectors for Dana's domain and her burner's.
		story.dumpAndRotate(ctx, t)
		dana.sleep(ctx, t, false, func() { story.keepSelectors() })

		// 2 and 3. Postgres is lost and restored. While the restore runs, Dana writes a message: her laptop finds no key at
		// either name server and may post none, so the message waits.
		const heldSubject = "The kiln is warm at last"
		var held *sidecar.MailSendResult
		before := len(shop.Mx().Transactions())
		progress := story.restore(ctx, t, nil, func() {
			for _, lost := range story.lost {
				fix.awaitServed(ctx, t, lost.Owner, "")
			}
			looked := dana.looks(story.lost[0].Owner)
			var err error
			held, err = dana.client.Send(ctx, &sidecar.MailSendArgs{From: dana.address, To: []string{shop.Address("support")}, Subject: heldSubject, Text: dana.writes("Come and see.")})
			if err != nil {
				t.Fatalf("queue a message during the restore: %v", err)
			}
			userRecoveryWait(ctx, t, "the laptop's looks for its key during the restore", func() (bool, error) {
				now := dana.looks(story.lost[0].Owner)
				return looked["ns1"]+2 <= now["ns1"] && looked["ns2"]+2 <= now["ns2"], nil
			})
			story.requireLost(ctx, t)
			if taken := len(shop.Mx().Transactions()); taken != before {
				t.Fatalf("the shop took %d messages signed under a selector the restore lost", taken-before)
			}
		})
		story.requireListed(ctx, t, progress)

		// The restore's end tells the laptop, which looks at both name servers and posts both selectors again. Nothing waits
		// to be signed under the burner's, so only that word can bring it back.
		for _, lost := range story.lost {
			fix.awaitServed(ctx, t, lost.Owner, lost.Value)
			if looked := dana.looks(lost.Owner); looked["ns1"] == 0 || looked["ns2"] == 0 {
				t.Errorf("the laptop posted %s after asking %v", lost.Owner, looked)
			}
		}
		if run.Chaos {
			if err := fix.world.Restart(WorldBlockDnsedge); err != nil {
				t.Fatal(err)
			}
			run.AddFaults(1)
		}

		// 4. The message that waited, a reply from the burner and one from her own address pass DMARC, and the day counts no
		// failure.
		fix.requireSigned(t, fix.judge(ctx, t, story.receiver, dana.taken(ctx, t, held.SendId, heldSubject, before), "the message the restore held"), story.lost[0])
		fix.requireSigned(t, fix.judge(ctx, t, story.receiver, dana.reply(ctx, t, story.burner, "The green vase, again"), "the reply from the burner"), story.lost[1])
		fix.requireSigned(t, fix.judge(ctx, t, story.receiver, dana.send(ctx, t, "Which glaze is it"), "the reply from Dana's address"), story.lost[0])
		fix.requireAggregates(t, story.receiver, 0)

		// The next check reads every record as set, and her phone shows it.
		fix.checkAfter(ctx, t, maildnsFixRetry, danaId)
		if err := maildnsFixAllSet(fix.screen(ctx, t, "phone", phone.app)); err != nil {
			t.Errorf("Dana's records after the restore: %v", err)
		}
		story.requireRetiredAgain(ctx, t)
		closing.Screens().Says("phone", "Burner settings' mail records", dana.domain, "hidden")
		run.Complete()
		closing.finish(ctx, t)
	})
}

// MAILDNS-10's Also: Dana's laptop is off through the restore, whose dump is older than its registration, its mail host
// key and its selectors. At its next start its refresh answers restore_required; the laptop registers again, and its
// selectors and host key are back before it sends.
func TestE2eUserMaildns10LaptopOff(t *testing.T) {
	run := newUserVariantRun(t, "MAILDNS-10", "hosted")
	closing := newCaseClose(t, "MAILDNS-10 with the laptop off", nil)
	requireUserSdkFixture(t)
	closing.leaveOut("the shop's MX counts each message in the step that sends it", sidecartest.CaseCheckOnce)
	closing.leaveOut("mail to the shop moves no money", sidecartest.CaseCheckMoney)
	closing.leaveOut("a selector's post is in no device's record", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		database := newLife5Database(t)
		defer database.close()
		fix := newMaildnsFix(t, run, closing, nil, WorldBlockSmtpedge, WorldBlockMxedge)
		defer fix.world.Close()
		defer fix.space.Close()
		ctx, cancel := fix.world.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		story := openMaildns10(ctx, t, fix, database, true)
		dana, shop := story.dana, fix.world.dnssec.sender
		danaId := dana.network.NetworkId
		clientId := server.Id(dana.laptop.Sidecar().Identity().ClientId)
		hostKeys := model.ListMailHostKeys(ctx, danaId)
		if len(hostKeys) != 1 || hostKeys[0].State != model.MailHostKeyStatePublished {
			t.Fatalf("Dana's laptop receives her mail with %d host keys", len(hostKeys))
		}
		tlsaOwner := maildnsFixRead[string](ctx, t, `SELECT owner FROM network_dns_record WHERE network_id = $1 AND rrtype = $2`, danaId, int(dns.TypeTLSA))
		tlsa, _ := maildnsFixRow(ctx, t, danaId, tlsaOwner, dns.TypeTLSA)
		story.dumpAndRotate(ctx, t)

		// What api hears from the laptop at its next start, in order, and what the shop had taken as it posted its selectors.
		calls := &maildns10Calls{shop: shop}
		before := len(shop.Mx().Transactions())
		dana.sleep(ctx, t, true, func() {
			story.keepSelectors()
			// due at once: the laptop was off past its token's refresh
			refresh := dana.laptop.Settings.TokenRefreshSettings
			refresh.RefreshWindowStart, refresh.RefreshWindowEnd = maildns10Due, maildns10Due
			progress := story.restore(ctx, t, func() {
				// the dump's age: it was taken before the laptop bound this client and served its host key
				for statement, args := range map[string][]any{
					`DELETE FROM sidecar_identity_binding WHERE client_id = $1`:            {clientId},
					`DELETE FROM mail_host_key WHERE network_id = $1`:                      {danaId},
					`DELETE FROM network_dns_record WHERE network_id = $1 AND rrtype = 52`: {danaId},
				} {
					if maildnsFixSql(ctx, t, statement, args...) != 1 {
						t.Fatalf("the restored database holds more or less than one row: %s", statement)
					}
				}
			}, nil)
			story.requireListed(ctx, t, progress, dns.CanonicalName(tlsaOwner)+" TLSA")
			story.requireLost(ctx, t)
			fix.world.T3().Api().SetApiHook(calls.hook)
		})
		defer fix.world.T3().Api().SetApiHook(nil)

		fix.requireSigned(t, fix.judge(ctx, t, story.receiver, dana.send(ctx, t, "Back from the mountains"), "the first message after the restore"), story.lost[0])
		// it posted its host key with its selectors, before that message
		again, _ := maildnsFixRow(ctx, t, danaId, tlsaOwner, dns.TypeTLSA)
		if keys := model.ListMailHostKeys(ctx, danaId); !slices.Equal(again, tlsa) || len(keys) != 1 || !slices.Equal(keys[0].SpkiSha256, hostKeys[0].SpkiSha256) {
			t.Errorf("the laptop sent with %d host keys and %v in the zone, not its host key again", len(keys), again)
		}
		fix.requireSigned(t, fix.judge(ctx, t, story.receiver, dana.reply(ctx, t, story.burner, "The green vase, again"), "the first reply after the restore"), story.lost[1])
		fix.requireAggregates(t, story.receiver, 0)
		calls.requireOrder(t, before, story.lost)
		if maildnsFixRead[int](ctx, t, `SELECT count(*) FROM sidecar_identity_binding WHERE client_id = $1`, clientId) != 1 {
			t.Error("the laptop did not bind its client again")
		}
		story.requireRetiredAgain(ctx, t)
		if run.Chaos {
			if err := fix.world.Restart(WorldBlockDnsedge); err != nil {
				t.Fatal(err)
			}
			run.AddFaults(1)
			fix.awaitServed(ctx, t, story.lost[0].Owner, story.lost[0].Value)
		}
		run.Complete()
		closing.finish(ctx, t)
	})
}

// Dana with her laptop, her burner and the database that will be lost.
type maildns10 struct {
	fix      *maildnsFix
	database *life5Database
	receives bool
	dana     *maildnsFixNetwork
	receiver *sidecartest.DmarcReceiver
	// the burner's address, whose label the product drew
	burner string
	// the selectors the dump holds, and those posted after it: her domain's, then her burner's
	old  []*maildnsFixSelector
	lost []*maildnsFixSelector
}

// Dana has sent from both addresses, and where her laptop only sends, a check found every record as set.
func openMaildns10(ctx context.Context, t testing.TB, fix *maildnsFix, database *life5Database, receives bool) *maildns10 {
	t.Helper()
	dana := fix.open(ctx, t, "dana", receives, nil)
	burner, err := dana.client.CreateBurner(ctx, &sidecar.MailBurnerCreateArgs{Site: maildns10Site})
	if err != nil || burner == nil || burner.Address == "" {
		t.Fatalf("make Dana's burner: %+v, %v", burner, err)
	}
	story := &maildns10{fix: fix, database: database, receives: receives, dana: dana, burner: burner.Address, receiver: fix.hosts.NewReceiver(sidecartest.DmarcRfc9989, nil)}
	fix.judge(ctx, t, story.receiver, dana.send(ctx, t, "Which clay is it"), "Dana's first message")
	fix.judge(ctx, t, story.receiver, dana.reply(ctx, t, story.burner, "The green vase"), "Dana's first reply")
	story.old = story.selectors(ctx, t)
	if !receives {
		// with a receiver online the check asks for its policy host's certificate too, which this world orders none of
		fix.begin(ctx, t, dana.network.NetworkId)
	}
	return story
}

// The live selectors of Dana's domain and her burner's, both served.
func (self *maildns10) selectors(ctx context.Context, t testing.TB) []*maildnsFixSelector {
	t.Helper()
	_, burnerDomain, _ := strings.Cut(self.burner, "@")
	selectors := []*maildnsFixSelector{self.dana.selector(ctx, t, self.dana.domain), self.dana.selector(ctx, t, burnerDomain)}
	for _, selector := range selectors {
		self.fix.awaitServed(ctx, t, selector.Owner, selector.Value)
	}
	return selectors
}

// Dumps the database while the laptop is off. The laptop starts again with both selectors at the end of their time, so
// its next message from each address goes out under a new one.
func (self *maildns10) dumpAndRotate(ctx context.Context, t testing.TB) {
	t.Helper()
	self.dana.sleep(ctx, t, self.receives, func() {
		self.database.dump(ctx, t)
		sender := self.dana.laptop.Settings.Connect.SmtpSender
		sender.DkimRotateTimeout, sender.DkimRetiredKeepTimeout = maildns10Rotate, maildns10Keep
	})
	posted := maildnsFixRead[time.Time](ctx, t, `SELECT max(publish_time) FROM smtp_dkim_key WHERE network_id = $1`, self.dana.network.NetworkId)
	select {
	case <-time.After(time.Until(posted.Add(maildns10Rotate + time.Second))): // the laptop dates its selectors by the answer to their post
	case <-ctx.Done():
		t.Fatalf("waiting for the end of the first selectors' time: %v", ctx.Err())
	}
	self.fix.judge(ctx, t, self.receiver, self.dana.send(ctx, t, "Which glaze did you use"), "the message under the new selector")
	self.fix.judge(ctx, t, self.receiver, self.dana.reply(ctx, t, self.burner, "The green vase, still"), "the reply under the new selector")
	self.lost = self.selectors(ctx, t)
	for index, selector := range self.lost {
		if selector.Selector == self.old[index].Selector {
			t.Fatalf("the laptop kept the selector of %s past its time", selector.Domain)
		}
	}
}

// The laptop's selectors last 90 days again from its next start.
func (self *maildns10) keepSelectors() {
	sender, defaults := self.dana.laptop.Settings.Connect.SmtpSender, sidecar.DefaultSmtpSenderSettings()
	sender.DkimRotateTimeout, sender.DkimRetiredKeepTimeout = defaults.DkimRotateTimeout, defaults.DkimRetiredKeepTimeout
}

// Loses the database and runs section 19.10's dns step over the one the dump gives: writes refused before any block reads the
// zone, the serial above every one the lost database issued, the edges' diffs, the lists, and writes again. older, where
// not nil, takes from the restored database what an older dump would lack; during runs once the changes are listed, with
// writes still refused.
func (self *maildns10) restore(ctx context.Context, t testing.TB, older func(), during func()) *dnsservice.DnsRestoreProgress {
	t.Helper()
	world := self.fix.world
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("restore the zone: %v", err)
		}
	}
	incidentId := server.NewId()
	check(world.Stop(WorldBlockDns))
	self.database.restore(ctx, t, incidentId)
	if older != nil {
		older()
	}
	store, err := dnshost.NewStore(sidecarhost.NewRedis(nil))
	check(err)
	defer store.Close()
	settings := *self.fix.hosts.DnsSettings()
	settings.Restore.DiffWaitSeconds = int(maildns10DiffWait / time.Second)
	settings.Restore.MapWaitSeconds = settings.Restore.DiffWaitSeconds // no interface serves a custom host here
	// the world's edge names no host in its reports, so its served serial is read as the world's api reads it
	step, err := dnsservice.NewRestoreStep(&settings, &dnsservice.RestoreStepDeps{
		Store: store, Restore: &maildns10RestoreStore{RestoreStore: &dnshost.RestoreStore{}, listed: during},
		CustomHostMaps: &dnshost.RestoreStore{}, SoaReader: &worldSoaReader{world: world},
	})
	check(err)
	check(step.SetRestoring(ctx, self.dana.zone.Root, true))
	check(world.Start(WorldBlockDns))
	progress, err := step.Run(ctx, self.dana.zone.Root, sidecar.Id(incidentId))
	check(err)
	if !progress.Done || progress.RestoreSerial == 0 || len(progress.StoppedNs)+len(progress.WaitingNs) != 0 || progress.Listing == nil {
		t.Fatalf("the restore ended as %+v", progress)
	}
	return progress
}

// The restore's lists, with a pause for the case once they are written.
type maildns10RestoreStore struct {
	*dnshost.RestoreStore
	listed func()
}

// Tells the case once a list was made.
func (self *maildns10RestoreStore) ListRestoreChanges(ctx context.Context, root string, incidentId sidecar.Id, keys []dnsservice.DnsRecordKey) (*dnsservice.DnsRestoreListing, error) {
	listing, err := self.RestoreStore.ListRestoreChanges(ctx, root, incidentId, keys)
	if err == nil && self.listed != nil {
		self.listed()
	}
	return listing, err
}

// The restore named, in Dana's network, both selectors it lost and the records in also, and told her admins once.
func (self *maildns10) requireListed(ctx context.Context, t testing.TB, progress *dnsservice.DnsRestoreProgress, also ...string) {
	t.Helper()
	danaId := self.dana.network.NetworkId
	listed := []string{}
	for _, entry := range progress.Listing.Entries {
		if entry.NetworkId != nil && server.Id(*entry.NetworkId) == danaId {
			listed = append(listed, dns.CanonicalName(entry.Owner)+" "+dns.TypeToString[entry.Type])
		}
	}
	// a selector's post writes its key and, at the same name, the row that keeps the zone's wildcard answering the other
	// types there (QD-1190), and the restore lost both
	want := also
	for _, lost := range self.lost {
		owner := dns.CanonicalName(lost.Owner)
		want = append(want, owner+" TXT", owner+" "+dns.TypeToString[dnsservice.DnsCopyType])
	}
	slices.Sort(listed)
	slices.Sort(want)
	if !slices.Equal(listed, want) {
		t.Errorf("the restore listed %v in Dana's network, not %v", listed, want)
	}
	events := 0
	for _, event := range model.GetNetworkAdminEvents(ctx, danaId, 0, 0) {
		if event.Action == model.AdminEventActionDnsRestore && event.TargetId != nil && *event.TargetId == server.Id(progress.IncidentId) {
			events++
		}
	}
	if events != 1 {
		t.Errorf("Dana's admin log names the restore %d times", events)
	}
}

// The restored database holds none of the selectors posted after the dump.
func (self *maildns10) requireLost(ctx context.Context, t testing.TB) {
	t.Helper()
	for index, lost := range self.lost {
		values, _ := maildnsFixRow(ctx, t, self.dana.network.NetworkId, lost.Owner, dns.TypeTXT)
		live := self.dana.selector(ctx, t, lost.Domain)
		if values != nil || live.Selector != self.old[index].Selector {
			t.Fatalf("the restored database has %q at %s, and %s live", values, lost.Owner, live.Selector)
		}
	}
}

// The selectors the laptop had retired came back with the dump. Its posts retired them again, and 7 days later they
// leave the zone, while those it signs under stay.
func (self *maildns10) requireRetiredAgain(ctx context.Context, t testing.TB) {
	t.Helper()
	for index, old := range self.old {
		retired := self.dana.selectors(ctx, t, old.Domain, model.SmtpDkimKeyStateRetired)
		if len(retired) != 1 || retired[0].Selector != old.Selector {
			t.Fatalf("%s has %d retired selectors, not the one the dump brought back", old.Domain, len(retired))
		}
		if live := self.dana.selector(ctx, t, old.Domain); live.Selector != self.lost[index].Selector {
			t.Errorf("%s signs under %s, not %s", old.Domain, live.Selector, self.lost[index].Selector)
		}
	}
	settings := model.DefaultSmtpRetentionSettings()
	result := model.ExpireSmtpDkimKeys(ctx, time.Now().Add(settings.DkimRetiredKeepTimeout+time.Minute), settings)
	if result.RemovedFromDnsCount != len(self.old) || result.FailedCount != 0 {
		t.Errorf("7 days after the posts the sweep answers %+v", result)
	}
	for index, old := range self.old {
		self.fix.awaitServed(ctx, t, old.Owner, "")
		self.fix.awaitServed(ctx, t, self.lost[index].Owner, self.lost[index].Value)
	}
}

// What the laptop asked of api, in order.
type maildns10Calls struct {
	shop *worldInternetSender

	stateLock sync.Mutex
	paths     []string
	codes     []string
	// how many messages the shop had taken when each call ended
	taken []int
}

// Notes each call of the laptop's for its session, its binding and its keys, with how api answered it.
func (self *maildns10Calls) hook(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
	response, err := serve()
	switch request.URL.Path {
	case "/auth/refresh", "/sidecar/bind", "/smtp/dkim-keys":
	default:
		return response, err
	}
	code := "none"
	if err == nil {
		code = fmt.Sprint(response.StatusCode)
		body, readErr := io.ReadAll(response.Body)
		response.Body.Close()
		response.Body = io.NopCloser(bytes.NewReader(body))
		if readErr == nil && bytes.Contains(body, []byte(sidecar.SidecarApiCodeRestoreRequired)) {
			code = sidecar.SidecarApiCodeRestoreRequired
		}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.paths = append(self.paths, request.URL.Path)
	self.codes = append(self.codes, code)
	self.taken = append(self.taken, len(self.shop.Mx().Transactions()))
	return response, err
}

// The laptop refreshed and was told to register again, bound its client, and posted every lost selector while the shop
// had taken no more than before.
func (self *maildns10Calls) requireOrder(t testing.TB, before int, lost []*maildnsFixSelector) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	told, bound, posts := -1, -1, 0
	for index, path := range self.paths {
		switch {
		case path == "/auth/refresh" && self.codes[index] == sidecar.SidecarApiCodeRestoreRequired && told < 0:
			told = index
		case path == "/sidecar/bind" && self.codes[index] == "200" && bound < 0:
			bound = index
		case path == "/smtp/dkim-keys" && self.codes[index] == "200" && self.taken[index] == before:
			posts++
		}
	}
	if told < 0 || bound < told || posts < len(lost) {
		t.Errorf("after the restore the laptop called %v, answered %v, with the shop at %v messages after %d", self.paths, self.codes, self.taken, before)
	}
}
