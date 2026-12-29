//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SITE-6: a throwaway address read on ur.io. Sam's computer at home takes the network's mail, and he has a laptop with
// `ur` and a phone. ur.io's page runs under Node (user_site_page_test.go): the page's own client, the key origin's frame
// and its Worker in burner mode, on the real services behind the world's front.
//
// The quick burner only reads (DESIGN §18.8), so Sam makes the address on his laptop and gives it to the site, and the
// page reads what the site mails there.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// The site Sam signs up at, and who its mail comes from.
	site6Site   = "https://books.example/signup"
	site6Sender = "account@books.example"
	site6Code   = "482913"
	// The page's burner before a device of its member's admits it, and after.
	site6Waiting  = "waiting"
	site6Admitted = "admitted"
)

// What the page shows of its burner (the page Worker's quick_burner).
type site6Burner struct {
	Ephemeral     bool   `json:"ephemeral"`
	State         string `json:"state"`
	MailboxRepoId string `json:"mailbox_repo_id"`
	SidecarId     string `json:"sidecar_id"`
	SafetyNumber  string `json:"safety_number"`
	// on Community, the stores a page that waits found on Sam's other devices
	Stores []*sitePageStore `json:"stores"`
}

// A name in the mailbox, in base64 where it is no text.
type site6NameView struct {
	Text   string `json:"text"`
	Base64 string `json:"base64"`
}

// One name of a folder the page lists.
type site6ListingEntry struct {
	Name site6NameView `json:"name"`
	Kind string        `json:"kind"`
}

// A folder of the mailbox.
type site6Listing struct {
	Entries []*site6ListingEntry `json:"entries"`
}

// A file of the mailbox, opened.
type site6File struct {
	ContentBase64 string `json:"content_base64"`
}

// One find of the page's search.
type site6SearchHit struct {
	RepoId string `json:"repo_id"`
	Title  string `json:"title"`
}

// What a search of the page has found so far.
type site6Search struct {
	SearchId string            `json:"search_id"`
	Hits     []*site6SearchHit `json:"hits"`
	Done     bool              `json:"done"`
}

// What the page's search keeps and may fetch.
type site6SearchStatus struct {
	Policy             string `json:"policy"`
	AllCachedByteCount int64  `json:"all_cached_byte_count"`
}

// Sam, his devices, the address he gave the site, and the browser he reads it in.
type site6Sam struct {
	world *userVariantWorld
	page  *sitePage
	// his computer at home, which receives for the network, and its mail: on Community the NAS that holds the store
	home    *sidecart3.T3Device
	mail    *sidecar.MailClient
	mailbox sidecar.Id
	address string
	label   string
	route   *WorldMailDns
	// the network's clients before any page
	before map[server.Id]bool

	stateLock sync.Mutex
	// what the browser's beacons carried
	beacons []string
}

// Sam reads a site's code in a page that keeps nothing, twice: he closes the first page and the second one is lost.
func TestE2eUserSite6(t *testing.T) {
	run := newUserVariantRun(t, "SITE-6", "node")
	closing := newCaseClose(t, "SITE-6", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		sam := &site6Sam{}
		pageSettings := DefaultSitePageSettings()
		// the platform admits no browser's socket here, as connect.yml's default has it and as a proxy may between, so the
		// page hears no hint and asks api every 15 s which topics moved while Sam looks at it (6.8). The network whose
		// store is on the NAS below has the socket
		settings := DefaultUserVariantSettings(userVariantHosted)
		settings.PhoneComponents = append(settings.PhoneComponents, sdk.SidecarComponentMail)
		settings.Configure = append(settings.Configure, closing.join)
		keep := pageSettings.keepCredentials(settings)
		sam.keepBeacons(settings, pageSettings.Name)
		sam.world = newUserVariantMailWorld(t, settings)
		ctx, cancel := sam.world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		subject, words := privacy.Canary("subject"), privacy.Canary("message")

		// Sam makes the address and gives it to the site, which mails a code. His laptop is off by then
		sam.takeMail(ctx, t)
		sam.makeAddress(ctx, t)
		sam.world.Laptop.Stop()
		sam.deliver(ctx, t, subject, "Your verification code is "+site6Code+". "+words)
		before, err := worldNetworkActiveClientIds(ctx, server.Id(sam.world.NetworkId()))
		if err != nil {
			t.Fatal(err)
		}
		sam.before = before
		letter, err := sam.world.World.AwaitMailMessage(ctx, sam.world.Owner, sam.mail, subject, nil, nil)
		if err != nil {
			t.Fatalf("the site's mail in Sam's mailbox: %v", err)
		}
		if letter.Entry.Entry.GetOneTimeCode() != site6Code || letter.Entry.Entry.GetAddress() != sam.address {
			t.Fatalf("Sam's mailbox holds the code %q for %s", letter.Entry.Entry.GetOneTimeCode(), letter.Entry.Entry.GetAddress())
		}

		// he opens the quick burner on ur.io. With no device of his to say yes, the page waits and shows no mail
		sam.page = newSitePage(ctx, t, sam.world, pageSettings)
		sam.page.SignIn(ctx, t, sam.world.mailbox.address, sam.world.mailbox.password)
		first := sam.open(ctx, t, "burner")
		sam.requireShut(ctx, t, "burner")
		if view := sam.await(ctx, t, "burner", "itself", func(*site6Burner) bool { return true }); view.State != site6Waiting {
			t.Fatalf("a page nobody admitted shows itself %+v", view)
		}

		// his laptop comes on. A no there, or a yes for a mailbox that is not his, changes nothing
		sam.world.Laptop.Start(ctx, t)
		sam.world.Laptop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		if said, err := sam.world.Laptop.run(ctx, "approve", "burner", first.SidecarId, sidecar.NewId().String(), "--for=1h"); err == nil || strings.Contains(said, "[y/N]") {
			t.Errorf("the laptop offers the page a mailbox Sam does not have: %q %v", said, err)
		}
		refusing := sam.approving(ctx, t, first)
		refusing.Answer("no")
		if said := refusing.Finish(); !strings.Contains(said, "nothing changed") {
			t.Errorf("the laptop does not say that a no changed nothing: %q", said)
		}
		sam.requireNoGrant(ctx, t, first.SidecarId)
		if view := sam.await(ctx, t, "burner", "itself", func(*site6Burner) bool { return true }); view.State != site6Waiting {
			t.Errorf("the page Sam refused shows itself %+v", view)
		}
		sam.requireShut(ctx, t, "burner")

		// his yes opens his mailbox to the page, and nothing else
		// one of the two admissions Sam gives is taken by api, whose answer to the laptop is lost, and it stands once
		disturbed := run.Disturb(t, sam.world.World, 0, 2, userLostConfigDelta())
		sam.admit(ctx, t, "burner", first, run.Picks(0, 2))
		disturbed()
		sam.requireGrant(ctx, t, first.SidecarId)
		shown := sam.requireLetter(ctx, t, "burner", letter, words)
		sam.requireSearch(ctx, t, "burner", subject)
		sam.requireMailboxAlone(ctx, t, "burner")
		if said, err := sam.world.Laptop.run(ctx, "devices"); err != nil || !slices.ContainsFunc(strings.Split(said, "\n"), func(line string) bool {
			return strings.HasPrefix(line, first.SidecarId) && strings.Contains(line, "burner")
		}) {
			t.Errorf("ur devices does not name the page a burner: %v\n%s", err, said)
		}

		// he asks the site for another code with the page open in front of him, and reads it there as it comes
		again := privacy.Canary("second subject")
		sam.deliver(ctx, t, again, "Your verification code is "+site6Code+". "+words)
		latest, err := sam.world.World.AwaitMailMessage(ctx, sam.world.Owner, sam.mail, again, nil, nil)
		if err != nil {
			t.Fatalf("the site's second mail in Sam's mailbox: %v", err)
		}
		sam.requireLetter(ctx, t, "burner", latest, words)
		keep(sam.page)
		if len(sam.usable(ctx, t)) == 0 {
			t.Fatal("api takes no credential the page showed it")
		}
		if storage := sam.page.Storage(ctx, t); len(storage.Databases) != 0 {
			t.Errorf("the browser keeps %+v of the burner", storage.Databases)
		}

		// he closes the page, whose last word ends its device
		sam.page.Close(ctx, t, "burner", false)
		sam.requireClosed(ctx, t)

		// another page is another device, which waits for its own yes. This one is lost with no last word
		second := sam.open(ctx, t, "again")
		if second.SidecarId == first.SidecarId || second.SafetyNumber == first.SafetyNumber {
			t.Errorf("a new page is the device of the last one: %+v", second)
		}
		sam.requireShut(ctx, t, "again")
		disturbed = run.Disturb(t, sam.world.World, 1, 2, userLostConfigDelta())
		sam.admit(ctx, t, "again", second, run.Picks(1, 2))
		disturbed()
		sam.requireLetter(ctx, t, "again", letter, words)
		sam.page.Close(ctx, t, "again", true)
		sam.requireReaped(ctx, t, first.SidecarId, second.SidecarId)
		keep(sam.page)
		if left := sam.usable(ctx, t); len(left) != 0 {
			t.Errorf("api still takes %d credentials of pages that are gone", len(left))
		}
		sam.requireNothingShown(ctx, t, 1)

		// the address is still Sam's: his phone shows the category with its mail, and the site's next letter arrives
		sam.world.Laptop.Stop()
		next := privacy.Canary("next subject")
		sam.deliver(ctx, t, next, "Your order is on its way.")
		inbox := sam.requirePhone(ctx, t, next, subject)
		privacy.Check(ctx, t)

		network, laptop := sam.world.Network, sam.world.Laptop.Binding.SidecarId
		screens := closing.Screens()
		screens.Showed("browser", "the site's letter", shown)
		screens.Says("browser", "the site's letter", site6Code, words)
		screens.Showed(userVariantPhone, "the inbox", inbox)
		screens.Says(userVariantPhone, "the inbox", next, subject, site6Code)
		closing.Effects().Did("message", subject)
		closing.Effects().Did("message", again)
		closing.Effects().Did("message", next)
		closing.Effects().Read("message", func(ctx context.Context) ([]string, error) { return site6Subjects(ctx, sam.mail) })
		record := holdSiteNetwork(closing, network, sam.world.Owner.Follower().Client(), map[sidecar.Id]string{
			sam.world.Owner.Sidecar().Identity().SidecarId: "first device", sam.world.Phone.app.Core().Identity().SidecarId: userVariantPhone, laptop: userVariantLaptop,
			sam.id(t, first.SidecarId): "first page", sam.id(t, second.SidecarId): "second page",
		})
		for _, signed := range [][2]string{
			{"sidecar_admit", "by first device"}, {"sidecar_admit", "by first device"}, {"key_register", "by phone"}, {"repo_create(mailcfg)", "by phone"},
			{"repo_create(mailbox)", "by phone"}, {"sidecar_admit", "by laptop"}, {"evs_share", "by laptop"}, {"sidecar_admit", "by laptop"}, {"evs_share", "by laptop"},
		} {
			record.Holds(signed[0], signed[1])
		}
		ledger := closing.transferLedger(network)
		ledger.DrawsAtLeast(sidecar.QuotaMeterEvs+" "+network.Name, network.Name, int64(len(words)))
		ledger.DrawsAtMost(sidecar.QuotaMeterRelay+" "+network.Name, network.Name, closing.settings.RelayMostByteCount)
		ledger.DrawsAtLeast(sidecar.QuotaMeterMx+" "+network.Name, network.Name, int64(len(words)))
		closing.finish(ctx, t)
	})
	run.Complete()
}

// On Community Sam's mailbox is in the store his NAS holds, and nowhere else. The page finds that store and shows its
// number; with his yes on his laptop, which shows the same one, and his word on the page, the burner reads the site's
// code there. With the NAS away a page finds no mail, and nothing of it is with URnetwork or in the browser.
func TestE2eUserSite6Community(t *testing.T) {
	run := newUserVariantRun(t, "SITE-6", "node")
	closing := newCaseClose(t, "SITE-6", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		sam := &site6Sam{}
		pageSettings := DefaultSitePageSettings()
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Blocks = userMailWorldBlocks()
		settings.PhoneComponents = []string{sdk.SidecarComponentEvs, sdk.SidecarComponentMail}
		settings.Configure = append(settings.Configure, func(settings *WorldSettings) {
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		}, admitSitePageOrigin, closing.join) // only the page's own socket reaches the NAS
		keep := pageSettings.keepCredentials(settings)
		sam.keepBeacons(settings, pageSettings.Name)
		sam.world = newUserVariantBase(t, settings)
		world := sam.world
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		subject, words := privacy.Canary("subject"), privacy.Canary("message")

		// Sam's NAS holds the network's store and takes its mail; his phone and his laptop use that store
		nas := sam.openCommunity(ctx, t)
		// Sam makes the address on his phone and gives it to the site, which mails a code
		sam.makeAddressOnPhone(ctx, t)
		sam.deliver(ctx, t, subject, "Your verification code is "+site6Code+". "+words)
		letter, err := world.World.AwaitMailMessage(ctx, sam.home, sam.mail, subject, nil, nil)
		if err != nil {
			t.Fatalf("the site's mail on Sam's NAS: %v", err)
		}
		if letter.Entry.Entry.GetOneTimeCode() != site6Code || letter.Entry.Entry.GetAddress() != sam.address {
			t.Fatalf("Sam's mailbox holds the code %q for %s", letter.Entry.Entry.GetOneTimeCode(), letter.Entry.Entry.GetAddress())
		}
		before, err := worldNetworkActiveClientIds(ctx, server.Id(world.NetworkId()))
		if err != nil {
			t.Fatal(err)
		}
		sam.before = before

		// with the NAS away the page finds no store, and so no mail
		nas.stopKeeper(ctx, t)
		sam.page = newSitePage(ctx, t, world, pageSettings)
		sam.page.SignIn(ctx, t, world.mailbox.address, world.mailbox.password)
		sam.start(ctx, t, "burner")
		if view := sam.await(ctx, t, "burner", "itself", func(view *site6Burner) bool { return view.SidecarId != "" }); view.State != site6Waiting || len(view.Stores) != 0 {
			t.Fatalf("with the NAS away the page shows itself %+v", view)
		}
		sam.requireShut(ctx, t, "burner")

		// the NAS is back. The page shows its store by the number the laptop shows for the page, and a no there or a word on
		// another number opens nothing
		nas.startKeeper(ctx, t)
		first := sam.awaitStore(ctx, t, "burner")
		refusing := sam.approving(ctx, t, first)
		refusing.Answer("no")
		if said := refusing.Finish(); !strings.Contains(said, "nothing changed") {
			t.Errorf("the laptop does not say that a no changed nothing: %q", said)
		}
		sam.requireNoGrant(ctx, t, first.SidecarId)
		if reply := sam.page.Call(ctx, t, "burner", "askStore", map[string]any{"number": strings.Repeat("0", 60), "language": "en", "theme": "dark"}); reply.Ok {
			t.Errorf("the page takes a store by a number it never showed: %s", reply.raw)
		}
		sam.requireShut(ctx, t, "burner")

		// his yes on both opens his mailbox to the page, and nothing else
		sam.join(ctx, t, "burner", first)
		if run.Chaos {
			// the NAS goes away again right after his yes, and the page that was let in finds it once it is back
			nas.stopKeeper(ctx, t)
			nas.startKeeper(ctx, t)
			run.AddFaults(1)
		}
		sam.requireGrant(ctx, t, first.SidecarId)
		shown := sam.requireLetter(ctx, t, "burner", letter, words)
		sam.requireSearch(ctx, t, "burner", subject)
		sam.requireMailboxAlone(ctx, t, "burner")
		for _, operation := range []string{"app_storage", "app_storage_join", "app_storage_cap"} {
			if reply := sam.page.Request(ctx, t, "burner", operation, nil); reply.Ok {
				t.Errorf("a burner answers %s: %s", operation, reply.raw)
			}
		}
		keep(sam.page)
		if len(sam.usable(ctx, t)) == 0 {
			t.Fatal("api takes no credential the page showed it")
		}

		// he closes the page, whose last word ends its device. A later page is another device, which waits for its own yes
		sam.page.Close(ctx, t, "burner", false)
		sam.requireClosed(ctx, t)
		sam.start(ctx, t, "again")
		second := sam.awaitStore(ctx, t, "again")
		if second.SidecarId == first.SidecarId || second.SafetyNumber == first.SafetyNumber {
			t.Errorf("a new page is the device of the last one: %+v", second)
		}
		sam.requireShut(ctx, t, "again")
		sam.page.Close(ctx, t, "again", false)
		sam.requireClosed(ctx, t)
		sam.requireNothingShown(ctx, t, 2)
		if files, err := os.ReadDir(filepath.Join(sam.page.work, "files")); err == nil && len(files) != 0 {
			t.Errorf("the browser keeps %d stores of burners", len(files))
		}

		// URnetwork saw none of it
		if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Errorf("a Community network's content went to the hosted services: %+v", calls)
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Errorf("api holds a log to %d", tip)
		}
		privacy.Check(ctx, t)

		capture := world.World.T3().Net().Capture()
		closing.Plant(capture, "message subject", subject)
		closing.Plant(capture, "message", words)
		closing.Screens().Showed("browser", "the site's letter", shown)
		closing.Screens().Says("browser", "the site's letter", site6Code, words)
		closing.Effects().Did("message", subject)
		closing.Effects().Read("message", func(ctx context.Context) ([]string, error) { return site6Subjects(ctx, nas.home.mail) })
		closing.leaveOut("the case reads the page's admission and share in the log of the NAS's store itself, as the phone verified it", sidecartest.CaseCheckRecord)
		closing.keepsItsOwnStore(world.Network, append(nas.sidecarIds, sam.id(t, first.SidecarId), sam.id(t, second.SidecarId)), sam.mailbox)
		ledger := closing.transferLedger(world.Network)
		ledger.MovesNothing(sidecar.QuotaMeterEvs+" "+world.Network.Name, world.Network.Name)
		ledger.DrawsAtMost(sidecar.QuotaMeterRelay+" "+world.Network.Name, world.Network.Name, closing.settings.RelayMostByteCount)
		ledger.DrawsAtLeast(sidecar.QuotaMeterMx+" "+world.Network.Name, world.Network.Name, int64(len(words)))
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Opens Sam's Community network: the NAS that holds its store, in storage format 2 by his choice, and takes its mail,
// then his phone and his laptop on that store. The NAS runs the desktop app (user_mail_store_test.go says why no stock one takes mail here), the laptop `ur`.
func (self *site6Sam) openCommunity(ctx context.Context, t testing.TB) *userMailStore {
	t.Helper()
	world := self.world
	nas := &userMailStore{userVariantWorld: world, setting: &userMailStoreCase{
		name: "SITE-6", variant: userVariantStore, home: &userMailHomeSettings{Receives: true},
	}}
	nas.openHome(ctx, t)
	mailbox, ok := worldMemberMailboxId(nas.home.laptop)
	if !ok {
		t.Fatal("Sam has no mailbox")
	}
	self.home, self.mail, self.mailbox = nas.home.laptop, nas.home.mail, mailbox
	// mail is indexed in storage format 2 alone, which a held store takes once its holder says so, and a page that only
	// reads the mailbox finds nothing without an index (DESIGN 11.14, 18.8)

	world.Settings.OpenApp = nil
	phone := world.NewPhone(ctx, t)
	enrollUserSdkPhone(ctx, t, phone)
	nas.joinPhone(ctx, t, phone)
	// his tap on the phone, which holds a gate as the shipped app does, is his yes to an address he makes there
	if _, err := world.World.InstallDeviceGate(ctx, sidecart3.NewT3AppDevice(world.Network, userVariantPhone, nil, phone.app.Core()), sidecar.SidecarActionAliasCreate); err != nil {
		t.Fatal(err)
	}

	world.Laptop = world.openNative(ctx, t, userVariantLaptop)
	self.joinLaptop(ctx, t, nas)
	return nas
}

// Joins Sam's laptop to the store of a NAS that runs the app, as JoinNative does where it runs `ur`: `ur storage join`
// and the NAS show one number, and he says yes on each.
func (self *site6Sam) joinLaptop(ctx context.Context, t testing.TB, nas *userMailStore) {
	t.Helper()
	laptop, keeper := self.world.Laptop, nas.keeper.app.Core()
	sidecarId := laptop.Binding.SidecarId
	joining := laptop.Terminal(ctx, t, "storage", "join")
	screen := joining.Await("[y/N] ")
	named := userVariantApproveLine.FindStringSubmatch(screen)
	if named == nil || named[1] != sidecarId.String() || !strings.Contains(screen, keeper.Identity().SidecarId.String()) {
		t.Fatalf("the laptop's join does not name the store's device and the command to run there: %q", screen)
	}
	preview, err := keeper.PreviewDeviceAdmission(ctx, sidecarId)
	if err != nil {
		t.Fatalf("the NAS shows no number for the laptop: %v", err)
	}
	if shown := userVariantNumber(t, screen); shown != preview.SafetyNumber {
		t.Fatalf("the laptop shows %s and the NAS %s", shown, preview.SafetyNumber)
	}
	if err := keeper.ConfirmDeviceAdmission(ctx, sidecarId, *preview, nil); err != nil {
		t.Fatalf("admit the laptop on the NAS: %v", err)
	}
	joining.Answer("yes")
	joining.Finish()
	laptop.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
	nas.sidecarIds = append(nas.sidecarIds, sidecarId)
}

// Sam makes the site's address on his phone, and the NAS takes mail at it.
func (self *site6Sam) makeAddressOnPhone(ctx context.Context, t testing.TB) {
	t.Helper()
	made := bwAnswer(ctx, t, "make the site's address", func(callback connect.ApiCallback[*sdk.SidecarBurner]) {
		self.world.Phone.app.GetMail().CreateBurner(site6Site, callback)
	})
	if !made.Ok {
		t.Fatalf("the phone made no address: %+v", made)
	}
	self.address, self.label = made.Address, made.Label
	self.awaitAddress(ctx, t)
}

// Waits until the page in tab found the store Sam's NAS holds, and answers what it shows, its number in the place of
// the one a hosted page shows.
func (self *site6Sam) awaitStore(ctx context.Context, t testing.TB, tab string) *site6Burner {
	t.Helper()
	view := self.await(ctx, t, tab, "the store of Sam's NAS", func(view *site6Burner) bool { return len(view.Stores) != 0 })
	if view.State != site6Waiting || view.SidecarId == "" || len(view.Stores) != 1 || view.Stores[0].Confirmed {
		t.Fatalf("a page that found the store shows itself %+v", view)
	}
	view.SafetyNumber = view.Stores[0].Number
	return view
}

// Sam's yes on the laptop and his word on the page, after which the page shows his mailbox.
func (self *site6Sam) join(ctx context.Context, t testing.TB, tab string, shown *site6Burner) {
	t.Helper()
	// a NAS that has just started again is offline to the laptop until its next dial: it says so, and he asks again
	if err := s5WaitEvery(ctx, time.Second, func() error {
		approving := self.approving(ctx, t, shown)
		approving.Answer("yes")
		said, err := approving.End()
		switch {
		case err == nil && strings.Contains(said, "approved"):
			return nil
		case err != nil && strings.Contains(said, "EVS_HOLDER_OFFLINE"):
			return fmt.Errorf("the laptop finds no store yet: %w", err)
		}
		t.Fatalf("the laptop does not say that it approved the page: %q, %v", said, err)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// admitted there, and still nothing until he says that the numbers match
	self.requireShut(ctx, t, tab)
	reply, sheet := self.page.CallAsked(ctx, t, tab, "askStore", map[string]any{"number": shown.SafetyNumber, "language": "en", "theme": "dark"}, "same",
		func(sheet *sitePageSheet) {
			// the key origin's own sheet says the number that Sam compares, not one of the page's (owner decision 1441)
			if sheet.Name != "store" || sheet.Snapshot.Number != shown.SafetyNumber {
				t.Fatalf("the sheet about the store asks %+v for %s", sheet, shown.SafetyNumber)
			}
		})
	if !reply.Ok || sheet.Outcome != "same" {
		t.Fatalf("the page does not take Sam's word on the store: %s, %s", reply.raw, sheet.Outcome)
	}
	if view := self.await(ctx, t, tab, "Sam's mailbox", func(view *site6Burner) bool { return view.State == site6Admitted }); view.MailboxRepoId != self.mailbox.String() {
		t.Fatalf("the page shows the mailbox %s, not %s", view.MailboxRepoId, self.mailbox)
	}
}

// Has the front keep what device's close beacons carry, beside whatever it keeps already.
func (self *site6Sam) keepBeacons(settings *userVariantSettings, device string) {
	next := settings.Ingress.Tee
	settings.Ingress.Tee = func(name string, head []byte, body []byte) {
		if line, _, _ := bytes.Cut(head, []byte("\n")); name == device && bytes.HasSuffix(line, []byte("/sidecar/close")) {
			self.stateLock.Lock()
			self.beacons = append(self.beacons, string(body))
			self.stateLock.Unlock()
		}
		next(name, head, body)
	}
}

// Sam turns mail on from his phone, and his computer at home receives it.
func (self *site6Sam) takeMail(ctx context.Context, t testing.TB) {
	t.Helper()
	userVariantResult(ctx, t, "turn mail on", self.world.Phone.app.GetMail().EnableNetworkMail)
	home := self.world.Owner
	if _, err := self.world.World.InstallApprovalGate(ctx, home); err != nil {
		t.Fatal(err)
	}
	// it indexes what it takes in, as `ur`'s daemon does (sidecar/cli's daemon_clients.go)
	evs, err := home.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	if err := home.Sidecar().BindSearchWrites(evs); err != nil {
		t.Fatal(err)
	}
	mail, err := self.world.World.StartMail(ctx, home, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := self.world.World.AwaitMailReceiver(ctx, home, mail, nil); err != nil {
		t.Fatal(err)
	}
	mailbox, ok := worldMemberMailboxId(home)
	if !ok {
		t.Fatal("Sam has no mailbox")
	}
	self.home, self.mail, self.mailbox = home, mail, mailbox
}

// Sam makes the site's address on his laptop, where `ur` asks for a yes that he gives on his phone.
func (self *site6Sam) makeAddress(ctx context.Context, t testing.TB) {
	t.Helper()
	const pending = "approval pending: run ur approve "
	create := func(approved bool) string {
		said := ""
		if err := s5Wait(ctx, func() (err error) {
			if said, err = self.world.Laptop.run(ctx, "burner", "create", site6Site); strings.Contains(said, pending) && !approved {
				return nil
			}
			return err
		}); err != nil {
			t.Fatalf("make the site's address on the laptop: %v\n%s", err, self.world.Laptop.recentLog())
		}
		return said
	}
	said := create(false)
	if _, rest, asked := strings.Cut(said, pending); asked {
		approvalId, _, _ := strings.Cut(rest, " ")
		if _, err := sdk.ParseId(approvalId); err != nil {
			t.Fatalf("the laptop names no request in %q: %v", said, err)
		}
		app := self.world.Phone.app
		defer func() {
			if t.Failed() {
				self.logRequest(t)
			}
		}()
		item := awaitUserStart1Approval(ctx, t, app, approvalId)
		userVariantResult(ctx, t, "approve the address", func(callback sdk.SidecarResultCallback) {
			userDecideShown(app.GetApprovals(), item, sdk.SidecarDecisionApprove, callback)
		})
		said = create(true)
	}
	self.address, _, _ = strings.Cut(said, "\n")
	_, domain, ok := strings.Cut(self.address, "@")
	if !ok {
		t.Fatalf("ur burner create answers no address: %q", said)
	}
	self.label, _, _ = strings.Cut(domain, ".")
	self.awaitAddress(ctx, t)
}

// Waits until the home computer takes the address, once it follows the device that made it, and the site can find it.
func (self *site6Sam) awaitAddress(ctx context.Context, t testing.TB) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, DefaultWorldMailSettings().Timeout)
	defer cancel()
	if err := s5Wait(waitCtx, func() error {
		burners, err := self.mail.Burners(waitCtx)
		if err != nil {
			return err
		}
		if len(burners) != 1 || burners[0].Label != self.label || burners[0].State != protocol.MailBurnerState_MAIL_BURNER_LIVE || !burners[0].Granted {
			return fmt.Errorf("the home computer knows %+v", burners)
		}
		return nil
	}); err != nil {
		t.Fatalf("the site's address at home: %v", err)
	}
	key, err := worldTlsKeySpkiSha256(self.home)
	if err != nil {
		t.Fatal(err)
	}
	_, domain, _ := strings.Cut(self.address, "@")
	if self.route, err = self.world.World.AwaitMailDns(ctx, domain, [][]byte{key}, nil); err != nil {
		t.Fatal(err)
	}
}

// Says, for a request the phone never listed, what the phone may decide and read, and what the laptop's daemon logged.
func (self *site6Sam) logRequest(t testing.TB) {
	t.Helper()
	core := self.world.Phone.app.Core()
	state := core.ConfigFollower().Client().State()
	acl, err := state.Acl()
	if err != nil {
		t.Logf("the phone's policy: %v", err)
		return
	}
	auth, phoneId := sidecar.NewRecordAuthView(state), core.Identity().SidecarId
	memberId, member := auth.Member(phoneId)
	vaultId, vault := auth.Vault(memberId)
	t.Logf("the phone is a member's %t, consented %t, approval-capable %t; Sam has a vault %t, which the phone reads %t",
		member, acl.ConsentedFor(phoneId, memberId), acl.ApprovalCapable(phoneId), vault, vault && auth.Reads(vaultId, phoneId))
	t.Logf("the laptop's daemon:\n%s", self.world.Laptop.recentLogs())
}

// The site mails Sam's address, through the network's MX.
func (self *site6Sam) deliver(ctx context.Context, t testing.TB, subject string, text string) {
	t.Helper()
	id := sidecar.NewId().String() + "@books.example"
	// a page's end moves the mailbox to a new key, which the computer at home asks for again after DropKeyWait, 30 s. The
	// site waits for its answer meanwhile, as RFC 5321 §4.5.3.2.6 has a sender do for 10 minutes: one that hangs up
	// sooner sends the letter twice
	settings := DefaultWorldMailSettings()
	settings.DeliveryTimeout = time.Minute
	if err := self.world.World.AwaitMailDelivery(ctx, &WorldMailDelivery{Dns: self.route, From: site6Sender, To: []string{self.address},
		Message: worldMailMessageBytes(site6Sender, self.address, subject, id, text)}, settings); err != nil {
		t.Fatalf("the site's mail: %v", err)
	}
}

// Sam opens the quick burner in a tab, whose page gives its frame a code of one use for his session. The answer is what
// the page shows while it waits: the device it is and the number to compare.
func (self *site6Sam) open(ctx context.Context, t testing.TB, tab string) *site6Burner {
	t.Helper()
	self.start(ctx, t, tab)
	return self.await(ctx, t, tab, "the number to compare", func(view *site6Burner) bool {
		return view.State == site6Waiting && view.SidecarId != "" && view.SafetyNumber != ""
	})
}

// Opens the quick burner in a tab, which may show nothing of itself yet.
func (self *site6Sam) start(ctx context.Context, t testing.TB, tab string) {
	t.Helper()
	code := struct {
		AuthCode string `json:"auth_code"`
	}{}
	self.page.api(ctx, t, "/auth/code-create", map[string]any{"uses": 1, "duration_minutes": 1}, &code)
	if code.AuthCode == "" {
		t.Fatal("ur.io's page got no code for its burner")
	}
	reply := self.page.reply(t, "quick_burner", self.page.mustAsk(ctx, t, "open the quick burner in "+tab,
		map[string]any{"tab": tab, "open": self.world.NetworkId().String(), "burner": code.AuthCode}))
	if !reply.Ok {
		t.Fatalf("the quick burner did not open: %s\n%s", reply.raw, self.page.diagnosis())
	}
}

// Waits until the page in tab shows its burner as found wants it, always labeled ephemeral.
func (self *site6Sam) await(ctx context.Context, t testing.TB, tab string, what string, found func(view *site6Burner) bool) *site6Burner {
	t.Helper()
	shown := struct {
		QuickBurner *site6Burner `json:"quick_burner"`
	}{}
	var last *sitePageReply
	if err := self.page.await(ctx, func() bool {
		last = self.page.Call(ctx, t, tab, "burnerStatus")
		shown.QuickBurner = nil
		last.into(t, &shown)
		return last.Ok && shown.QuickBurner != nil && found(shown.QuickBurner)
	}); err != nil {
		t.Fatalf("%s does not show %s: %v %s\n%s", tab, what, err, last.raw, self.page.diagnosis())
	}
	if !shown.QuickBurner.Ephemeral {
		t.Errorf("the page does not label its burner ephemeral: %s", last.raw)
	}
	return shown.QuickBurner
}

// A page nobody admitted reads none of Sam's mail.
func (self *site6Sam) requireShut(ctx context.Context, t testing.TB, tab string) {
	t.Helper()
	for operation, fields := range map[string]map[string]any{
		"list":          {"repo_id": self.mailbox.String()},
		"read_view":     {"repo_id": self.mailbox.String(), "path": "m"},
		"search":        {"query": "verification"},
		"search_status": nil,
	} {
		if reply := self.page.Request(ctx, t, tab, operation, fields); reply.Ok || reply.Code != "refused" {
			t.Errorf("a page nobody admitted answers %s with %s", operation, reply.raw)
		}
	}
}

// `ur approve burner` on the laptop with the id the page shows and Sam's mailbox, up to its question. Both show one number.
func (self *site6Sam) approving(ctx context.Context, t testing.TB, shown *site6Burner) *userVariantTerminal {
	t.Helper()
	terminal := self.world.Laptop.Terminal(ctx, t, "approve", "burner", shown.SidecarId, self.mailbox.String(), "--for=1h")
	screen := terminal.Await("[y/N] ")
	if number := userVariantNumber(t, screen); number != shown.SafetyNumber && sidecar.FormatSafetyNumber(number) != shown.SafetyNumber {
		t.Fatalf("the page shows %q and the laptop %s", shown.SafetyNumber, number)
	}
	if want := "Grant ephemeral device " + shown.SidecarId + " read access to mailbox " + self.mailbox.String() + " until "; !strings.Contains(screen, want) {
		t.Errorf("the laptop does not say %q: %q", want, screen)
	}
	return terminal
}

// Sam's yes on the laptop, after which the page shows his mailbox.
// Where api's answer to it is lost, the laptop says that it is signed and goes again, and the page opens all the same.
func (self *site6Sam) admit(ctx context.Context, t testing.TB, tab string, shown *site6Burner, lost bool) {
	t.Helper()
	approving := self.approving(ctx, t, shown)
	approving.Answer("yes")
	want := "Browser device " + shown.SidecarId + " approved."
	if lost {
		want = "signed: the network's answer was lost, so the same statements are sent again until they land"
	}
	if said := approving.Finish(); !strings.Contains(said, want) {
		t.Fatalf("the laptop does not say %q of the page's approval: %q", want, said)
	}
	view := self.await(ctx, t, tab, "Sam's mailbox", func(view *site6Burner) bool {
		return view.State == site6Admitted
	})
	if view.MailboxRepoId != self.mailbox.String() {
		t.Fatalf("the page shows the mailbox %s, not %s", view.MailboxRepoId, self.mailbox)
	}
}

// The network's log as Sam's computer at home verified it now, or on Community his phone.
func (self *site6Sam) state(ctx context.Context, t testing.TB) *sidecar.ConfigState {
	t.Helper()
	var config *sidecar.ConfigClient
	if self.world.Owner != nil {
		config = self.world.Owner.Follower().Client()
	} else {
		config = self.world.Phone.app.Core().ConfigFollower().Client()
	}
	// a holder that has just started again is offline to the phone until the phone's next dial
	if err := s5Wait(ctx, func() error {
		err := config.CatchUp(ctx)
		if _, away := sidecar.EvsHolderOfflineOf(err); err != nil && !away {
			t.Fatal(err)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return config.State()
}

// The device a page shows, as the log and the services name it.
func (self *site6Sam) id(t testing.TB, shown string) sidecar.Id {
	t.Helper()
	id, err := sidecar.ParseId(shown)
	if err != nil {
		t.Fatalf("the page names no device in %q: %v", shown, err)
	}
	return id
}

// The network's log says nothing of a page Sam refused.
func (self *site6Sam) requireNoGrant(ctx context.Context, t testing.TB, shown string) {
	t.Helper()
	burner, state := self.id(t, shown), self.state(ctx, t)
	if row := state.SidecarRow(burner); row != nil {
		t.Errorf("a no admitted the page: %v", row)
	}
	for _, share := range state.Repo(self.mailbox).GetShares() {
		if bytes.Equal(share.GetSubject(), burner.Bytes()) {
			t.Errorf("a no shared the mailbox: %v", share)
		}
	}
}

// The network's log holds the page as an ephemeral device with no authority, which the laptop admitted, and which reads
// Sam's mailbox by a share of the laptop's for the hour he gave it, and nothing else.
func (self *site6Sam) requireGrant(ctx context.Context, t testing.TB, shown string) {
	t.Helper()
	burner, state, laptop := self.id(t, shown), self.state(ctx, t), self.world.Laptop.Binding.SidecarId
	row := state.SidecarRow(burner)
	if until := time.UnixMilli(row.GetNotAfter()); !row.GetEphemeral() || row.GetCapabilities() != 0 || row.GetOwnerConfirmedAt() != 0 || row.GetRevokedAt() != 0 ||
		until.Before(time.Now()) || time.Now().Add(time.Hour).Before(until) {
		t.Fatalf("the log holds the page as %v", row)
	}
	if signers := row.GetAdmissionSigners(); len(signers) != 1 || !bytes.Equal(signers[0], laptop.Bytes()) {
		t.Errorf("the page was admitted by %x, not by the laptop %x", signers, laptop.Bytes())
	}
	if genesis := state.Genesis(); bytes.Equal(genesis.GetOwnerSidecarId(), burner.Bytes()) {
		t.Error("the page signed the network's first entry")
	}
	shares := 0
	for _, share := range state.Repo(self.mailbox).GetShares() {
		if bytes.Equal(share.GetSubject(), burner.Bytes()) {
			shares++
			if share.GetExpires() != row.GetNotAfter() || !bytes.Equal(share.GetSigner(), laptop.Bytes()) {
				t.Errorf("the mailbox is shared with the page by %v", share)
			}
		}
	}
	acl, err := state.Acl()
	if err != nil || shares != 1 {
		t.Fatalf("%d shares open the mailbox to the page: %v", shares, err)
	}
	// an ephemeral device's ceiling (D-ACL-19): the config, which every admitted device reads, and what its member's own
	// repos let any device of theirs drop there, and its own file among the network's listed services, which every device
	// reads (DESIGN-COMPUTE 26.6). The share adds the mailbox's read, and nothing adds a write of Sam's content
	vaultCount := 0
	for _, repoId := range acl.RepoIds() {
		want := sidecar.AclEvsRights(0)
		kind, deletion := acl.Repo(repoId).GetKind(), acl.Repo(repoId).GetDeletion()
		switch kind {
		case protocol.RepoKind_REPO_KIND_CONFIG:
			want = sidecar.AclEvsRead
		case protocol.RepoKind_REPO_KIND_VAULT, protocol.RepoKind_REPO_KIND_MAILBOX:
			want = sidecar.AclEvsDeposit
		case protocol.RepoKind_REPO_KIND_LISTENERS:
			want = sidecar.AclEvsRead | sidecar.AclEvsWrite
		}
		if repoId == self.mailbox {
			want |= sidecar.AclEvsRead
		}
		if kind == protocol.RepoKind_REPO_KIND_VAULT {
			// two of Sam's devices that make his vault at once leave one: the other is deleted, empty, by the device that
			// made it (sidecar record_vault.go), and nothing of a deleted repo is open to anyone
			if deletion.GetDeletedAt() != 0 && deletion.GetRestoredAt() == 0 {
				want = 0
			} else {
				vaultCount++
			}
		}
		if access := acl.EvsAccess(sidecar.AclSidecarSubject(burner), repoId, sidecar.AclTokenAudienceEvs, time.Now()); access.Rights != want {
			t.Errorf("the page holds %b on %s of kind %s, want %b", access.Rights, repoId, kind, want)
		}
	}
	if vaultCount == 0 {
		t.Error("Sam has no vault for the page to drop its record in")
	}
}

// The name of an entry as the page's listing gives it.
func site6Name(t testing.TB, name site6NameView) string {
	t.Helper()
	if name.Base64 == "" {
		return name.Text
	}
	decoded, err := base64.StdEncoding.DecodeString(name.Base64)
	if err != nil {
		t.Fatal(err)
	}
	return string(decoded)
}

// Sam opens the folders of his mailbox in the page down to the site's letter, and reads the code there. Answers the
// letter as the page shows it.
func (self *site6Sam) requireLetter(ctx context.Context, t testing.TB, tab string, letter *WorldMailMessage, words string) string {
	t.Helper()
	id, err := sidecar.IdFromBytes(letter.Entry.Entry.GetId())
	if err != nil {
		t.Fatal(err)
	}
	names := strings.Split(sidecar.MailMessagePath(sidecar.MailYearMonthOf(letter.Entry.Entry.GetTime()), id), "/")
	fields := map[string]any{"repo_id": self.mailbox.String()}
	for index, name := range names {
		kind := "directory"
		if index == len(names)-1 {
			kind = "file"
		}
		var last *sitePageReply
		// the browser's copy of the mailbox opens with the share's key, as that reaches it
		if err := self.page.await(ctx, func() bool {
			last = self.page.Request(ctx, t, tab, "list", fields)
			view := struct{ Listing *site6Listing }{}
			last.into(t, &view)
			return last.Ok && view.Listing != nil && slices.ContainsFunc(view.Listing.Entries, func(entry *site6ListingEntry) bool {
				return entry.Kind == kind && site6Name(t, entry.Name) == name
			})
		}); err != nil {
			t.Fatalf("the page does not list the letter's %s %q under %v: %v %s\n%s", kind, name, fields, err, last.raw, self.page.diagnosis())
		}
		fields["path_base64"] = base64.StdEncoding.EncodeToString([]byte(strings.Join(names[:index+1], "/")))
	}
	read := self.page.Request(ctx, t, tab, "read_view", fields)
	view := struct{ File *site6File }{}
	read.into(t, &view)
	if !read.Ok || view.File == nil {
		t.Fatalf("the page did not open the letter: %s\n%s", read.raw, self.page.diagnosis())
	}
	content, err := base64.StdEncoding.DecodeString(view.File.ContentBase64)
	if err != nil || !bytes.Contains(content, []byte(site6Code)) || !bytes.Contains(content, []byte(words)) {
		t.Errorf("the page shows the letter without its code or words: %q %v", content, err)
	}
	return string(content)
}

// The page finds the letter by its subject, in the mailbox alone and never by fetching all of it.
func (self *site6Sam) requireSearch(ctx context.Context, t testing.TB, tab string, subject string) {
	t.Helper()
	var last *sitePageReply
	// a search goes on until its last page, and one that ends without the letter is asked again
	searchId := ""
	if err := self.page.await(ctx, func() bool {
		if searchId == "" {
			last = self.page.Call(ctx, t, tab, "search", map[string]any{"query": subject})
		} else {
			last = self.page.Call(ctx, t, tab, "searchMore", searchId)
		}
		searchId = ""
		view := struct{ Search *site6Search }{}
		last.into(t, &view)
		if !last.Ok || view.Search == nil {
			return false
		}
		if !view.Search.Done {
			searchId = view.Search.SearchId
		}
		for _, hit := range view.Search.Hits {
			if hit.RepoId != self.mailbox.String() {
				t.Errorf("the page's search found %+v outside the mailbox", hit)
			}
		}
		return slices.ContainsFunc(view.Search.Hits, func(hit *site6SearchHit) bool { return hit.Title == subject })
	}); err != nil {
		t.Errorf("the page does not find the letter by its subject: %v %s\n%s", err, last.raw, self.page.diagnosis())
	}
	status := struct {
		SearchStatus *site6SearchStatus `json:"search_status"`
	}{}
	self.page.Do(ctx, t, tab, "search_status", nil, &status)
	if held := status.SearchStatus; held == nil || held.Policy != sidecar.SearchPolicyNever || held.AllCachedByteCount != 0 {
		t.Errorf("the page's search stands at %+v", held)
	}
	if reply := self.page.Call(ctx, t, tab, "search", map[string]any{"query": subject, "scope": "all"}); reply.Ok || reply.Code != "unsupported" {
		t.Errorf("the page fetches all of the mailbox: %s", reply.raw)
	}
}

// Beyond the mailbox the page has nothing to ask for.
func (self *site6Sam) requireMailboxAlone(ctx context.Context, t testing.TB, tab string) {
	t.Helper()
	for operation, fields := range map[string]map[string]any{
		"config_view":       nil,
		"directory_view":    nil,
		"approvals_pending": nil,
		"record_view":       {"log_id": self.mailbox.String()},
		"drop_states":       {"repo_id": self.mailbox.String()},
		"list":              {"repo_id": sidecar.NewId().String()},
	} {
		if reply := self.page.Request(ctx, t, tab, operation, fields); reply.Ok {
			t.Errorf("the burner answers %s: %.300s", operation, reply.raw)
		}
	}
}

// The credentials of the browser's burners that api still takes.
func (self *site6Sam) usable(ctx context.Context, t testing.TB) []string {
	t.Helper()
	return self.page.usable(ctx, t, self.world.NetworkId())
}

// The page's last word reached the services, which know its device no more.
func (self *site6Sam) requireClosed(ctx context.Context, t testing.TB) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := s5Wait(waitCtx, func() error {
		active, err := worldNetworkActiveClientIds(waitCtx, server.Id(self.world.NetworkId()))
		if err == nil && !maps.Equal(active, self.before) {
			err = fmt.Errorf("the network has %d clients, and had %d before the page", len(active), len(self.before))
		}
		return err
	}); err != nil {
		t.Fatalf("a closed page's device: %v\n%s", err, self.page.diagnosis())
	}
	if left := self.usable(ctx, t); len(left) != 0 {
		t.Errorf("api still takes %d credentials of the closed page", len(left))
	}
}

// The services take out a page that was lost, 35 to 36 minutes after they last heard of it, and the network's log then
// holds neither page as a device that reads anything.
func (self *site6Sam) requireReaped(ctx context.Context, t testing.TB, closed string, lost string) {
	t.Helper()
	active, err := worldNetworkActiveClientIds(ctx, server.Id(self.world.NetworkId()))
	if err != nil {
		t.Fatal(err)
	}
	maps.DeleteFunc(active, func(clientId server.Id, _ bool) bool { return self.before[clientId] })
	if len(active) != 1 {
		t.Fatalf("a lost page left %d devices", len(active))
	}
	network := &WorldTeam{WorldNetwork: &WorldNetwork{T3Network: self.world.Network}}
	for clientId := range active {
		awaitUserCiSilentReap(ctx, t, network, clientId, self.before)
	}
	verifyUserCiReapTick(ctx, t, network, self.world.Owner, self.mailbox, self.id(t, closed), self.id(t, lost))
}

// The key origin showed the page none of its burners' credentials, nor the word that ends one, and the browser kept to
// the origins the page's policy names and kept nothing. Sam closed so many pages himself.
func (self *site6Sam) requireNothingShown(ctx context.Context, t testing.TB, closed int) {
	t.Helper()
	if storage := self.page.Storage(ctx, t); len(storage.Databases) != 0 {
		t.Errorf("the browser keeps %+v", storage.Databases)
	}
	self.stateLock.Lock()
	secrets := slices.Clone(self.beacons)
	self.stateLock.Unlock()
	if len(secrets) != closed || slices.Contains(secrets, "") {
		t.Errorf("%d pages said their last word, not the %d Sam closed", len(secrets), closed)
	}
	page := self.page
	page.stateLock.Lock()
	defer page.stateLock.Unlock()
	for credential := range page.credentials {
		if credential != page.Session {
			secrets = append(secrets, credential)
		}
	}
	for _, message := range page.shown {
		for _, secret := range secrets {
			if secret != "" && bytes.Contains(message, []byte(secret)) {
				t.Errorf("the key origin gave the page a secret of its Worker's: %.300s", message)
			}
		}
	}
	if len(page.refused) != 0 {
		t.Errorf("the browser refused the page: %q", page.refused)
	}
}

// The subject of each letter in the inbox mail receives into.
func site6Subjects(ctx context.Context, mail *sidecar.MailClient) ([]string, error) {
	messages, err := listBwMessages(ctx, mail, sidecar.MailFolderInbox)
	if err != nil {
		return nil, err
	}
	subjects := []string{}
	for _, message := range messages {
		subjects = append(subjects, message.Entry.GetSubject())
	}
	return subjects, nil
}

// Sam's phone shows the category with its address, live, and both letters under it. Answers what it shows of them.
func (self *site6Sam) requirePhone(ctx context.Context, t testing.TB, subjects ...string) string {
	t.Helper()
	mail := self.world.Phone.app.GetMail()
	userRecoveryWait(ctx, t, "the category on Sam's phone", func() (bool, error) {
		shown, err := mail.Book().State()
		if err != nil {
			return false, err
		}
		book := struct {
			Categories []struct {
				Label     string
				State     string
				Addresses []string
			}
		}{}
		if err := json.Unmarshal([]byte(shown), &book); err != nil {
			return false, err
		}
		if len(book.Categories) != 1 || book.Categories[0].Label != self.label || book.Categories[0].State != "live" ||
			!slices.Contains(book.Categories[0].Addresses, self.address) {
			return false, fmt.Errorf("the phone shows %+v, not %s", book.Categories, self.address)
		}
		return true, nil
	})
	messages, listed := map[string]string{}, ""
	userRecoveryWait(ctx, t, "the site's letters on Sam's phone", func() (_ bool, err error) {
		listed, err = mail.Inbox().List(`{"folder":"all","limit":50}`)
		if err != nil {
			return false, err
		}
		page := struct {
			Ok bool `json:"ok"`
			sidecar.MailInboxPage
		}{}
		if err := json.Unmarshal([]byte(listed), &page); err != nil {
			return false, err
		}
		for _, message := range page.Messages {
			if message.Address == self.address && message.BurnerLabel == self.label {
				messages[message.Subject] = message.Id
			}
		}
		for _, subject := range subjects {
			if messages[subject] == "" {
				return false, errors.New("the phone lists " + listed)
			}
		}
		return true, nil
	})
	read, err := mail.Inbox().Read(messages[subjects[len(subjects)-1]])
	if err != nil || !strings.Contains(read, site6Code) {
		t.Errorf("the phone does not show the code: %v %.400s", err, read)
	}
	return listed + "\n" + read
}

// The credentials this browser showed the services as a device of the network that api still takes. The person's own
// session on ur.io is none of them.
func (self *sitePage) usable(ctx context.Context, t testing.TB, networkId sidecar.Id) []string {
	t.Helper()
	usable := []string{}
	for credential := range self.credentials {
		claims := struct {
			NetworkId string `json:"network_id"`
			ClientId  string `json:"client_id"`
		}{}
		parts := strings.Split(credential, ".")
		if len(parts) != 3 {
			continue
		}
		body, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil || json.Unmarshal(body, &claims) != nil || claims.NetworkId != networkId.String() || claims.ClientId == "" {
			continue
		}
		status, _, err := self.world.World.T3().Api().Call(ctx, http.MethodGet, "/sidecar/limits", "Bearer "+credential, nil)
		if err != nil {
			t.Fatal(err)
		}
		if status == http.StatusOK {
			usable = append(usable, credential)
		}
	}
	return usable
}
