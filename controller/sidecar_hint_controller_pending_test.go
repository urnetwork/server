//go:build sidecar_pending

package controller

// POST /sidecar/hint through the controller on the private stack (D-PROTO-24, §6.8's Local stores, §18.7's Community
// wakes, FS-129's phone clause): a Community store's holder asks for a sleeping phone and the phone's {scp_<C>} gets
// the content-free evs hint and its evs-class wake; a target that is no client of the caller's network, another
// network's, a revoked one, one whose client was removed and one api never bound, answers 403 alone and is not
// written; 600 items a minute a network, 429 with the window's rest past it and nothing counted or written; a
// caller that is no sidecar's client is refused; and a check that cannot run refuses the call. Bindings are real,
// on MG1's tables, so this runs under sidecar_pending. The rate's window turns on the test's clock.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/pushservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// The test's clock for the rate: 12.345 s into a minute.
var sidecarHintTestWindowStart = time.UnixMilli(1_800_000_040_000 / 60_000 * 60_000)

// The wake switch on and the rate's clock the test's, until the test ends. The clock is what now answers.
func sidecarHintTestWorld(t testing.TB) (now *time.Time) {
	t.Helper()
	at := sidecarHintTestWindowStart.Add(12_345 * time.Millisecond)
	now = &at
	previousNow := sidecarHintNow
	sidecarHintNow = func() time.Time { return *now }
	t.Cleanup(func() { sidecarHintNow = previousNow })
	t.Cleanup(server.Testing_PushSidecarConfig("sidecar:\n  wake: {enabled: true}\n"))
	return now
}

// One network and its user's session.
type sidecarHintTestNet struct {
	t           testing.TB
	ctx         context.Context
	networkId   server.Id
	userSession *session.ClientSession
}

func newSidecarHintTestNet(t testing.TB, ctx context.Context) *sidecarHintTestNet {
	t.Helper()
	networkId, userId := server.NewId(), server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, "sidecar-hint-"+networkId.String(), userId)
	return &sidecarHintTestNet{
		t:           t,
		ctx:         ctx,
		networkId:   networkId,
		userSession: session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId, NetworkName: "sidecar-hint"}),
	}
}

// A client of the network with no sidecar: its session and its client.
func (self *sidecarHintTestNet) client() (*session.ClientSession, server.Id) {
	self.t.Helper()
	authResult, err := model.AuthNetworkClient(&model.AuthNetworkClientArgs{Description: "synthetic", DeviceSpec: "synthetic"}, self.userSession)
	if err != nil || authResult.Error != nil || authResult.ByClientJwt == nil {
		self.t.Fatalf("client: %v %+v", err, authResult)
	}
	byJwt, err := session.ParseByJwt(self.ctx, *authResult.ByClientJwt)
	if err != nil {
		self.t.Fatal(err)
	}
	return session.Testing_CreateClientSession(self.ctx, byJwt), *byJwt.ClientId
}

// A bound device: its client's session, its sidecar and its client.
func (self *sidecarHintTestNet) device() (*session.ClientSession, server.Id, server.Id) {
	self.t.Helper()
	clientSession, clientId := self.client()
	keys := newSidecarBindTestKeys(self.t)
	if _, err := SidecarBind(&SidecarBindArgs{Binding: keys.bind(self.t, clientSession, 1)}, clientSession); err != nil {
		self.t.Fatal(err)
	}
	return clientSession, keys.sidecarId, clientId
}

// The items counted for the network in at's window.
func (self *sidecarHintTestNet) itemCount(at time.Time) int64 {
	self.t.Helper()
	itemCount, err := model.GetSidecarHintItemCount(self.ctx, self.networkId, at, nil)
	if err != nil {
		self.t.Fatal(err)
	}
	return itemCount
}

// A wake token for clientId, as POST /push/token leaves one.
func sidecarHintTestToken(t testing.TB, ctx context.Context, clientId server.Id) {
	t.Helper()
	token := pushservice.WakeTokenValue(sidecar.PushTokenPlatformApns, "synthetic-apns-token-0123456789")
	if err := model.NewSidecarPushRedis(nil).Set(ctx, pushservice.HintTokenKey(connect.Id(clientId)), token, 0); err != nil {
		t.Fatal(err)
	}
}

// The versions clientId's {scp_<C>}ver holds, by topic.
func sidecarHintTestVersions(t testing.TB, ctx context.Context, clientId server.Id) map[string]string {
	t.Helper()
	fieldValues, err := model.NewSidecarPushRedis(nil).HashGetAll(ctx, pushservice.HintVersionsKey(connect.Id(clientId)))
	if err != nil {
		t.Fatal(err)
	}
	versions := map[string]string{}
	for topic, version := range fieldValues {
		versions[topic] = string(version)
	}
	return versions
}

// The hints in clientId's {scp_<C>}hint, oldest first.
func sidecarHintTestStream(t testing.TB, ctx context.Context, clientId server.Id) []*protocol.PushHint {
	t.Helper()
	streamEntries, err := model.NewSidecarPushRedis(nil).StreamRange(ctx, pushservice.HintStreamKey(connect.Id(clientId)), "", 1000)
	if err != nil {
		t.Fatal(err)
	}
	hints := []*protocol.PushHint{}
	for _, streamEntry := range streamEntries {
		hint, err := pushservice.ParseHintEntry(streamEntry)
		if err != nil {
			t.Fatal(err)
		}
		hints = append(hints, hint)
	}
	return hints
}

// The wake-queue entries of clientId.
func sidecarHintTestQueued(t testing.TB, ctx context.Context, clientId server.Id) []*pushservice.WakeEntry {
	t.Helper()
	settings := pushservice.DefaultWakeQueueSettings()
	key := pushservice.WakeQueueKey(pushservice.WakeQueueShard(connect.Id(clientId), settings.ShardCount))
	streamEntries, err := model.NewSidecarPushRedis(nil).StreamRange(ctx, key, "", 1000)
	if err != nil {
		t.Fatal(err)
	}
	entries := []*pushservice.WakeEntry{}
	for _, streamEntry := range streamEntries {
		entry, err := pushservice.ParseWakeEntry(streamEntry)
		if err != nil {
			t.Fatal(err)
		}
		if entry.ClientId == connect.Id(clientId) {
			entries = append(entries, entry)
		}
	}
	return entries
}

// The statuses of a call's results, in order.
func sidecarHintTestStatuses(result *SidecarHintResult) []int {
	statuses := []int{}
	if result != nil {
		for _, itemResult := range result.Results {
			statuses = append(statuses, itemResult.Status)
		}
	}
	return statuses
}

// FS-129's phone clause, api's half: the holder asks for a sleeping phone, and the phone's slot gets the repo's
// version, the content-free hint and the evs wake; a device with no token is hinted and not woken; and a target that
// is no client of the caller's network answers 403 alone, alike whatever it is, with nothing written for it.
func TestSidecarHintWakesASleepingPhoneAndRefusesOtherNetworksTargets(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		now := sidecarHintTestWorld(t)
		net, otherNet := newSidecarHintTestNet(t, ctx), newSidecarHintTestNet(t, ctx)
		holderSession, _, _ := net.device()
		_, phone, phoneClientId := net.device()
		sidecarHintTestToken(t, ctx, phoneClientId)
		_, desktop, desktopClientId := net.device()
		strangerSession, stranger, strangerClientId := otherNet.device()
		sidecarHintTestToken(t, ctx, strangerClientId)
		_, revoked, revokedClientId := net.device()
		sidecarHintTestToken(t, ctx, revokedClientId)
		if !model.SetSidecarIdentityRevoked(ctx, revoked, server.NowUtc()) {
			t.Fatal("not revoked")
		}
		_, removed, removedClientId := net.device()
		sidecarHintTestToken(t, ctx, removedClientId)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET active = false WHERE client_id = $1`, removedClientId))
		})
		unknown := server.NewId()

		notes, photos := sidecar.NewId(), sidecar.NewId()
		// evs's push sequence is near 1.8e18, past what a double holds exactly (§6.8's Hints)
		const version = uint64(1_800_000_000_000_000_123)
		before := time.Now().UnixMilli()
		result, err := SidecarHint(&SidecarHintArgs{Hints: []*SidecarHintItem{
			sidecarHintTestItem(phone, notes, version),
			sidecarHintTestItem(desktop, notes, version),
			sidecarHintTestItem(stranger, notes, version),
			sidecarHintTestItem(revoked, notes, version),
			sidecarHintTestItem(unknown, notes, version),
			sidecarHintTestItem(removed, notes, version),
			sidecarHintTestItem(phone, photos, 7),
		}}, holderSession)
		after := time.Now().UnixMilli()
		if err != nil {
			t.Fatal(err)
		}
		if statuses := sidecarHintTestStatuses(result); !slices.Equal(statuses, []int{200, 200, 403, 403, 403, 403, 200}) {
			t.Fatalf("statuses %v", statuses)
		}

		// the phone: both repos' versions, exactly, two hints with no bytes, and an evs wake each, due at once
		notesTopic, photosTopic := sidecar.PushTopicEvs(notes), sidecar.PushTopicEvs(photos)
		if versions := sidecarHintTestVersions(t, ctx, phoneClientId); len(versions) != 2 || versions[notesTopic] != "1800000000000000123" || versions[photosTopic] != "7" {
			t.Errorf("the phone's versions %v", versions)
		}
		hints := sidecarHintTestStream(t, ctx, phoneClientId)
		if len(hints) != 2 {
			t.Fatalf("the phone has %d hints", len(hints))
		}
		for i, want := range []struct {
			topic   string
			version uint64
		}{{notesTopic, version}, {photosTopic, 7}} {
			hint := hints[i]
			if hint.GetTopic() != want.topic || hint.GetVersion() != want.version || hint.GetKind() != uint32(protocol.MessageType_EVS_HEAD_CHANGED) || len(hint.GetHint()) != 0 {
				t.Errorf("the phone's hint %d: %+v", i, hint)
			}
		}
		wakes := sidecarHintTestQueued(t, ctx, phoneClientId)
		if len(wakes) != 2 {
			t.Fatalf("the phone has %d wakes", len(wakes))
		}
		for i, wantVersion := range []uint64{version, 7} {
			if wakes[i].TopicClass != "evs" || wakes[i].Version != wantVersion || wakes[i].DueMs < before || after < wakes[i].DueMs {
				t.Errorf("the phone's wake %d: %+v", i, wakes[i])
			}
		}
		// the desktop, which holds no token: hinted, never woken
		if versions := sidecarHintTestVersions(t, ctx, desktopClientId); len(versions) != 1 || versions[notesTopic] != "1800000000000000123" {
			t.Errorf("the desktop's versions %v", versions)
		}
		if wakes := sidecarHintTestQueued(t, ctx, desktopClientId); len(wakes) != 0 {
			t.Errorf("a device with no token was woken: %+v", wakes)
		}
		// what was refused: nothing in any of their slots, token holders though they are
		for name, clientId := range map[string]server.Id{"another network's": strangerClientId, "a revoked": revokedClientId, "a removed": removedClientId} {
			if versions := sidecarHintTestVersions(t, ctx, clientId); len(versions) != 0 {
				t.Errorf("%s device's versions %v", name, versions)
			}
			if hints := sidecarHintTestStream(t, ctx, clientId); len(hints) != 0 {
				t.Errorf("%s device has %d hints", name, len(hints))
			}
			if wakes := sidecarHintTestQueued(t, ctx, clientId); len(wakes) != 0 {
				t.Errorf("%s device was woken: %+v", name, wakes)
			}
		}
		// every item of the call counts against the caller's network, a refused one too, and no other network's
		if itemCount := net.itemCount(*now); itemCount != 7 {
			t.Errorf("%d items counted, want 7", itemCount)
		}
		if itemCount := otherNet.itemCount(*now); itemCount != 0 {
			t.Errorf("%d items counted for the other network", itemCount)
		}

		// the other network's holder asks for this network's phone: 403 for that item, nothing more in its slot, and
		// its own budget spent; its own device is its to ask for
		result, err = SidecarHint(&SidecarHintArgs{Hints: []*SidecarHintItem{
			sidecarHintTestItem(phone, notes, version+1),
			sidecarHintTestItem(stranger, notes, 3),
		}}, strangerSession)
		if err != nil {
			t.Fatal(err)
		}
		if statuses := sidecarHintTestStatuses(result); !slices.Equal(statuses, []int{403, 200}) {
			t.Fatalf("the other network's statuses %v", statuses)
		}
		if versions := sidecarHintTestVersions(t, ctx, phoneClientId); versions[notesTopic] != "1800000000000000123" {
			t.Errorf("another network raised the phone's version to %s", versions[notesTopic])
		}
		if hints := sidecarHintTestStream(t, ctx, phoneClientId); len(hints) != 2 {
			t.Errorf("another network's call left the phone %d hints", len(hints))
		}
		if versions := sidecarHintTestVersions(t, ctx, strangerClientId); versions[notesTopic] != "3" {
			t.Errorf("the other network's own device: %v", versions)
		}
		if itemCount := otherNet.itemCount(*now); itemCount != 2 {
			t.Errorf("%d items counted for the other network, want 2", itemCount)
		}

		// a call that comes late, at a lower version, is written and never lowers the version the slot holds
		result, err = SidecarHint(&SidecarHintArgs{Hints: []*SidecarHintItem{sidecarHintTestItem(phone, notes, version-5)}}, holderSession)
		if err != nil || !slices.Equal(sidecarHintTestStatuses(result), []int{200}) {
			t.Fatalf("a late call: %v %v", sidecarHintTestStatuses(result), err)
		}
		if versions := sidecarHintTestVersions(t, ctx, phoneClientId); versions[notesTopic] != "1800000000000000123" {
			t.Errorf("a late call lowered the phone's version to %s", versions[notesTopic])
		}
	})
}

// 600 items a minute a network, all of a call's items or none: past it 429 with the window's rest, Retry-After and
// nothing counted or written; the next minute counts afresh; and another network's budget is its own.
func TestSidecarHintRateAnswers429WithTheWindowsRest(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		now := sidecarHintTestWorld(t)
		net, otherNet := newSidecarHintTestNet(t, ctx), newSidecarHintTestNet(t, ctx)
		holderSession, _, _ := net.device()
		_, phone, phoneClientId := net.device()
		otherHolderSession, otherPhone, otherPhoneClientId := otherNet.device()
		repoId := sidecar.NewId()
		topic := sidecar.PushTopicEvs(repoId)

		// 9 calls of 64, each for sidecars api never bound: every item 403, every item counted
		for i := range 9 {
			args := &SidecarHintArgs{}
			for range 64 {
				args.Hints = append(args.Hints, sidecarHintTestItem(server.NewId(), repoId, 1))
			}
			result, err := SidecarHint(args, holderSession)
			if err != nil || len(result.Results) != 64 {
				t.Fatalf("call %d: %v", i, err)
			}
			for _, itemResult := range result.Results {
				if itemResult.Status != http.StatusForbidden {
					t.Fatalf("call %d: an unbound sidecar answered %d", i, itemResult.Status)
				}
			}
		}
		if itemCount := net.itemCount(*now); itemCount != 576 {
			t.Fatalf("%d items counted, want 576", itemCount)
		}

		// 25 more would pass 600: 429, the window's rest, nothing counted, nothing written
		past := &SidecarHintArgs{}
		for i := range 25 {
			past.Hints = append(past.Hints, sidecarHintTestItem(phone, repoId, uint64(100+i)))
		}
		result, err := SidecarHint(past, holderSession)
		rateErr := &SidecarHintRateError{}
		if result != nil || !errors.As(err, &rateErr) || sidecarHintStatus(err) != http.StatusTooManyRequests {
			t.Fatalf("past the limit: %+v, %v", result, err)
		}
		if rateErr.RetryAfterMs != 60_000-12_345 {
			t.Errorf("retry_after_ms %d, want the window's rest %d", rateErr.RetryAfterMs, 60_000-12_345)
		}
		w := httptest.NewRecorder()
		if !router.RaiseHttpError(err, w) || w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "48" {
			t.Errorf("the router's answer: %d, Retry-After %q", w.Code, w.Header().Get("Retry-After"))
		}
		if itemCount := net.itemCount(*now); itemCount != 576 {
			t.Errorf("a refused call counted: %d items", itemCount)
		}
		if versions := sidecarHintTestVersions(t, ctx, phoneClientId); len(versions) != 0 {
			t.Errorf("a refused call wrote %v", versions)
		}

		// 24 fill the window exactly, and are written; then not one more
		result, err = SidecarHint(&SidecarHintArgs{Hints: past.Hints[:24]}, holderSession)
		if err != nil || len(result.Results) != 24 {
			t.Fatalf("the last 24: %v", err)
		}
		if versions := sidecarHintTestVersions(t, ctx, phoneClientId); versions[topic] != "123" {
			t.Errorf("the phone's version %v, want the newest of the 24, 123", versions)
		}
		if _, err := SidecarHint(&SidecarHintArgs{Hints: past.Hints[24:]}, holderSession); !errors.As(err, &rateErr) {
			t.Fatalf("one past 600: %v", err)
		}
		if versions := sidecarHintTestVersions(t, ctx, phoneClientId); versions[topic] != "123" {
			t.Errorf("one past 600 wrote: %v", versions)
		}

		// another network asks in the same minute
		result, err = SidecarHint(&SidecarHintArgs{Hints: []*SidecarHintItem{sidecarHintTestItem(otherPhone, repoId, 5)}}, otherHolderSession)
		if err != nil || !slices.Equal(sidecarHintTestStatuses(result), []int{200}) {
			t.Fatalf("another network in the same minute: %v %v", sidecarHintTestStatuses(result), err)
		}
		if versions := sidecarHintTestVersions(t, ctx, otherPhoneClientId); versions[topic] != "5" {
			t.Errorf("the other network's phone: %v", versions)
		}

		// in the window's last millisecond the wait is 1 ms, a second in the header; the minute after counts afresh
		*now = sidecarHintTestWindowStart.Add(59_999 * time.Millisecond)
		if _, err := SidecarHint(&SidecarHintArgs{Hints: past.Hints[24:]}, holderSession); !errors.As(err, &rateErr) || rateErr.RetryAfterMs != 1 || rateErr.RetryAfterSeconds() != 1 {
			t.Fatalf("the window's last ms: %v", err)
		}
		*now = sidecarHintTestWindowStart.Add(time.Minute)
		result, err = SidecarHint(&SidecarHintArgs{Hints: past.Hints[24:]}, holderSession)
		if err != nil || !slices.Equal(sidecarHintTestStatuses(result), []int{200}) {
			t.Fatalf("the next minute: %v %v", sidecarHintTestStatuses(result), err)
		}
		if versions := sidecarHintTestVersions(t, ctx, phoneClientId); versions[topic] != "124" {
			t.Errorf("the next minute's hint: %v", versions)
		}
		if itemCount := net.itemCount(*now); itemCount != 1 {
			t.Errorf("%d items counted in the next minute, want 1", itemCount)
		}
	})
}

// The caller is a sidecar's client of its own network, its identity active: a client with no binding and a revoked
// sidecar's client are refused, with nothing counted, read or written.
func TestSidecarHintTakesASidecarsClientAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		now := sidecarHintTestWorld(t)
		net := newSidecarHintTestNet(t, ctx)
		_, phone, phoneClientId := net.device()
		args := &SidecarHintArgs{Hints: []*SidecarHintItem{sidecarHintTestItem(phone, sidecar.NewId(), 1)}}

		unboundSession, _ := net.client()
		revokedSession, revoked, _ := net.device()
		if !model.SetSidecarIdentityRevoked(ctx, revoked, server.NowUtc()) {
			t.Fatal("not revoked")
		}
		restore := sidecarHintTestNothingReadOrWritten(t)
		for name, clientSession := range map[string]*session.ClientSession{
			"a client with no sidecar":   unboundSession,
			"a revoked sidecar's client": revokedSession,
			"the network's user":         net.userSession,
		} {
			if result, err := SidecarHint(args, clientSession); result != nil || sidecarHintStatus(err) != http.StatusForbidden {
				t.Errorf("%s: %+v, %v", name, result, err)
			}
		}
		restore()
		if itemCount := net.itemCount(*now); itemCount != 0 {
			t.Errorf("%d items counted for refused callers", itemCount)
		}
		if versions := sidecarHintTestVersions(t, ctx, phoneClientId); len(versions) != 0 {
			t.Errorf("a refused caller wrote %v", versions)
		}
		// the phone itself may ask: any sidecar's client is a caller (QD-1571)
		phoneHolderSession, _, _ := net.device()
		if result, err := SidecarHint(args, phoneHolderSession); err != nil || !slices.Equal(sidecarHintTestStatuses(result), []int{200}) {
			t.Fatalf("a sidecar's client: %v %v", sidecarHintTestStatuses(result), err)
		}
	})
}

// A check that cannot run refuses the call, and one target's failed write is that item's alone.
func TestSidecarHintRefusesWhatItCannotCheckAndAnswersEachWrite(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		now := sidecarHintTestWorld(t)
		net := newSidecarHintTestNet(t, ctx)
		holderSession, _, _ := net.device()
		_, phone, phoneClientId := net.device()
		_, tablet, tabletClientId := net.device()
		_, watch, watchClientId := net.device()
		repoId := sidecar.NewId()
		topic := sidecar.PushTopicEvs(repoId)
		args := &SidecarHintArgs{Hints: []*SidecarHintItem{
			sidecarHintTestItem(phone, repoId, 4),
			sidecarHintTestItem(tablet, repoId, 4),
			sidecarHintTestItem(watch, repoId, 4),
		}}
		previousSettings, previousTargets, previousWrite := sidecarHintSettings, sidecarHintTargets, sidecarHintWrite
		t.Cleanup(func() {
			sidecarHintSettings, sidecarHintTargets, sidecarHintWrite = previousSettings, previousTargets, previousWrite
		})

		// the rate cannot count: 503, and neither the targets nor a hint follows
		restore := sidecarHintTestNothingReadOrWritten(t)
		broken := DefaultSidecarHintSettings()
		broken.Rate.ItemsPerWindow = 0
		sidecarHintSettings = broken
		if result, err := SidecarHint(args, holderSession); result != nil || sidecarHintStatus(err) != http.StatusServiceUnavailable {
			t.Fatalf("an uncounted call: %+v, %v", result, err)
		}
		sidecarHintSettings = previousSettings
		restore()

		// the targets cannot be read: 503, nothing hinted unverified
		for name, targets := range map[string]func(ctx context.Context, networkId server.Id, sidecarIds []server.Id) (map[server.Id]server.Id, error){
			"an error": func(ctx context.Context, networkId server.Id, sidecarIds []server.Id) (map[server.Id]server.Id, error) {
				return nil, errors.New("synthetic: the store is away")
			},
			"unlinked": func(ctx context.Context, networkId server.Id, sidecarIds []server.Id) (map[server.Id]server.Id, error) {
				return nil, model.ErrSidecarIdentityClientsUnlinked
			},
		} {
			sidecarHintTargets = targets
			if result, err := SidecarHint(args, holderSession); result != nil || sidecarHintStatus(err) != http.StatusServiceUnavailable {
				t.Fatalf("targets unread by %s: %+v, %v", name, result, err)
			}
		}
		sidecarHintTargets = previousTargets
		for _, clientId := range []server.Id{phoneClientId, tabletClientId, watchClientId} {
			if versions := sidecarHintTestVersions(t, ctx, clientId); len(versions) != 0 {
				t.Fatalf("a refused call wrote %v", versions)
			}
		}

		// the route reads the targets once a call, each sidecar named once, of the caller's network
		readCount := 0
		sidecarHintTargets = func(ctx context.Context, networkId server.Id, sidecarIds []server.Id) (map[server.Id]server.Id, error) {
			readCount += 1
			if networkId != net.networkId || len(sidecarIds) != 3 {
				t.Errorf("the targets read: network %s, %d sidecars", networkId, len(sidecarIds))
			}
			return previousTargets(ctx, networkId, sidecarIds)
		}
		// the tablet's write fails and the watch's raises: 503 for each alone, the phone's hint written
		sidecarHintWrite = func(ctx context.Context, clientId server.Id, topic string, version uint64) error {
			switch clientId {
			case tabletClientId:
				return errors.New("synthetic: the slot is away")
			case watchClientId:
				panic(errors.New("synthetic: the write raised"))
			}
			return previousWrite(ctx, clientId, topic, version)
		}
		twice := &SidecarHintArgs{Hints: append(append([]*SidecarHintItem{}, args.Hints...), sidecarHintTestItem(phone, repoId, 5), sidecarHintTestItem(tablet, repoId, 5))}
		result, err := SidecarHint(twice, holderSession)
		if err != nil {
			t.Fatal(err)
		}
		if statuses := sidecarHintTestStatuses(result); !slices.Equal(statuses, []int{200, 503, 503, 200, 503}) {
			t.Fatalf("statuses %v", statuses)
		}
		if readCount != 1 {
			t.Errorf("the targets were read %d times in one call", readCount)
		}
		if versions := sidecarHintTestVersions(t, ctx, phoneClientId); versions[topic] != "5" {
			t.Errorf("the phone's version %v", versions)
		}
		for _, clientId := range []server.Id{tabletClientId, watchClientId} {
			if versions := sidecarHintTestVersions(t, ctx, clientId); len(versions) != 0 {
				t.Errorf("a failed write left %v", versions)
			}
		}
		// each call's items were counted, the refused calls' too, but for the one the rate could not count
		if itemCount := net.itemCount(*now); itemCount != 3+3+5 {
			t.Errorf("%d items counted, want 11", itemCount)
		}
	})
}
