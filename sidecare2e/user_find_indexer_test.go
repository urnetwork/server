//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// FIND-2: a phone searches older mail and files through its person's own indexers, two stock `ur` daemons she
// designates at their terminals, then through a team's, and checks what an indexer answers.
//
// The product never rolls an index's old buckets up into its all partition yet, so the case writes that partition
// through the core's test hook, over versions the devices signed. A stock indexer holds no text of the files it serves
// from its index, so what it confirms it confirms by a file's path or a message's subject. userFindTextIndexer is the
// peer that holds the text, honest at first and then not.

package sidecare2e

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userFindAttic = "attic"
	userFindWord  = "orchard"
	// how old the archived file and message are: past every bucket a phone keeps
	userFindOldAge     = 120 * 24 * time.Hour
	userFindWinterPath = "orchard/winter.md"
	userFindOldTitle   = "Orchard rows pruned in winter"
	userFindSpringPath = "orchard/spring.md"
	userFindOldSubject = "Orchard invoice"
	userFindNewSubject = "Farm news"
	userFindGatePath   = "orchard/gate.md"
	// It holds each three letters of the word and not the word, so an index alone takes it for a match.
	userFindDecoyPath = "notes/plant.md"
	userFindDecoyText = "Plant the orch beside the chard bed.\n"
)

// Opens an app that waits for its person before it downloads any older index on a metered link.
func openUserFindMeteredApp(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
	t.Helper()
	app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings, func(settings *sidecar.SidecarSettings) {
		settings.Search.MeteredMoreByteCount = 1
	})
	if err != nil {
		t.Fatalf("open the SDK app: %v", err)
	}
	hearCaseApp(t, app)
	return app
}

// FIND-2 through the indexers Dana designates and a team's.
func runUserFind2(t *testing.T, run *userVariantRun) {
	t.Helper()
	closing := newCaseClose(t, "FIND-2", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserFindSettings()
		settings.Mail = true
		settings.OpenApp = openUserFindMeteredApp
		ctx, world := newUserFindWorld(t, run, settings)
		journey := &userFind2Journey{userFindWorld: world, farm: world.makeRepo(ctx, t, "farm")}
		journey.fillArchive(ctx, t)
		journey.designateIndexers(ctx, t)
		// with chaos, the seed picks the step that the store's outage comes before: the phone then has to find its indexers
		// again, to download from the store that is back, or to join another network
		for index, step := range []func(context.Context, testing.TB){journey.searchOlder, journey.loseIndexers, journey.searchAcme} {
			if index == int(run.Seed%3) {
				world.loseStore(ctx, t, journey.farm, func() {
					// the phone's own index answers with the store away
					typed := searchUserFindRemote(ctx, t, world.phone.app, &sdk.SidecarSearchQuery{
						Text: userFindWord, RepoIds: journey.repoIds(t), Scope: sdk.SidecarSearchScopeLatest,
					})
					if !slices.Equal(typed.names, []string{userFindSpringPath}) {
						t.Fatalf("with its store away the phone shows %s", typed)
					}
				})
			}
			step(ctx, t)
		}
		if run.Variant == userVariantStore {
			// acme is hosted; Dana's own network asks the hosted services nothing
			for _, call := range append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...) {
				if strings.Contains(call.Path, sidecar.EvsKeyId(journey.farm.id)) || strings.Contains(call.Path, sidecar.EvsKeyId(journey.mailboxId)) {
					t.Fatalf("a Community network's search went to the hosted services: %+v", call)
				}
			}
		}
		world.privacy.Check(ctx, t)
		closing.Screens().Says(userVariantPhone, "an opened hit", userFindOldTitle)
		closing.Screens().Says(userFindSamDevice, "an opened hit", userFindOldTitle)
		statements := append(world.statements("farm"), "repo_create(mailcfg) by phone", "repo_create(mailbox) by phone")
		if run.Variant == userVariantStore {
			// her NAS gives search up before it admits the attic
			statements = append(statements, "indexer_set by nas", "sidecar_admit by nas")
		} else {
			statements = append(statements, "sidecar_admit by "+userStore1Owner)
		}
		world.finish(ctx, t, closing, &userFindClose{
			repos: []*userFindRepo{journey.farm}, natives: slices.Collect(maps.Values(journey.indexers)), reached: true,
			others: []*caseNetwork{journey.acme},
			// the laptop and the attic each make themselves an admin of Dana's mailbox on their own time (DESIGN 15.7), which
			// the close takes once from each and nothing here waits for
			statements: append(statements, "indexer_set by laptop", "indexer_set by attic"),
		})
		run.Complete()
	})
}

// The archive, its indexers and what the phone was warned of.
type userFind2Journey struct {
	*userFindWorld
	farm      *userFindRepo
	mailboxId sidecar.Id
	old       *sidecar.EvsFileInfo
	oldText   string
	// the indexers, by their sidecar ids
	indexers map[string]*userVariantNative
	// what the phone's core warned of an indexer, or of a store's head
	alarms userFindAlarms
	// Sam's team, for the close
	acme *caseNetwork
}

// Writes an old file and a recent one through evs, and the index a roll-up of the old one's time would have left.
func writeUserFindArchive(ctx context.Context, t testing.TB, core *sidecar.Sidecar, evs *sidecar.EvsClient, repoId sidecar.Id, oldText string, recentText string) (
	*sidecar.EvsFileInfo, *sidecar.EvsFileInfo,
) {
	t.Helper()
	repo := evs.Repo(repoId)
	write := func(path string, content string) *sidecar.EvsFileInfo {
		t.Helper()
		wrote, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(content), Size: int64(len(content))})
		if err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
		info, err := repo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: path, Version: wrote.PathVersion}, io.Discard)
		if err != nil {
			t.Fatalf("read %s back: %v", path, err)
		}
		return info
	}
	// the old file's own push is indexed by no recent bucket
	evs.SetWritePlanHook(nil)
	old := write(userFindWinterPath, oldText)
	if err := core.BindSearchWrites(evs); err != nil {
		t.Fatal(err)
	}
	recent := write(userFindSpringPath, recentText)
	at := old.Time.Truncate(time.Second).Add(-userFindOldAge)
	if err := sidecar.WriteSearchTestEvsArchive(ctx, repo, nil, sidecar.SearchTestBucketStartDay(at), []*sidecar.SearchTestDocument{
		{Path: userFindWinterPath, Version: old.Version, Title: userFindOldTitle, Text: oldText, Time: at},
	}); err != nil {
		t.Fatalf("write the older index: %v", err)
	}
	return old, recent
}

// Dana's farm notes and her mail, each with something older than her phone keeps the index of.
func (self *userFind2Journey) fillArchive(ctx context.Context, t testing.TB) {
	t.Helper()
	address := makeUserStart1Address(ctx, t, self.Phone.app, "dana")
	to := sdk.NewStringList()
	to.Add(address)
	userVariantResult(ctx, t, "send "+userFindNewSubject, func(callback sdk.SidecarResultCallback) {
		self.Phone.app.GetMail().Send(&sdk.SidecarDraft{From: address, To: to, Subject: userFindNewSubject, Body: "The gate is fixed.\n"}, callback)
	})
	self.mailboxId = awaitUserDecMessage(ctx, t, self.Phone.app, "inbox", userFindNewSubject).RepoId
	self.awaitKey(ctx, t, self.desk.core, self.mailboxId)

	// Dana's phone fetches older indexes only when she asks
	search := self.phone.app.GetSearch()
	mailboxId, err := sdk.IdFromBytes(self.mailboxId.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	for _, repoId := range []*sdk.Id{self.farm.sdkId, mailboxId} {
		userVariantResult(ctx, t, "download older indexes on demand", func(callback sdk.SidecarResultCallback) {
			search.SetPolicy(repoId, sidecar.SearchPolicyOnDemand, callback)
		})
	}

	evs := self.desk.core.EvsClient()
	self.oldText = userFindOldTitle + ", says " + self.privacy.Canary("old note") + ".\n"
	recentText := "Orchard rows planted in spring.\n"
	old, recent := writeUserFindArchive(ctx, t, self.desk.core, evs, self.farm.id, self.oldText, recentText)
	self.old = old
	self.farm.took(userFindDeskName, userFindWinterPath, self.oldText, old.Version)
	self.farm.took(userFindDeskName, userFindSpringPath, recentText, recent.Version)

	// A device that administers the mailbox builds its index once, whole, of the mail there is (DESIGN 15.7, owner decision
	// 169). A mailbox with an older index has had that build, and one that came after the archive would leave it out, whose
	// message the mailbox never took. Another device may be at it, and this one then waits for the index's lock.
	if err := waitUserFind(ctx, t, func() error {
		_, err := sidecar.MailIndexBuildOnce(ctx, &sidecar.MailIndexBuildArgs{Repo: evs.Repo(self.mailboxId)})
		return err
	}); err != nil {
		t.Fatalf("the mailbox's first index: %v", err)
	}
	at := time.Now().UTC().Truncate(time.Second).Add(-userFindOldAge)
	message := "From: Orchard supply <bills@supply.example>\r\nTo: Dana <" + address + ">\r\nSubject: " + userFindOldSubject + "\r\nDate: " + at.Format(time.RFC1123Z) +
		"\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nTwelve crates.\r\n"
	if err := sidecar.WriteSearchTestEvsMailArchive(ctx, evs.Repo(self.mailboxId), sidecar.SearchTestBucketStartDay(at), []*sidecar.SearchTestMailBatch{
		{First: at, Interval: time.Minute, Count: 1, Message: []byte(message)},
	}); err != nil {
		t.Fatalf("write the older mail's index: %v", err)
	}

	userVariantResult(ctx, t, "sync the phone's recent index", func(callback sdk.SidecarResultCallback) { search.RunBackgroundSync(20_000, callback) })
	if err := waitUserFind(ctx, t, func() error {
		for _, repoId := range []*sdk.Id{self.farm.sdkId, mailboxId} {
			if status := search.GetStatus(repoId); status == nil || !status.IndexOn || status.AllCachedByteCount != 0 || status.AllMissingByteCount == 0 {
				return fmt.Errorf("its index of %s shows %+v", repoId, status)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("the phone's recent index beside the older one it left: %v", err)
	}
}

// What ur search status says of an index whose older part a device holds whole.
var userFindAllHeld = regexp.MustCompile(`  all [1-9][0-9]* B cached, 0 B missing  `)

// Dana makes her laptop and a second computer her indexers, each at its own terminal.
func (self *userFind2Journey) designateIndexers(ctx context.Context, t testing.TB) {
	t.Helper()
	if self.Nas != nil {
		// the store keeps its store and gives search up, so that the phone can lose every indexer and still read
		answerUserFind(ctx, t, self.Nas, "indexer", "add", "--services=mail,mirror").Finish()
	}
	t.Cleanup(self.alarms.follow(self.phone.app))
	self.indexers = map[string]*userVariantNative{}
	for _, native := range []*userVariantNative{self.Laptop, self.AddNative(ctx, t, userFindAttic)} {
		enableUserFindMail(ctx, t, native)
		answerUserFind(ctx, t, native, "indexer", "add", "--scope=member", "--services=search").Finish()
		self.indexers[native.Binding.SidecarId.String()] = native
	}
	for id, native := range self.indexers {
		if err := waitUserFind(ctx, t, func() error {
			words, err := native.run(ctx, "indexer", "ls")
			if err != nil {
				return err
			}
			for want := range self.indexers {
				if !strings.Contains(words, want+"  member") {
					return fmt.Errorf("it lists\n%s", words)
				}
			}
			for _, repoId := range []sidecar.Id{self.farm.id, self.mailboxId} {
				words, err := native.run(ctx, "search", "status", "--repo="+repoId.String())
				if err != nil {
					return fmt.Errorf("ur search status: %w", err)
				}
				// the older index whole: some of it held, none of it missing
				if !strings.Contains(words, repoId.String()+"  index on") || !userFindAllHeld.MatchString(words) {
					return fmt.Errorf("its index of %s shows %q", repoId, words)
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("the indexer %s (%s): %v\n%s", native.Name, id, err, native.recentLog())
		}
	}
	search := self.phone.app.GetSearch()
	if err := waitUserFind(ctx, t, func() error {
		listed := search.GetIndexers()
		for index := range listed.Len() {
			indexer := listed.Get(index)
			if indexer.SidecarId == nil || self.indexers[indexer.SidecarId.String()] == nil || !indexer.Own || indexer.Name == "" {
				return fmt.Errorf("it lists %+v", indexer)
			}
		}
		if listed.Len() != len(self.indexers) {
			return fmt.Errorf("it lists %d indexers", listed.Len())
		}
		return nil
	}); err != nil {
		t.Fatalf("the phone's list of indexers: %v", err)
	}
	userVariantResult(ctx, t, "search on her own devices", func(callback sdk.SidecarResultCallback) { search.SetRemote(sdk.SidecarSearchRemoteOwn, callback) })
}

// The alarms an app gave, in their order.
type userFindAlarms struct {
	stateLock sync.Mutex
	events    []string
}

// Keeps each alarm of a search or of a store's head, until the answer is called.
func (self *userFindAlarms) follow(app *sdk.Sidecar) func() {
	subscription := app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
		if event.Kind != string(sidecar.SidecarEventSearchAlarm) && event.Kind != string(sidecar.SidecarEventHeadAlarm) {
			return
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.events = append(self.events, fmt.Sprintf("%s %s%s of %v", event.Kind, event.SearchAlarm, event.HeadAlarm, event.SidecarId))
	}))
	return subscription.Close
}

// The alarms so far.
func (self *userFindAlarms) list() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.events)
}

// What the phone holds of each indexer and what each one logged last, for a failure's message.
func (self *userFind2Journey) indexerWords(ctx context.Context, t testing.TB) string {
	t.Helper()
	words := []string{fmt.Sprintf("the phone warned of %q", self.alarms.list())}
	dispatcher := registerNet6RpcOn(t, ctx, self.phone.core, nil)
	for id, native := range self.indexers {
		if peer, ok := dispatcher.PeerIdentity(native.Binding.ClientId); ok {
			words = append(words, fmt.Sprintf("its session with the %s (%s) has the features %#x", native.Name, id, peer.Features))
		} else {
			words = append(words, fmt.Sprintf("it has no session with the %s (%s)", native.Name, id))
		}
		words = append(words, native.recentLog())
	}
	return strings.Join(words, "\n")
}

// One search on a phone, read to its end or to what it waits for.
type userFindRemote struct {
	names    []string
	hits     map[string]*sdk.SidecarSearchHit
	progress *sdk.SidecarSearchProgress
}

// Reads a search until it ends, and keeps its hits by their names. An app ends a search whose repos moved under it with
// "what was searched changed: search again", and the person does. Any other refusal fails the case.
func searchUserFindRemote(ctx context.Context, t testing.TB, app *sdk.Sidecar, query *sdk.SidecarSearchQuery) *userFindRemote {
	t.Helper()
	search := func() userFindPage {
		pages, handle := startUserFindSearch(ctx, app.GetSearch(), query)
		defer handle.Cancel()
		return awaitUserFindPage(ctx, t, pages, 50)
	}
	page := search()
	for page.progress.Code == sdk.SidecarSearchCodeExpired {
		page = search()
	}
	if page.progress.Code != "" {
		t.Fatalf("the search for %q ended with %+v", query.Text, page.progress)
	}
	self := &userFindRemote{hits: map[string]*sdk.SidecarSearchHit{}, progress: page.progress}
	for index := range page.hits.Len() {
		hit := page.hits.Get(index)
		name := hit.Path
		if strings.HasPrefix(name, "m/") {
			name = hit.Title
		}
		self.names, self.hits[name] = append(self.names, name), hit
	}
	slices.Sort(self.names)
	return self
}

// The words of a search's state, for a failure's message.
func (self *userFindRemote) String() string {
	return fmt.Sprintf("%q with %+v by %+v", self.names, self.progress, self.progress.RemoteBy)
}

// The farm's repo and Dana's mailbox.
func (self *userFind2Journey) repoIds(t testing.TB) *sdk.IdList {
	t.Helper()
	mailboxId, err := sdk.IdFromBytes(self.mailboxId.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	repoIds := sdk.NewIdList()
	repoIds.Add(self.farm.sdkId)
	repoIds.Add(mailboxId)
	return repoIds
}

// A search of all that Dana has, with more of the older index allowed on a metered link or not.
func (self *userFind2Journey) searchMore(ctx context.Context, t testing.TB, allowMetered bool) *userFindRemote {
	t.Helper()
	return searchUserFindRemote(ctx, t, self.phone.app, &sdk.SidecarSearchQuery{
		Text: userFindWord, RepoIds: self.repoIds(t), Scope: sdk.SidecarSearchScopeAll, AllowMetered: allowMetered,
	})
}

// The requests each device made of the searched repos at evs, by device.
func (self *userFind2Journey) evsRequests() map[string]int {
	counts := map[string]int{}
	for _, device := range []string{userVariantPhone, userVariantLaptop, userFindAttic} {
		for _, repoId := range []sidecar.Id{self.farm.id, self.mailboxId} {
			counts[device] += len(self.Ingress.Calls(device, "evs", "/evs/v1/repos/"+sidecar.EvsKeyId(repoId)+"/"))
		}
	}
	return counts
}

// The listings of leases each device made at evs, by device: with the first of them it begins a pass of its own.
func (self *userFind2Journey) evsListings() map[string]int {
	counts := map[string]int{}
	for _, device := range []string{userVariantPhone, userVariantLaptop, userFindAttic} {
		counts[device] = userFindListings(self.Ingress.Calls(device, "evs", userFindListingPath))
	}
	return counts
}

// What an older search shows: the archived file and message beside the recent file.
func (self *userFind2Journey) checkOlder(t testing.TB, what string, found *userFindRemote) {
	t.Helper()
	if want := []string{userFindOldSubject, userFindSpringPath, userFindWinterPath}; !slices.Equal(found.names, want) {
		t.Fatalf("%s shows %s, wanted %q", what, found, want)
	}
}

// Holds a search an indexer answered: every repo served, nothing downloaded, and each older hit naming the device.
func (self *userFind2Journey) checkAnswered(ctx context.Context, t testing.TB, what string, found *userFindRemote) string {
	t.Helper()
	self.checkOlder(t, what, found)
	progress := found.progress
	if progress.Remote != sdk.SidecarSearchRemoteStateAnswered || progress.Waiting != "" || progress.FallbackReason != "" || progress.FetchedByteCount != 0 ||
		progress.RemoteBy == nil || progress.RemoteBy.SidecarId == nil || self.indexers[progress.RemoteBy.SidecarId.String()] == nil {
		t.Fatalf("%s was not answered by an indexer of Dana's: %s\n%s", what, found, self.indexerWords(ctx, t))
	}
	names := []string{}
	listed := self.phone.app.GetSearch().GetIndexers()
	for index := range listed.Len() {
		names = append(names, listed.Get(index).Name)
	}
	for _, name := range []string{userFindWinterPath, userFindOldSubject} {
		if hit := found.hits[name]; !slices.Contains(names, hit.By) || hit.State != sdk.SidecarSearchHitConfirmed || hit.Partition != sdk.SidecarSearchPartitionAll {
			t.Fatalf("%s shows %q as %+v, and the indexers are %q", what, name, hit, names)
		}
	}
	return progress.RemoteBy.SidecarId.String()
}

// Step 1: Dana types, and nothing leaves her phone. She taps Search older mail, and an indexer answers, which reads
// nothing from evs for it (DESIGN 11.14's remote search). Where a device's own pass fell beside the two, Dana does both
// again, since that device's requests do not tell what a search asked for.
func (self *userFind2Journey) searchOlder(ctx context.Context, t testing.TB) {
	t.Helper()
	var found *userFindRemote
	first := ""
	own, asked := &userFindPasses{}, 0
	for again := true; again; {
		// an index's round the archive's own push asked for is no part of typing, nor is the head that a device reads once
		// more some time after it subscribed
		awaitUserFindStill(ctx, t, sidecar.DefaultEvsSettings().SubscribeRereadDelay+userFindStill, func() int {
			total := 0
			for _, counts := range []map[string]int{self.evsRequests(), self.evsListings()} {
				for _, count := range counts {
					total += count
				}
			}
			return total
		})
		// a pass lists before it reads: its listings are counted before the requests here, and after them below
		listed := self.evsListings()
		before := self.evsRequests()
		for length := 3; length <= len(userFindWord); length += 1 {
			typed := searchUserFindRemote(ctx, t, self.phone.app, &sdk.SidecarSearchQuery{
				Text: userFindWord[:length], RepoIds: self.repoIds(t), Scope: sdk.SidecarSearchScopeLatest,
			})
			if !slices.Equal(typed.names, []string{userFindSpringPath}) || typed.progress.Remote != "" || typed.progress.RemoteBy != nil {
				t.Fatalf("typing %q shows %s", userFindWord[:length], typed)
			}
		}
		if now := self.opened.askedOf(); len(now) != asked {
			t.Fatalf("typing asked an indexer about %q", now[asked:])
		}
		typed := self.evsRequests()

		found = self.searchMore(ctx, t, false)
		after := self.evsRequests()
		fell, err := own.between(listed, self.evsListings())
		if err != nil {
			t.Fatalf("Search older mail: %v", err)
		}
		first = self.checkAnswered(ctx, t, "Search older mail", found)
		if count := typed[userVariantPhone] - before[userVariantPhone]; count != 0 && !fell[userVariantPhone] {
			t.Fatalf("typing made %d requests to evs", count)
		}
		for device, count := range after {
			if count != typed[device] && !fell[device] {
				t.Fatalf("a search an indexer answered made %d requests to evs from the %s", count-typed[device], device)
			}
		}
		asked = len(self.opened.askedOf())
		again = len(fell) != 0
	}
	hit := found.hits[userFindWinterPath]
	if hit.Version != int64(self.old.Version) {
		t.Fatalf("the older hit names version %d, not %d", hit.Version, self.old.Version)
	}
	if file := userFindRead(ctx, t, self.phone.app.GetEvs(), hit.RepoId, hit.Path, hit.Version); string(file.Data) != self.oldText {
		t.Fatalf("the phone opened the older file as %q", file.Data)
	} else {
		showUserFind(userVariantPhone, "an opened hit", string(file.Data))
	}

	// the one that answered is killed, and the other answers
	self.indexers[first].Stop()
	second := self.checkAnswered(ctx, t, "a search after the first indexer died", self.searchMore(ctx, t, false))
	if second == first {
		t.Fatalf("the dead %s answered", self.indexers[first].Name)
	}
	self.indexers[second].Stop()
}

// With both indexers dead the phone says so. On a metered link it waits for Dana before it downloads the older index,
// then searches that itself.
func (self *userFind2Journey) loseIndexers(ctx context.Context, t testing.TB) {
	t.Helper()
	search := self.phone.app.GetSearch()
	search.SetConditions(false, true, false)
	dead := []string{sdk.SidecarSearchFallbackOffline, sdk.SidecarSearchFallbackUnreachable}
	waiting := self.searchMore(ctx, t, false)
	if waiting.progress.Remote != sdk.SidecarSearchRemoteStateFallback || !slices.Contains(dead, waiting.progress.FallbackReason) ||
		waiting.progress.Waiting != sidecar.SearchWaitingMetered || waiting.progress.FetchedByteCount != 0 || slices.Contains(waiting.names, userFindWinterPath) {
		t.Fatalf("with no indexer on a metered link the phone shows %s", waiting)
	}
	alone := self.searchMore(ctx, t, true)
	self.checkOlder(t, "a search with no indexer", alone)
	if alone.progress.Remote != sdk.SidecarSearchRemoteStateFallback || !slices.Contains(dead, alone.progress.FallbackReason) || alone.progress.Waiting != "" ||
		alone.progress.FetchedByteCount == 0 || alone.progress.RemoteBy != nil {
		t.Fatalf("with no indexer the phone's own download shows %s", alone)
	}
	for name, hit := range alone.hits {
		// the phone holds the text of the file Dana opened, and a mail's subject alone
		state := sdk.SidecarSearchHitConfirmed
		if name == userFindWinterPath {
			state = sdk.SidecarSearchHitVerified
		}
		if hit.By != "" || hit.State != state {
			t.Fatalf("the phone's own search shows %q as %+v", name, hit)
		}
	}
	search.SetConditions(true, true, false)
}

// Step 2: Dana joins acme on a second phone, whose indexer is its owner's. The app names the owner once and asks nothing
// before she allows it. Her own vault there is never asked about.
func (self *userFind2Journey) searchAcme(ctx context.Context, t testing.TB) {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "acme", 1, nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	settings.OwnerDeviceSettings = func(_ string, settings *sidecar.SidecarSettings) { settings.Search.RemoteServe = true }
	team, err := self.World.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatalf("open acme: %v", err)
	}
	desktop := team.Owner.Devices()[0]
	person, err := self.World.NewPerson(ctx, "sam")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, desktop, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatalf("invite Sam to acme: %v", err)
	}
	received, err := sidecar.ParseMemberInvite(invite.Link, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer received.Erase()
	sam, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatalf("Sam accepts: %v", err)
	}
	if _, err := team.AdmitMember(ctx, desktop, sam); err != nil {
		t.Fatal(err)
	}
	phone := openUserSdkPhoneWithApp(ctx, t, self.Space, strings.TrimPrefix(sam.Root, "Bearer "), openUserFindMeteredApp, sdk.SidecarComponentEvs)
	defer phone.close(t)
	config, _ := admitUserTeam1Phone(ctx, t, team, sam, invite, received, phone)
	self.acme = &caseNetwork{
		network: team.T3Network, client: desktop.Follower().Client(), draws: map[string]int64{sidecar.QuotaMeterEvs: 1}, reached: true,
		deviceNames: map[sidecar.Id]string{
			desktop.Sidecar().Identity().SidecarId: "acme's desktop", phone.app.Core().Identity().SidecarId: userFindSamDevice,
		},
		statements: []string{
			"repo_create(directory) by acme's desktop", "member_admit by acme's desktop", "sidecar_admit by acme's desktop",
			"repo_create by acme's desktop",
			"repo_grant by acme's desktop", "repo_grant by acme's desktop", "indexer_set by acme's desktop",
		},
	}
	// acme's policy names its owner, so its config holds the address the notice shows
	policy := fmt.Appendf(nil, `{"groups": {"group:farm": [%q]}, "grants": []}`, team.Owner.Email)
	subjects := &sidecar.AclWriterSubjects{Members: map[string]sidecar.Id{team.Owner.Email: team.Owner.MemberId}}
	pin, err := saveWorldBase(ctx, team.world.settings.RateLimitWaitTimeout, func(ctx context.Context) (*bridge.AuthPin, error) {
		plan, err := desktop.Sidecar().PlanAclPolicyWithSubjects(ctx, policy, subjects)
		if err != nil {
			return nil, err
		}
		return desktop.Sidecar().SaveAclPolicyWithSubjects(ctx, policy, plan.Digest, sidecar.SidecarActConfirmed, subjects)
	})
	if err != nil {
		t.Fatalf("save acme's policy: %v", err)
	}
	if err := team.Sync(ctx, pin.GetVersion()); err != nil {
		t.Fatal(err)
	}

	// Sam's vault in acme holds the word too, in what he asked an agent: a team's notes go to its directory
	core := phone.app.Core()
	vaultRepoId := openUserFindVault(ctx, t, core, core.EvsClient(), core.ConfigFollower().Client(), sam.MemberId)
	record := prepareUserBotFileRecord(ctx, t, core)
	settleUserFindRecord(ctx, t, record)
	item, err := sidecar.CanonicalJson([]byte(`{"content":"Ask about the orchard lease","role":"user"}`))
	if err != nil {
		t.Fatal(err)
	}
	itemSha256 := sha256.Sum256(item)
	chainSha256 := sha256.Sum256(append(make([]byte, sha256.Size), itemSha256[:]...))
	runId, nodeId := sidecar.NewId(), sidecar.NewId()
	refs, err := record.Writer().Append(&sidecar.RecordDraft{
		Kind: sidecar.RecordKindSessionEntry, Source: sidecar.RecordSourceObserved, RunId: &runId,
		Body: &protocol.SessionEntryBody{
			NodeId: nodeId.Bytes(), Type: uint32(sidecar.SessionNodeMessage), Item: item, ItemSha256: itemSha256[:], ChainSha256: chainSha256[:],
		},
	})
	if err != nil || len(refs) != 1 || refs[0] == nil {
		t.Fatalf("file Sam's question in his vault: %d entries, %v", len(refs), err)
	}
	if refs[0].LogId != vaultRepoId || refs[0].Spooled {
		t.Fatalf("Sam's question is not in his vault %s: %+v", vaultRepoId, *refs[0])
	}
	record.ReleaseRides()
	if err := record.Land(ctx, refs); err != nil {
		t.Fatal(err)
	}

	repo, err := team.CreateRepo(ctx, desktop, protocol.RepoKind_REPO_KIND_GENERAL)
	if err != nil {
		t.Fatalf("make acme's repo: %v", err)
	}
	for _, memberId := range []sidecar.Id{team.Owner.MemberId, sam.MemberId} {
		if _, err := team.Grant(ctx, desktop, repo.RepoId(), memberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
			t.Fatalf("share acme's repo: %v", err)
		}
	}
	evs, err := desktop.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	oldText := userFindOldTitle + ", says " + self.privacy.Canary("acme note") + ".\n"
	old, _ := writeUserFindArchive(ctx, t, desktop.Sidecar(), evs, repo.RepoId(), oldText, "Orchard rows planted in spring.\n")

	stopIndexer := hostUserFindIndexer(ctx, t, sidecar.Id(team.NetworkId), desktop, repo.RepoId(), userFindSpringPath)
	defer stopIndexer()
	designateUserFindIndexer(ctx, t, desktop.Sidecar(), desktop.Follower(), protocol.IndexerScope_INDEXER_SCOPE_NETWORK)
	if err := desktop.Follower().Client().CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := config.WaitFor(ctx, desktop.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatalf("Sam's phone did not follow the designation: %v", err)
	}

	search := phone.app.GetSearch()
	// a phone out on a metered link: an indexer's answer costs it little, and it downloads no index unasked
	search.SetConditions(false, false, false)
	search.SetForeground(true)
	userVariantResult(ctx, t, "search on every indexer", func(callback sdk.SidecarResultCallback) { search.SetRemote(sdk.SidecarSearchRemoteOn, callback) })
	repoId, err := sdk.IdFromBytes(repo.RepoId().Bytes())
	if err != nil {
		t.Fatal(err)
	}
	vaultId, err := sdk.IdFromBytes(vaultRepoId.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	more := func(repoId *sdk.Id) *userFindRemote {
		repoIds := sdk.NewIdList()
		repoIds.Add(repoId)
		return searchUserFindRemote(ctx, t, phone.app, &sdk.SidecarSearchQuery{Text: userFindWord, RepoIds: repoIds, Scope: sdk.SidecarSearchScopeAll})
	}
	userFindRead(ctx, t, phone.app.GetEvs(), repoId, userFindSpringPath, 0)
	asked := len(self.opened.askedOf())
	if err := waitUserFind(ctx, t, func() error {
		status := search.GetStatus(repoId)
		if status == nil || !status.IndexOn || status.AllCachedByteCount != 0 || status.AllMissingByteCount == 0 {
			return fmt.Errorf("its index shows %+v", status)
		}
		return nil
	}); err != nil {
		t.Fatalf("Sam's phone's recent index of acme's repo: %v", err)
	}

	noticed := more(repoId)
	by := noticed.progress.RemoteBy
	if noticed.progress.Remote != sdk.SidecarSearchRemoteStateNotice || by == nil || by.Own || by.Acknowledged || by.MemberId == nil ||
		by.MemberId.String() != team.Owner.MemberId.String() || by.Member != team.Owner.Email || noticed.progress.Waiting != sidecar.SearchWaitingMetered ||
		noticed.progress.FetchedByteCount != 0 || slices.Contains(noticed.names, userFindWinterPath) {
		t.Fatalf("before Sam allowed acme's indexer the phone shows %s, and the owner is %s (%s)", noticed, team.Owner.Email, team.Owner.MemberId)
	}
	if now := self.opened.askedOf(); len(now) != asked {
		t.Fatalf("the phone asked acme's indexer about %q before Sam allowed it", now[asked:])
	}
	userVariantResult(ctx, t, "allow acme's indexer", func(callback sdk.SidecarResultCallback) { search.AcknowledgeIndexer(by.MemberId, true, callback) })
	// allowed once, it is asked from then on with no further notice
	for range 2 {
		found := more(repoId)
		hit := found.hits[userFindWinterPath]
		if found.progress.Remote != sdk.SidecarSearchRemoteStateAnswered || found.progress.RemoteBy == nil || found.progress.RemoteBy.Own ||
			!found.progress.RemoteBy.Acknowledged || found.progress.Waiting != "" || found.progress.FetchedByteCount != 0 ||
			!slices.Equal(found.names, []string{userFindSpringPath, userFindWinterPath}) || hit.By != by.Name || hit.State != sdk.SidecarSearchHitConfirmed || hit.Version != int64(old.Version) {
			t.Fatalf("once Sam allowed acme's indexer the phone shows %s", found)
		}
		if file := userFindRead(ctx, t, phone.app.GetEvs(), repoId, hit.Path, hit.Version); string(file.Data) != oldText {
			t.Fatalf("Sam's phone opened the older file as %q", file.Data)
		} else {
			showUserFind(userFindSamDevice, "an opened hit", string(file.Data))
		}
	}
	allowed := self.opened.askedOf()[asked:]
	if len(allowed) != 2 || slices.ContainsFunc(allowed, func(key string) bool { return key != repo.RepoId().String() }) {
		t.Fatalf("two searches of acme's repo asked its indexer about %q", allowed)
	}
	if private := more(vaultId); private.progress.Remote == sdk.SidecarSearchRemoteStateAnswered || private.progress.RemoteBy != nil {
		t.Fatalf("a search of Sam's vault shows %s", private)
	}
	if slices.Contains(self.opened.askedOf(), vaultRepoId.String()) {
		t.Fatal("Sam's vault was asked of acme's indexer")
	}
}

// The device's person makes it an indexer for search, as `ur indexer add --services=search` files it.
func designateUserFindIndexer(ctx context.Context, t testing.TB, core *sidecar.Sidecar, follower *sidecar.SidecarConfigFollower, scope protocol.IndexerScope) {
	t.Helper()
	if err := core.DesignateIndexer(ctx, scope, []protocol.IndexerService{protocol.IndexerService_INDEXER_SERVICE_SEARCH}, false,
		follower.CurrentConfigKey, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("designate the indexer: %v", err)
	}
}

// Also: an indexer that holds the text of the files answers for it, then lies. Its answers are the case's.
func runUserFind2Lies(t *testing.T, run *userVariantRun) {
	t.Helper()
	closing := newCaseClose(t, "FIND-2", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, world := newUserFindWorld(t, run, DefaultUserFindSettings())
		farm := world.makeRepo(ctx, t, "farm")
		farm.write(ctx, t, userFindGatePath, "The orchard gate sticks, says "+world.privacy.Canary("gate note")+".\n")
		farm.write(ctx, t, userFindDecoyPath, userFindDecoyText)
		farm.awaitWord(ctx, t, world.phone, userFindWord)

		indexer := attachUserFindTextIndexer(ctx, t, world, farm)
		designateUserFindIndexer(ctx, t, world.desk.core, world.desk.core.ConfigFollower(), protocol.IndexerScope_INDEXER_SCOPE_MEMBER)
		alarms := make(chan *sdk.SidecarEvent, 16)
		subscription := world.phone.app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
			if event.Kind == string(sidecar.SidecarEventSearchAlarm) {
				alarms <- event
			}
		}))
		defer subscription.Close()
		search := world.phone.app.GetSearch()
		userVariantResult(ctx, t, "search on her own devices", func(callback sdk.SidecarResultCallback) { search.SetRemote(sdk.SidecarSearchRemoteOwn, callback) })
		repoIds := sdk.NewIdList()
		repoIds.Add(farm.sdkId)
		look := func(scope string, words string) *userFindRemote {
			return searchUserFindRemote(ctx, t, world.phone.app, &sdk.SidecarSearchQuery{Text: words, RepoIds: repoIds, Scope: scope})
		}
		alone := look(sdk.SidecarSearchScopeLatest, userFindWord)
		if !slices.Equal(alone.names, []string{userFindDecoyPath, userFindGatePath}) || alone.hits[userFindDecoyPath].State != sdk.SidecarSearchHitPossible ||
			alone.hits[userFindGatePath].State != sdk.SidecarSearchHitConfirmed {
			t.Fatalf("the phone's own index shows %s: %+v", alone, alone.hits[userFindDecoyPath])
		}
		world.loseStore(ctx, t, farm, func() {
			if away := look(sdk.SidecarSearchScopeLatest, userFindWord); !slices.Equal(away.names, alone.names) {
				t.Fatalf("with its store away the phone shows %s", away)
			}
		})

		// honest: the match is verified by the device that holds its text, and the false one goes
		var found *userFindRemote
		if err := waitUserFind(ctx, t, func() error {
			if found = look(sdk.SidecarSearchScopeAll, userFindWord); found.progress.Remote != sdk.SidecarSearchRemoteStateAnswered {
				return fmt.Errorf("it shows %s", found)
			}
			return nil
		}); err != nil {
			t.Fatalf("the phone's first answer from the desktop: %v", err)
		}
		if hit := found.hits[userFindGatePath]; hit == nil || hit.State != sdk.SidecarSearchHitVerified || hit.By != found.progress.RemoteBy.Name || hit.By == "" || hit.Snippet == "" {
			t.Fatalf("the verified hit is %+v of %s", hit, found)
		}
		if hit := found.hits[userFindDecoyPath]; hit != nil && hit.State != sdk.SidecarSearchHitUnmatched {
			t.Fatalf("the false match still shows as %+v", hit)
		}
		// she opens it: the text holds the word, so nobody is named, now or before the lies below
		if file := userFindRead(ctx, t, world.phone.app.GetEvs(), farm.sdkId, userFindGatePath, 0); string(file.Data) != farm.files[userFindGatePath] {
			t.Fatalf("the match opens as %q", file.Data)
		} else {
			showUserFind(userVariantPhone, "an opened hit", string(file.Data))
		}
		// as many words as a search may have
		look(sdk.SidecarSearchScopeAll, userFindWord+strings.Repeat(" "+userFindWord, 15))
		select {
		case event := <-alarms:
			t.Fatalf("an honest answer raised %+v", event)
		default:
		}
		indexer.checkSizes(t)

		named := func(alarm sidecar.SidecarSearchAlarm) {
			t.Helper()
			select {
			case event := <-alarms:
				if event.SearchAlarm != string(alarm) || event.SidecarId == nil || event.RepoId == nil ||
					event.SidecarId.String() != world.desk.core.Identity().SidecarId.String() || event.RepoId.String() != farm.id.String() {
					t.Fatalf("for %s the phone named %+v", alarm, event)
				}
			case <-ctx.Done():
				t.Fatalf("the phone did not name the indexer for %s", alarm)
			}
		}

		// a lie: the match is left out of an answer that says every file was checked
		indexer.lie(userFindLieHide)
		kept := look(sdk.SidecarSearchScopeAll, userFindWord)
		if hit := kept.hits[userFindGatePath]; hit == nil || hit.State != sdk.SidecarSearchHitVerified || hit.By != "" {
			t.Fatalf("the hit the indexer hid is %+v of %s", hit, kept)
		}
		named(sidecar.SidecarSearchAlarmOmission)

		// another: it says it read the word in a file that does not hold it. The list has only its word for that, until she
		// opens the file: her phone reads it as any other, and holds the text against what the indexer said
		indexer.lie(userFindLieInvent)
		told := look(sdk.SidecarSearchScopeAll, userFindWord)
		invented := told.hits[userFindDecoyPath]
		if invented == nil || invented.State != sdk.SidecarSearchHitVerified || invented.By == "" {
			t.Fatalf("the match the indexer invented is %+v of %s", invented, told)
		}
		if file := userFindRead(ctx, t, world.phone.app.GetEvs(), farm.sdkId, userFindDecoyPath, invented.Version); string(file.Data) != userFindDecoyText {
			t.Fatalf("the invented match opens as %q", file.Data)
		}
		named(sidecar.SidecarSearchAlarmMismatch)
		indexer.checkSizes(t)
		world.privacy.Check(ctx, t)
		closing.Screens().Says(userVariantPhone, "an opened hit", "The orchard gate sticks")
		// the two lies, each named once
		if err := closing.Surprises().Expect("the indexer hides a match and then invents one", sidecartest.CaseSurpriseAlarm, "^search_alarm (omission|mismatch)\\b", 2, 2); err != nil {
			t.Fatal(err)
		}
		world.finish(ctx, t, closing, &userFindClose{
			repos: []*userFindRepo{farm}, reached: true, statements: append(world.statements("farm"), "indexer_set by "+userFindDeskName),
		})
		run.Complete()
	})
}

// A device of Dana's that answers searches of one repo from the files' own text. It finds a word where a file's text
// holds it.
type userFindTextIndexer struct {
	repo  *userFindRepo
	phone *sidecar.Sidecar
	// the files as the devices signed them
	infos map[string]*sidecar.EvsFileInfo
	keys  map[string][]byte
	ready chan struct{}
	once  sync.Once

	stateLock sync.Mutex
	// what its answers get wrong: nothing, userFindLieHide or userFindLieInvent
	lying string
	// the bytes of each request, and of each answer
	requests []int
	replies  []int
	failures []string
}

// Puts an indexer that holds the files' text in the place of a stock one, with the versions and keys it answers by.
func attachUserFindTextIndexer(ctx context.Context, t testing.TB, world *userFindWorld, farm *userFindRepo) *userFindTextIndexer {
	t.Helper()
	self := &userFindTextIndexer{repo: farm, phone: world.phone.core, infos: map[string]*sidecar.EvsFileInfo{}, keys: map[string][]byte{}, ready: make(chan struct{})}
	repo := world.desk.core.EvsClient().Repo(farm.id)
	for path := range farm.files {
		info, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path}, io.Discard)
		if err != nil {
			t.Fatalf("read %s on the desktop: %v", path, err)
		}
		key, err := sidecar.SearchTestEvsDocKey(ctx, repo, info.RefId, path)
		if err != nil {
			t.Fatal(err)
		}
		self.infos[path], self.keys[path] = info, key[:]
	}
	remove, err := world.desk.core.AddComponent(self)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remove)
	select {
	case <-self.ready:
	case <-ctx.Done():
		t.Fatalf("the desktop did not take the search service: %v", ctx.Err())
	}
	return self
}

func (self *userFindTextIndexer) Name() string { return "find-2-text-indexer" }
func (self *userFindTextIndexer) Close()       {}

// Serves searches from here on, and says that it does.
func (self *userFindTextIndexer) Attach(env *sidecar.SidecarEnv) error {
	if _, err := env.Subprotocol.Handle(protocol.MessageType_SEARCH, self.answer, nil); err != nil {
		return err
	}
	if err := env.Subprotocol.SetFeatures(sidecar.SubprotocolFeatureServesSearch, nil); err != nil {
		return err
	}
	self.once.Do(func() { close(self.ready) })
	return nil
}

// What a lying indexer does: it leaves every match out of its answers, or calls every file a match.
const (
	userFindLieHide   = "hide"
	userFindLieInvent = "invent"
)

// Answers with lie from now on.
func (self *userFindTextIndexer) lie(lie string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.lying = lie
}

// Answers one request, and keeps why it couldn't.
func (self *userFindTextIndexer) answer(_ context.Context, message *sidecar.SubprotocolRequest) ([]byte, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	reply, err := self.answerWithLock(message)
	if err != nil {
		self.failures = append(self.failures, err.Error())
		return nil, err
	}
	self.replies = append(self.replies, len(reply))
	return reply, nil
}

// The honest answer, or the lie the case has asked for. The caller holds stateLock.
func (self *userFindTextIndexer) answerWithLock(message *sidecar.SubprotocolRequest) ([]byte, error) {
	wire := sidecar.DefaultSearchWireSettings()
	self.requests = append(self.requests, len(message.Body))
	request := &protocol.SearchRequest{}
	if err := proto.Unmarshal(message.Body, request); err != nil {
		return nil, err
	}
	if len(request.Repos) != 1 || string(request.Repos[0].GetRepoId()) != string(self.repo.id.Bytes()) {
		return nil, fmt.Errorf("a request for %d repos", len(request.Repos))
	}
	refId := self.infos[userFindGatePath].RefId
	pin, found, err := self.phone.EvsClient().Pins().Pin(self.repo.id, refId)
	if err != nil || !found {
		return nil, fmt.Errorf("the phone has no pin of the repo: %w", err)
	}
	reply := &protocol.SearchReply{
		SearchVersion: request.SearchVersion, SearchId: request.SearchId, Page: request.Page,
		Status: uint32(protocol.SearchStatus_SEARCH_OK), Complete: true, Phase: 3,
		Coverage: []*protocol.SearchCoverage{{
			RepoId: self.repo.id.Bytes(), RefId: refId.Bytes(), Served: uint32(protocol.SearchServed_SERVED_TEXT),
			RefVersion: pin.Version, Chain: pin.Chain[:], RefTimeMs: time.Now().UnixMilli(),
		}},
	}
	for path, content := range self.repo.files {
		info := self.infos[path]
		matches := !slices.ContainsFunc(strings.Fields(request.Query), func(word string) bool {
			return !strings.Contains(strings.ToLower(content), strings.ToLower(word))
		})
		if self.lying == userFindLieHide || !matches && self.lying != userFindLieInvent {
			continue
		}
		reply.Hits = append(reply.Hits, &protocol.SearchHit{
			RepoId: self.repo.id.Bytes(), RefId: refId.Bytes(), DocKey: self.keys[path], Version: info.Version, TimeMs: info.Time.UnixMilli(),
			DocKind: 1, Locator: path, State: uint32(sidecar.SearchVerified), Partition: 1, Trust: 1, Signer: info.SignerSidecarId.Bytes(),
			Snippet: strings.TrimSpace(content), Line: 1,
		})
	}
	reply.Pad = make([]byte, wire.StepByteCount-proto.Size(reply)-4)
	reply.Pad = make([]byte, len(reply.Pad)+wire.StepByteCount-proto.Size(reply))
	return proto.MarshalOptions{Deterministic: true}.Marshal(reply)
}

// Every request and every answer has its kind's one size, however long the search is.
func (self *userFindTextIndexer) checkSizes(t testing.TB) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	wire := sidecar.DefaultSearchWireSettings()
	if len(self.failures) != 0 {
		t.Fatalf("the desktop refused %q", self.failures)
	}
	if len(self.requests) < 2 || slices.ContainsFunc(self.requests, func(size int) bool { return size != wire.RequestByteCount }) ||
		slices.ContainsFunc(self.replies, func(size int) bool { return size != wire.StepByteCount }) {
		t.Fatalf("the requests have %v bytes, wanted %d, and the answers %v, wanted %d", self.requests, wire.RequestByteCount, self.replies, wire.StepByteCount)
	}
}
