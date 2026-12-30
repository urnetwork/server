//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// NOTICE-14 (QD-1718, QD-1721): a search keeps its cursor through a sync that changes nothing, loses it to an erasure or
// a lost read, and waits once, in all, for the syncs of what it reads.
//
// Two of QD-1721's three delays happen on real services: the directory's policy as the search opens, and the check of
// the laptop's hits against the same log. The third, a vault's built index, does not: the index of a record log rides a
// push of its own (sidecar's IndexCompanion), which no device makes yet, so every vault is scanned.

package sidecare2e

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A device's clock that runs with real time but where the case holds it still.
type notice14Clock struct {
	*sidecartest.FakeClock

	stateLock sync.Mutex
	halt      func()
}

// A clock that runs until it is held, which the test's end does.
func newNotice14Clock(t testing.TB) *notice14Clock {
	self := &notice14Clock{FakeClock: sidecartest.NewFakeClock(time.Now())}
	self.run()
	t.Cleanup(self.hold)
	return self
}

// Follows real time from now until hold.
func (self *notice14Clock) run() {
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case at := <-ticker.C:
				self.AdvanceTo(at)
			}
		}
	}()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.halt = func() {
		cancel()
		<-stopped
	}
}

// Stands still from now, but for what the case advances it. Safe to call again.
func (self *notice14Clock) hold() {
	halt := func() func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		halt := self.halt
		self.halt = nil
		return halt
	}()
	if halt != nil {
		halt()
	}
}

// Waits until something on the clock waits for exactly at.
func (self *notice14Clock) awaitTimer(ctx context.Context, t testing.TB, at time.Time) {
	t.Helper()
	for {
		pending, added := self.WatchTimers()
		if slices.ContainsFunc(pending, at.Equal) {
			return
		}
		select {
		case <-added:
		case <-ctx.Done():
			t.Fatalf("no wait ends at %s, %s from the clock's now: %v", at, at.Sub(self.Now()), ctx.Err())
		}
	}
}

// One sync of a device's record, held before it reads anything, with the log marked as being read.
type notice14Sync struct {
	barriers *sidecartest.BarrierDriver
	site     string
	run      *sidecartest.ActorRun
	released bool
}

// The barrier at name for logId.
func notice14Site(name string, logId sidecar.Id) string {
	return sidecartest.BarrierSite(name, fmt.Sprintf("%x", logId.Bytes()))
}

// Starts a sync of logId by reader, and holds it. who names it apart from any other sync the case holds. The caller
// releases it before its world closes. A device's own sync of the log can come to the barrier first, which no actor's
// name tells apart, so the log is held only once this reader holds it for a sync.
func holdNotice14Sync(ctx context.Context, t testing.TB, world *World, who string, reader *sidecar.RecordReader, logId sidecar.Id) *notice14Sync {
	t.Helper()
	net := world.T3().Net()
	barriers, site := net.Barriers(), notice14Site("record.sync.before", logId)
	var held error
	for attempt := range 10 {
		actor := net.Actors().Actor(ctx, fmt.Sprintf("notice-14 %s %d", who, attempt))
		if err := barriers.Arm(site, actor.Name(), 0); err != nil {
			t.Fatal(err)
		}
		self := &notice14Sync{barriers: barriers, site: sidecartest.ActorBarrierSite(actor.Name(), site)}
		self.run = barriers.Start(actor, func() error { return reader.Sync(actor.Context(), logId) })
		held = barriers.AwaitHeldOrEnded(ctx, site, actor.Name(), self.run)
		if held == nil && reader.SyncingForTest(logId) {
			return self
		}
		self.finish(ctx, t)
	}
	t.Fatalf("hold the %s's sync: %v", who, held)
	return nil
}

// Lets the sync go on. Safe to call again.
func (self *notice14Sync) release() {
	if !self.released {
		self.released = true
		_ = self.barriers.Release(self.site)
	}
}

// Lets the sync go on and waits for its end.
func (self *notice14Sync) finish(ctx context.Context, t testing.TB) {
	t.Helper()
	self.release()
	select {
	case <-self.run.Ended():
		if err := self.run.Err(); err != nil {
			t.Fatalf("the held sync: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("the held sync did not end: %v", ctx.Err())
	}
}

// Dana's phone, whose app pages through her vault.
type notice14Phone struct {
	world   *World
	closing *caseClose
	app     *sdk.Sidecar
	reader  *sidecar.RecordReader
	vaultId sidecar.Id
	query   string
}

// The query over repoIds, a page of size hits.
func (self *notice14Phone) ask(t testing.TB, size int32, repoIds ...sidecar.Id) *sdk.SidecarSearchQuery {
	t.Helper()
	repos := sdk.NewIdList()
	for _, repoId := range repoIds {
		id, err := sdk.IdFromBytes(repoId.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		repos.Add(id)
	}
	return &sdk.SidecarSearchQuery{Text: self.query, RepoIds: repos, PageSize: size, Remote: sdk.SidecarSearchRemoteOff}
}

// What a page shows: each hit's title, or its path where it has none.
func (self *notice14Phone) shown(page userFindPage) []string {
	titles := []string{}
	for index := range page.hits.Len() {
		hit := page.hits.Get(index)
		title := hit.Title
		if title == "" {
			title = hit.Path
		}
		self.closing.Screens().Showed("phone", "search", title)
		titles = append(titles, title)
	}
	return titles
}

// All the search finds in repoIds, in one page.
func (self *notice14Phone) whole(ctx context.Context, t testing.TB, repoIds ...sidecar.Id) []string {
	t.Helper()
	page, _, handle := awaitUserFindVaultPage(ctx, t, self.app.GetSearch(), self.ask(t, 50, repoIds...))
	defer handle.Cancel()
	if !page.done {
		t.Fatalf("a search of everything stopped short: %+v", page.progress)
	}
	return self.shown(page)
}

// Pages through the vault one run at a time while a sync that finds nothing new is held: the second page comes while it
// waits, a search that starts beside it answers whole once it ends, and the last page follows.
func (self *notice14Phone) pagePastAQuietSync(ctx context.Context, t testing.TB, titles []string) {
	t.Helper()
	inOrder := self.whole(ctx, t, self.vaultId)
	if !slices.Equal(slices.Sorted(slices.Values(inOrder)), slices.Sorted(slices.Values(titles))) {
		t.Fatalf("the vault's search shows %q, want %q", inOrder, titles)
	}
	search := self.app.GetSearch()
	first, pages, handle := awaitUserFindVaultPage(ctx, t, search, self.ask(t, 1, self.vaultId))
	defer handle.Cancel()
	paged := self.shown(first)
	if first.done || len(paged) != 1 {
		t.Fatalf("the first page shows %q, done %t", paged, first.done)
	}
	quiet := holdNotice14Sync(ctx, t, self.world, "phone", self.reader, self.vaultId)
	defer quiet.release()
	handle.More(1)
	second := awaitUserFindPage(ctx, t, pages, 1)
	if second.done || second.progress.Code != "" || second.hits.Len() != 1 {
		t.Fatalf("while the sync is held the next page has %d hits, done %t: %+v", second.hits.Len(), second.done, second.progress)
	}
	paged = append(paged, self.shown(second)...)

	barriers, wait := self.world.T3().Net().Barriers(), notice14Site("record.view.wait", self.vaultId)
	if err := barriers.Arm(wait, "", 0); err != nil {
		t.Fatal(err)
	}
	besidePages, besideHandle := startUserFindSearch(ctx, search, self.ask(t, 50, self.vaultId))
	defer besideHandle.Cancel()
	waiting, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := barriers.AwaitHeld(waiting, wait, ""); err != nil {
		t.Fatalf("a search beside the held sync did not wait for it: %v", err)
	}
	if err := barriers.Release(wait); err != nil {
		t.Fatal(err)
	}
	quiet.finish(ctx, t)
	if beside := awaitUserFindPage(ctx, t, besidePages, 50); !beside.done || beside.progress.Code != "" || !slices.Equal(self.shown(beside), inOrder) {
		t.Errorf("the search that waited for the sync shows %q, done %t, want %q: %+v", self.shown(beside), beside.done, inOrder, beside.progress)
	}
	for range len(titles) {
		handle.More(1)
		page := awaitUserFindPage(ctx, t, pages, 1)
		if page.progress.Code != "" {
			t.Fatalf("the cursor ended after a sync that changed nothing: %+v", page.progress)
		}
		paged = append(paged, self.shown(page)...)
		if page.done {
			break
		}
	}
	if !slices.Equal(paged, inOrder) {
		t.Errorf("the pages show %q, want each of %q once, in that order", paged, inOrder)
	}
}

// Opens the first of several pages of repoIds, lets change happen, and asks for the next: the cursor has ended, and the
// page says so and holds nothing.
func (self *notice14Phone) cursorEndsAt(ctx context.Context, t testing.TB, what string, change func(), repoIds ...sidecar.Id) {
	t.Helper()
	first, pages, handle := awaitUserFindVaultPage(ctx, t, self.app.GetSearch(), self.ask(t, 1, repoIds...))
	defer handle.Cancel()
	if first.done || len(self.shown(first)) != 1 {
		t.Fatalf("before %s the first page has %d hits, done %t", what, first.hits.Len(), first.done)
	}
	change()
	handle.More(1)
	next := awaitUserFindPage(ctx, t, pages, 1)
	if !next.done || next.hits.Len() != 0 || next.progress.Code != sdk.SidecarSearchCodeExpired || next.progress.Message == "" {
		t.Errorf("after %s the next page has %d hits, done %t: %+v", what, next.hits.Len(), next.done, next.progress)
	}
	self.closing.Screens().Showed("phone", "ended search", next.progress.Message)
	self.closing.Screens().Says("phone", "ended search", "what was searched changed", "search again")
}

// Dana's tablet, which searches her whole network and asks her laptop too, on a clock the case holds.
type notice14Tablet struct {
	world       *World
	closing     *caseClose
	device      *sidecart3.T3Device
	reader      *sidecar.RecordReader
	clock       *notice14Clock
	query       string
	vaultId     sidecar.Id
	directoryId sidecar.Id
	laptopId    sidecar.Id
	// §16.10's one wait of a search for the syncs it starts beside.
	budget time.Duration
}

// A search as it opened.
type notice14Opened struct {
	// the device it was asked on
	on     string
	stream *sidecar.SearchStream
	err    error
}

// All a search answered.
type notice14Answer struct {
	hits     []sidecar.SearchHit
	progress sidecar.SearchProgress
	err      error
}

// Starts a search of the network and its other devices.
func (self *notice14Tablet) search(ctx context.Context) <-chan *notice14Opened {
	return self.searchOn(ctx, self.device, "")
}

// Starts a search of the network on device, which asks no other device where remote is off.
func (self *notice14Tablet) searchOn(ctx context.Context, device *sidecart3.T3Device, remote string) <-chan *notice14Opened {
	opened, on := make(chan *notice14Opened, 1), "tablet"
	if device != self.device {
		on = "laptop"
	}
	go func() {
		stream, err := device.Sidecar().Search(ctx, &sidecar.SearchRequest{Text: self.query, Scope: sidecar.SearchAll, Remote: remote})
		opened <- &notice14Opened{on: on, stream: stream, err: err}
	}()
	return opened
}

// Pages through what opened gives, to its end.
func (self *notice14Tablet) read(ctx context.Context, opened *notice14Opened) <-chan *notice14Answer {
	answered := make(chan *notice14Answer, 1)
	go func() {
		defer opened.stream.Close()
		answer := &notice14Answer{}
		for done := false; !done && answer.err == nil && ctx.Err() == nil; {
			var hits []sidecar.SearchHit
			hits, answer.progress, done, answer.err = opened.stream.Next()
			answer.hits = append(answer.hits, hits...)
			for _, hit := range hits {
				for _, field := range hit.Fields {
					self.closing.Screens().Showed(opened.on, "search", field.Text)
				}
			}
		}
		answered <- answer
	}()
	return answered
}

// What came on answered, within limit of real time.
func awaitNotice14[T any](ctx context.Context, t testing.TB, what string, answered <-chan T) T {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	select {
	case answer := <-answered:
		return answer
	case <-ctx.Done():
		t.Fatalf("%s: %v", what, ctx.Err())
		panic("t.Fatalf returned")
	}
}

// Watches for a search that finds the directory being read and waits for it.
func (self *notice14Tablet) watchWait(t testing.TB) {
	t.Helper()
	if err := self.world.T3().Net().Barriers().Arm(notice14Site("record.view.wait", self.directoryId), "", 0); err != nil {
		t.Fatal(err)
	}
}

// Lets a search still held at its wait for the directory go on, for a case that stops early.
func (self *notice14Tablet) letGo() {
	barriers := self.world.T3().Net().Barriers()
	if site := notice14Site("record.view.wait", self.directoryId); slices.Contains(barriers.HeldSites(), site) {
		_ = barriers.Release(site)
	}
}

// Lets the search that watchWait watched for go on into its wait, once it comes to it.
func (self *notice14Tablet) awaitWait(ctx context.Context, t testing.TB) {
	t.Helper()
	barriers, site := self.world.T3().Net().Barriers(), notice14Site("record.view.wait", self.directoryId)
	awaitPassiveVaultT3(t, ctx, "the search's wait for the directory", func(context.Context) (bool, error) {
		return slices.Contains(barriers.HeldSites(), site), nil
	})
	if err := barriers.Release(site); err != nil {
		t.Fatal(err)
	}
}

// Checks an answer that left nothing out: every run, the folder's card from a directory read whole, and the laptop's
// answer for it.
func (self *notice14Tablet) checkWhole(t testing.TB, when string, answer *notice14Answer, runCount int) {
	t.Helper()
	if problem := self.gap(answer, runCount); problem != "" {
		t.Errorf("%s: %s", when, problem)
	}
}

// What keeps an answer from holding all of the directory, "" for nothing.
func (self *notice14Tablet) directoryGap(answer *notice14Answer) string {
	if answer.err != nil {
		return "the search failed: " + answer.err.Error()
	}
	progress := answer.progress
	if !slices.ContainsFunc(progress.Coverage, func(row sidecar.SearchRepoCoverage) bool {
		return row.RepoId == self.directoryId && row.State == "searched"
	}) || slices.ContainsFunc(progress.Excluded, func(row sidecar.SearchExclusion) bool { return row.RepoId == self.directoryId }) {
		return fmt.Sprintf("the directory was not searched whole: coverage %+v, excluded %+v", progress.Coverage, progress.Excluded)
	}
	return ""
}

// What keeps an answer from being whole, "" for nothing.
func (self *notice14Tablet) gap(answer *notice14Answer, runCount int) string {
	if answer.err != nil {
		return "the search failed: " + answer.err.Error()
	}
	counts := map[sidecar.Id]int{}
	for _, hit := range answer.hits {
		counts[hit.Repo] += 1
	}
	progress := answer.progress
	described := fmt.Sprintf("%d hits; coverage %+v, excluded %+v, remote %s by %v, fallback %q",
		len(answer.hits), progress.Coverage, progress.Excluded, progress.Remote, progress.RemoteBy, progress.FallbackReason)
	if counts[self.vaultId] != runCount || counts[self.directoryId] != 1 || len(answer.hits) != runCount+1 {
		return fmt.Sprintf("%d runs and %d cards of %s", counts[self.vaultId], counts[self.directoryId], described)
	}
	if problem := self.directoryGap(answer); problem != "" {
		return problem
	}
	// the laptop has no index of the vault to answer from, so its answer is for the directory alone
	if progress.Remote != sidecar.SearchRemoteStatePartial || progress.RemoteBy == nil || *progress.RemoteBy != self.laptopId {
		return "the laptop did not answer for the directory: " + described
	}
	return ""
}

// Delays the directory as the search opens and again as the laptop's hits are checked, for no longer in all than one
// wait allows: the search answers whole.
func (self *notice14Tablet) finishWithinTheWait(ctx context.Context, t testing.TB, runCount int) {
	t.Helper()
	left := self.budget
	var held *notice14Sync
	hold := func(who string) {
		t.Helper()
		held = holdNotice14Sync(ctx, t, self.world, who, self.reader, self.directoryId)
		self.watchWait(t)
	}
	defer func() {
		if held != nil {
			held.release()
		}
		self.letGo()
	}()
	pass := func(share int) {
		t.Helper()
		self.awaitWait(ctx, t)
		// each wait may take what the ones before it left, and no more
		self.clock.awaitTimer(ctx, t, self.clock.Now().Add(left))
		took := self.budget * time.Duration(share) / 100
		self.clock.Advance(took)
		left -= took
		held.finish(ctx, t)
	}
	hold("tablet's directory")
	opened := self.search(ctx)
	pass(50)
	search := awaitNotice14(ctx, t, "the search after the directory's sync", opened)
	if search.err != nil {
		t.Fatalf("the search after the directory's sync: %v", search.err)
	}
	// the laptop's answer comes while the directory is read once more
	hold("tablet's directory again")
	answered := self.read(ctx, search)
	pass(40)
	self.checkWhole(t, "two delays within one wait", awaitNotice14(ctx, t, "the answer after two delays", answered), runCount)
}

// Delays the directory for longer than one wait, from before the search opens to after its answer: the opening uses the
// wait up, the check of the laptop's hits waits no more, and the answer names the directory as left out.
func (self *notice14Tablet) exceedTheWait(ctx context.Context, t testing.TB, runCount int) {
	t.Helper()
	// What the last sync read whole stands while the next one runs, so no sync alone leaves a gap. A sync cut short in its
	// read does: the directory isn't read whole until another sync ends.
	cutCtx, cut := context.WithCancel(ctx)
	defer cut()
	broken := holdNotice14Sync(cutCtx, t, self.world, "tablet's directory, cut short", self.reader, self.directoryId)
	cut()
	broken.release()
	select {
	case <-broken.run.Ended():
		if broken.run.Err() == nil {
			t.Fatal("the sync of the directory that was cut short read it all")
		}
	case <-ctx.Done():
		t.Fatalf("the sync that was cut short did not end: %v", ctx.Err())
	}
	held := holdNotice14Sync(ctx, t, self.world, "tablet's directory", self.reader, self.directoryId)
	defer held.release()
	defer self.letGo()
	self.watchWait(t)
	opened := self.search(ctx)
	self.awaitWait(ctx, t)
	started := self.clock.Now()
	self.clock.awaitTimer(ctx, t, started.Add(self.budget))
	self.clock.Advance(self.budget)
	search := awaitNotice14(ctx, t, "the search past its one wait, with the clock still", opened)
	if search.err != nil {
		t.Fatalf("the search past its one wait: %v", search.err)
	}
	// the clock stands still from here, so a second wait would never end
	self.watchWait(t)
	answered := self.read(ctx, search)
	self.awaitWait(ctx, t)
	answer := awaitNotice14(ctx, t, "the answer past the one wait, with the clock still", answered)
	if took := self.clock.Now().Sub(started); took != self.budget {
		t.Errorf("the search took %s of the tablet's time, want one wait of %s", took, self.budget)
	}
	if answer.err != nil {
		t.Errorf("the search past its one wait: %v", answer.err)
	}
	if !slices.ContainsFunc(answer.progress.Excluded, func(row sidecar.SearchExclusion) bool {
		return row.RepoId == self.directoryId && row.Reason == sidecar.SearchExcludedUnbuilt
	}) {
		t.Errorf("the search does not say that it left out the directory: excluded %+v", answer.progress.Excluded)
	}
	// the laptop's own hits stay unshown too: this device cannot check them against a log it has not read whole
	runs := 0
	for _, hit := range answer.hits {
		if hit.Repo == self.directoryId {
			t.Errorf("the search shows %s of the directory, which it could not check", hit.Path)
		}
		if hit.Repo == self.vaultId {
			runs++
		}
	}
	if runs != runCount {
		t.Errorf("past its one wait the search shows %d runs of the vault, want %d", runs, runCount)
	}
	if self.gap(answer, runCount) == "" {
		t.Error("the search called itself whole past its one wait")
	}
	held.finish(ctx, t)
	after := awaitNotice14(ctx, t, "the search once the sync had ended", self.search(ctx))
	if after.err != nil {
		t.Fatalf("the search once the sync had ended: %v", after.err)
	}
	self.checkWhole(t, "once the sync had ended", awaitNotice14(ctx, t, "the answer once the sync had ended", self.read(ctx, after)), runCount)
}

// What Dana's devices signed for her vault, and the laptop's admission of phoneId among it, as the log has them. Her
// tablet makes the vault as it stands and the laptop as the case asks for one: of two that file one at once, the earlier
// stands, and the other's maker takes its own away again (DESIGN 11.12).
func notice14VaultSigned(ctx context.Context, t testing.TB, client *sidecar.ConfigClient, deviceNames map[sidecar.Id]string, phoneId sidecar.Id) []string {
	t.Helper()
	if err := client.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	state, err := client.State().Acl()
	if err != nil {
		t.Fatal(err)
	}
	phone := client.State().SidecarRow(phoneId)
	if phone == nil {
		t.Fatal("the log admits no phone")
	}
	signed := map[uint64]string{phone.GetAdmittedAt(): "sidecar_admit by laptop"}
	sign := func(at uint64, statement string, signer []byte) string {
		signerId, err := sidecar.IdFromBytes(signer)
		if err != nil {
			t.Fatal(err)
		}
		name := deviceNames[signerId]
		if name == "" {
			t.Fatalf("the log's %s at %d is signed by %s, none of Dana's devices", statement, at, signerId)
		}
		signed[at] = statement + " by " + name
		return name
	}
	standing, made := 0, map[string]int{}
	for _, repoId := range state.RepoIds() {
		repo := state.Repo(repoId)
		if repo.GetKind() != protocol.RepoKind_REPO_KIND_VAULT {
			continue
		}
		// the repo's first admin row is of the statement that made it, and its signer the maker
		first := slices.MinFunc(repo.GetAdmins(), func(a, b *protocol.AclRepoAdminRow) int { return cmp.Compare(a.GetAt(), b.GetAt()) })
		maker := sign(first.GetAt(), "repo_create(vault)", first.GetSigner())
		if made[maker] += 1; 1 < made[maker] {
			t.Errorf("Dana's %s made %d vaults", maker, made[maker])
		}
		if deletion := repo.GetDeletion(); deletion != nil {
			// a device takes away its own alone, where another device's stood before it (DESIGN 11.12)
			if deleter := sign(deletion.GetDeletedAt(), "repo_delete", deletion.GetSigner()); deleter != maker {
				t.Errorf("Dana's %s deleted the vault that her %s made", deleter, maker)
			}
		} else {
			standing += 1
		}
	}
	if standing != 1 {
		t.Errorf("Dana has %d vaults", standing)
	}
	statements := []string{}
	for _, at := range slices.Sorted(maps.Keys(signed)) {
		statements = append(statements, signed[at])
	}
	return statements
}

// Enrolls a second device of Dana's with settings, and admits it from the laptop once it follows her network by itself.
func joinNotice14Tablet(ctx context.Context, t testing.TB, team *WorldTeam, laptop *sidecart3.T3Device,
	settings func(name string, settings *sidecar.SidecarSettings)) (*sidecart3.T3Device, *sidecar.MemberReplica) {
	t.Helper()
	devices, err := team.WorldNetwork.AddSidecars(ctx, 1, settings)
	if err != nil {
		t.Fatalf("enroll the tablet: %v", err)
	}
	anchor, err := laptop.Sidecar().Anchor()
	if err != nil {
		t.Fatal(err)
	}
	joining := devices[0].Sidecar()
	if err := joining.TrustFirstUse(anchor.GenesisSha256); err != nil {
		t.Fatal(err)
	}
	replica, err := joining.OpenMemberReplica(ctx)
	if err != nil {
		t.Fatalf("open the tablet's replica: %v", err)
	}
	userAdmitCore(ctx, t, laptop, joining)
	return devices[0], replica
}

// Search waits once and preserves a cursor across unchanged sync.
func TestE2eUserNotice14(t *testing.T) {
	run := newUserVariantRun(t, "NOTICE-14", "default")
	closing := newCaseClose(t, "NOTICE-14", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()

		// Dana's laptop writes and serves searches. Her tablet runs on the case's clock and joins as an app's device does,
		// by a replica of its own, which is what asks other devices. Her phone is an app.
		const query = "marshland"
		clock := newNotice14Clock(t)
		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name, teamSettings.OwnerDeviceCount, teamSettings.Tags = "dana-search", 1, nil
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		teamSettings.OwnerDeviceSettings = func(_ string, settings *sidecar.SidecarSettings) { settings.Search.RemoteServe = true }
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatalf("open Dana's network: %v", err)
		}
		laptop := team.Owner.Devices()[0]
		budget := time.Duration(0)
		tablet, replica := joinNotice14Tablet(ctx, t, team, laptop, func(_ string, settings *sidecar.SidecarSettings) {
			settings.Clock = clock
			settings.Search.RemoteAsk = true
			budget = settings.Search.RecordSyncWaitTimeout
		})
		defer replica.Close()
		if budget <= 0 {
			t.Fatal("a search on the tablet waits for no sync")
		}
		laptopId, tabletId := laptop.Sidecar().Identity().SidecarId, tablet.Sidecar().Identity().SidecarId
		// Her tablet may have made her vault as it stood (DESIGN 11.12); else the laptop makes it, before her phone's app.
		writer, err := laptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		if err := laptop.Sidecar().BindSearchWrites(writer); err != nil {
			t.Fatal(err)
		}
		memberId := team.Owner.MemberId
		vaultId, err := createDeviceMemberVault(ctx, laptop.Sidecar(), memberId)
		if err != nil {
			t.Fatalf("create Dana's vault: %v", err)
		}
		if _, err := worldKeysAwaitGeneration(ctx, laptop, vaultId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("the laptop never got the key of Dana's vault: %v", err)
		}
		phone := openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "), sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		core := phone.app.Core()
		phoneId := core.Identity().SidecarId

		// Her vault holds the record of three runs, a folder a file, and the team's directory that folder's card.
		laptopRecord, laptopDirectory := userDayTeamRecord(ctx, t, laptop)
		// a new writer holds its first entries back until it has looked at what waited from before
		userRecoveryWait(ctx, t, "the laptop's record to write at once", func() (bool, error) {
			err := laptopRecord.Flush(ctx)
			return err == nil, err
		})
		laptopRuns, err := laptop.Sidecar().Runs()
		if err != nil {
			t.Fatal(err)
		}
		// in a team a note is the directory's, and what a vault's search shows is its runs
		recordRun := func(title string) *sidecar.RecordEntryRef {
			t.Helper()
			runId := sidecar.NewId()
			if err := laptopRuns.Create(ctx, &sidecar.RunFile{RunId: runId, Harness: "codex"}); err != nil {
				t.Fatalf("begin a run on the laptop: %v", err)
			}
			refs, err := laptopRecord.Writer().Append(&sidecar.RecordDraft{
				Kind: sidecar.RecordKindContext, Source: sidecar.RecordSourceObserved, RunId: &runId, Body: &protocol.ContextBody{Stage: 1, Harness: "codex", Title: title},
			})
			// the run itself is the vault's, and its line in the team record is the second (§8.8's team_record row)
			if err != nil || len(refs) != 2 || refs[0] == nil || refs[1] == nil || refs[0].LogId != vaultId || refs[1].LogId != team.RecordId() ||
				refs[0].Spooled || refs[1].Spooled {
				t.Fatalf("record a run in the vault %s and the team record %s: %d refs, the first %+v, %v", vaultId, team.RecordId(), len(refs),
					slices.Concat(refs, []*sidecar.RecordEntryRef{nil})[0], err)
			}
			if err := laptopRecord.Land(ctx, refs); err != nil {
				t.Fatal(err)
			}
			return refs[0]
		}
		titles := []string{"Marshland survey at the inlet", "Marshland survey by the ferry", "Marshland survey under the bridge"}
		entries := []*sidecar.RecordEntryRef{}
		landed := run.Disturb(t, world, 0, 1, userLostPush(1+int(run.Seed%3), vaultId))
		for _, title := range titles {
			entries = append(entries, recordRun(title))
		}
		landed()
		const folderPath, folderText = "loans/marshland-gauge.txt", "Marshland gauge on loan until Friday"
		folder, err := team.CreateRepo(ctx, laptop, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		folderId := folder.RepoId()
		if _, err := team.Grant(ctx, laptop, folderId, phoneId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
			t.Fatalf("let the phone read the folder: %v", err)
		}
		if _, err := folder.Write(ctx, &sidecar.EvsWriteArgs{Path: folderPath, Content: strings.NewReader(folderText), Size: int64(len(folderText))}); err != nil {
			t.Fatalf("save the folder's file: %v", err)
		}
		if _, err := laptopDirectory.AnnounceRepo(ctx, &sidecar.DirectoryRepoAnnounceArgs{
			RepoId: folderId, DisplayName: "Marshland instruments", Confirmed: true,
		}); err != nil {
			t.Fatalf("name the folder in the directory: %v", err)
		}
		if err := laptopRecord.Flush(ctx); err != nil {
			t.Fatal(err)
		}

		// 1. The phone's record component reads the vault by itself; the folder's index comes with its own search sync.
		config := core.ConfigFollower().Client()
		if err := config.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		phoneRecord, err := core.Record()
		if err != nil {
			t.Fatal(err)
		}
		view := &notice14Phone{world: world, closing: closing, app: phone.app, reader: phoneRecord.Reader(), vaultId: vaultId, query: query}
		holds := func(state sidecar.RecordEntryState, ref *sidecar.RecordEntryRef) bool {
			_, complete := view.reader.Streams(vaultId)
			entry, found := view.reader.Entry(vaultId, ref.EntryId)
			return complete && found && entry != nil && entry.State == state
		}
		awaitPassiveVaultT3(t, ctx, "the runs on the phone", func(context.Context) (bool, error) {
			return !slices.ContainsFunc(entries, func(ref *sidecar.RecordEntryRef) bool { return !holds(sidecar.RecordEntryLive, ref) }), nil
		})
		search := phone.app.GetSearch()
		search.SetConditions(true, true, false)
		search.SetForeground(true)
		s12SdkResult(ctx, t, "keep the phone's searches on the phone", func(callback sdk.SidecarResultCallback) {
			search.SetRemote(sidecar.SearchRemoteOff, callback)
		})
		sdkFolderId, err := sdk.IdFromBytes(folderId.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		awaitNoticeRepoKey(ctx, t, "phone", core, folderId)
		if file := userFindRead(ctx, t, phone.app.GetEvs(), sdkFolderId, folderPath, 0); string(file.Data) != folderText {
			t.Fatalf("the phone opens the folder's file as %q", file.Data)
		}
		s12SdkResult(ctx, t, "sync the phone's index", func(callback sdk.SidecarResultCallback) { search.RunBackgroundSync(5_000, callback) })

		view.pagePastAQuietSync(ctx, t, titles)
		erased := entries[2]
		view.cursorEndsAt(ctx, t, "an erasure", func() {
			result, err := laptopRecord.Eraser().Erase(ctx, &sidecar.RecordEraseArgs{
				LogId: vaultId, EntryIds: []sidecar.Id{erased.EntryId}, Reason: sidecar.RecordErasureReasonPerson, Confirmed: true,
			})
			if err != nil || result == nil || !slices.Equal(result.Erased, []sidecar.Id{erased.EntryId}) {
				t.Fatalf("erase a run on the laptop: %+v, %v", result, err)
			}
			closing.Effects().Did("a run erased", erased.EntryId.String())
			awaitPassiveVaultT3(t, ctx, "the erasure on the phone", func(context.Context) (bool, error) { return holds(sidecar.RecordEntryErased, erased), nil })
		}, vaultId)
		closing.Effects().Read("a run erased", func(ctx context.Context) ([]string, error) {
			marks, err := writer.Repo(vaultId).ReadErasures(ctx, 0)
			keys := []string{}
			for _, mark := range marks {
				if !mark.Completion {
					keys = append(keys, erased.EntryId.String())
				}
			}
			return keys, err
		})
		left := slices.Sorted(slices.Values(titles[:2]))
		if shown := slices.Sorted(slices.Values(view.whole(ctx, t, vaultId))); !slices.Equal(shown, left) {
			t.Errorf("after the erasure a new search shows %q, want %q", shown, left)
		}
		if shown := view.whole(ctx, t, folderId); len(shown) != 1 {
			t.Fatalf("the phone finds %q in the folder, want its one file", shown)
		}
		view.cursorEndsAt(ctx, t, "a lost read", func() {
			pin, err := team.FileStatement(ctx, laptop, bridge.SignedType_SIGNED_REPO_REVOKE, &protocol.RepoRevoke{RepoId: folderId.Bytes(), Subject: phoneId.Bytes()})
			if err != nil {
				t.Fatalf("take the folder back from the phone: %v", err)
			}
			if _, err := config.WaitFor(ctx, pin.GetVersion()); err != nil {
				t.Fatalf("the phone did not learn that it lost the folder: %v", err)
			}
		}, vaultId, folderId)
		if shown := slices.Sorted(slices.Values(view.whole(ctx, t, vaultId))); !slices.Equal(shown, left) {
			t.Errorf("after the lost read a new search shows %q, want %q", shown, left)
		}

		// 2. The laptop answers the tablet's searches, and the tablet holds what it needs to answer them itself.
		stopIndexer := hostTierIndexer(ctx, t, team.WorldNetwork, laptop)
		defer stopIndexer()
		running := tablet.Sidecar()
		tabletRecord, err := running.Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := tabletRecord.BindMemberReplica(replica.Config(), replica.Evs()); err != nil {
			t.Fatal(err)
		}
		reader, tabletDirectory := tabletRecord.Reader(), bindUserTeam1Directory(t, running, replica.Evs(), replica.Config())
		running.SetSearchConditions(true, true, false)
		running.SetSearchForeground(true)
		if err := running.SetSearchRemote(sidecar.SearchRemoteOwn); err != nil {
			t.Fatal(err)
		}
		asker := &notice14Tablet{
			world: world, closing: closing, device: tablet, reader: reader, clock: clock, query: query, budget: budget,
			vaultId: vaultId, directoryId: team.DirectoryId(), laptopId: laptopId,
		}
		problems := []string{}
		defer func() {
			if t.Failed() {
				t.Logf("the tablet's searches before the delays, each problem as it came up: %q", problems)
			}
		}()
		not := func(problem string) (bool, error) {
			if len(problems) == 0 || problems[len(problems)-1] != problem {
				problems = append(problems, problem)
			}
			return false, nil
		}
		awaitPassiveVaultWithinT3(t, ctx, time.Minute, "a whole search on the tablet", func(ctx context.Context) (bool, error) {
			for _, logId := range []sidecar.Id{asker.vaultId, asker.directoryId} {
				if err := reader.Sync(ctx, logId); err != nil {
					return not("sync the tablet's record: " + err.Error())
				}
			}
			if err := tabletDirectory.Sync(ctx); err != nil {
				return not("sync the tablet's directory: " + err.Error())
			}
			// a repo the laptop refuses once is not asked of it again for minutes, so each shows that it holds the directory
			// before the tablet asks
			for _, device := range []*sidecart3.T3Device{laptop, tablet} {
				if err := device.Sidecar().RunSearchBackgroundSync(ctx); err != nil {
					return not(fmt.Sprintf("sync %s's index: %v", device.Name, err))
				}
				opened := awaitNotice14(ctx, t, "a search of "+device.Name+" alone", asker.searchOn(ctx, device, sidecar.SearchRemoteOff))
				if opened.err != nil {
					return not(fmt.Sprintf("search %s alone: %v", device.Name, opened.err))
				}
				if problem := asker.directoryGap(awaitNotice14(ctx, t, "the answer of "+device.Name+" alone", asker.read(ctx, opened))); problem != "" {
					return not(device.Name + " alone: " + problem)
				}
			}
			if indexers := running.GetSearchIndexers(); len(indexers) != 1 || indexers[0].SidecarId != laptopId {
				return not(fmt.Sprintf("the tablet lists %d indexers", len(indexers)))
			}
			opened := awaitNotice14(ctx, t, "a search with no delay", asker.search(ctx))
			if opened.err != nil {
				return not(opened.err.Error())
			}
			if problem := asker.gap(awaitNotice14(ctx, t, "an answer with no delay", asker.read(ctx, opened)), len(left)); problem != "" {
				return not(problem)
			}
			return true, nil
		})
		clock.hold()
		asker.finishWithinTheWait(ctx, t, len(left))
		asker.exceedTheWait(ctx, t, len(left))
		clock.run()

		closing.Screens().Says("phone", "search", titles[0], titles[1])
		closing.Screens().Says("tablet", "search", titles[0], titles[1], "Marshland instruments")
		closing.Screens().Says("laptop", "search", "Marshland instruments")
		capture := world.T3().Net().Capture()
		closing.Plant(capture, "run", titles[0])
		closing.Plant(capture, "erased run", titles[2])
		closing.Plant(capture, "file", folderText)
		closing.Plant(capture, "folder's name", "Marshland instruments")
		deviceNames := map[sidecar.Id]string{laptopId: "laptop", tabletId: "tablet", phoneId: "phone"}
		closing.expect(&caseNetwork{
			network: team.T3Network, client: laptop.Follower().Client(), deviceNames: deviceNames,
			// the tablet asks the laptop on a stream of theirs
			reached: true,
			files: []*caseRepoFile{{
				repo: folder, path: folderPath, versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(folderText)}},
			}},
			statements: slices.Concat(
				[]string{"repo_create(directory) by laptop", "sidecar_admit by laptop"},
				notice14VaultSigned(ctx, t, laptop.Follower().Client(), deviceNames, phoneId),
				[]string{"repo_create by laptop", "repo_grant by laptop", "repo_revoke by laptop", "indexer_set by laptop"},
			),
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}
