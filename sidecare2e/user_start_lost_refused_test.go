//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// START-4's lost phone in the order that once left it not knowing: its credential is refused before the log told it of its
// removal (DESIGN.md §5.6, §7.10; D-CORE-29). api's answers to the phone end before the removal, so the refusal of its
// credential is all it can learn from.

package sidecare2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The bodies of api's refusals of the withheld device's log reads. Safe for concurrent use.
type userStart4Refusals struct {
	withholder *userStart4Withholder

	stateLock sync.Mutex
	bodies    [][]byte
}

// The hook in front of api: the withholder's, keeping what a refusal says.
func (self *userStart4Refusals) hook(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
	response, err := self.withholder.hook(request, serve)
	if err != nil || response == nil || response.StatusCode != http.StatusUnauthorized ||
		request.URL.Path != "/network/config/projection" || !self.withholder.asks(request) {
		return response, err
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		return nil, err
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.bodies = append(self.bodies, body)
	return response, nil
}

// The bodies of the refusals so far.
func (self *userStart4Refusals) said() [][]byte {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([][]byte{}, self.bodies...)
}

// Dana removes her lost phone on her laptop. The phone's credential ends before the phone read of it, and the phone still
// says that it was removed, by the signed entry its refusal carries. The refusal gives it that entry and nothing else: what
// Dana does next stays unread, also when somebody asks with the phone's credential for the whole log. The phone can still
// be signed out, which wipes it. With chaos the first answers to the phone from the removal on never arrive.
func TestE2eUserStart4RefusedBeforeItHears(t *testing.T) {
	run := newUserVariantRun(t, "START-4", userVariantHosted)
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "START-4", nil)
	closing.settings.Privacy.NoCanaryReason = "nobody writes anything: Dana admits a phone and removes it"
	closing.leaveOut("the case moves no file", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case shows no person a screen: it reads what the phone says of itself", sidecartest.CaseCheckScreen)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
		defer cancel()
		defer worldRunConfigLogEffects(world.T3().Context())()
		network, err := world.AddNetwork(ctx, "dana-refused-phone", 1, nil)
		if err != nil {
			world.FailProgress(t, "open Dana's hosted network", err, nil)
		}
		laptop := network.Owner()
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		core := phone.app.Core()
		lost := core.Identity()
		expectUserStartGone(t, closing, "Dana's lost phone", lost.ClientId.String())
		if err := closing.Surprises().Expect("a hint of the removal that reaches the phone before its refusal makes it say that api keeps something from it",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventHeadAlarm)+" "+string(sidecar.SidecarHeadAlarmWithheld)+`\b`, 0, 1); err != nil {
			t.Fatal(err)
		}

		api := world.T3().Api()
		credential := api.ClientToken(lost.ClientId)
		log := core.ConfigFollower().Client()
		if err := log.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		refusals := &userStart4Refusals{withholder: newUserStart4Withholder(lost.ClientId)}
		api.SetApiHook(refusals.hook)
		defer api.SetApiHook(nil)
		held := log.Pin()
		refusals.withholder.withhold(held)

		over := run.Disturb(t, world, 0, 1, sidecart3.T3ApiFault{Count: 3, Match: userAskedBy(lost.ClientId)})
		removed, err := network.FileStatement(ctx, laptop, bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
			SidecarId: lost.SidecarId.Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST,
		})
		if err != nil {
			t.Fatalf("remove the lost phone: %v", err)
		}
		if _, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
			t.Fatalf("what Dana does after the removal: %v", err)
		}
		awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateRevoked, sidecar.SidecarReasonSigned)
		over()
		if !log.Removed(lost.SidecarId) {
			t.Error("the phone's log client does not hold the phone removed")
		}
		// the entry right after the phone's newest joins its log. One further on stands beside the log, which ends where it
		// did: the entries between are not the phone's to read any more
		wantTip, wantRow := held.GetVersion(), uint64(0)
		if removed.GetVersion() == held.GetVersion()+1 {
			wantTip, wantRow = removed.GetVersion(), removed.GetVersion()
		}
		if tip, row := log.Pin().GetVersion(), log.State().SidecarRow(lost.SidecarId).GetRevokedAt(); tip != wantTip || row != wantRow {
			t.Errorf("the phone's log went from %d to %d with its removal at %d, and it was removed at %d", held.GetVersion(), tip, row, removed.GetVersion())
		}
		if phone.app.GetSidecarId() == nil {
			t.Error("the removed phone threw its identity away, which only a sign-out does")
		}

		status, _, err := api.Call(ctx, http.MethodGet, "/network/config/projection?after=0", "Bearer "+credential, nil)
		if err != nil || status != http.StatusUnauthorized {
			t.Errorf("the whole log with the phone's credential: HTTP %d, %v", status, err)
		}
		said, named := refusals.said(), 0
		for _, body := range said {
			if err := checkUserStart4Refusal(body, removed.GetVersion()); err != nil {
				t.Errorf("a refusal of the phone's credential: %v", err)
				continue
			}
			named += 1
		}
		if named == 0 {
			t.Errorf("none of %d refusals named the phone's removal", len(said))
		}
		t.Logf("the phone, whose log ended at %d, was refused before it read of its removal at %d, and %d refusals named it",
			held.GetVersion(), removed.GetVersion(), named)

		// whoever has the phone now can sign it out, which alone takes its keys, though api takes its credential no more
		review := reviewUserDecSignOut(ctx, t, phone.app)
		if result := userDecAnswer(ctx, t, "the removed phone's sign-out", func(callback sdk.SidecarResultCallback) {
			phone.app.SignOutDevice(review.Review, false, callback)
		}); !result.Ok {
			t.Errorf("the removed phone's sign-out answered %+v", result)
		}
		if left := userDecFiles(t, filepath.Join(phone.settings.StateDir, "net")); core.Identity() != nil || len(left) != 0 {
			t.Errorf("the signed-out phone still holds its device and %d of its network's files", len(left))
		}

		closing.expect(&caseNetwork{
			network: network.T3Network, client: laptop.Follower().Client(),
			deviceNames: map[sidecar.Id]string{laptop.Sidecar().Identity().SidecarId: "laptop", lost.SidecarId: "lost phone"},
			statements:  []string{"sidecar_admit by laptop", "sidecar_revoke by laptop", "repo_create by laptop", "repo_grant by laptop"},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// A refusal's body: the plain words, the code and the signed entry at revokedAt, and nothing besides.
func checkUserStart4Refusal(body []byte, revokedAt uint64) error {
	refusal := struct {
		Error      string `json:"error"`
		Code       string `json:"code"`
		Revocation []byte `json:"revocation"`
	}{}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&refusal); err != nil {
		return err
	}
	entry := &bridge.AuthEntry{}
	if err := proto.Unmarshal(refusal.Revocation, entry); err != nil {
		return err
	}
	if refusal.Code != "sidecar_revoked" || entry.GetN() != revokedAt || entry.GetKind() != bridge.AuthEntryKindStatement {
		return fmt.Errorf("it says %q with entry %d of kind %v, not the removal at %d", refusal.Code, entry.GetN(), entry.GetKind(), revokedAt)
	}
	return nil
}
