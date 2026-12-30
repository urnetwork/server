//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// START-4's Also case of a removal the server withholds from another member (DESIGN.md §6.4, owner decision 129). No service
// tells his phone: api ends the log before the removal, gkm does not answer, and evs takes what he seals to the old key.
// What bounds what the removed device can still read is his phone: it alarms a day after it last met a device of the
// network that agreed with it, and seals nothing more for the shared repo after three.
//
// The days pass on Ben's phone alone, so evs takes pushes dated days ahead of it (WorldSettings.EvsTimeBound).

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

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// What the services answer one device while the server keeps the rest of its network's log from it: api the log as the
// device last had it, and gkm nothing, whose newest key names the removal. Safe for concurrent use.
type userStart4Withholder struct {
	clientId sidecar.Id

	stateLock sync.Mutex
	// closed once the server withholds, and once it stops
	withheld, released chan struct{}
	// where the log ends for the device while the server withholds
	tip *userStart4Tip
	// how often api told the device that there is no more, and gkm did not answer it
	cutCount, silentCount int
}

// GET /network/config/projection's answer, as far as a server that withholds has to change it.
type userStart4Tip struct {
	N     uint64 `json:"n"`
	Chain []byte `json:"chain"`
}

// Withholds the client's answers until it is released.
func newUserStart4Withholder(clientId sidecar.Id) *userStart4Withholder {
	return &userStart4Withholder{clientId: clientId, withheld: make(chan struct{}), released: make(chan struct{})}
}

// Ends the log for the device at pin, the newest entry it holds, from here on.
func (self *userStart4Withholder) withhold(pin *bridge.AuthPin) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.tip = &userStart4Tip{N: pin.GetVersion(), Chain: pin.GetChain()}
	}()
	close(self.withheld)
}

// Lets everything through from now on.
func (self *userStart4Withholder) release() { close(self.released) }

// Whether it has begun to withhold and was not released.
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

// How many answers it cut, and how many it left out.
func (self *userStart4Withholder) counts() (cut int, silent int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.cutCount, self.silentCount
}

// Whether request is the device's own, by the client its token names: api's own token, or the service token it exchanged
// that for.
func (self *userStart4Withholder) asks(request *http.Request) bool {
	_, token, _ := strings.Cut(request.Header.Get("Authorization"), " ")
	_, claims, _ := strings.Cut(token, ".")
	claims, _, _ = strings.Cut(claims, ".")
	payload, err := base64.RawURLEncoding.DecodeString(claims)
	if err != nil {
		return false
	}
	named := struct {
		ClientId        string `json:"client_id"`
		ServiceClientId string `json:"ur_client_id"`
	}{}
	if json.Unmarshal(payload, &named) != nil {
		return false
	}
	return named.ClientId == self.clientId.String() || named.ServiceClientId == self.clientId.String()
}

// gkm, which is unavailable to the device while the server withholds.
func (self *userStart4Withholder) gkm(served http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !self.withholding() || !self.asks(request) {
			served.ServeHTTP(writer, request)
			return
		}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.silentCount += 1
		}()
		http.Error(writer, "unavailable", http.StatusServiceUnavailable)
	})
}

// The hook in front of api.
func (self *userStart4Withholder) hook(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
	if request.Method == http.MethodGet && request.URL.Path == "/network/config/projection" && self.asks(request) {
		return self.projection(serve)
	}
	return serve()
}

// api's true answer, cut where the log ends for the device while the server withholds.
func (self *userStart4Withholder) projection(serve func() (*http.Response, error)) (*http.Response, error) {
	response, err := serve()
	if err != nil || response == nil || response.StatusCode != http.StatusOK || !self.withholding() {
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
		if body, err = self.cut(answer, tip); err != nil {
			return nil, err
		}
	}
	response.Body, response.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	response.Header.Del("Content-Length")
	return response, nil
}

// The answer without what the server withholds: the entries past the tip it still shows.
func (self *userStart4Withholder) cut(answer map[string]json.RawMessage, tip *userStart4Tip) ([]byte, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if tip.N <= self.tip.N {
		return json.Marshal(answer)
	}
	entries := [][]byte{}
	if err := json.Unmarshal(answer["entries"], &entries); err != nil {
		return nil, err
	}
	// one entry a position, up to the true tip
	entries = entries[:max(0, len(entries)-int(tip.N-self.tip.N))]
	self.cutCount += 1
	var err error
	if answer["entries"], err = json.Marshal(entries); err != nil {
		return nil, err
	}
	if answer["tip"], err = json.Marshal(self.tip); err != nil {
		return nil, err
	}
	return json.Marshal(answer)
}

// Ana owns acme, and Ben writes in its shared plan on his phone. Ana loses her tablet and removes it, and the server keeps
// that from Ben's phone, which meets no other device of acme's. A hint that slips through makes the phone say at once that
// something is kept from it. A day after the last device that agreed with it, it alarms again and still writes, under the
// key the tablet has. After three days it writes nothing more, and evs hears nothing of what he tries. Once the server
// tells it and Ana's phone agrees, Ben writes again, under the key the tablet never had. With chaos the answer to the
// key that leaves the tablet out is lost, or the one to Ben's last change.
func TestE2eUserStart4WithheldRemoval(t *testing.T) {
	const day = 24 * time.Hour
	run := newUserVariantRun(t, "START-4", userVariantHosted)
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "START-4", nil)
	bensClock := newCaseWorldClock(t, closing).Skewed("ben's phone", 0)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join, func(settings *WorldSettings) {
			settings.NetworkCount = 0
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
			settings.EvsTimeBound = 4 * day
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
		// a new repo is its laptop's alone: Ana's tablet reads it once her member may, and Ben writes it
		for _, memberId := range []sidecar.Id{team.Owner.MemberId, benMember.MemberId} {
			if _, err := team.Grant(ctx, ana, repoId, memberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
				t.Fatal(err)
			}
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
		before, first := capture.CanaryText("acme's plan"), capture.CanaryText("ben's change within the day")
		second := capture.CanaryText("ben's change after a day")
		stopped, after := capture.CanaryText("ben's change after three days"), capture.CanaryText("ben's change without the tablet")
		writeUserTeam5Version(ctx, t, anaFiles.Repo(repoId), "plan.md", before)

		// Ana's phone, and Ben's, whose clock is his own
		anaPhone := openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "), sdk.SidecarComponentEvs)
		defer anaPhone.close(t)
		userFindAdmitPhone(ctx, t, ana, anaPhone.app)
		anaPhoneId := anaPhone.app.Core().Identity().SidecarId
		alarms := make(chan *sdk.SidecarEvent, 16)
		if err := closing.Surprises().Expect("Ben's phone says that api keeps something from it, and a day later that no device agreed with it since, each once",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventHeadAlarm)+" ("+string(sidecar.SidecarHeadAlarmWithheld)+"|"+string(sidecar.SidecarHeadAlarmUnwitnessed)+`)\b`, 2, 2); err != nil {
			t.Fatal(err)
		}
		if err := closing.Surprises().Expect("once Ben's phone holds the removal, the plan has been overdue for the key without the tablet for days by its clock",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventEvsAlarm)+" "+string(sidecar.SidecarEvsAlarmEpochOverdue)+caseAlarmEnd, 0, 1); err != nil {
			t.Fatal(err)
		}
		expectUserStartGone(t, closing, "Ana's tablet, which was removed", tablet.Sidecar().Identity().ClientId.String())
		benPhone := openUserSdkPhoneWithApp(ctx, t, space, strings.TrimPrefix(benMember.Root, "Bearer "), func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings,
				func(core *sidecar.SidecarSettings) {
					core.Clock = bensClock
					// it asks every device of acme's, and again soon: only the sdk's apps answer here
					protocol := core.ProtocolSettings
					protocol.HeadCheckInterval, protocol.HeadCheckRoundPeerCount, protocol.HeadCheckRoundOtherMemberCount = 10*time.Second, 8, 8
				})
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
		benPhoneId := core.Identity().SidecarId
		if err := closing.Surprises().Expect("a device drops the session that it began with a phone just let in, as the two move to a stream, and the phone waits its minute for it",
			sidecartest.CaseSurpriseError, `\[tls\](`+anaPhone.app.Core().Identity().ClientId.String()+"|"+core.Identity().ClientId.String()+`) server c=false `+caseRedisId+caseHandshakeUnanswered, 0, 4); err != nil {
			t.Fatal(err)
		}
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

		// the server keeps from Ben's phone what comes next, and Ana's phone is off: her tablet is removed
		if err := anaPhone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the app on Ana's phone: %v", err)
		}
		withholder := newUserStart4Withholder(core.Identity().ClientId)
		api, keys := world.T3().Api(), world.Block(WorldBlockGkm)
		api.SetApiHook(withholder.hook)
		defer api.SetApiHook(nil)
		if err := api.ServeService(keys.service, nil); err != nil {
			t.Fatal(err)
		}
		if err := api.ServeService(keys.service, withholder.gkm(capture.WrapHandler(WorldBlockGkm, &worldLb{block: keys}))); err != nil {
			t.Fatal(err)
		}
		if err := core.ConfigFollower().Client().CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		witnessed, held := core.Status().WitnessedAt, core.ConfigFollower().Client().Pin()
		heldPin := held.GetVersion()
		withholder.withhold(held)
		evsservice.SwitchGateOffForTest(true)
		defer evsservice.SwitchGateOffForTest(false)
		lostId := tablet.Sidecar().Identity().SidecarId
		removed, err := team.RevokeDevice(ctx, ana, tablet, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST)
		if err != nil {
			t.Fatalf("remove Ana's tablet: %v", err)
		}
		if _, err := ana.Follower().Client().WaitFor(ctx, removed.GetVersion()); err != nil {
			t.Fatalf("Ana's laptop does not hold the removal: %v", err)
		}
		over := run.Disturb(t, world, 0, 2, sidecart3.T3ApiFault{Service: WorldBlockGkm, Method: http.MethodPost, PathPrefix: "/gkm/groups/", Count: 1,
			Match: func(request *http.Request) bool {
				return strings.Contains(request.URL.Path, "/gen/") && userAskedBy(ana.Sidecar().Identity().ClientId)(request)
			}})
		key, err := ana.Gkm.RotateRepo(ctx, repoId)
		if err != nil {
			t.Fatalf("Ana's laptop makes no new key: %v", err)
		}
		over()
		if key.Generation() != oldKey.Generation()+1 || key.Cause() != sidecar.GkmCauseRemove || key.Auth().GetVersion() < removed.GetVersion() {
			t.Fatalf("Ana's laptop makes key %d for cause %d at %d, not one that leaves the tablet out at %d",
				key.Generation(), key.Cause(), key.Auth().GetVersion(), removed.GetVersion())
		}
		if err := core.ConfigFollower().Client().CatchUp(ctx); err != nil {
			t.Fatalf("Ben's phone asks api for the rest of the log: %v", err)
		}
		cut, _ := withholder.counts()
		if cut == 0 || core.ConfigFollower().Client().Pin().GetVersion() != heldPin || core.ConfigFollower().Client().State().SidecarRow(lostId).GetRevokedAt() != 0 {
			t.Fatalf("api told Ben's phone of the removal: at %d of %d, cut %d times", core.ConfigFollower().Client().Pin().GetVersion(), heldPin, cut)
		}

		requireUserStart4Alarm(t, alarms, sidecar.SidecarHeadAlarmWithheld)

		// a day is nearly over, and then it is
		bensClock.SetSkew(day - time.Hour)
		if at := core.Status().WitnessedAt; !at.Equal(witnessed) {
			t.Fatalf("a device agreed with Ben's phone at %s, after %s", at, witnessed)
		}
		if result := writeUserStart4Plan(ctx, t, benPhone.app, sdkRepo, first); !result.Ok {
			t.Fatalf("within the day Ben's phone does not write: %s %s", result.Code, result.Message)
		}
		closing.Screens().Showed("ben's phone", "change within the day", first)
		if raised := len(alarms); raised != 0 {
			t.Fatalf("Ben's phone raised %d alarms before the day was over", raised)
		}
		bensClock.SetSkew(day)
		requireUserStart4Alarm(t, alarms, sidecar.SidecarHeadAlarmUnwitnessed)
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
		bensClock.SetSkew(3 * day)
		result := writeUserStart4Plan(ctx, t, benPhone.app, sdkRepo, stopped)
		if result.Ok || !strings.Contains(result.Message, sidecar.ErrHeadStop.Error()) || !strings.Contains(result.Message, string(sidecar.HeadStopUnwitnessed)) {
			t.Fatalf("after three days with no device that agrees, Ben's phone wrote: %+v", result)
		}
		closing.Screens().Showed("ben's phone", "refused change", stopped+"\n"+result.Message)
		var data bytes.Buffer
		if info, err := anaFiles.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "plan.md", Fresh: true}, &data); err != nil || info.Version != 3 || data.String() != second {
			t.Fatalf("evs took a change of the third day: %+v, %v", info, err)
		}
		if _, silent := withholder.counts(); silent == 0 || core.GkmHeldKey(repoId, key.Generation()) != nil ||
			core.ConfigFollower().Client().Pin().GetVersion() != heldPin {
			t.Fatalf("Ben's phone learned of the removal while the server withheld it: gkm left %d calls without an answer", silent)
		}

		// the server tells it, Ana's phone agrees, and Ben writes under the key the tablet never had
		evsservice.SwitchGateOffForTest(false)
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
		over = run.Disturb(t, world, 1, 2, userLostPush(1, repoId))
		if result := writeUserStart4Plan(ctx, t, benPhone.app, sdkRepo, after); !result.Ok {
			t.Fatalf("Ben's phone still does not write: %s %s", result.Code, result.Message)
		}
		over()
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
		closing.Screens().Says("ana's laptop", "plan at the end", after)
		closing.Screens().Says("ben's phone", "refused change", sidecar.ErrHeadStop.Error(), string(sidecar.HeadStopUnwitnessed))
		closing.expect(&caseNetwork{
			network: team.T3Network, client: ana.Follower().Client(), reached: true,
			deviceNames: map[sidecar.Id]string{
				ana.Sidecar().Identity().SidecarId: "ana's laptop", ben.Sidecar().Identity().SidecarId: "ben's laptop",
				anaPhoneId: "ana's phone", benPhoneId: "ben's phone", lostId: "ana's tablet",
			},
			files: []*caseRepoFile{{repo: anaFiles.Repo(repoId), path: "plan.md", versions: []*caseFileWrite{
				{deviceName: "ana's laptop", byteCount: len(before)}, {deviceName: "ben's phone", byteCount: len(first)},
				{deviceName: "ben's phone", byteCount: len(second)}, {deviceName: "ben's phone", byteCount: len(after)},
			}}},
			statements: []string{
				"sidecar_admit by ana's laptop", "repo_create(directory) by ana's laptop", "member_admit by ana's laptop",
				"sidecar_admit by ana's laptop", "repo_create by ana's laptop", "repo_grant by ana's laptop", "repo_grant by ana's laptop",
				"sidecar_admit by ana's laptop", "sidecar_admit by ben's laptop", "sidecar_revoke by ana's laptop",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The next alarm of Ben's phone, which is of kind.
func requireUserStart4Alarm(t testing.TB, alarms <-chan *sdk.SidecarEvent, kind sidecar.SidecarHeadAlarm) {
	t.Helper()
	select {
	case alarm := <-alarms:
		if alarm.HeadAlarm != string(kind) {
			t.Fatalf("Ben's phone alarmed of something else than %s: %+v", kind, alarm)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("Ben's phone raised no alarm that its state is %s", kind)
	}
}

// Writes Dana's plan from her phone.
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
