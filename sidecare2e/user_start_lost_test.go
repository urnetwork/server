//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// START-4: Dana's phone is stolen, and she removes it with `ur` on her laptop. The world's phone is her tablet, which
// stays hers, and the stolen phone is one more app. What the removal does to the keys, record by record, is
// TestE2eUserStart4RemovesTheGeneration's.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userStart4NotePath = "notes.txt"
	// what the thief writes, which must reach nobody
	userStart4ThiefPath = "thief.txt"
	// The socket Dana's phone serves.
	userStart4AppSocket = "phone/echo"
	// By when a removed device's connections are closed.
	userStart4CloseTimeout = 90 * time.Second
	// How often Dana opens her tablet again while it does not reach her store.
	userStart4LookInterval = 5 * time.Second
)

// Dana's devices around the stolen phone.
type userStart4World struct {
	*userVariantWorld
	closing *caseClose
	// her account's client and device on the phone that was taken
	stolen   *userSdkPhone
	identity *sidecar.SidecarIdentity
	// what the phone's services take from it
	bearer   string
	issuedAt time.Time
}

// START-4 on hosted and on the NAS's store. The phone goes offline with a change it had not sent. Dana looks at it on her
// laptop, declines once and then removes it. When the phone comes back every service and every device of hers refuses
// it, what she writes from then on is under a key it never gets, and its change reaches nobody.
func TestE2eUserStart4(t *testing.T) {
	run := newUserVariantRun(t, "START-4", userVariantHosted, userVariantStore)
	closing := newCaseClose(t, "START-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserStart4World(t, closing, run.Variant, sdk.SidecarComponentMail)
		ctx, cancel := world.World.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		defer worldRunConfigLogEffects(world.World.T3().Context())()
		tablet, laptop, community := world.Phone.app, world.Laptop, run.Variant != userVariantHosted
		memberId, capture := world.Network.MemberId(), world.World.T3().Net().Capture()
		address := makeUserStart1Address(ctx, t, tablet, "dana")
		world.openStolen(ctx, t)
		stolen := world.stolen.app
		allowUserSdkPresence(ctx, t, world.stolen, memberId)
		if community {
			expectUserStartGone(t, closing, "the phone that was removed", world.identity.ClientId.String())
			expectUserStartGone(t, closing, "the tablet, which is offline for a while in the same place", tablet.Core().Identity().ClientId.String())
		}

		// what the phone holds before it is taken: her notes, her address, her laptop, a wake token and her say on new devices
		before, after := capture.CanaryText("Dana's note"), capture.CanaryText("Dana's note after the theft")
		repoId := world.shareNote(ctx, t, before)
		userRecoveryWait(ctx, t, "Dana's note and her address on the phone", func() (bool, error) {
			read := readUserRevokeFile(ctx, t, stolen.GetEvs(), repoId, userStart4NotePath)
			if !read.Ok || string(read.Data) != before {
				return false, errors.New(read.Code)
			}
			closing.Screens().Showed("phone", "note", string(read.Data))
			return userStart1HoldsAddress(stolen, address), nil
		})
		closing.Screens().Says("phone", "note", before)
		held := userEncGeneration(stolen.Core(), sidecar.Id(repoId.Bytes()))
		if held == 0 {
			t.Fatal("the phone holds no key of Dana's notes")
		}
		pushToken := "fixture-wake-" + sidecar.NewId().String()
		s12SdkResult(ctx, t, "register the phone's wake token", func(callback sdk.SidecarResultCallback) {
			stolen.SetPushToken(sdk.SidecarPushPlatformApns, pushToken, callback)
		})
		requireUserStart1Push(ctx, t, server.Id(world.identity.ClientId), pushToken)
		echo := startUserStart2Echo(t)
		userRecoveryWait(ctx, t, "the laptop's listener", func() (bool, error) {
			_, err := listenUserStart2(ctx, laptop, echo)
			return err == nil, err
		})
		for name, app := range map[string]*sdk.Sidecar{"phone": stolen, "tablet": tablet} {
			userRecoveryWait(ctx, t, "a stream from the "+name+" to the laptop", func() (bool, error) {
				err := dialUserStart2(ctx, t, app, "before the theft")
				return err == nil, err
			})
		}
		waiting := world.openNative(ctx, t, "a machine that asks to join")
		request := world.askStolen(t, waiting)
		files, sockets, mail, approvals := stolen.GetEvs(), stolen.GetSockets(), stolen.GetMail(), stolen.GetApprovals()
		if files == nil || sockets == nil || mail == nil || approvals == nil {
			t.Fatal("the phone's app shows no files, sockets, mail or approvals")
		}
		// a message within her network, which a device sends with no approval
		to := sdk.NewStringList()
		to.Add(address)
		send := func(what string, subject string) *sdk.SidecarResult {
			return world.answer(ctx, t, what, func(callback connect.ApiCallback[*sdk.SidecarResult]) {
				mail.Send(&sdk.SidecarDraft{From: address, To: to, Subject: subject, Body: "Please send me the code."}, callback)
			})
		}
		if sent := send("send mail from the phone", "A reminder"); sent == nil || !sent.Ok {
			t.Fatalf("the phone sends no mail before it is removed: %+v", sent)
		}

		// 1. The phone is offline with a change of its own. On Community it waits for the NAS, on hosted for nothing.
		stolenAt := time.Now()
		world.Ingress.SetOffline(userVariantPhone, true)
		callback, unsent := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
		files.Write(repoId, userStart4ThiefPath, []byte("written while the phone was offline"), "", callback)
		if community {
			select {
			case answer := <-unsent:
				if answer.Error != nil || answer.Result == nil || !answer.Result.Ok || answer.Result.Value != "queued" {
					t.Fatalf("the offline phone's change does not wait for the NAS: %+v, %v", answer.Result, answer.Error)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}

		// Dana looks at the phone on her laptop, keeps it for a moment, and then removes it as stolen: what it signs from the
		// theft on counts for nothing
		config := tablet.Core().ConfigFollower().Client()
		if output, err := laptop.run(ctx, "devices"); err != nil || !strings.Contains(output, world.identity.SidecarId.String()) {
			t.Fatalf("ur devices on the laptop: %v\n%s", err, output)
		}
		removed := ""
		for _, answer := range []string{"no", "yes"} {
			terminal := laptop.Revoke(ctx, t, world.identity.SidecarId.String(), stolenAt)
			shown := terminal.Await("Revoke it? [y/N] ")
			if !strings.Contains(shown, world.identity.SidecarId.String()+" as compromise, from entry ") || !strings.Contains(shown, "key     ") {
				t.Fatalf("the laptop does not show which phone goes and the key it registered: %q", shown)
			}
			closing.Screens().Showed("laptop", "removal", shown)
			terminal.Answer(answer)
			words := terminal.Finish()
			if answer == "no" && !strings.Contains(words, "nothing changed") ||
				answer == "yes" && !strings.Contains(words, "device "+world.identity.SidecarId.String()+" revoked at entry ") {
				t.Fatalf("the laptop answers Dana's %s with %q", answer, words)
			}
			closing.Screens().Showed("laptop", "removal answered "+answer, words)
			removed = words
		}
		closing.Screens().Says("laptop", "removal", world.identity.SidecarId.String()+" as compromise, from entry ")
		world.endSignIn(ctx, t, removed)
		world.awaitRefused(ctx, t, time.Now().Add(userStart4CloseTimeout))

		// 2. The phone comes back, and the tablet, which was in the same place, goes on
		world.Ingress.SetOffline(userVariantPhone, false)
		looked := time.Time{}
		userRevokeWait(ctx, t, "the tablet to list the phone as removed", func() (bool, error) {
			if community && userStart4LookInterval <= time.Since(looked) {
				// an app she opens asks the NAS at once, where one left alone waits out its next redial
				looked = time.Now()
				tablet.Core().RefreshStoreJoin()
			}
			if err := config.CatchUp(ctx); err != nil {
				return false, err
			}
			return userRevokeListed(tablet, world.identity.SidecarId), nil
		})
		requireUserStart4Entry(t, config, world.identity.SidecarId, removed)
		world.awaitOut(ctx, t)
		if !community {
			select {
			case answer := <-unsent:
				if answer.Error == nil && answer.Result != nil && answer.Result.Ok {
					t.Errorf("the removed phone's offline change was taken: %+v", answer.Result)
				}
			case <-ctx.Done():
				t.Fatalf("the phone's offline write never ended: %v", ctx.Err())
			}
		}
		assertUserRevokeFilesHeld(ctx, t, files, repoId, userStart4NotePath)
		if err := exchangeUserStart2(sockets, "after the theft"); err == nil {
			t.Error("the removed phone reached the laptop")
		}
		if listener, err := sockets.Listen(userStart4AppSocket, 0); err == nil {
			listener.Close()
			t.Error("the removed phone listens")
		}
		if sent := send("send mail from the removed phone", "From the thief"); sent != nil && sent.Ok {
			t.Errorf("the removed phone's mail was taken: %+v", sent)
		}
		if decided := world.answer(ctx, t, "approve a device on the removed phone", func(callback connect.ApiCallback[*sdk.SidecarResult]) {
			decideShownApproval(approvals, request, sdk.SidecarDecisionApprove, callback)
		}); decided != nil && decided.Ok {
			t.Error("the removed phone admitted a device")
		}
		closing.Effects().Refused("admission to "+world.Network.Name, waiting.Binding.SidecarId.String())
		userRevokeWait(ctx, t, "the phone's wake token to end", func() (bool, error) {
			row, err := model.GetPushToken(ctx, server.Id(world.identity.ClientId))
			return err == nil && (row == nil || row.Tombstone()), err
		})

		// 3. Dana writes on, and both devices she kept read it
		if run.Chaos {
			run.AddFaults(world.loseStore(ctx, t))
		}
		userVariantResult(ctx, t, "write a new note", func(callback sdk.SidecarResultCallback) {
			tablet.GetEvs().Write(repoId, userStart4NotePath, []byte(after), "", callback)
		})
		tools := sidecartest.NewPrivacyCapture()
		userRecoveryWait(ctx, t, "the new note on the laptop", func() (bool, error) {
			var read struct {
				Content string `json:"content"`
			}
			refusal, err := callUserStart2Mcp(ctx, tools, laptop, "evs_read", map[string]any{"repo": repoId.String(), "path": userStart4NotePath}, &read)
			if err != nil || refusal != nil {
				return false, fmt.Errorf("%+v: %w", refusal, err)
			}
			closing.Screens().Showed("laptop", "note", read.Content)
			return read.Content == after, nil
		})
		generation := userEncGeneration(tablet.Core(), sidecar.Id(repoId.Bytes()))
		if generation <= held || stolen.Core().GkmHeldKey(sidecar.Id(repoId.Bytes()), generation) != nil {
			t.Errorf("Dana writes under key %d of her notes, and the phone held %d", generation, held)
		}
		assertUserRevokeFilesHeld(ctx, t, files, repoId, userStart4NotePath)
		world.requireNoThiefFile(ctx, t, repoId)

		// the app killed and opened again is as far out as before
		if err := stolen.CloseAndWait(ctx); err != nil {
			t.Fatal(err)
		}
		world.stolen.app = openUserSdkApp(t, world.stolen)
		userVariantResult(ctx, t, "unlock the reopened phone", func(callback sdk.SidecarResultCallback) { world.stolen.app.Unlock("", callback) })
		world.awaitOut(ctx, t)
		assertUserRevokeFilesHeld(ctx, t, world.stolen.app.GetEvs(), repoId, userStart4NotePath)
		if !community {
			// the machine still asks, and the tablet says no
			newCasePerson(closing, "dana", nil).decline(ctx, t, "tablet", tablet, &casePersonCard{
				Kind: sdk.SidecarApprovalKindAdmission, Reads: []string{waiting.Binding.SidecarId.String()},
			})
			closing.Screens().Says("tablet", "approval", waiting.Binding.SidecarId.String())
		}

		if community {
			if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
				t.Errorf("a Community network's files went to the hosted services: %+v", calls)
			}
			if tip := world.HostedTip(ctx, t); tip != 0 {
				t.Errorf("api holds a log to %d", tip)
			}
		}
		closing.Plant(capture, "note", before)
		closing.Plant(capture, "new note", after)
		closing.Screens().Says("laptop", "note", after)
		closing.expect(world.expected(repoId, []int{len(before), len(after)}, []string{
			"repo_create(mailcfg) by tablet", "repo_create(mailbox) by tablet",
		}, "key_register by phone"))
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The phone is taken while it is in use: it has a stream to Dana's laptop open and serves a socket of its own. Dana
// removes it, and within 90 seconds the stream is closed, nobody finds its socket, and its credentials are refused. With
// chaos the NAS that keeps the log restarts as soon as it holds the removal, or sockets refuses the next requests.
func TestE2eUserStart4ClosesWhatThePhoneHadOpen(t *testing.T) {
	run := newUserVariantRun(t, "START-4", userVariantStore)
	closing := newCaseClose(t, "START-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserStart4World(t, closing, userVariantStore)
		ctx, cancel := world.World.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		defer worldRunConfigLogEffects(world.World.T3().Context())()
		world.openStolen(ctx, t)
		tablet, stolen, laptop := world.Phone.app, world.stolen.app, world.Laptop
		note := world.World.T3().Net().Capture().CanaryText("Dana's note")
		repoId := world.shareNote(ctx, t, note)
		echo := startUserStart2Echo(t)
		userRecoveryWait(ctx, t, "the laptop's listener", func() (bool, error) {
			_, err := listenUserStart2(ctx, laptop, echo)
			return err == nil, err
		})

		// the stream the phone keeps open, and the socket it serves
		var stream *sdk.Socket
		userRecoveryWait(ctx, t, "a stream from the phone to the laptop", func() (bool, error) {
			opened, err := openUserStartStream(stolen.GetSockets(), userStart2SocketName, "in use")
			stream = opened
			return err == nil, err
		})
		defer stream.Close()
		var listener *sdk.SidecarSocketListener
		userRecoveryWait(ctx, t, "the phone's own socket", func() (bool, error) {
			opened, err := stolen.GetSockets().Listen(userStart4AppSocket, 0)
			listener = opened
			return err == nil, err
		})
		defer listener.Close()
		reached := func() error {
			opened, err := tablet.GetSockets().Dial(userStart4AppSocket, 5000)
			if err != nil {
				return err
			}
			return opened.Close()
		}
		userRecoveryWait(ctx, t, "the phone's socket from the tablet", func() (bool, error) {
			err := reached()
			return err == nil, err
		})
		phoneId := world.identity.SidecarId.String()
		if output, err := laptop.run(ctx, "socket", "listeners", userStart4AppSocket); err != nil || !strings.Contains(output, phoneId) {
			t.Fatalf("ur socket listeners on the laptop: %v\n%s", err, output)
		}
		api := world.World.T3().Api()
		service := &userStart4Sockets{origin: api.ServiceOrigin("sockets"), transport: api.Transport()}
		token, err := stolen.Core().ServiceToken(ctx, service.origin, nil)
		if err != nil {
			t.Fatalf("the phone's credential for sockets: %v", err)
		}
		claims, err := world.World.T3().ServiceTokens().Verify(token, "sockets")
		if err != nil || claims.IssuedAt == nil || claims.ExpiresAt == nil {
			t.Fatalf("the phone's credential for sockets does not verify: %v", err)
		}
		if lifetime := claims.ExpiresAt.Sub(claims.IssuedAt.Time); lifetime <= 0 || 15*time.Minute < lifetime {
			t.Errorf("a credential for sockets lasts %v", lifetime)
		}
		if status, err := service.list(ctx, token); err != nil || status != http.StatusOK {
			t.Fatalf("the phone lists the network's sockets: HTTP %d, %v", status, err)
		}

		// the socket's name under each K_sock a device's listeners take, newest first (DESIGN 9.4)
		namePaths := func(device *sdk.Sidecar) ([][]byte, error) {
			ring := device.Core().SocketKeyRing()
			if ring == nil {
				return nil, errors.New("the device holds no socket key")
			}
			return ring.RegisterTokenPaths(userStart4AppSocket, time.Now().UnixMilli())
		}
		oldPaths, err := namePaths(tablet)
		if err != nil || len(oldPaths) != 1 {
			t.Fatalf("the tablet holds %d socket keys before the removal: %v", len(oldPaths), err)
		}

		removing := laptop.Revoke(ctx, t, phoneId, time.Now())
		removing.Await("Revoke it? [y/N] ")
		removing.Answer("yes")
		words := removing.Finish()
		if !strings.Contains(words, "device "+phoneId+" revoked at entry ") {
			t.Fatalf("the laptop answers Dana's yes with %q", words)
		}
		closing.Screens().Showed("laptop", "removal", words)
		closing.Screens().Says("laptop", "removal", phoneId)
		deadline := time.Now().Add(userStart4CloseTimeout)
		world.endSignIn(ctx, t, words)
		if run.Picks(0, 2) {
			run.AddFaults(world.loseStore(ctx, t))
		}
		over := run.Disturb(t, world.World, 1, 2, sidecart3.T3ApiFault{Service: WorldBlockSockets, Status: http.StatusServiceUnavailable, Count: 3})

		world.awaitRefused(ctx, t, deadline)
		if err := stream.SetReadDeadlineMillis(deadline.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if read, err := stream.Read(1); err == nil && !read.Eof || !time.Now().Before(deadline) {
			t.Errorf("the phone's stream to the laptop stood for %v: %+v, %v", userStart4CloseTimeout, read, err)
		}
		closeCtx, cancelClose := context.WithDeadline(ctx, deadline)
		defer cancelClose()
		userRevokeWait(closeCtx, t, "sockets to refuse the phone's credential", func() (bool, error) {
			status, err := service.list(closeCtx, token)
			return err == nil && status == http.StatusUnauthorized, fmt.Errorf("HTTP %d: %w", status, err)
		})
		userRevokeWait(closeCtx, t, "the phone's socket to be gone", func() (bool, error) {
			if err := reached(); err == nil {
				return false, errors.New("the tablet still reaches it")
			}
			output, err := laptop.run(closeCtx, "socket", "listeners", userStart4AppSocket)
			return !strings.Contains(output, phoneId), fmt.Errorf("ur socket listeners: %w\n%s", err, output)
		})
		over()
		// the removal rotated K_sock: the tablet reads the new key from the config the laptop signed and keeps the old
		// one beside it, so it goes on reaching the laptop, and the phone never holds the new one
		newPaths := [][]byte{}
		userRevokeWait(ctx, t, "the tablet to hold the new socket key beside the old one", func() (bool, error) {
			paths, err := namePaths(tablet)
			newPaths = paths
			return err == nil && len(paths) == 2 && !bytes.Equal(paths[0], oldPaths[0]) && bytes.Equal(paths[1], oldPaths[0]),
				fmt.Errorf("the tablet holds %d socket keys: %w", len(paths), err)
		})
		requireUserStart4Entry(t, tablet.Core().ConfigFollower().Client(), world.identity.SidecarId, words)
		if err := exchangeUserStart2(tablet.GetSockets(), "still hers"); err != nil {
			t.Errorf("the tablet lost the laptop with the phone: %v", err)
		}
		if paths, err := namePaths(stolen); err == nil && slices.ContainsFunc(paths, func(path []byte) bool { return bytes.Equal(path, newPaths[0]) }) {
			t.Error("the removed phone holds the socket key made for its removal")
		}
		world.awaitOut(ctx, t)

		closing.Plant(world.World.T3().Net().Capture(), "note", note)
		file := userFindRead(ctx, t, tablet.GetEvs(), repoId, userStart4NotePath, 0)
		closing.Screens().Showed("tablet", "note", string(file.Data))
		closing.Screens().Says("tablet", "note", note)
		closing.expect(world.expected(repoId, []int{len(note)}, nil))
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Holds what the laptop said of the removal to the entry of the signed log that revokes the device, as another of Dana's
// devices has verified it.
func requireUserStart4Entry(t testing.TB, config *sidecar.ConfigClient, lostId sidecar.Id, words string) {
	t.Helper()
	row := config.State().Sidecar(lostId)
	if row == nil || row.Row.GetRevokedAt() == 0 {
		t.Fatalf("the signed config does not revoke %s", lostId)
	}
	said := fmt.Sprintf("device %s revoked at entry %d", lostId, row.Row.GetRevokedAt())
	if !slices.ContainsFunc(strings.Split(words, "\n"), func(line string) bool { return strings.TrimSpace(line) == said }) {
		t.Fatalf("the laptop answers Dana's yes with %q, want the line %q", words, said)
	}
}

// Dana's network on the variant with her tablet and her laptop.
func newUserStart4World(t testing.TB, closing *caseClose, variant string, components ...string) *userStart4World {
	t.Helper()
	settings := DefaultUserVariantSettings(variant)
	settings.PhoneComponents = append([]string{sdk.SidecarComponentEvs, sdk.SidecarComponentSockets}, components...)
	settings.Configure = append(settings.Configure, func(settings *WorldSettings) {
		settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  wake: {enabled: true}")
	}, closing.join)
	if slices.Contains(components, sdk.SidecarComponentMail) {
		return &userStart4World{userVariantWorld: newUserVariantMailWorld(t, settings), closing: closing}
	}
	return &userStart4World{userVariantWorld: newUserVariantWorld(t, settings), closing: closing}
}

// The phone that will be stolen, one more app of Dana's.
func (self *userStart4World) openStolen(ctx context.Context, t testing.TB) {
	t.Helper()
	self.stolen = self.AddPhone(ctx, t)
	self.identity = self.stolen.app.Core().Identity()
	self.bearer = "Bearer " + self.World.T3().Api().ClientToken(self.identity.ClientId)
	claims, err := session.ParseByJwt(ctx, strings.TrimPrefix(self.bearer, "Bearer "))
	if err != nil || claims.ClientId == nil || *claims.ClientId != server.Id(self.identity.ClientId) || claims.IssuedAt == nil {
		t.Fatalf("the phone holds no credential of its own: %v", err)
	}
	self.issuedAt = claims.IssuedAt.Time
	if status, err := self.registerWake(ctx); err != nil || status != http.StatusOK {
		t.Fatalf("api refuses the phone before it is removed: HTTP %d, %v", status, err)
	}
}

// One request of the phone's to api on its own credential, as its app makes them.
func (self *userStart4World) registerWake(ctx context.Context) (int, error) {
	status, _, err := self.World.T3().Api().Call(ctx, http.MethodPost, "/sidecar/push-token", self.bearer,
		map[string]string{"platform": sdk.SidecarPushPlatformApns, "token": "fixture-wake-from-the-phone"})
	return status, err
}

// Dana ends the phone's sign-in too, once the laptop's removal of it answered words. With a hosted log api reads the
// removal there. With the NAS's it hears of it from the device that signed it, and takes it from no computer that came by
// an auth key: ur says that the phone is still signed in, and Dana ends that with her own sign-in.
func (self *userStart4World) endSignIn(ctx context.Context, t testing.TB, words string) {
	t.Helper()
	atHome := self.Settings.Variant == userVariantStore
	if atHome != strings.Contains(words, userRevokedStaysSignedIn) {
		t.Errorf("the laptop says of the phone's sign-in: %q", words)
	}
	if atHome {
		removeUserHome10SignIn(ctx, t, self.userVariantWorld, self.stolen)
	}
}

// Waits until api refuses the phone's credential, by deadline.
func (self *userStart4World) awaitRefused(ctx context.Context, t testing.TB, deadline time.Time) {
	t.Helper()
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	userRevokeWait(ctx, t, "api to refuse the removed phone", func() (bool, error) {
		status, err := self.registerWake(ctx)
		return err == nil && (status == http.StatusUnauthorized || status == http.StatusForbidden), fmt.Errorf("HTTP %d: %w", status, err)
	})
	checker := self.World.revocations()
	kind, subjectId := sidecar.RevocationKindSidecar, self.identity.SidecarId
	if self.Settings.Variant == userVariantStore {
		// api was told of the sign-in that ended, and reads no log that says whose device it was
		kind, subjectId = sidecar.RevocationKindClient, self.identity.ClientId
	}
	userRevokeWait(ctx, t, "the revocation record that every edge reads", func() (bool, error) {
		revocation, err := checker.Revocation(ctx, self.NetworkId(), kind, subjectId)
		return err == nil && revocation != nil && revocation.Voids(self.issuedAt), err
	})
}

// Waits until the phone's app says that it is out of the network.
func (self *userStart4World) awaitOut(ctx context.Context, t testing.TB) {
	t.Helper()
	app := self.stolen.app
	userRevokeWait(ctx, t, "the phone's app to say that it is out", func() (bool, error) {
		state := sidecar.SidecarState(app.GetState())
		return state == sidecar.SidecarStateRevoked || state == sidecar.SidecarStateUnenrolled, fmt.Errorf("it says %s (%s)", state, app.GetStateReason())
	})
	t.Logf("the removed phone says %s (%s)", app.GetState(), app.GetStateReason())
}

// Dana's note in a repo that each of her devices may write, made on her tablet.
func (self *userStart4World) shareNote(ctx context.Context, t testing.TB, note string) *sdk.Id {
	t.Helper()
	files := self.Phone.app.GetEvs()
	repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
		files.CreateRepo("general", "notes", false, callback)
	}))
	if err != nil {
		t.Fatal(err)
	}
	granted := self.Grant(ctx, t, repoId, self.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	userVariantResult(ctx, t, "write a note", func(callback sdk.SidecarResultCallback) {
		files.Write(repoId, userStart4NotePath, []byte(note), "", callback)
	})
	if _, err := self.stolen.app.Core().ConfigFollower().Client().WaitFor(ctx, granted); err != nil {
		t.Fatalf("the phone follows the notes' grant: %v", err)
	}
	self.Laptop.AwaitConfig(ctx, t, granted)
	return repoId
}

// The machine's request to join, on the phone's list, which may approve it.
func (self *userStart4World) askStolen(t testing.TB, waiting *userVariantNative) *sdk.SidecarApprovalItem {
	t.Helper()
	side := *self.userVariantWorld
	side.Phone = self.stolen
	item := openUserStart2Request(t, &side, waiting.Binding.SidecarId, waiting.Binding.IdentityPublicKey)
	if item.Decisions == nil || !item.Decisions.Contains(sdk.SidecarDecisionApprove) {
		t.Fatalf("the phone may not approve before it is removed: %+v", item)
	}
	return item
}

// The answer of one call of an app, nil where the app has none by the time its device may take.
func (self *userStart4World) answer(ctx context.Context, t testing.TB, what string, call func(callback connect.ApiCallback[*sdk.SidecarResult])) *sdk.SidecarResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	callback, answers := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	call(callback)
	select {
	case answer := <-answers:
		t.Logf("%s: %+v, %v", what, answer.Result, answer.Error)
		return answer.Result
	case <-ctx.Done():
		t.Errorf("%s: no answer: %v", what, ctx.Err())
		return nil
	}
}

// What holds Dana's files goes away once and comes back.
func (self *userStart4World) loseStore(ctx context.Context, t testing.TB) int {
	t.Helper()
	if self.Settings.Variant == userVariantHosted {
		if err := self.World.Restart(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		return 1
	}
	self.Nas.Stop()
	self.Nas.Start(ctx, t)
	self.Nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
	return 1
}

// The repo holds no file of the thief's, as Dana's tablet lists it at its store.
func (self *userStart4World) requireNoThiefFile(ctx context.Context, t testing.TB, repoId *sdk.Id) {
	t.Helper()
	listing, err := self.Phone.app.Core().EvsClient().Repo(sidecar.Id(repoId.Bytes())).List(ctx, &sidecar.EvsReadArgs{Fresh: true})
	if err != nil {
		t.Fatalf("list Dana's notes: %v", err)
	}
	names := []string{}
	for _, entry := range listing.Entries {
		names = append(names, string(entry.Name))
	}
	if !slices.Equal(names, []string{userStart4NotePath}) {
		t.Errorf("Dana's notes hold %q", names)
	}
}

// The network at the close: each device once, the notes' versions by the tablet, and the log's statements. mail is what
// the network's mail wrote before the phone came, and more what followed the phone's admission.
func (self *userStart4World) expected(repoId *sdk.Id, byteCounts []int, mail []string, more ...string) *caseNetwork {
	tablet := self.Phone.app.Core()
	expected := &caseNetwork{
		network: self.Network, client: tablet.ConfigFollower().Client(), community: self.Settings.Variant != userVariantHosted, reached: true,
		deviceNames: map[sidecar.Id]string{
			tablet.Identity().SidecarId: "tablet", self.Laptop.Binding.SidecarId: "laptop", self.identity.SidecarId: "phone",
		},
	}
	file := &caseRepoFile{repo: tablet.EvsClient().Repo(sidecar.Id(repoId.Bytes())), path: userStart4NotePath}
	for _, byteCount := range byteCounts {
		file.versions = append(file.versions, &caseFileWrite{deviceName: "tablet", byteCount: byteCount})
	}
	expected.files = []*caseRepoFile{file}
	admitter := "first device"
	if expected.community {
		admitter = "nas"
		expected.deviceNames[self.Nas.Binding.SidecarId] = admitter
		expected.statements = []string{"indexer_set by nas"}
	} else {
		expected.deviceNames[self.Owner.Sidecar().Identity().SidecarId] = admitter
	}
	expected.statements = append(expected.statements, "sidecar_admit by "+admitter, "sidecar_admit by "+admitter)
	if 0 < len(mail) {
		expected.statements = append(expected.statements, append([]string{"key_register by tablet"}, mail...)...)
		if !expected.community {
			// the least a mailbox draws; what it weighs sealed is the store's own
			expected.draws = map[string]int64{sidecar.QuotaMeterEvs: 1}
		}
	}
	expected.statements = append(expected.statements, "sidecar_admit by "+admitter)
	expected.statements = append(expected.statements, more...)
	expected.statements = append(expected.statements, "repo_create by tablet", "repo_grant by tablet", "sidecar_revoke by laptop")
	return expected
}
