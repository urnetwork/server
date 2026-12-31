//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SITE-5: a team read in a browser. Ana owns the team and has her phone, Ben is an Admin and Cleo a member, each with a
// phone. Ben and Cleo open ur.io's page under Node (user_site_page_test.go): the page's own client, the key origin's
// frame and its Worker, on the team's real services behind the world's front.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// What the team's people share before anyone opens a browser.
const (
	site5RepoName   = "Release meetings"
	site5NotesPath  = "team/meeting.txt"
	site5AgendaPath = "team/old-agenda.txt"
	// What every fixture account signs in to ur.io with (model.Testing_CreateNetwork).
	site5Password = "password"
)

// One person of the team: their membership and their phone.
type site5Person struct {
	*WorldTeamMember
	phone *sidecart3.T3Device
}

// The team before the browsers.
type site5Team struct {
	*WorldTeam
	world *userVariantWorld
	// Ana's computer, which founded the team, and her phone's app
	ana       *sidecart3.T3Device
	anaPhone  *userSdkPhone
	ben, cleo *site5Person
	// what Cleo wrote for Ben, in a repo Ana made and announced, and the drop Ana asked for in it
	repoId sidecar.Id
	notes  string
	dropId sidecar.Id
	// Ben's own network, open beside the team, with his computer there and the browser as a device of it
	home         *sidecart3.T3Network
	homeComputer *sidecart3.T3Device
	homePage     sidecar.Id
}

// What the page shows of the team's people and rules.
type site5ConfigView struct {
	Config struct {
		NetworkId string `json:"network_id"`
		Members   []struct {
			MemberId string   `json:"member_id"`
			Role     string   `json:"role"`
			Emails   []string `json:"emails"`
		} `json:"members"`
		Sidecars []struct {
			SidecarId string `json:"sidecar_id"`
			MemberId  string `json:"member_id"`
			ReadOnly  bool   `json:"read_only"`
			State     string `json:"state"`
		} `json:"sidecars"`
		Tags   []struct{ Name string } `json:"tags"`
		Policy *struct {
			HasDocument bool `json:"has_document"`
			Source      *struct {
				Text string `json:"text"`
			} `json:"source"`
		} `json:"policy"`
	} `json:"config"`
}

// What the page shows of one record log.
type site5RecordView struct {
	Record struct {
		LogId   string `json:"log_id"`
		Entries []struct {
			EntryId         string `json:"entry_id"`
			WriterSidecarId string `json:"writer_sidecar_id"`
			RunId           string `json:"run_id"`
			Kind            string `json:"kind"`
			Source          string `json:"source"`
			State           string `json:"state"`
			BodyInvalid     bool   `json:"body_invalid"`
			BodyBase64      string `json:"body_base64"`
		} `json:"entries"`
	} `json:"record"`
}

// SITE-5. Ben signs in on ur.io, his phone admits the browser, and he reads the team: its people and roles, its rules,
// its directory, its drops and a record Cleo shared. He approves his new computer on the page, as his phone would, and his
// phone admits another browser of his (TestE2eUserSite5OtherBrowser). Cleo's browser only reads. Ana removes Ben's browser
// while the page is open.
func TestE2eUserSite5(t *testing.T) {
	run := newUserVariantRun(t, "SITE-5", "node")
	closing := newCaseClose(t, "SITE-5", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantHosted)
		benSettings, cleoSettings, secondSettings := DefaultSitePageSettings(), DefaultSitePageSettings(), DefaultSitePageSettings()
		benSettings.Name, benSettings.Address = "ben's browser", "127.0.0.31:8081"
		cleoSettings.Name, cleoSettings.Address = "cleo's browser", "127.0.0.31:8082"
		secondSettings.Name, secondSettings.Address = "ben's other browser", "127.0.0.31:8083"
		keepers := []func(page *sitePage){}
		tees := []func(device string, head []byte, body []byte){}
		for _, browser := range []*sitePageSettings{benSettings, cleoSettings, secondSettings} {
			keepers = append(keepers, browser.keepCredentials(settings))
			tees = append(tees, settings.Ingress.Tee)
		}
		settings.Ingress.Tee = func(device string, head []byte, body []byte) {
			for _, tee := range tees {
				tee(device, head, body)
			}
		}
		// the page's own socket brings it the team's hints
		settings.Configure = append(settings.Configure, admitSitePageOrigin, closing.join)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		team := newSite5Team(ctx, t, world, "Cleo's fixture team meeting notes "+privacy.Canary("notes")+"\n")

		// Ben signs in on ur.io and picks his team, and his phone admits the browser
		console := newSitePage(ctx, t, world, benSettings)
		signInSite5(ctx, t, console, team.ben, sidecar.Id(team.NetworkId))
		if hello := console.Open(ctx, t, "team"); !hello.MemberDevice || !hello.BrowserStorageClear {
			t.Errorf("the page does not say what a browser device is: %+v", hello)
		}
		if view := console.Request(ctx, t, "team", "config_view", nil); view.Ok {
			t.Fatalf("a browser nobody admitted reads the team: %s", view.raw)
		}
		console.Enroll(ctx, t, "team")
		// the team's record says that this device of his runs in a browser (owner decision 1436)
		benPage := approveSite5(ctx, t, console, "team", team.ben.phone, sidecar.BrowserAdmissionMemberPage)
		team.requireDevice(ctx, t, benPage, team.ben, team.ben.phone.Sidecar().Identity().SidecarId, uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_BROWSER))

		// he reads the team there, though one call of his browser to the vault host is refused, or its answer lost
		disturbed := run.DisturbDevice(t, world, 0, 1, userVariantFault{Device: benSettings.Name, Service: "evs"})
		team.requireConfig(ctx, t, console, benPage, false)
		team.requireDirectory(ctx, t, console)
		team.requireDrops(ctx, t, console)
		notesShown := team.requireNotes(ctx, t, console)
		archive := team.shareArchive(ctx, t, benPage, team.ben.phone.Sidecar().Identity().SidecarId)
		if receipts, _, err := readSite5Receipts(ctx, team.cleo.phone.Follower().Client(), archive, benPage); err != nil || len(receipts) != 0 {
			t.Fatalf("Cleo holds receipts before Ben opened her record: %d %v", len(receipts), err)
		}
		team.requireArchive(ctx, t, console, archive)
		opened := team.awaitReceipts(ctx, t, archive, benPage)
		disturbed()
		// opening it again reads the browser's own copy or the store's and writes no other receipt
		team.requireArchive(ctx, t, console, archive)
		if again := team.awaitReceipts(ctx, t, archive, benPage); !maps.Equal(opened, again) {
			t.Error("reading the record again changed the receipts Cleo holds")
		}
		// the app's own receipts for the same record say the same
		record, _ := userDayTeamRecord(ctx, t, team.ben.phone)
		if err := record.Reader().Sync(ctx, archive.vault.RepoId()); err != nil {
			t.Fatalf("Ben opens Cleo's record on his phone: %v", err)
		}
		if _, ok := record.Reader().Entry(archive.vault.RepoId(), archive.entryId); !ok {
			t.Fatal("Ben's phone does not show Cleo's record")
		}
		if err := flushCaseRecord(ctx, record); err != nil {
			t.Fatal(err)
		}
		team.awaitReceipts(ctx, t, archive, team.ben.phone.Sidecar().Identity().SidecarId)

		// no page and no browser changes a role: the key origin has no such request and the team's log stands still
		before := team.pin(ctx, t)
		for _, operation := range []string{"change_role", "admin_set", "member_admit"} {
			if reply := console.Request(ctx, t, "team", operation, map[string]any{"member_id": team.cleo.MemberId.String(), "role": "admin"}); reply.Ok || reply.Code != "unknown_operation" {
				t.Errorf("the page answered %s: %s", operation, reply.raw)
			}
		}
		if after := team.pin(ctx, t); !proto.Equal(before, after) {
			t.Error("a request the page refused moved the team's log")
		}

		// what his phone may approve, the page may: Ben admits his new computer on it
		benComputer := team.approveOnPage(ctx, t, console)
		team.requireDevice(ctx, t, benComputer, team.ben, benPage, 0)

		// his other browser waits, which no page looks at by itself, and his phone admits it
		other := newSitePage(ctx, t, world, secondSettings)
		signInSite5(ctx, t, other, team.ben, sidecar.Id(team.NetworkId))
		other.Open(ctx, t, "team")
		other.Enroll(ctx, t, "team")
		waiting := other.awaitNumber(ctx, t, "team")
		if reply := console.Request(ctx, t, "team", "browser_admission_preview", map[string]any{"target_sidecar_id": waiting.SidecarId, "member_device": true}); reply.Ok {
			t.Errorf("the page looks at a waiting browser by itself: %s", reply.raw)
		}
		otherPage := approveSite5(ctx, t, other, "team", team.ben.phone, sidecar.BrowserAdmissionMemberPage)
		team.requireDevice(ctx, t, otherPage, team.ben, team.ben.phone.Sidecar().Identity().SidecarId, uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_BROWSER))

		// Cleo's browser blocks storage. The page says it cannot open, and opens once she allows it. Her phone then admits
		// it to read alone
		reader := newSitePage(ctx, t, world, cleoSettings)
		signInSite5(ctx, t, reader, team.cleo, sidecar.Id(team.NetworkId))
		signedIn := len(world.Ingress.Calls(cleoSettings.Name, "api", "/auth/"))
		reader.block(ctx, t, true)
		if code := reader.refusedOpen(ctx, t, "blocked", sidecar.Id(team.NetworkId)); code != "failed" {
			t.Errorf("a browser that blocks storage opened the page with %q", code)
		}
		if len(world.Ingress.Calls(cleoSettings.Name, "api", "/auth/")) != signedIn || len(world.Ingress.Calls(cleoSettings.Name, "api", "/network/auth-client")) != 0 {
			t.Errorf("a browser that keeps nothing went on to enroll:\n%s", world.recentCalls(cleoSettings.Name))
		}
		reader.block(ctx, t, false)
		reader.Open(ctx, t, "team")
		reader.Enroll(ctx, t, "team")
		cleoPage := approveSite5(ctx, t, reader, "team", team.cleo.phone, sidecar.BrowserAdmissionPage)
		team.requireDevice(ctx, t, cleoPage, team.cleo, team.cleo.phone.Sidecar().Identity().SidecarId, uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_READ_ONLY))
		team.requireConfig(ctx, t, reader, cleoPage, true)
		team.requireNotes(ctx, t, reader)
		before = team.pin(ctx, t)
		for operation, fields := range map[string]map[string]any{
			"approvals_pending": nil,
			"approval_decide":   {"approval_id": otherPage.String(), "decision": sidecar.SidecarDecisionApprove, "confirmation": strings.Repeat("0", 64)},
		} {
			if reply := reader.Request(ctx, t, "team", operation, fields); reply.Ok {
				t.Errorf("a browser that only reads was asked to approve by %s: %s", operation, reply.raw)
			}
		}
		if after := team.pin(ctx, t); !proto.Equal(before, after) {
			t.Error("a browser that only reads moved the team's log")
		}
		changedPage := team.requireReadOnlyVerified(ctx, t)

		// a script of another site writes to both windows and forges the Worker's answers: neither listens
		console.requireForeignIgnored(ctx, t, "team", team)

		// Ben's own network is open beside the team's, in a tab of its own
		personal := team.openPersonal(ctx, t, console)

		// Ana removes Ben's browser from her phone while it is open
		for index, page := range []*sitePage{console, reader, other} {
			keepers[index](page)
			page.RequireNoKey(ctx, t)
		}
		held := console.usable(ctx, t, sidecar.Id(team.NetworkId))
		if len(held) == 0 {
			t.Fatal("api takes no credential Ben's browser showed it")
		}
		team.revoke(ctx, t, benPage)
		team.requireRevoked(ctx, t, console, archive, held)
		// nobody else lost anything
		team.requireConfig(ctx, t, other, otherPage, false)
		team.requireNotes(ctx, t, reader)
		personal(ctx, t)

		// a browser that only reads signs one thing for the team's log, its own sign-out
		if reply := reader.Call(ctx, t, "team", "signOut"); !reply.Ok {
			t.Fatalf("Cleo's browser did not sign out: %s", reply.raw)
		}
		if err := s5Wait(ctx, func() error {
			if err := team.ana.Follower().Client().CatchUp(ctx); err != nil {
				return err
			}
			if row := team.ana.Follower().Client().State().SidecarRow(cleoPage); row.GetRevokedAt() == 0 {
				return errors.New("Cleo's browser still stands in the team")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		requireSite5Unverified(ctx, t, team)
		privacy.Check(ctx, t)

		screens := closing.Screens()
		screens.Showed(benSettings.Name, "Cleo's notes", notesShown)
		screens.Says(benSettings.Name, "Cleo's notes", team.notes)
		names := map[sidecar.Id]string{
			team.ana.Sidecar().Identity().SidecarId: "ana's computer", team.anaPhone.app.Core().Identity().SidecarId: "ana's phone",
			team.ben.phone.Sidecar().Identity().SidecarId: "ben's phone", team.cleo.phone.Sidecar().Identity().SidecarId: "cleo's phone",
			benPage: benSettings.Name, benComputer: "ben's new computer", otherPage: secondSettings.Name, cleoPage: cleoSettings.Name, changedPage: "cleo's changed page",
		}
		statements := holdSiteNetwork(closing, team.T3Network, team.ana.Follower().Client(), names)
		for _, signed := range [][2]string{
			{"repo_create(directory)", "by ana's computer"}, {"repo_create(team_record)", "by ana's computer"}, {"member_admit", "by ana's computer"},
			// Ben's phone, his first device, comes in by his invite before he is an admin (owner decision 1126)
			{"sidecar_admit", "by ana's computer"}, {"admin_set", "by ana's computer"}, {"member_admit", "by ana's computer"}, {"sidecar_admit", "by ana's computer"},
			{"sidecar_admit", "by ana's computer"}, {"repo_create", "by ana's computer"}, {"repo_grant", "by ana's computer"},
			{"repo_grant", "by ana's computer"}, {"sidecar_admit", "by ben's phone"}, {"owner_confirm", "by ben's phone"},
			{"evs_share", "by cleo's phone"}, {"evs_share", "by cleo's phone"},
			// his new computer: only a browser's admission is confirmed as well
			{"sidecar_admit", "by ben's browser"}, {"sidecar_admit", "by ben's phone"}, {"owner_confirm", "by ben's phone"}, {"sidecar_admit", "by cleo's phone"}, {"owner_confirm", "by cleo's phone"},
			{"sidecar_admit", "by cleo's phone"}, {"owner_confirm", "by cleo's phone"}, {"sidecar_revoke", "by cleo's changed page"},
			{"sidecar_revoke", "by ana's phone"}, {"sidecar_revoke", "by cleo's browser"},
		} {
			statements.Holds(signed[0], signed[1])
		}
		own := holdSiteNetwork(closing, team.home, team.homeComputer.Follower().Client(), map[sidecar.Id]string{
			team.homeComputer.Sidecar().Identity().SidecarId: "ben's computer", team.homePage: benSettings.Name,
		})
		for _, signed := range []string{"sidecar_admit", "owner_confirm"} {
			own.Holds(signed, "by ben's computer")
		}
		network := team.T3Network
		ledger := closing.transferLedger(network, team.home)
		ledger.DrawsAtMost(sidecar.QuotaMeterEvs+" "+team.home.Name, team.home.Name, siteQuietByteCount)
		ledger.DrawsAtMost(sidecar.QuotaMeterRelay+" "+team.home.Name, team.home.Name, closing.settings.RelayMostByteCount)
		ledger.DrawsAtLeast(sidecar.QuotaMeterEvs+" "+network.Name, network.Name, int64(len(team.notes)))
		ledger.DrawsAtMost(sidecar.QuotaMeterRelay+" "+network.Name, network.Name, closing.settings.RelayMostByteCount)
		closing.finish(ctx, t)
	})
	run.Complete()
}

// The team with its people, their phones and what they share, Cleo's notes among it.
func newSite5Team(ctx context.Context, t testing.TB, world *userVariantWorld, notes string) *site5Team {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name = "site-console"
	settings.OwnerDeviceCount = 1
	settings.SidecarLimits["config_bases_per_min"] = 6000
	opened, err := world.World.AddTeamNetwork(ctx, settings)
	if err != nil {
		world.World.FailProgress(t, "the browser console's team", err, nil)
	}
	world.Network = opened.T3Network
	team := &site5Team{WorldTeam: opened, world: world, ana: opened.Owner.Devices()[0], notes: notes}
	team.ben = team.join(ctx, t, "ben", bridge.MemberRole_MEMBER_ROLE_ADMIN)
	team.cleo = team.join(ctx, t, "cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER)
	team.anaPhone = openUserSdkPhoneWithRoot(ctx, t, world.Space, strings.TrimPrefix(opened.Owner.Root, "Bearer "), sdk.SidecarComponentEvs)
	userVariantCleanup(t, func() { team.anaPhone.close(t) })
	userFindAdmitPhone(ctx, t, team.ana, team.anaPhone.app)

	// Cleo writes in a repo of Ana's, which Ben may read
	repo, err := opened.CreateRepo(ctx, team.ana, protocol.RepoKind_REPO_KIND_GENERAL)
	if err != nil {
		t.Fatal(err)
	}
	team.repoId = repo.RepoId()
	for memberId, role := range map[sidecar.Id]protocol.RepoGrantRole{
		team.cleo.MemberId: protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER,
		team.ben.MemberId:  protocol.RepoGrantRole_REPO_GRANT_ROLE_READER,
	} {
		if _, err := opened.Grant(ctx, team.ana, team.repoId, memberId, role); err != nil {
			t.Fatalf("share Ana's repo: %v", err)
		}
	}
	for _, device := range []*sidecart3.T3Device{team.ana, team.cleo.phone} {
		if _, err := worldKeysAwaitGeneration(ctx, device, team.repoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("%s has no key of the repo: %v", device.Name, err)
		}
	}
	cleoEvs, err := team.cleo.phone.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	for _, write := range [][2]string{{site5AgendaPath, "The first agenda\n"}, {site5AgendaPath, "The second agenda\n"}, {site5NotesPath, notes}} {
		if _, err := cleoEvs.Repo(team.repoId).Write(ctx, &sidecar.EvsWriteArgs{Path: write[0], Content: strings.NewReader(write[1]),
			Size: int64(len(write[1])), Versioning: sidecar.EvsVersioningOn}); err != nil {
			t.Fatalf("Cleo writes %s: %v", write[0], err)
		}
	}

	// Ana announces it, and drops the old agenda's history, which waits out its window
	record, directory := userDayTeamRecord(ctx, t, team.ana)
	if _, err := directory.AnnounceRepo(ctx, &sidecar.DirectoryRepoAnnounceArgs{RepoId: team.repoId, DisplayName: site5RepoName, Confirmed: true}); err != nil {
		t.Fatalf("Ana announces the repo: %v", err)
	}
	if err := flushCaseRecord(ctx, record); err != nil {
		t.Fatal(err)
	}
	team.dropId = dropSite5History(ctx, t, world.World, team.ana, team.repoId, site5AgendaPath, 2)
	return team
}

// A person joins the team by Ana's invite with one phone; an Admin gets that role from Ana.
func (self *site5Team) join(ctx context.Context, t testing.TB, name string, role bridge.MemberRole) *site5Person {
	t.Helper()
	person, err := self.world.World.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	invite, err := self.Invite(ctx, self.Owner, self.ana, person.Email, role)
	if err != nil {
		t.Fatalf("invite %s: %v", name, err)
	}
	member, err := self.Accept(ctx, person, invite)
	if err != nil {
		t.Fatalf("%s accepts the team: %v", name, err)
	}
	if _, err := self.AdmitMember(ctx, self.ana, member); err != nil {
		t.Fatalf("admit %s: %v", name, err)
	}
	// no device lets in an admin's first one
	devices, err := self.AddMemberDevices(ctx, member, invite, 1)
	if err != nil {
		t.Fatalf("%s's phone: %v", name, err)
	}
	if role == bridge.MemberRole_MEMBER_ROLE_ADMIN {
		if _, err := self.SetAdmins(ctx, self.ana, []*WorldTeamMember{member}); err != nil {
			t.Fatalf("set %s's admin role: %v", name, err)
		}
		if err := self.AwaitServerRole(ctx, member, model.NetworkMemberRoleAdmin); err != nil {
			t.Fatalf("mirror %s's admin role: %v", name, err)
		}
	}
	return &site5Person{WorldTeamMember: member, phone: devices[0]}
}

// Drops path's history on admin's device: the store's preview, whose dry run the worker runs, then the typed path. The
// drop stays pending for its window.
func dropSite5History(ctx context.Context, t testing.TB, world *World, admin *sidecart3.T3Device, repoId sidecar.Id, path string, versionCount uint64) sidecar.Id {
	t.Helper()
	worker, err := newEvsConcurrencyWorker(world)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.close()
	evs, err := admin.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	done, finished := make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := worker.runDryRuns(ctx, repoId, 50*time.Millisecond, done)
		finished <- err
	}()
	preview, previewErr := evs.Repo(repoId).DropHistoryPreview(ctx, &sidecar.EvsDropPreviewArgs{Paths: []string{path}})
	close(done)
	if err := errors.Join(previewErr, <-finished); err != nil {
		t.Fatalf("preview the drop of %s: %v", path, err)
	}
	if preview.VersionCount != versionCount {
		t.Fatalf("the drop of %s covers %d versions, not %d", path, preview.VersionCount, versionCount)
	}
	dropped, err := evs.Repo(repoId).DropHistory(ctx, &sidecar.EvsDropHistoryArgs{PreviewId: preview.PreviewId, ConfirmPath: sidecar.EvsDropConfirmText(preview)})
	if err != nil || len(dropped.Pushes) != 1 {
		t.Fatalf("drop the history of %s: %v", path, err)
	}
	return dropped.Pushes[0].DropId
}

// A person signs in on ur.io with their account and picks a network of theirs, as the page's network menu does.
func signInSite5(ctx context.Context, t testing.TB, page *sitePage, person *site5Person, networkId sidecar.Id) {
	t.Helper()
	page.Session = ""
	page.SignIn(ctx, t, person.Email, site5Password)
	if networkId == sidecar.Id(person.PersonalNetworkId) {
		return
	}
	answer := struct {
		ByJwt    string `json:"by_jwt"`
		MemberId string `json:"member_id"`
	}{}
	page.api(ctx, t, "/auth/network-switch", map[string]any{"network_id": networkId.String()}, &answer)
	if answer.ByJwt == "" || answer.MemberId != person.MemberId.String() {
		t.Fatalf("%s's session did not move to the team as their membership", person.Name)
	}
	page.Session = answer.ByJwt
}

// Waits until tab shows the number a person compares. The page has none until it read the network's log, and says so.
func (self *sitePage) awaitNumber(ctx context.Context, t testing.TB, tab string) *sitePageAdmission {
	t.Helper()
	var last *sitePageReply
	if err := self.await(ctx, func() bool {
		last = self.Call(ctx, t, tab, "admissionStatus")
		return last.Ok && last.Admission != nil && last.Admission.State == "waiting" && last.Admission.SafetyNumber != ""
	}); err != nil {
		t.Fatalf("%s shows no number to compare: %v %s\n%s", tab, err, last.raw, self.diagnosis())
	}
	return last.Admission
}

// The person admits the browser that shows in tab on a device of theirs, once both show one number. mode says whether it
// becomes a full device or only reads.
func approveSite5(ctx context.Context, t testing.TB, page *sitePage, tab string, device *sidecart3.T3Device, mode string) sidecar.Id {
	t.Helper()
	waiting := page.awaitNumber(ctx, t, tab)
	target, err := sidecar.ParseId(waiting.SidecarId)
	if err != nil {
		t.Fatalf("the page names no device: %+v", waiting)
	}
	preview, err := device.Sidecar().PreviewBrowserAdmission(ctx, target, sidecar.BrowserAdmissionTerms{Mode: mode})
	if err != nil {
		t.Fatalf("%s previews the browser: %v", device.Name, err)
	}
	if sidecar.FormatSafetyNumber(preview.SafetyNumber) != waiting.SafetyNumber {
		t.Fatalf("the page shows %q and %s %q", waiting.SafetyNumber, device.Name, sidecar.FormatSafetyNumber(preview.SafetyNumber))
	}
	if err := device.Sidecar().ConfirmBrowserAdmission(ctx, target, *preview, nil); err != nil {
		t.Fatalf("%s admits the browser: %v", device.Name, err)
	}
	if admitted := page.AwaitAdmission(ctx, t, tab, "admitted"); admitted.Mode != mode || admitted.SidecarId != target.String() {
		t.Fatalf("the page shows itself admitted as %+v", admitted)
	}
	return target
}

// Ben admits his new computer on the page, whose card for it has the number that the computer shows. His yes is to that
// number alone, and it is the key origin's sheet that asks him for it (owner decision 1441). Answers the computer's id.
func (self *site5Team) approveOnPage(ctx context.Context, t testing.TB, console *sitePage) sidecar.Id {
	t.Helper()
	devices, err := self.EnrollMemberDevices(ctx, self.ben.WorldTeamMember, 1, "ben-computer")
	if err != nil {
		t.Fatal(err)
	}
	computer := devices[0].Sidecar()
	target := computer.Identity().SidecarId
	// it takes the log that it is shown for the team's, and its number says which that is
	anchor, err := self.ana.Sidecar().Anchor()
	if err != nil {
		t.Fatal(err)
	}
	if err := computer.TrustFirstUse(anchor.GenesisSha256); err != nil {
		t.Fatal(err)
	}
	number, err := computer.SafetyNumber()
	if err != nil {
		t.Fatalf("Ben's computer shows no number: %v", err)
	}
	card := console.awaitApproval(ctx, t, "team", "card for Ben's computer", func(item *sitePageApproval) bool {
		return item.Kind == sidecar.SidecarApprovalAdmission && item.SidecarId == target.String()
	})
	if card.MemberId != self.ben.MemberId.String() || card.SafetyNumber != sidecar.FormatSafetyNumber(number) || card.Confirmation == "" ||
		!slices.Contains(card.Decisions, sidecar.SidecarDecisionApprove) {
		t.Fatalf("Ben's page shows %+v for his computer, which shows %s", card, sidecar.FormatSafetyNumber(number))
	}
	before := self.pin(ctx, t)
	// no script of ur.io's admits anything by itself
	for _, operation := range []string{"browser_admission_preview", "browser_admission_confirm", "presence_enroll"} {
		if reply := console.Request(ctx, t, "team", operation, map[string]any{"target_sidecar_id": target.String(), "member_device": true}); reply.Ok || reply.Code != "refused" {
			t.Errorf("a script of ur.io's got %s from the key origin: %s", operation, reply.raw)
		}
	}
	confirm := func(number string, confirmation string) *sitePageReply {
		return console.Press(ctx, t, "team", "decideApproval", []string{sitePageDecisionButtons[sidecar.SidecarDecisionApprove]}, map[string]any{
			"approvalId": card.Id, "decision": sidecar.SidecarDecisionApprove, "safetyNumber": number, "confirmation": confirmation})
	}
	for what, refused := range map[string]*sitePageReply{
		"another number":             confirm(strings.Repeat("0", len(card.SafetyNumber)), card.Confirmation),
		"a confirmation of no card":  confirm(card.SafetyNumber, strings.Repeat("0", len(card.Confirmation))),
		"a card with no safe number": confirm("", card.Confirmation),
	} {
		if refused.Ok {
			t.Errorf("the page admitted a computer on %s: %s", what, refused.raw)
		}
	}
	if after := self.pin(ctx, t); !proto.Equal(before, after) {
		t.Error("an approval the page refused moved the team's log")
	}
	if reply := confirm(card.SafetyNumber, card.Confirmation); !reply.Ok || !strings.Contains(sitePageDigits(reply.read()), sitePageDigits(card.SafetyNumber)) {
		t.Fatalf("Ben's yes on the page: %s\n%s", reply.raw, console.diagnosis())
	}
	if err := self.FollowMemberDevice(ctx, self.ben.WorldTeamMember, devices[0]); err != nil {
		t.Fatalf("Ben's computer after his yes: %v", err)
	}
	return target
}

// What SITE-5 asks of the page beside its new computer (DESIGN-UI TM3, owner decision 1476): Ben's other browser let in on it.
func TestE2eUserSite5OtherBrowser(t *testing.T) {
	t.Skip("not run: ur.io has no way to a browser that waits. api's core answer names none (model/sidecar_member_devices_model.go), the group " +
		"that lists one and opens its request is not built for a page (sdk's sidecar_waiting_devices_view_controller.go), and no sheet of the key " +
		"origin asks for browser_admission_preview (mmm's sidecar.ur.io/v1/loader.js)")
}

// The team's log as Ana's computer verified it now.
func (self *site5Team) pin(ctx context.Context, t testing.TB) *bridge.AuthPin {
	t.Helper()
	if err := self.ana.Follower().Client().CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	return self.ana.Follower().Client().Pin()
}

// Ana's computer verifies the browser as person's live device with these rights, admitted by admitter's signature.
func (self *site5Team) requireDevice(ctx context.Context, t testing.TB, browser sidecar.Id, person *site5Person, admitter sidecar.Id, capabilities uint32) {
	t.Helper()
	self.pin(ctx, t)
	row := self.ana.Follower().Client().State().SidecarRow(browser)
	if row == nil || row.GetRevokedAt() != 0 || !bytes.Equal(row.GetMemberId(), person.MemberId.Bytes()) || row.GetCapabilities() != capabilities || row.GetEphemeral() ||
		!slices.ContainsFunc(row.GetAdmissionSigners(), func(signer []byte) bool { return bytes.Equal(signer, admitter.Bytes()) }) {
		t.Fatalf("the team holds %s's browser as %v, admitted by %s with %d wanted", person.Name, row, admitter, capabilities)
	}
}

// A page changed to sign whatever it is told gains nothing. It is one that Cleo's phone admits to read alone and that
// follows no log, so nothing on it says no: the log takes no word of it against another device, and
// auth grants it no write to the notes Cleo herself may write. It may read them, and sign itself out. Answers its id.
func (self *site5Team) requireReadOnlyVerified(ctx context.Context, t testing.TB) sidecar.Id {
	t.Helper()
	t3, phone := self.world.World.T3(), self.cleo.phone.Sidecar()
	api := t3.Api()
	changed, err := sidecart3.StartT3Sidecar(ctx, t3.Net(), "cleo's changed page", api, t3.Exchange(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer changed.Close()
	bearer := ""
	if err := changed.EnrollOnline(ctx, &sidecar.SidecarEnrollCredential{MintChild: func(ctx context.Context, _ []byte) (*sidecar.SidecarAuthClientResult, error) {
		// the client a browser that Cleo signed in on gets
		status, answer, err := api.Call(ctx, http.MethodPost, "/network/auth-client", self.cleo.Root, &model.AuthNetworkClientArgs{
			DeviceSpec: sidecar.BrowserAdmissionPage, Description: sidecar.BrowserAdmissionPage, StrictExp: true, AdminRefused: true, DeclaresNoEgress: true,
		})
		if err != nil {
			return nil, err
		}
		mint := &model.AuthNetworkClientResult{}
		if err := json.Unmarshal(answer, mint); err != nil || mint.ByClientJwt == nil || mint.ClientId == nil {
			return nil, fmt.Errorf("the changed page got no client: %d %s", status, answer)
		}
		bearer = "Bearer " + *mint.ByClientJwt
		return &sidecar.SidecarAuthClientResult{ClientId: sidecar.Id(*mint.ClientId), ByClientJwt: *mint.ByClientJwt, AdminRefused: mint.AdminRefused, StrictExp: mint.StrictExp}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	anchor, err := self.ana.Sidecar().Anchor()
	if err != nil {
		t.Fatal(err)
	}
	if err := changed.Sidecar().TrustFirstUse(anchor.GenesisSha256); err != nil {
		t.Fatal(err)
	}
	identity, phoneId := changed.Sidecar().Identity(), phone.Identity().SidecarId
	preview, err := phone.PreviewBrowserAdmission(ctx, identity.SidecarId, sidecar.BrowserAdmissionTerms{Mode: sidecar.BrowserAdmissionPage})
	if err != nil {
		t.Fatalf("Cleo's phone previews the changed page: %v", err)
	}
	if number, err := changed.Sidecar().SafetyNumber(); err != nil || preview.SafetyNumber != number {
		t.Fatalf("Cleo's phone and the changed page show two numbers: %v", err)
	}
	if err := phone.ConfirmBrowserAdmission(ctx, identity.SidecarId, *preview, nil); err != nil {
		t.Fatalf("Cleo's phone admits the changed page: %v", err)
	}
	self.requireDevice(ctx, t, identity.SidecarId, self.cleo, phoneId, uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_READ_ONLY))

	read, write := "repo:"+self.repoId.String()+":r", "repo:"+self.repoId.String()+":rw"
	if _, granted, err := phone.GrantedServiceToken(ctx, api.ServiceOrigin("evs"), []string{write}); err != nil || !slices.Contains(granted, write) {
		t.Fatalf("auth grants Cleo's phone %q for the notes: %v", granted, err)
	}
	if err := s5Wait(ctx, func() error {
		_, granted, err := changed.Sidecar().GrantedServiceToken(ctx, api.ServiceOrigin("evs"), []string{read})
		if err == nil && !slices.Contains(granted, read) {
			err = fmt.Errorf("auth grants the changed page %q", granted)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, granted, err := changed.Sidecar().GrantedServiceToken(ctx, api.ServiceOrigin("evs"), []string{read, write}); err == nil && slices.Contains(granted, write) {
		t.Errorf("auth grants the changed page %q", granted)
	}

	revokes := func(target sidecar.Id) (int, string) {
		t.Helper()
		nonce := sidecar.NewId()
		body, err := proto.MarshalOptions{Deterministic: true}.Marshal(&bridge.SidecarRevoke{
			Header: &bridge.StatementHeader{NetworkId: identity.NetworkId.Bytes(), At: self.pin(ctx, t), Nonce: nonce.Bytes(),
				NotAfterMs: time.Now().Add(time.Minute).UnixMilli()},
			SidecarId: target.Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED,
		})
		if err != nil {
			t.Fatal(err)
		}
		purpose, _ := sidecar.ConfigStatementPurpose(bridge.SignedType_SIGNED_SIDECAR_REVOKE)
		signed, err := changed.Sidecar().Sign(purpose, bridge.SignedType_SIGNED_SIDECAR_REVOKE, body, nil)
		if err != nil {
			t.Fatalf("the changed page does not sign: %v", err)
		}
		statement, err := proto.MarshalOptions{Deterministic: true}.Marshal(signed)
		if err != nil {
			t.Fatal(err)
		}
		status, answer, err := api.Call(ctx, http.MethodPost, "/network/config/delta", bearer, &controller.NetworkConfigDeltaArgs{Signed: statement})
		if err != nil {
			t.Fatal(err)
		}
		return status, string(answer)
	}
	before := self.pin(ctx, t)
	if status, answer := revokes(phoneId); status != http.StatusForbidden || !strings.Contains(answer, "config_refused") {
		t.Errorf("the log answers a page that only reads and removes Cleo's phone with %d %s", status, answer)
	}
	if after := self.pin(ctx, t); !proto.Equal(before, after) {
		t.Error("a statement of a page that only reads moved the team's log")
	}
	// the same statement about itself is its sign-out
	if status, answer := revokes(identity.SidecarId); status != http.StatusOK {
		t.Fatalf("the log answers the changed page's sign-out with %d %s", status, answer)
	}
	self.pin(ctx, t)
	if row := self.ana.Follower().Client().State().SidecarRow(identity.SidecarId); row.GetRevokedAt() == 0 {
		t.Error("the changed page stands after it signed out")
	}
	return identity.SidecarId
}

// The page shows the team's people with their roles, its rules, and the browser among its member's devices.
func (self *site5Team) requireConfig(ctx context.Context, t testing.TB, page *sitePage, browser sidecar.Id, readOnly bool) {
	t.Helper()
	view := &site5ConfigView{}
	page.Do(ctx, t, "team", "config_view", nil, view)
	if view.Config.NetworkId != self.NetworkId.String() || view.Config.Policy == nil || !view.Config.Policy.HasDocument ||
		view.Config.Policy.Source == nil || !strings.Contains(view.Config.Policy.Source.Text, "tag:ci") {
		t.Fatalf("the page does not show the team's rules: %+v", view.Config)
	}
	for memberId, role := range map[sidecar.Id]string{self.Owner.MemberId: "owner", self.ben.MemberId: "admin", self.cleo.MemberId: "member"} {
		found := false
		for _, member := range view.Config.Members {
			found = found || member.MemberId == memberId.String() && member.Role == role
		}
		if !found {
			t.Errorf("the page does not show member %s as %s: %+v", memberId, role, view.Config.Members)
		}
	}
	found := false
	for _, device := range view.Config.Sidecars {
		found = found || device.SidecarId == browser.String() && device.State == "live" && device.ReadOnly == readOnly
	}
	if !found {
		t.Errorf("the page does not show its own browser: %+v", view.Config.Sidecars)
	}
}

// The page shows the repo Ana announced, under the name she gave it.
func (self *site5Team) requireDirectory(ctx context.Context, t testing.TB, page *sitePage) {
	t.Helper()
	view := struct {
		Directory struct {
			DirectoryId string `json:"directory_id"`
			Items       []struct {
				RepoId          string            `json:"repo_id"`
				Kind            string            `json:"kind"`
				Display         string            `json:"display"`
				SignerSidecarId string            `json:"signer_sidecar_id"`
				MemberId        string            `json:"member_id"`
				Identifiers     map[string]string `json:"identifiers"`
				UntrustedText   map[string]string `json:"untrusted_text"`
			} `json:"items"`
		} `json:"directory"`
	}{}
	page.settled(ctx, t, "team", "directory_view", map[string]any{"kind": "repo"}).into(t, &view)
	if view.Directory.DirectoryId != self.DirectoryId().String() {
		t.Fatalf("the page reads another directory: %+v", view.Directory)
	}
	for _, item := range view.Directory.Items {
		if item.RepoId != self.repoId.String() {
			continue
		}
		texts := slices.Concat(slices.Collect(maps.Values(item.Identifiers)), slices.Collect(maps.Values(item.UntrustedText)))
		if item.Display != "active" || item.SignerSidecarId != self.ana.Sidecar().Identity().SidecarId.String() ||
			item.MemberId != self.Owner.MemberId.String() || !slices.Contains(texts, site5RepoName) {
			t.Errorf("the page shows Ana's repo as %+v", item)
		}
		return
	}
	t.Errorf("the page's directory lacks Ana's repo: %+v", view.Directory.Items)
}

// The page shows the drop Ana asked for, still pending, and the command that cancels it, which the page cannot.
func (self *site5Team) requireDrops(ctx context.Context, t testing.TB, page *sitePage) {
	t.Helper()
	view := struct {
		DropStates struct {
			RepoId string `json:"repo_id"`
			Drops  []struct {
				DropId          string `json:"drop_id"`
				State           string `json:"state"`
				NotBeforeMillis int64  `json:"not_before_millis"`
				Paths           []struct {
					Text string `json:"text"`
				} `json:"paths"`
				DeviceCommand string `json:"device_command"`
			} `json:"drops"`
		} `json:"drop_states"`
	}{}
	page.settled(ctx, t, "team", "drop_states", map[string]any{"repo_id": self.repoId.String()}).into(t, &view)
	drops := view.DropStates.Drops
	if view.DropStates.RepoId != self.repoId.String() || len(drops) != 1 || drops[0].DropId != self.dropId.String() || drops[0].State != "pending" ||
		drops[0].NotBeforeMillis <= time.Now().UnixMilli() || drops[0].DeviceCommand == "" ||
		len(drops[0].Paths) != 1 || drops[0].Paths[0].Text != site5AgendaPath {
		t.Errorf("the page shows the drops as %+v, want %s pending", view.DropStates, self.dropId)
	}
}

// The page opens the notes Cleo wrote, with her phone's signature.
func (self *site5Team) requireNotes(ctx context.Context, t testing.TB, page *sitePage) string {
	t.Helper()
	view := struct {
		File struct {
			SignerSidecarId string `json:"signer_sidecar_id"`
			ContentBase64   string `json:"content_base64"`
		} `json:"file"`
	}{}
	page.settled(ctx, t, "team", "read_view", map[string]any{"repo_id": self.repoId.String(), "path": site5NotesPath}).into(t, &view)
	if view.File.ContentBase64 != base64.StdEncoding.EncodeToString([]byte(self.notes)) ||
		view.File.SignerSidecarId != self.cleo.phone.Sidecar().Identity().SidecarId.String() {
		t.Errorf("the page shows Cleo's notes as %+v", view.File)
	}
	shown, err := base64.StdEncoding.DecodeString(view.File.ContentBase64)
	if err != nil {
		t.Errorf("the page shows Cleo's notes as %+v: %v", view.File, err)
	}
	return string(shown)
}

// An operation of the page whose answer a repo's key opens, which reaches a new browser soon after its admission.
func (self *sitePage) settled(ctx context.Context, t testing.TB, tab string, operation string, fields map[string]any) *sitePageReply {
	t.Helper()
	var last *sitePageReply
	if err := self.await(ctx, func() bool {
		last = self.Request(ctx, t, tab, operation, fields)
		return last.Ok
	}); err != nil {
		t.Fatalf("%s on the page: %v %s\n%s", operation, err, last.raw, self.diagnosis())
	}
	return last
}

// Cleo's record in her own vault, shared with each of readers.
func (self *site5Team) shareArchive(ctx context.Context, t testing.TB, readers ...sidecar.Id) *site5Archive {
	t.Helper()
	evs, err := self.cleo.phone.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	archive := &site5Archive{userSite5Archive: writeUserSite5Archive(ctx, t, self.cleo.phone, evs, self.cleo.MemberId, self.RecordId()), shares: map[sidecar.Id]*bridge.AuthPin{}}
	for _, reader := range readers {
		share, err := self.FileStatement(ctx, self.cleo.phone, bridge.SignedType_SIGNED_EVS_SHARE, &protocol.EvsShare{RepoId: archive.vault.RepoId().Bytes(), Subject: reader.Bytes()})
		if err != nil {
			t.Fatalf("Cleo shares her record: %v", err)
		}
		archive.shares[reader] = share
	}
	return archive
}

// The page opens the record Cleo shared as her phone signed it.
func (self *site5Team) requireArchive(ctx context.Context, t testing.TB, page *sitePage, archive *site5Archive) {
	t.Helper()
	view := &site5RecordView{}
	var last *sitePageReply
	// the browser takes the share and its key as they reach it
	if err := page.await(ctx, func() bool {
		last = page.Request(ctx, t, "team", "record_view", map[string]any{"log_id": archive.vault.RepoId().String()})
		if !last.Ok {
			return false
		}
		view = &site5RecordView{}
		last.into(t, view)
		return len(view.Record.Entries) != 0
	}); err != nil {
		t.Fatalf("the page did not open Cleo's record: %v %s\n%s", err, last.raw, page.diagnosis())
	}
	for _, entry := range view.Record.Entries {
		if entry.EntryId != archive.entryId.String() {
			continue
		}
		if entry.WriterSidecarId != self.cleo.phone.Sidecar().Identity().SidecarId.String() || entry.RunId != archive.runId.String() || entry.Kind != "context" ||
			entry.Source != "observed" || entry.State != "live" || entry.BodyInvalid || entry.BodyBase64 != archive.bodyBase64 {
			t.Fatalf("the page shows Cleo's record as %+v", entry)
		}
		return
	}
	t.Fatalf("the page's record of Cleo's lacks her entry: %s", last.raw)
}

// Cleo reads the receipts reader left for her record, once they name all that showing it reads.
func (self *site5Team) awaitReceipts(ctx context.Context, t testing.TB, archive *site5Archive, reader sidecar.Id) map[sidecar.EvsToken]userSite5Receipt {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var receipts map[sidecar.EvsToken]userSite5Receipt
	var last error
	if err := s5Wait(ctx, func() (err error) {
		unnamed := 0
		if receipts, unnamed, err = readSite5Receipts(ctx, self.cleo.phone.Follower().Client(), archive, reader); err == nil && unnamed != 0 {
			err = fmt.Errorf("%d receipts stand and leave %d objects she read out", len(receipts), unnamed)
		}
		if ctx.Err() == nil {
			last = err
		}
		return err
	}); err != nil {
		t.Fatalf("Cleo reads the receipts of %s: %v, after %v", reader, err, last)
	}
	return receipts
}

// A script of another site posts requests to the key origin's frame, and forged answers to the page: the frame answers
// none of them, and the page shows the team as its own Worker answers.
func (self *sitePage) requireForeignIgnored(ctx context.Context, t testing.TB, tab string, team *site5Team) {
	t.Helper()
	const mark = "foreign-request"
	for _, origin := range []string{"https://ur.io.shop.example", "https://sidecar.ur.io", "http://ur.io", "null"} {
		self.mustAsk(ctx, t, "a script at "+origin, map[string]any{"tab": tab, "foreign": map[string]any{"origin": origin,
			"request": map[string]any{"urnetwork_sidecar": 1, "id": mark, "op": "config_view"}}})
	}
	// each answer to the page's next request comes second to a forged one from another origin
	for _, origin := range []string{"https://ur.io", "https://sidecar.ur.io.shop.example", "null"} {
		reply := struct {
			site5ConfigView
			Forged bool `json:"forged"`
		}{}
		raw := self.mustAsk(ctx, t, "a forged answer from "+origin, map[string]any{"tab": tab, "op": "config_view", "forge": map[string]any{"origin": origin,
			"reply": map[string]any{"urnetwork_sidecar": 1, "ok": true, "forged": true}}})
		if err := json.Unmarshal(raw, &reply); err != nil || reply.Forged || reply.Config.NetworkId != team.NetworkId.String() {
			t.Errorf("the page took an answer from %s: %.300s %v", origin, raw, err)
		}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, message := range self.shown {
		if bytes.Contains(message, []byte(mark)) {
			t.Errorf("the key origin answered another site: %.300s", message)
		}
	}
}

// Has the browser refuse the key origin its storage, as a person's setting does, or allow it again.
func (self *sitePage) block(ctx context.Context, t testing.TB, blocked bool) {
	t.Helper()
	self.mustAsk(ctx, t, "set the browser's storage", map[string]any{"block": blocked, "storage_setting": true})
}

// Opens the page in a tab that must not open, and answers the reason it gives.
func (self *sitePage) refusedOpen(ctx context.Context, t testing.TB, tab string, networkId sidecar.Id) string {
	t.Helper()
	opened := struct {
		Ok   bool
		Code string
	}{}
	if err := json.Unmarshal(self.mustAsk(ctx, t, "open "+tab, map[string]any{"tab": tab, "open": networkId.String(), "by_jwt": self.Session}), &opened); err != nil || opened.Ok {
		t.Fatalf("%s opened: %v", tab, err)
	}
	return opened.Code
}

// Ben opens his own network in another tab of the browser that shows the team, as a device of its own there. Neither tab
// shows the other's network. The answer checks that the tab still reads his network.
func (self *site5Team) openPersonal(ctx context.Context, t testing.TB, page *sitePage) func(ctx context.Context, t testing.TB) {
	t.Helper()
	network, err := self.world.World.T3().AddNetworkOf(ctx, &sidecart3.T3NetworkOf{Name: "ben-home", NetworkId: self.ben.PersonalNetworkId,
		OwnerUserId: self.ben.UserId, OwnerMemberId: sidecar.Id(self.ben.UserId), Root: self.ben.PersonalRoot})
	if err != nil {
		t.Fatal(err)
	}
	if err := sidecart3.GrantComputePlan(ctx, network.NetworkId, self.world.Settings.PlanDuration); err != nil {
		t.Fatalf("put Ben's own network on a plan: %v", err)
	}
	devices, err := network.AddSidecars(ctx, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := network.Bootstrap(ctx, devices[0]); err != nil {
		t.Fatal(err)
	}
	const tab = "home"
	signInSite5(ctx, t, page, self.ben, sidecar.Id(network.NetworkId))
	opened := struct {
		Ok    bool
		Hello *sitePageHello
	}{}
	raw := page.mustAsk(ctx, t, "open "+tab, map[string]any{"tab": tab, "open": network.NetworkId.String(), "by_jwt": page.Session})
	if err := json.Unmarshal(raw, &opened); err != nil || !opened.Ok || opened.Hello.NetworkId != network.NetworkId.String() || opened.Hello.State == "relay" {
		t.Fatalf("Ben's own network opened as %s: %v", raw, err)
	}
	if reply := page.Request(ctx, t, tab, "config_view", nil); reply.Ok {
		t.Fatalf("a tab of another network reads the team: %s", reply.raw)
	}
	page.Enroll(ctx, t, tab)
	home := approveSite5(ctx, t, page, tab, devices[0], sidecar.BrowserAdmissionMemberPage)
	self.home, self.homeComputer, self.homePage = network, devices[0], home
	check := func(ctx context.Context, t testing.TB) {
		t.Helper()
		view := &site5ConfigView{}
		page.Do(ctx, t, tab, "config_view", nil, view)
		if view.Config.NetworkId != network.NetworkId.String() || len(view.Config.Members) != 1 {
			t.Errorf("Ben's own tab shows %+v", view.Config)
		}
		for _, operation := range []map[string]any{{"op": "read_view", "repo_id": self.repoId.String(), "path": site5NotesPath}, {"op": "drop_states", "repo_id": self.repoId.String()}} {
			name := operation["op"].(string)
			fields := maps.Clone(operation)
			delete(fields, "op")
			if reply := page.Request(ctx, t, tab, name, fields); reply.Ok {
				t.Errorf("Ben's own tab reads the team's repo by %s: %s", name, reply.raw)
			}
		}
	}
	check(ctx, t)
	if team := page.AwaitAdmission(ctx, t, "team", "admitted"); team.SidecarId == home.String() {
		t.Error("one browser is the same device in two networks")
	}
	if storage := page.Storage(ctx, t); len(storage.Databases) != 2 {
		t.Errorf("two networks keep %d databases", len(storage.Databases))
	}
	return check
}

// Ana removes browser from the team on her phone. The app removes a person's own devices, so for Ben's the phone signs the
// Owner's statement itself.
func (self *site5Team) revoke(ctx context.Context, t testing.TB, browser sidecar.Id) {
	t.Helper()
	core := self.anaPhone.app.Core()
	config, err := core.ConfigFollower().WaitStanding(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pin, _ := fileUserTeam1SdkStatement(ctx, t, self.world.World, self.WorldTeam, core, config, bridge.SignedType_SIGNED_SIDECAR_REVOKE,
		func(header *bridge.StatementHeader) proto.Message {
			return &bridge.SidecarRevoke{Header: header, SidecarId: browser.Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED}
		})
	self.pin(ctx, t)
	if row := self.ana.Follower().Client().State().SidecarRow(browser); row.GetRevokedAt() != pin.GetVersion() {
		t.Fatal("the team does not hold Ana's removal")
	}
}

// The open page of a removed browser says so and shows nothing more, and none of the credentials it held opens api.
func (self *site5Team) requireRevoked(ctx context.Context, t testing.TB, page *sitePage, archive *site5Archive, held []string) {
	t.Helper()
	// revoked once Ana's word on it verified here, or unenrolled where api's refusal of the removed browser came first
	// (D-SDK-14). A claim of a revocation that did not verify leaves it unenrolled too, with no such refusal
	if admission := page.AwaitAdmission(ctx, t, "team", "revoked", "unenrolled"); admission.State == "unenrolled" &&
		!slices.ContainsFunc(self.world.Ingress.Calls(page.settings.Name, "api", "/auth/refresh"), func(call userVariantCall) bool {
			return call.Status == http.StatusUnauthorized
		}) {
		t.Errorf("the removed browser is unenrolled, and api never refused it\n%s", page.diagnosis())
	}
	for operation, fields := range map[string]map[string]any{
		"config_view":       nil,
		"directory_view":    nil,
		"approvals_pending": nil,
		"read_view":         {"repo_id": self.repoId.String(), "path": site5NotesPath},
		"record_view":       {"log_id": archive.vault.RepoId().String()},
		"drop_states":       {"repo_id": self.repoId.String()},
		"search":            {"query": "agenda"},
		"approval_decide":   {"approval_id": sidecar.NewId().String(), "decision": sidecar.SidecarDecisionApprove, "confirmation": strings.Repeat("0", 64)},
	} {
		if reply := page.Request(ctx, t, "team", operation, fields); reply.Ok {
			t.Errorf("the removed browser still answers %s: %.300s", operation, reply.raw)
		}
	}
	if left := page.usable(ctx, t, sidecar.Id(self.NetworkId)); len(left) != 0 {
		t.Errorf("api still takes %d of the %d credentials the removed browser held", len(left), len(held))
	}
}

// A build of the page Worker that is not the one the key origin's loader names never starts.
func requireSite5Unverified(ctx context.Context, t testing.TB, team *site5Team) {
	t.Helper()
	folder, err := os.MkdirTemp("", "ur-altered-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(folder)
	inputs := os.Getenv(sitePageInputEnv)
	stageSitePage(ctx, t, inputs, filepath.Join(inputs, "sidecar.wasm"), folder)
	name := filepath.Join(folder, "sidecar.wasm")
	build, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	// a new file, since the staged one is a link to the input
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, append(build, 0), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := DefaultSitePageSettings()
	settings.Name, settings.Address, settings.KeyOrigin = "a browser given an altered build", "127.0.0.31:8084", folder
	page := newSitePage(ctx, t, team.world, settings)
	signInSite5(ctx, t, page, team.ben, sidecar.Id(team.NetworkId))
	if code := page.refusedOpen(ctx, t, "altered", sidecar.Id(team.NetworkId)); code != "unverified" {
		t.Errorf("an altered build of the Worker opened with %q", code)
	}
}

type userSite5Archive struct {
	vault       *sidecar.EvsRepo
	entryId     sidecar.Id
	runId       sidecar.Id
	bodyBase64  string
	entryBase64 string
	push        *protocol.EvsPush
	pushId      sidecar.Id
	path        string
	pathVersion uint64
	// Each file of her vault's stream, the entry's first, then her copy of what the Team's record holds of it.
	files []*userSite5File
}

// What a reader's receipts of one file name: the file's own objects, and the slot of its body's key.
type userSite5File struct {
	objects     map[string]bool
	bodyKeySlot sidecar.Id
}

// Cleo commits one normal Record entry. Her authenticated stream read
// identifies its signed EVS placement before the page receives the share.
func writeUserSite5Archive(ctx context.Context, t testing.TB, cleo *sidecart3.T3Device, evs *sidecar.EvsClient, memberId sidecar.Id,
	teamRecordId sidecar.Id) userSite5Archive {
	t.Helper()
	vault, err := evs.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
		Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &memberId, Confirmed: true,
	})
	if err != nil {
		t.Fatalf("create Cleo's owner-bound vault: %v", err)
	}
	record, err := cleo.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.BindMemberReplica(cleo.Follower().Client(), evs); err != nil {
		t.Fatal(err)
	}
	if err := record.PrepareDirectWrites(ctx); err != nil {
		t.Fatalf("prepare Cleo's vault writer: %v", err)
	}
	// Coordination notes route to the Team directory. A context entry
	// gives this member's vault its original captured record.
	runId := sidecar.NewId()
	runs, err := cleo.Sidecar().Runs()
	if err != nil {
		t.Fatalf("open Cleo's run store: %v", err)
	}
	if err := runs.Create(ctx, &sidecar.RunFile{RunId: runId, Harness: "codex"}); err != nil {
		t.Fatalf("create Cleo's fixture run: %v", err)
	}
	body := &protocol.ContextBody{Stage: 1, Harness: "codex", Title: "Cleo's retained fixture context for the team console"}
	refs, err := record.Writer().Append(&sidecar.RecordDraft{
		Kind: sidecar.RecordKindContext, Source: sidecar.RecordSourceObserved, RunId: &runId, Body: body,
	})
	if err != nil {
		t.Fatalf("append Cleo's signed vault context: %v", err)
	}
	// Her vault's own entry, the Team record's line of it, and the copy an author who only deposits there keeps (§16.8).
	if len(refs) != 3 {
		t.Fatalf("Cleo's context produced %d refs, wanted her vault's, the Team record's and her copy's", len(refs))
	}
	logIds := []sidecar.Id{}
	for _, ref := range refs {
		if ref == nil || ref.Spooled {
			t.Fatal("Cleo's context lacked an immediately signed record ref")
		}
		logIds = append(logIds, ref.LogId)
	}
	if wanted := []sidecar.Id{vault.RepoId(), teamRecordId, vault.RepoId()}; !slices.Equal(logIds, wanted) {
		t.Fatalf("Cleo's context routed to %s, wanted %s", logIds, wanted)
	}
	ref := refs[0]
	if err := record.Land(ctx, refs); err != nil {
		t.Fatalf("publish Cleo's signed vault context: %v", err)
	}
	cleoId := cleo.Sidecar().Identity().SidecarId
	streams, err := vault.ReadStreams(ctx, []*sidecar.EvsStreamRead{{RefName: sidecar.RecordStreamRefName(cleoId)}})
	for _, stream := range streams {
		defer stream.Close()
	}
	if err != nil || len(streams) != 1 || streams[0].More != 0 || streams[0].Behind != 0 {
		t.Fatalf("read the signed files in Cleo's vault stream: %v", err)
	}
	var version *sidecar.EvsStreamVersion
	var file *sidecar.EvsStreamFileRead
	var encoded []byte
	files := []*userSite5File{}
	for _, each := range streams[0].Versions {
		for _, held := range each.Files {
			if held.Erased || held.Content == nil {
				t.Fatal("Cleo's signed vault context did not have a readable EVS file")
			}
			contents, err := sidecar.RecordStreamBytes(held.Content)
			if err != nil {
				t.Fatalf("read Cleo's recorded entry: %v", err)
			}
			stored := &protocol.RecordEntry{}
			if proto.Unmarshal(contents, stored) != nil ||
				bridge.VerifySigned(stored.GetHeader(), sidecar.RecordEntryPurpose, bridge.SignedType_SIGNED_RECORD_HEADER,
					bridge.SignedKeyAlgDouble, cleo.Follower().VerifiedState().IdentityKey(cleoId)) != nil {
				t.Fatal("the signed EVS placement did not contain a record entry of Cleo's")
			}
			read := readUserSite5File(t, each, held, stored)
			if sidecar.RecordLeafHash(stored.GetHeader().GetBody()) == ref.Leaf {
				version, file, encoded = each, held, contents
				files = slices.Insert(files, 0, read)
			} else {
				files = append(files, read)
			}
		}
	}
	if len(files) != 2 || file == nil {
		t.Fatalf("Cleo's vault stream holds %d signed files, wanted her entry's and her copy's; hers is there: %t", len(files), file != nil)
	}
	push := version.Statement.Statement.Push
	pushId, err := sidecar.IdFromBytes(push.GetPushId())
	if err != nil || push.GetGeneration() == 0 || !bytes.Equal(push.GetSignerSidecarId(), cleoId.Bytes()) {
		t.Fatal("Cleo's verified archive push did not identify its writer and generation")
	}
	bodyBytes, err := proto.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	path, err := sidecar.RecordStreamPath(ref.Seq)
	if err != nil {
		t.Fatal(err)
	}
	return userSite5Archive{
		vault: vault, entryId: ref.EntryId, runId: runId, bodyBase64: base64.StdEncoding.EncodeToString(bodyBytes),
		entryBase64: base64.StdEncoding.EncodeToString(encoded), push: push, pushId: pushId,
		path: path, pathVersion: file.Entry.GetVersion(), files: files,
	}
}

// The objects a receipt of file names, whose push must bring in its entry's body key in a slot of its own.
func readUserSite5File(t testing.TB, version *sidecar.EvsStreamVersion, file *sidecar.EvsStreamFileRead, stored *protocol.RecordEntry) *userSite5File {
	t.Helper()
	objects := map[string]bool{}
	for _, location := range file.Entry.GetChain() {
		if id := location.GetId(); len(id) != 0 {
			objects[string(id)] = true
		}
	}
	for _, id := range file.Entry.GetSlotIds() {
		objects[string(id)] = true
	}
	if len(objects) == 0 {
		t.Fatal("the signed vault entry had no physical EVS objects to receipt")
	}
	bodyKeySlot, err := sidecar.IdFromBytes(stored.GetKeySlotId())
	if err != nil || bodyKeySlot == (sidecar.Id{}) || objects[string(bodyKeySlot.Bytes())] ||
		!slices.ContainsFunc(version.Payload.NewObjects, func(object *sidecar.EvsNewObject) bool {
			return object.Kind == protocol.EvsNewObjectKind_EVS_NEW_OBJECT_SLOT && bytes.Equal(object.Id, bodyKeySlot.Bytes())
		}) {
		t.Fatal("the signed archive push did not introduce the record's separate body key slot")
	}
	return &userSite5File{objects: objects, bodyKeySlot: bodyKeySlot}
}

type userSite5Receipt struct {
	pushId sidecar.Id
	leaf   [sha256.Size]byte
}

// Cleo's record as shared: who may read it, and since where in the team's log.
type site5Archive struct {
	userSite5Archive
	shares map[sidecar.Id]*bridge.AuthPin
}

// Reads the receipts reader left in Cleo's vault through her own store client, and checks each deposit, its signature and
// what it says was read: files of her stream or keys of their bodies, each named once. A read's receipt names all that it
// read, so files read together share one. Answers how many objects no receipt names yet of what showing her entry reads:
// her stream's files and the key of the entry's own body.
func readSite5Receipts(ctx context.Context, config *sidecar.ConfigClient, archive *site5Archive, reader sidecar.Id) (receipts map[sidecar.EvsToken]userSite5Receipt, unnamed int, err error) {
	if err := config.CatchUp(ctx); err != nil {
		return nil, 0, err
	}
	state, share := config.State(), archive.shares[reader]
	key := state.IdentityKey(reader)
	maxBytes := sidecar.DefaultSidecarSettings().Record.DepositByteCount
	receipts = map[sidecar.EvsToken]userSite5Receipt{}
	fileObjects, keySlots, named := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, file := range archive.files {
		maps.Copy(fileObjects, file.objects)
		keySlots[string(file.bodyKeySlot.Bytes())] = true
	}
	err = archive.vault.ReadDeposits(ctx, reader, 0, func(deposit *sidecar.EvsDeposit, body io.Reader) error {
		if deposit.SignerSidecarId != reader || deposit.AuthPin.GetVersion() < share.GetVersion() ||
			!state.OnChain(deposit.AuthPin) || deposit.Size == 0 || uint64(maxBytes) < deposit.Size {
			return errors.New("receipt deposit did not authenticate the reader under Cleo's share")
		}
		encoded, err := io.ReadAll(io.LimitReader(body, int64(maxBytes)+1))
		defer clear(encoded)
		if err != nil || uint64(len(encoded)) != deposit.Size {
			return errors.New("receipt deposit body was incomplete")
		}
		entries, err := sidecar.RecordDepositBatchParse(sidecar.BlobOf(encoded), maxBytes)
		if err != nil || len(entries) != 1 {
			return errors.New("receipt deposit did not carry one record")
		}
		entry := entries[0]
		defer clear(entry.Key)
		defer clear(entry.Salt)
		signed := &bridge.Signed{}
		if proto.Unmarshal(entry.Signed, signed) != nil || !bytes.Equal(signed.GetSignerId(), reader.Bytes()) ||
			bridge.VerifySigned(signed, sidecar.RecordEntryPurpose, bridge.SignedType_SIGNED_RECORD_HEADER, bridge.SignedKeyAlgDouble, key) != nil {
			return errors.New("receipt record did not carry the reader's authentic signature")
		}
		header, err := sidecar.ParseStoredRecordHeader(signed.GetBody())
		if err != nil || !bytes.Equal(header.Header.GetWriterSidecarId(), reader.Bytes()) ||
			!bytes.Equal(header.Header.GetLogId(), archive.vault.RepoId().Bytes()) ||
			header.Header.GetPolicyVersion() < share.GetVersion() || header.Header.GetPolicyVersion() > deposit.AuthPin.GetVersion() ||
			header.Kind() != sidecar.RecordKindRead || header.Header.GetSource() != uint32(sidecar.RecordSourceObserved) {
			return errors.New("receipt did not describe an observed read in Cleo's vault")
		}
		sealed, err := sidecar.RecordStreamBytes(entry.SealedBody)
		if err != nil {
			return errors.New("receipt's sealed body was unavailable")
		}
		opened, err := sidecar.RecordOpen(header, sealed, entry.Key, entry.Salt)
		defer clear(opened)
		read := &protocol.ReadBody{}
		if err != nil || proto.Unmarshal(opened, read) != nil || sidecar.RecordBodyValidate(sidecar.RecordKindRead, read) != nil ||
			read.GetPurpose() != uint32(sidecar.RecordReadPurposeRead) || len(read.GetReadLogId()) != 0 {
			return errors.New("receipt did not describe an ordinary read")
		}
		ids := read.GetObjectIds()
		// files read together share a receipt, and so do the keys of their bodies, but never a file with a key
		wanted := fileObjects
		if len(ids) != 0 && keySlots[string(ids[0])] {
			wanted = keySlots
		}
		if len(ids) == 0 {
			return errors.New("receipt named no object")
		}
		for _, id := range ids {
			if !wanted[string(id)] {
				return fmt.Errorf("receipt named %x beside or in place of the %d objects of Cleo's %d signed EVS files", id, len(wanted), len(archive.files))
			}
			if named[string(id)] {
				return fmt.Errorf("object %x received a duplicate receipt", id)
			}
			named[string(id)] = true
		}
		receipts[deposit.EntryId] = userSite5Receipt{pushId: deposit.PushId, leaf: header.LeafHash()}
		return nil
	})
	needed := maps.Clone(fileObjects)
	needed[string(archive.files[0].bodyKeySlot.Bytes())] = true
	for id := range needed {
		if !named[id] {
			unnamed++
		}
	}
	return receipts, unnamed, err
}
