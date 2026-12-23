//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// START-4's Also case of a removal the server withholds from another member (DESIGN.md §6.4, owner decision 129): his
// phone has no way to learn of it, so it alarms a day after it last met a device of the network that agreed with it, and
// seals nothing more for the shared repo after three.
//
// The days pass on Ben's phone alone. Its clock starts a day behind and is put right when the first day is over, since
// evs keeps the machine's time and takes a push only within minutes of it; the other two days are after the last push it
// makes on them.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// What api answers one device while the server keeps the rest of its network's log from it: the log as the device last
// had it, and no word that there is more. Safe for concurrent use.
type userStart4Withholder struct {
	clientId sidecar.Id

	stateLock sync.Mutex
	// closed once the server withholds, and once it stops
	withheld, released chan struct{}
	// the tip of the log api last served the device before it withheld
	tip *userStart4Tip
	// how often the device asked for more and was told there is none
	refusedCount int
}

// GET /network/config/projection's answer, as far as a server that withholds has to change it.
type userStart4Tip struct {
	N     uint64          `json:"n"`
	Chain json.RawMessage `json:"chain"`
}

func newUserStart4Withholder(clientId sidecar.Id) *userStart4Withholder {
	return &userStart4Withholder{clientId: clientId, withheld: make(chan struct{}), released: make(chan struct{})}
}

func (self *userStart4Withholder) withhold() { close(self.withheld) }

func (self *userStart4Withholder) release() { close(self.released) }

func (self *userStart4Withholder) withholding() bool {
	select {
	case <-self.released:
		return false
	default:
	}
	select {
	case <-self.withheld:
		return true
	default:
		return false
	}
}

func (self *userStart4Withholder) refused() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.refusedCount
}

// The hook in front of api.
func (self *userStart4Withholder) hook(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
	bearer := strings.Fields(request.Header.Get("Authorization"))
	if request.Method != http.MethodGet || len(bearer) == 0 || grantLagSubjectClientId(bearer[len(bearer)-1]) != self.clientId {
		return serve()
	}
	switch request.URL.Path {
	case "/network/config/projection":
		return self.projection(serve)
	case "/sidecar/sync/poll", "/sidecar/sync/versions":
		return self.hints(request, serve)
	}
	return serve()
}

// api's true answer, cut at the tip it last served the device.
func (self *userStart4Withholder) projection(serve func() (*http.Response, error)) (*http.Response, error) {
	response, err := serve()
	if err != nil || response == nil || response.StatusCode != http.StatusOK {
		return response, err
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		return nil, err
	}
	answer := map[string]json.RawMessage{}
	tip := &userStart4Tip{}
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, err
	}
	if len(answer["tip"]) != 0 {
		if err := json.Unmarshal(answer["tip"], tip); err != nil {
			return nil, err
		}
	}
	if tip.N != 0 {
		if self.withholding() {
			body, err = self.cut(answer, tip)
		} else {
			self.serve(tip)
		}
	}
	if err != nil {
		return nil, err
	}
	response.Body, response.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	response.Header.Del("Content-Length")
	return response, nil
}

func (self *userStart4Withholder) serve(tip *userStart4Tip) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.tip = tip
}

func (self *userStart4Withholder) cut(answer map[string]json.RawMessage, tip *userStart4Tip) ([]byte, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.tip == nil {
		return nil, fmt.Errorf("the device had no log before the server withheld it")
	}
	if tip.N <= self.tip.N {
		return json.Marshal(answer)
	}
	entries := [][]byte{}
	if err := json.Unmarshal(answer["entries"], &entries); err != nil {
		return nil, err
	}
	// one entry a position, up to the true tip
	entries = entries[:max(0, len(entries)-int(tip.N-self.tip.N))]
	self.refusedCount += 1
	var err error
	if answer["entries"], err = json.Marshal(entries); err != nil {
		return nil, err
	}
	if answer["tip"], err = json.Marshal(self.tip); err != nil {
		return nil, err
	}
	return json.Marshal(answer)
}

// A poll that hears nothing until the server releases what it withholds. The cursor stays the device's own, so the hints
// it missed come then.
func (self *userStart4Withholder) hints(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
	if !self.withholding() {
		response, err := serve()
		if !self.withholding() {
			return response, err
		}
		if err == nil && response != nil {
			response.Body.Close()
		}
	}
	select {
	case <-self.released:
		return serve()
	case <-request.Context().Done():
		return nil, request.Context().Err()
	case <-time.After(20 * time.Second):
	}
	cursor, err := base64.RawURLEncoding.DecodeString(request.URL.Query().Get("cursor"))
	if err != nil {
		return nil, err
	}
	body, err := proto.Marshal(&protocol.PollResponse{Cursor: cursor})
	if err != nil {
		return nil, err
	}
	return &http.Response{
		Status: "200 OK", StatusCode: http.StatusOK, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Request: request,
		Header: http.Header{"Content-Type": {"application/octet-stream"}},
		Body:   io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)),
	}, nil
}

// Ana owns acme, and Ben writes in its shared plan on his phone. Ana loses her tablet and removes it, and api keeps that
// from Ben's phone, which meets no other device of acme's. A day after the last one that agreed with it the phone alarms
// and still writes. After three days it writes nothing more, and evs hears nothing of what he tries. Once api tells it and
// Ana's phone agrees, Ben writes again, under the key the tablet never had.
func TestE2eUserStart4WithheldRemoval(t *testing.T) {
	const day = 24 * time.Hour
	reportUserCase(t, "START-4", userVariantHosted)
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "START-4", nil)
	bensClock := newCaseWorldClock(t, closing).Skewed("ben's phone", -day)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join, func(settings *WorldSettings) {
			settings.NetworkCount = 0
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		defer worldRunConfigLogEffects(world.T3().Context())()
		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name, teamSettings.OwnerDeviceCount, teamSettings.Tags = "acme", 2, nil
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			world.FailProgress(t, "make acme", err, nil)
		}
		ana, tablet := team.Owner.Devices()[0], team.Owner.Devices()[1]
		benMember, ben := addUserTeam5Member(ctx, t, world, team, ana, "ben")
		created, err := team.CreateRepo(ctx, ana, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		repoId := created.RepoId()
		if _, err := team.Grant(ctx, ana, repoId, benMember.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
			t.Fatal(err)
		}
		sdkRepo, err := sdk.ParseId(repoId.String())
		if err != nil {
			t.Fatal(err)
		}
		anaFiles, err := ana.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		capture := world.T3().Net().Capture()
		before, second := capture.CanaryText("acme's plan"), capture.CanaryText("ben's change after a day")
		stopped, after := capture.CanaryText("ben's change after three days"), capture.CanaryText("ben's change without the tablet")
		writeUserTeam5Version(ctx, t, anaFiles.Repo(repoId), "plan.md", before)

		// Ana's phone, and Ben's, whose clock is his own
		anaPhone := openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "), sdk.SidecarComponentEvs)
		defer anaPhone.close(t)
		userFindAdmitPhone(ctx, t, ana, anaPhone.app)
		anaPhoneId := anaPhone.app.Core().Identity().SidecarId
		alarms := make(chan *sdk.SidecarEvent, 16)
		if err := closing.Surprises().Expect("nobody who agrees with Ben's phone has met it for a day, and it says so once",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventHeadAlarm)+`\b`, 1, 1); err != nil {
			t.Fatal(err)
		}
		benPhone := openUserSdkPhoneWithApp(ctx, t, space, strings.TrimPrefix(benMember.Root, "Bearer "), func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings,
				func(core *sidecar.SidecarSettings) { core.Clock = bensClock })
			if err != nil {
				t.Fatalf("open Ben's app: %v", err)
			}
			return app
		}, sdk.SidecarComponentEvs)
		defer benPhone.close(t)
		listen := benPhone.app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
			if event.Kind == string(sidecar.SidecarEventHeadAlarm) {
				select {
				case alarms <- event:
				default:
				}
			}
		}))
		defer listen.Close()
		userFindAdmitPhone(ctx, t, ben, benPhone.app)
		core := benPhone.app.Core()
		benPhoneId, start := core.Identity().SidecarId, bensClock.Now()
		userRevokeWait(ctx, t, "acme's plan on Ben's phone", func() (bool, error) {
			read := readUserRevokeFile(ctx, t, benPhone.app.GetEvs(), sdkRepo, "plan.md")
			return read.Ok && string(read.Data) == before, fmt.Errorf("%s %s", read.Code, read.Message)
		})
		closing.Screens().Showed("ben's phone", "plan", before)
		userRevokeWait(ctx, t, "a device of acme's that agrees with Ben's phone", func() (bool, error) {
			return !core.Status().WitnessedAt.IsZero(), nil
		})
		oldKey, err := ana.Gkm.CurrentRepoKey(ctx, repoId)
		if err != nil {
			t.Fatal(err)
		}

		// api keeps from Ben's phone what comes next, and Ana's phone is off: her tablet is removed
		if err := anaPhone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the app on Ana's phone: %v", err)
		}
		withholder := newUserStart4Withholder(core.Identity().ClientId)
		world.T3().Api().SetApiHook(withholder.hook)
		defer world.T3().Api().SetApiHook(nil)
		if err := core.ConfigFollower().Client().CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		witnessed, heldPin := core.Status().WitnessedAt, core.ConfigFollower().Client().Pin().GetVersion()
		withholder.withhold()
		lostId := tablet.Sidecar().Identity().SidecarId
		if _, err := team.RevokeDevice(ctx, ana, tablet, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST); err != nil {
			t.Fatalf("remove Ana's tablet: %v", err)
		}
		key, err := worldKeysAwaitGeneration(ctx, ana, repoId, oldKey.Generation()+1, defaultWorldKeysSettings())
		if err != nil {
			t.Fatal(err)
		}
		if err := core.ConfigFollower().Client().CatchUp(ctx); err != nil {
			t.Fatalf("Ben's phone asks api for the rest of the log: %v", err)
		}
		if withholder.refused() == 0 || core.ConfigFollower().Client().Pin().GetVersion() != heldPin || core.ConfigFollower().Client().State().SidecarRow(lostId).GetRevokedAt() != 0 {
			t.Fatalf("api told Ben's phone of the removal: at %d of %d, cut %d times", core.ConfigFollower().Client().Pin().GetVersion(), heldPin, withholder.refused())
		}

		// the first day is over
		awaitUserStart4Alarm(t, alarms, false)
		bensClock.SetSkew(0)
		alarm := awaitUserStart4Alarm(t, alarms, true)
		if alarm.HeadAlarm != string(sidecar.SidecarHeadAlarmUnwitnessed) {
			t.Fatalf("after a day Ben's phone alarmed of something else: %+v", alarm)
		}
		if passed := bensClock.Now().Sub(witnessed); passed < day || start.Add(2*day).Before(bensClock.Now()) {
			t.Fatalf("Ben's phone alarmed %s after the last device that agreed with it", passed)
		}
		if result := writeUserStart4Plan(ctx, t, benPhone.app, sdkRepo, second); !result.Ok {
			t.Fatalf("after a day Ben's phone no longer writes: %s %s", result.Code, result.Message)
		}
		userRevokeWait(ctx, t, "Ben's change on Ana's laptop", func() (bool, error) {
			var data bytes.Buffer
			_, err := anaFiles.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "plan.md", Fresh: true}, &data)
			return err == nil && data.String() == second, err
		})
		closing.Screens().Showed("ana's laptop", "plan after a day", second)

		// three days are over: what Ben writes stays on his phone, and it says why
		bensClock.SetSkew(2 * day)
		result := writeUserStart4Plan(ctx, t, benPhone.app, sdkRepo, stopped)
		if result.Ok || !strings.Contains(result.Message, sidecar.ErrHeadStop.Error()) || !strings.Contains(result.Message, string(sidecar.HeadStopUnwitnessed)) {
			t.Fatalf("after three days with no device that agrees, Ben's phone wrote: %+v", result)
		}
		closing.Screens().Showed("ben's phone", "refused change", result.Message)
		var data bytes.Buffer
		if info, err := anaFiles.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "plan.md", Fresh: true}, &data); err != nil || info.Version != 2 || data.String() != second {
			t.Fatalf("evs took a change of the third day: %+v, %v", info, err)
		}
		if core.GkmHeldKey(repoId, key.Generation()) != nil || core.ConfigFollower().Client().Pin().GetVersion() != heldPin {
			t.Fatal("Ben's phone learned of the removal while api withheld it")
		}

		// api tells it, Ana's phone agrees, and Ben writes under the key the tablet never had
		withholder.release()
		if err := core.ConfigFollower().Client().CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		if core.ConfigFollower().Client().State().SidecarRow(lostId).GetRevokedAt() == 0 {
			t.Fatal("Ben's phone does not hold the removal api now serves")
		}
		anaPhone.app = openUserSdkApp(t, anaPhone)
		userBot4AwaitReopened(ctx, t, anaPhone.app, anaPhoneId)
		userRevokeWait(ctx, t, "Ana's phone to agree with Ben's", func() (bool, error) {
			at := core.Status().WitnessedAt
			return witnessed.Add(3 * day).Before(at), fmt.Errorf("last agreed at %s, before the days at %s", at, witnessed)
		})
		bensClock.SetSkew(0)
		if result := writeUserStart4Plan(ctx, t, benPhone.app, sdkRepo, after); !result.Ok {
			t.Fatalf("Ben's phone still does not write: %s %s", result.Code, result.Message)
		}
		if core.GkmHeldKey(repoId, key.Generation()) == nil {
			t.Fatal("Ben's phone wrote without the key that leaves the tablet out")
		}
		userRevokeWait(ctx, t, "Ben's last change on Ana's laptop", func() (bool, error) {
			var data bytes.Buffer
			_, err := anaFiles.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "plan.md", Fresh: true}, &data)
			return err == nil && data.String() == after, err
		})
		closing.Screens().Showed("ana's laptop", "plan at the end", after)

		closing.Plant(capture, "plan", before)
		closing.Plant(capture, "plan after a day", second)
		closing.Plant(capture, "plan at the end", after)
		closing.Screens().Says("ben's phone", "refused change", sidecar.ErrHeadStop.Error(), string(sidecar.HeadStopUnwitnessed))
		closing.expect(&caseNetwork{
			network: team.T3Network, client: ana.Follower().Client(),
			deviceNames: map[sidecar.Id]string{
				ana.Sidecar().Identity().SidecarId: "ana's laptop", ben.Sidecar().Identity().SidecarId: "ben's laptop",
				anaPhoneId: "ana's phone", benPhoneId: "ben's phone", lostId: "ana's tablet",
			},
			files: []*caseRepoFile{{repo: anaFiles.Repo(repoId), path: "plan.md", versions: []*caseFileWrite{
				{deviceName: "ana's laptop", byteCount: len(before)}, {deviceName: "ben's phone", byteCount: len(second)},
				{deviceName: "ben's phone", byteCount: len(after)},
			}}},
			statements: []string{
				"repo_create(directory) by ana's laptop", "sidecar_admit by ana's laptop", "member_admit by ana's laptop",
				"sidecar_admit by ana's laptop", "repo_create by ana's laptop", "repo_grant by ana's laptop",
				"sidecar_admit by ana's laptop", "sidecar_admit by ben's laptop", "sidecar_revoke by ana's laptop",
			},
		})
		closing.finish(ctx, t)
	})
}

// The next alarm of Ben's phone, or none: with none wanted, whatever alarm it raised already fails the case.
func awaitUserStart4Alarm(t testing.TB, alarms <-chan *sdk.SidecarEvent, wanted bool) *sdk.SidecarEvent {
	t.Helper()
	if !wanted {
		select {
		case alarm := <-alarms:
			t.Fatalf("Ben's phone alarmed before a day had passed: %+v", alarm)
		default:
		}
		return nil
	}
	select {
	case alarm := <-alarms:
		return alarm
	case <-time.After(30 * time.Second):
		t.Fatal("Ben's phone raised no alarm")
		return nil
	}
}

func writeUserStart4Plan(ctx context.Context, t testing.TB, app *sdk.Sidecar, repoId *sdk.Id, text string) *sdk.SidecarResult {
	t.Helper()
	callback, answer := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	app.GetEvs().Write(repoId, "plan.md", []byte(text), sidecar.EvsVersioningOn, callback)
	select {
	case result := <-answer:
		if result.Error != nil || result.Result == nil {
			t.Fatalf("write the plan on the phone: %v", result.Error)
		}
		return result.Result
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return nil
	}
}
