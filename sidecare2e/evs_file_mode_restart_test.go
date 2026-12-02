//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
)

const (
	evsFileModeDirectory = "notes"
	evsFileModePath      = evsFileModeDirectory + "/journal.txt"
	evsFileModeWait      = 5 * time.Second
)

type evsFileModeNotice struct {
	at     time.Time
	pushId sidecar.Id
}

type evsFileModeNotices struct {
	hint   evsFileModeNotice
	change evsFileModeNotice
}

type evsFileModeExpectation struct {
	version uint64
	notices *sidecar.MonitorValue[evsFileModeNotices]
}

// The observer timestamps the ordinary push notice at the receiving device.
// The device's EVS component and subscription do their own catch-up.
type evsFileModeSubscriber struct {
	device   *sidecart3.T3Device
	repoId   sidecar.Id
	refId    sidecar.Id
	attached chan error
	pending  atomic.Pointer[evsFileModeExpectation]
}

func (self *evsFileModeSubscriber) Name() string { return "evs-notice-observer" }
func (self *evsFileModeSubscriber) Close()       {}

func (self *evsFileModeSubscriber) Attach(env *sidecar.SidecarEnv) error {
	if env.Subprotocol == nil {
		return fmt.Errorf("the subscriber has no push dispatcher")
	}
	topic := sidecar.PushTopicEvs(self.repoId)
	remove, err := env.Subprotocol.Subscribe(topic, func(notice sidecar.PushNotice) {
		at := time.Now()
		sample := self.pending.Load()
		if sample == nil || notice.Kind != uint32(protocol.MessageType_EVS_HEAD_CHANGED) {
			return
		}
		delta := &protocol.EvsHeadChanged{}
		if proto.Unmarshal(notice.Hint, delta) != nil || delta.GetVersion() != sample.version ||
			!bytes.Equal(delta.GetRefId(), self.refId.Bytes()) || len(delta.GetPushId()) != len(sidecar.Id{}) {
			return
		}
		sample.notices.Update(func(notices evsFileModeNotices) evsFileModeNotices {
			if notices.hint.at.IsZero() || at.Before(notices.hint.at) {
				notices.hint = evsFileModeNotice{at: at, pushId: sidecar.Id(delta.GetPushId())}
			}
			return notices
		})
	})
	if err == nil {
		context.AfterFunc(env.Ctx, remove)
	}
	select {
	case self.attached <- err:
	default:
	}
	return err
}

func (self *evsFileModeSubscriber) changed(change *sidecar.EvsRepoChange) {
	at := time.Now()
	sample := self.pending.Load()
	if sample == nil || change.Gap || change.RepoId != self.repoId || change.RefId != self.refId ||
		change.Version != sample.version || !slices.Equal(change.Paths, []string{evsFileModeDirectory}) {
		return
	}
	sample.notices.Update(func(notices evsFileModeNotices) evsFileModeNotices {
		if notices.change.at.IsZero() || at.Before(notices.change.at) {
			notices.change = evsFileModeNotice{at: at, pushId: change.PushId}
		}
		return notices
	})
}

func (self *evsFileModeExpectation) await(ctx context.Context, deadline time.Time) evsFileModeNotices {
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for {
		notices, changed := self.notices.Get()
		if !notices.hint.at.IsZero() && !notices.change.at.IsZero() {
			return notices
		}
		select {
		case <-ctx.Done():
			return self.notices.Value()
		case <-changed:
		}
	}
}

func (self evsFileModeNotice) matches(ack *sidecar.EvsWriteResult, deadline time.Time) bool {
	return !self.at.IsZero() && !self.at.After(deadline) && self.pushId == ack.PushId
}

type evsFileModeWrite struct {
	path string
	body string
	ack  *sidecar.EvsWriteResult
}

type evsFileModeRepo struct {
	writer      *sidecart3.T3Device
	repo        *sidecar.EvsRepo
	refId       sidecar.Id
	subscribers []*evsFileModeSubscriber
	writes      []evsFileModeWrite
}

func evsFileModeEvs(t testing.TB, device *sidecart3.T3Device) *sidecar.EvsClient {
	t.Helper()
	client, err := device.EvsClient()
	if err != nil {
		t.Fatalf("%s EVS client: %v", device.Name, err)
	}
	return client
}

func newEvsFileModeRepo(t testing.TB, ctx context.Context, world *World, name string, subscribers int) *evsFileModeRepo {
	t.Helper()
	network, err := world.AddNetwork(ctx, name, subscribers+1, nil)
	if err != nil {
		world.FailProgress(t, "enroll file-mode devices", err, nil)
	}
	repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		world.FailProgress(t, "create file-mode repo", err, nil)
	}
	writer := network.Owner()
	fixture := &evsFileModeRepo{writer: writer, repo: evsFileModeEvs(t, writer).Repo(repoId)}
	seed := fixture.write(t, ctx, evsFileModePath, "initial journal\n")
	for _, reader := range network.Clients[1:] {
		repo := evsFileModeEvs(t, reader).Repo(repoId)
		var content bytes.Buffer
		info, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: evsFileModePath, Fresh: true}, &content)
		if err != nil || info == nil || content.String() != fixture.writes[0].body || info.PushId != seed.PushId || info.CommitVersion != seed.Version {
			t.Fatalf("%s baseline read: content %q, info %+v, err %v, want push %s at version %d", reader.Name, content.String(), info, err, seed.PushId, seed.Version)
		}
		if fixture.refId != (sidecar.Id{}) && fixture.refId != info.RefId {
			t.Fatalf("%s baseline used ref %s, want %s", reader.Name, info.RefId, fixture.refId)
		}
		fixture.refId = info.RefId
		subscriber := &evsFileModeSubscriber{device: reader, repoId: repoId, refId: info.RefId, attached: make(chan error, 1)}
		remove, err := reader.Sidecar().AddComponent(subscriber)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(remove)
		attachCtx, cancel := context.WithTimeout(ctx, evsFileModeWait)
		select {
		case err = <-subscriber.attached:
		case <-attachCtx.Done():
			err = attachCtx.Err()
		}
		cancel()
		if err != nil {
			t.Fatalf("%s attach push observer: %v", reader.Name, err)
		}
		leaseCtx, cancel := context.WithTimeout(ctx, evsFileModeWait)
		subscription, err := repo.Subscribe(leaseCtx, &sidecar.EvsSubscribeArgs{
			RefId: &fixture.refId, Paths: []string{evsFileModeDirectory}, Changes: subscriber.changed,
		})
		cancel()
		if err != nil {
			t.Fatalf("%s subscribe: %v", reader.Name, err)
		}
		t.Cleanup(subscription.Close)
		fixture.subscribers = append(fixture.subscribers, subscriber)
	}
	return fixture
}

func (self *evsFileModeRepo) write(t testing.TB, ctx context.Context, path, body string) *sidecar.EvsWriteResult {
	t.Helper()
	ack, err := self.repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(body), Size: int64(len(body))})
	if err != nil || ack == nil {
		t.Fatalf("%s write %s: acknowledgement %+v, error %v", self.writer.Name, path, ack, err)
	}
	wantVersion := uint64(len(self.writes) + 1)
	if ack.Version != wantVersion || ack.PathVersion == 0 || ack.PushId == (sidecar.Id{}) {
		t.Fatalf("%s write %s acknowledgement %+v, want commit version %d and a push ID", self.writer.Name, path, ack, wantVersion)
	}
	self.writes = append(self.writes, evsFileModeWrite{path: path, body: body, ack: ack})
	return ack
}

// The expected ref version and each online reader are fixed before publication.
func (self *evsFileModeRepo) expectNext(t testing.TB) []*evsFileModeExpectation {
	t.Helper()
	samples := make([]*evsFileModeExpectation, len(self.subscribers))
	for i, subscriber := range self.subscribers {
		if status := subscriber.device.Sidecar().Status(); status.State != sidecar.SidecarStateOnline {
			t.Errorf("%s state before write: %+v, want online", subscriber.device.Name, status)
		}
		sample := &evsFileModeExpectation{
			version: uint64(len(self.writes) + 1),
			notices: sidecar.NewMonitorValue(evsFileModeNotices{}),
		}
		subscriber.pending.Store(sample)
		samples[i] = sample
	}
	return samples
}

func (self *evsFileModeRepo) writeAndObserve(t testing.TB, ctx context.Context, path, body string) {
	t.Helper()
	samples := self.expectNext(t)
	ack := self.write(t, ctx, path, body)
	deadline := time.Now().Add(evsFileModeWait)
	observed := true
	for i, sample := range samples {
		noticed := sample.await(ctx, deadline)
		if !noticed.hint.matches(ack, deadline) || !noticed.change.matches(ack, deadline) {
			observed = false
			t.Errorf("%s commit %d (%s): expected raw hint and verified subscription change, got %+v",
				self.subscribers[i].device.Name, ack.Version, ack.PushId, noticed)
		}
	}
	if !observed {
		t.FailNow()
	}
}

// A durable commit happens within these two times around its successful head
// CAS. Since the hook fires on failures too, an ambiguous bracket fails.
func (self *evsFileModeRepo) timedWrite(t testing.TB, ctx context.Context, body string) (*sidecar.EvsWriteResult, time.Time, time.Time) {
	t.Helper()
	type casEvent struct {
		name string
		at   time.Time
	}
	cas := make(chan casEvent, 3)
	refKey := sidecar.EvsKeyId(self.repo.RepoId()) + ":" + sidecar.EvsKeyId(self.refId)
	sidecar.SetTestHooks(&sidecar.TestHooks{Barrier: func(name, key string) {
		if key == refKey && (name == evsservice.BarrierHeadCasBefore || name == evsservice.BarrierHeadCasAfter) {
			select {
			case cas <- casEvent{name: name, at: time.Now()}:
			default:
			}
		}
	}})
	defer sidecar.SetTestHooks(nil)
	ack := self.write(t, ctx, evsFileModePath, body)
	if len(cas) != 2 {
		t.Fatalf("commit %d (%s) has %d CAS events, want one before/after pair", ack.Version, ack.PushId, len(cas))
	}
	before, after := <-cas, <-cas
	if before.name != evsservice.BarrierHeadCasBefore || after.name != evsservice.BarrierHeadCasAfter || after.at.Before(before.at) {
		t.Fatalf("commit %d (%s) has an invalid CAS bracket: %+v, %+v", ack.Version, ack.PushId, before, after)
	}
	return ack, before.at, after.at
}

func evsFileModeWorld(t testing.TB) *World {
	t.Helper()
	settings := DefaultWorldSettings()
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
	// Match the synthetic network's bootstrap base to this build's feature set.
	features := "[" + strings.Join(sidecar.AuthFeaturesImplemented().Names(), ", ") + "]"
	settings.SidecarYamlLines = []string{
		fmt.Sprintf("  auth_features: {api: %s, evs: %s, gkm: %s, mxedge: %s, compute: %s}", features, features, features, features, features),
	}
	return NewWorld(t, settings)
}

func TestE2eEvsFileModeHintLatency(t *testing.T) {
	const commits, subscribers = 50, 2
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := evsFileModeWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		fixture := newEvsFileModeRepo(t, ctx, world, "a", subscribers)
		fixture.writeAndObserve(t, ctx, evsFileModePath, "warm subscription\n")

		var lower, upper []time.Duration
		var maxCasDuration time.Duration
		missedHints, missedChanges := 0, 0
		defer func() {
			acknowledged := (len(fixture.writes) - 2) * subscribers
			t.Logf("planned pairs=%d, acknowledged pairs=%d, observed hints=%d, missed hints=%d, unclassified pairs=%d, missed changes=%d, observation window=%s, max CAS duration=%s",
				commits*subscribers, acknowledged, len(upper), missedHints, acknowledged-len(upper)-missedHints, missedChanges, evsFileModeWait, maxCasDuration)
		}()
		for round := range commits {
			samples := fixture.expectNext(t)
			ack, before, after := fixture.timedWrite(t, ctx, fmt.Sprintf("journal round %d\n", round))
			maxCasDuration = max(maxCasDuration, after.Sub(before))
			deadline := after.Add(evsFileModeWait)
			for i, sample := range samples {
				noticed := sample.await(ctx, deadline)
				name := fixture.subscribers[i].device.Name
				if noticed.hint.matches(ack, deadline) && !noticed.hint.at.Before(before) {
					lower = append(lower, max(0, noticed.hint.at.Sub(after)))
					upper = append(upper, noticed.hint.at.Sub(before))
				} else {
					missedHints++
					t.Errorf("%s commit %d (%s) missing a matching hint within %s: %+v",
						name, ack.Version, ack.PushId, evsFileModeWait, noticed.hint)
				}
				if !noticed.change.matches(ack, deadline) || noticed.change.at.Before(before) {
					missedChanges++
					t.Errorf("%s commit %d (%s) missing a matching verified subscription change within %s: %+v",
						name, ack.Version, ack.PushId, evsFileModeWait, noticed.change)
				}
			}
		}
		if len(upper) != commits*subscribers {
			t.Log("latency quantiles require observations for all planned pairs")
			return
		}
		slices.Sort(lower)
		slices.Sort(upper)
		for _, gate := range []struct {
			percentile int
			bound      time.Duration
		}{{50, 300 * time.Millisecond}, {99, 2 * time.Second}} {
			index := (commits*subscribers*gate.percentile+99)/100 - 1
			t.Logf("observed commit-to-hint p%d is within [%s, %s]", gate.percentile, lower[index], upper[index])
			if lower[index] > gate.bound {
				t.Errorf("commit-to-hint p%d exceeds %s", gate.percentile, gate.bound)
			} else if upper[index] > gate.bound {
				t.Errorf("commit-to-hint p%d straddles the %s bound", gate.percentile, gate.bound)
			}
		}
	})
}

type evsFileModeRead struct {
	path          string
	body          string
	commitVersion uint64
	pathVersion   uint64
}

func (self *evsFileModeRepo) readVersions(t testing.TB, ctx context.Context, repo *sidecar.EvsRepo) []evsFileModeRead {
	t.Helper()
	signer := self.writer.Sidecar().Identity().SidecarId
	var visible []evsFileModeRead
	for _, write := range self.writes {
		var content bytes.Buffer
		info, err := repo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: write.path, Version: write.ack.PathVersion, Fresh: true}, &content)
		if err != nil || info == nil || info.RefId != self.refId || info.PushId != write.ack.PushId || info.Version != write.ack.PathVersion ||
			info.CommitVersion != write.ack.Version || info.SignerSidecarId != signer || content.String() != write.body {
			t.Fatalf("%s exact read of acknowledged %s (%s): %q, %+v, %v",
				self.writer.Name, write.path, write.ack.PushId, content.String(), info, err)
		}
		visible = append(visible, evsFileModeRead{write.path, content.String(), info.CommitVersion, info.Version})
	}
	return visible
}

func (self *evsFileModeRepo) readLatest(t testing.TB, ctx context.Context, repo *sidecar.EvsRepo) []evsFileModeRead {
	t.Helper()
	head := self.writes[len(self.writes)-1].ack.Version
	listing, err := repo.List(ctx, &sidecar.EvsReadArgs{Path: evsFileModeDirectory, Fresh: true})
	if err != nil || listing == nil || listing.RefId != self.refId || listing.HeadVersion != head {
		t.Fatalf("%s directory at head %d: %+v, %v", self.writer.Name, head, listing, err)
	}
	latest := map[string]evsFileModeWrite{}
	for _, write := range self.writes {
		latest[write.path] = write
	}
	if len(listing.Entries) != len(latest) {
		t.Fatalf("%s directory has %d entries, want %d", self.writer.Name, len(listing.Entries), len(latest))
	}
	var visible []evsFileModeRead
	for _, entry := range listing.Entries {
		path := evsFileModeDirectory + "/" + string(entry.Name)
		write, ok := latest[path]
		if !ok || entry.Kind != protocol.EvsEntryKind_EVS_ENTRY_FILE {
			t.Fatalf("%s unexpected directory entry %s (%s)", self.writer.Name, path, entry.Kind)
		}
		var content bytes.Buffer
		info, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &content)
		if err != nil || info == nil || info.RefId != self.refId || info.HeadVersion != head || info.PushId != write.ack.PushId ||
			info.CommitVersion != write.ack.Version || info.Version != write.ack.PathVersion || content.String() != write.body {
			t.Fatalf("%s read latest %s: %q, %+v, %v, want push %s at head %d",
				self.writer.Name, path, content.String(), info, err, write.ack.PushId, head)
		}
		visible = append(visible, evsFileModeRead{path, content.String(), info.CommitVersion, info.Version})
		delete(latest, path)
	}
	slices.SortFunc(visible, func(a, b evsFileModeRead) int { return strings.Compare(a.path, b.path) })
	return visible
}

func TestE2eEvsFileModeAcknowledgedWritesAcrossWriterRestart(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := evsFileModeWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		restarted := newEvsFileModeRepo(t, ctx, world, "a", 1)
		control := newEvsFileModeRepo(t, ctx, world, "b", 1)
		for _, fixture := range []*evsFileModeRepo{restarted, control} {
			fixture.writeAndObserve(t, ctx, evsFileModePath, "acknowledged before restart\n")
		}

		oldWriter := restarted.writer.Sidecar()
		identity := oldWriter.Identity()
		controlWriter := control.writer.Sidecar()
		if err := restarted.writer.Restart(ctx); err != nil {
			t.Fatalf("restart the writer after commit %d was acknowledged and observed: %v", len(restarted.writes), err)
		}
		newWriter := restarted.writer.Sidecar()
		if got := newWriter.Identity(); newWriter == oldWriter || got == nil || got.SidecarId != identity.SidecarId || got.ClientId != identity.ClientId {
			t.Fatalf("writer restart failed to reopen the original enrollment")
		}
		newClient := evsFileModeEvs(t, restarted.writer)
		if newClient == restarted.repo.Client() {
			t.Fatal("restart retained the original writer EVS client")
		}
		restarted.repo = newClient.Repo(restarted.repo.RepoId())
		if got, want := restarted.readVersions(t, ctx, restarted.repo), control.readVersions(t, ctx, control.repo); !slices.Equal(got, want) {
			t.Fatalf("pre-restart acknowledgements read differently: restarted %+v, control %+v", got, want)
		}

		for _, fixture := range []*evsFileModeRepo{restarted, control} {
			fixture.writeAndObserve(t, ctx, evsFileModePath, "acknowledged after restart\n")
			fixture.writeAndObserve(t, ctx, evsFileModeDirectory+"/summary.txt", "another file\n")
		}
		gotReader := evsFileModeEvs(t, restarted.subscribers[0].device).Repo(restarted.repo.RepoId())
		wantReader := evsFileModeEvs(t, control.subscribers[0].device).Repo(control.repo.RepoId())
		if got, want := restarted.readVersions(t, ctx, gotReader), control.readVersions(t, ctx, wantReader); !slices.Equal(got, want) {
			t.Fatalf("subscribers read different acknowledged versions: restarted %+v, control %+v", got, want)
		}
		if got, want := restarted.readLatest(t, ctx, gotReader), control.readLatest(t, ctx, wantReader); !slices.Equal(got, want) {
			t.Fatalf("subscribers read different visible files: restarted %+v, control %+v", got, want)
		}
		if control.writer.Sidecar() != controlWriter {
			t.Fatal("control writer restarted")
		}
		t.Logf("writer restarted after two acknowledgements, second observed by the subscriber. Both subscribers opened all %d acknowledged pushes", len(restarted.writes))
	})
}
