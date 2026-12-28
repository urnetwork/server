//go:build sidecar_pending

package model

// Which removals end the sign-in that a device lived on (network_client_remove_sign_in.go, network_log_removal.go; owner
// decision 1592), on Postgres and Redis: the binding's columns, a device that rested for more than 30 days, one that took
// another's place on the same app, who may ask, and why; that what is told before a removal comes true; and where our
// servers hold the log, a new removal alone, never one that a restart, a base or a store that moves here reads again, and
// after a restore one from after the backup, also where the restored rows know the removal and not that its session ended.

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

const (
	testReasonLost       = bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST
	testReasonCompromise = bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_COMPROMISE
	testReasonRemoved    = bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED
)

// An app that a person signed in to: the sign-in, the app's own client, and its sidecar.
type testSignedInApp struct {
	signIn  *session.ClientSession
	device  *session.ClientSession
	sidecar *testRemoveSignedDevice
}

func newTestSignedInApp(t testing.TB, owner *clientOwnerFixture) *testSignedInApp {
	t.Helper()
	_, signIn := owner.login(t, owner.authCode(t, owner.root))
	device, app := newTestRemoveSignedApp(t, owner.ctx, signIn)
	return &testSignedInApp{signIn: signIn, device: device, sidecar: app}
}

// Requires the app's own client and its sign-in to be over, or to stand.
func (self *testSignedInApp) requireSignedIn(t testing.TB, name string, signedIn bool) {
	t.Helper()
	ctx := self.device.Ctx
	if active := testEffectsClientActive(t, ctx, *self.device.ByJwt.ClientId); active != signedIn {
		t.Errorf("%s: the app's own client is active: %v", name, active)
	}
	if err := session.ValidateByJwtState(ctx, self.signIn.ByJwt, false); (err == nil) != signedIn {
		t.Errorf("%s: the sign-in's token: %v", name, err)
	}
}

// What a sidecar's newest binding keeps of its sign-in.
func testBindingSignIn(t testing.TB, ctx context.Context, sidecarId server.Id) (deviceClientId *server.Id, sessionId *server.Id) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT device_client_id, session_id FROM sidecar_identity_binding WHERE sidecar_id = $1 ORDER BY generation DESC LIMIT 1`,
			sidecarId,
		).Scan(&deviceClientId, &sessionId))
	})
	return
}

func requireTestId(t testing.TB, name string, got *server.Id, want *server.Id) {
	t.Helper()
	if (got == nil) != (want == nil) || got != nil && *got != *want {
		t.Errorf("%s: %v, want %v", name, got, want)
	}
}

// Posts signed as the device, with the devices its log admits, requiring the removal to be taken.
func (self *testRemoveSignedDevice) removeAdmitting(t testing.TB, signed []byte, admitted ...server.Id) {
	t.Helper()
	result, err := RemoveNetworkClient(&RemoveNetworkClientArgs{Signed: signed, Admitted: admitted}, self.session)
	if err != nil || result == nil || result.Error != nil {
		t.Fatalf("remove: %v %+v", err, result)
	}
}

// What a person would be told before the device removes sidecarId, with the devices its log admits.
func (self *testRemoveSignedDevice) preview(t testing.TB, sidecarId server.Id, admitted ...server.Id) *RemovalSignOut {
	t.Helper()
	signOut, ok, err := PreviewRemovalSignOut(self.session, sidecarId, admitted)
	if err != nil || !ok || signOut == nil {
		t.Fatalf("the preview: %v %v", ok, err)
	}
	return signOut
}

// Requires what would be told: whether a removal as lost, and one as used by somebody else, signs the app out.
func (self *testRemoveSignedDevice) requirePreview(t testing.TB, name string, sidecarId server.Id, want RemovalSignOut, admitted ...server.Id) {
	t.Helper()
	if signOut := self.preview(t, sidecarId, admitted...); *signOut != want {
		t.Errorf("%s: told %+v, want %+v", name, *signOut, want)
	}
}

// A binding names the app's own client and its session for a person's device, the session alone for one that is
// top-level, and nothing for a client that lives on no person's sign-in; and it follows its client to a later sign-in.
func TestSidecarBindingNamesItsSignIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		owner := newClientOwnerFixture(t)
		owner.pushPreview(t)
		defer session.Testing_SetSessionCreationEnabled(true)()

		app := newTestSignedInApp(t, owner)
		deviceClientId, sessionId := testBindingSignIn(t, owner.ctx, app.sidecar.sidecarId)
		requireTestId(t, "an app's client", deviceClientId, app.device.ByJwt.ClientId)
		requireTestId(t, "an app's session", sessionId, app.signIn.ByJwt.SessionId)

		browser := newTestRemoveSignedDevice(t, owner.ctx, app.signIn, false)
		deviceClientId, sessionId = testBindingSignIn(t, owner.ctx, browser.sidecarId)
		requireTestId(t, "a browser's client", deviceClientId, nil)
		requireTestId(t, "a browser's session", sessionId, app.signIn.ByJwt.SessionId)

		for name, sidecarId := range map[string]server.Id{
			"an ephemeral client": newTestRemoveSignedDevice(t, owner.ctx, app.signIn, true).sidecarId,
			"a sidecar's child":   newTestRemoveSignedDevice(t, owner.ctx, app.sidecar.session, false).sidecarId,
		} {
			deviceClientId, sessionId = testBindingSignIn(t, owner.ctx, sidecarId)
			requireTestId(t, name+"'s client", deviceClientId, nil)
			requireTestId(t, name+"'s session", sessionId, nil)
		}

		// the browser's client signs in again
		later, _ := owner.login(t, owner.authCode(t, owner.root))
		credential := *browser.byJwt
		credential.SessionId, credential.CreateTime = later.SessionId, later.CreateTime
		server.Tx(owner.ctx, func(tx server.PgTx) {
			server.Raise(session.AssociateSessionClientInTx(owner.ctx, tx, &credential, true))
		})
		_, sessionId = testBindingSignIn(t, owner.ctx, browser.sidecarId)
		requireTestId(t, "a browser's session after another sign-in", sessionId, later.SessionId)
	})
}

// A device whose Sidecar rested for more than 30 days, so that the reap deleted its client, is signed out by its removal
// as any other is, and the device that removed it stays.
func TestRemoveClientSignedSignsOutARestedDevice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		owner := newClientOwnerFixture(t)
		owner.pushPreview(t)
		defer session.Testing_SetSessionCreationEnabled(true)()
		rested := newTestSignedInApp(t, owner)

		// the children alone: the app itself is still in use
		now := server.NowUtc()
		RemoveDisconnectedNetworkClients(owner.ctx, now.Add(-time.Hour), now.Add(time.Hour), now.Add(-TopLevelClientIdleExpiration))
		if countRows(owner.ctx, `SELECT COUNT(*) FROM network_client WHERE client_id = $1`, rested.sidecar.clientId) != 0 {
			t.Fatal("the rested sidecar's client was not reaped")
		}
		rested.requireSignedIn(t, "before its removal", true)

		keeper := newTestSignedInApp(t, owner)
		keeper.sidecar.requirePreview(t, "before its removal", rested.sidecar.sidecarId, RemovalSignOut{Lost: true, Compromise: true})
		rested.requireSignedIn(t, "told, and not removed", true)
		keeper.sidecar.remove(t, keeper.sidecar.sidecarRevoke(t, owner.networkId, rested.sidecar.sidecarId, testReasonLost))
		rested.requireSignedIn(t, "removed after its rest", false)
		keeper.requireSignedIn(t, "the device that removed it", true)
		keeper.sidecar.requirePreview(t, "signed out already", rested.sidecar.sidecarId, RemovalSignOut{})
		keeper.sidecar.requirePreview(t, "a device nobody knows", server.NewId(), RemovalSignOut{})
	})
}

// Somebody starts over on an app and doesn't open Sidecar there for more than 30 days, so the new device's client is
// reaped. The old entry's removal still leaves them signed in, for the log admits the new device; without that it doesn't.
func TestRemoveClientSignedLeavesWhatARestedNewDeviceLivesOn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		owner := newClientOwnerFixture(t)
		owner.pushPreview(t)
		defer session.Testing_SetSessionCreationEnabled(true)()
		kept, ended := newTestSignedInApp(t, owner), newTestSignedInApp(t, owner)
		next := newTestRemoveSignedDevice(t, owner.ctx, kept.device, false)
		newTestRemoveSignedDevice(t, owner.ctx, ended.device, false)

		now := server.NowUtc()
		RemoveDisconnectedNetworkClients(owner.ctx, now.Add(-time.Hour), now.Add(time.Hour), now.Add(-TopLevelClientIdleExpiration))
		if countRows(owner.ctx, `SELECT COUNT(*) FROM network_client WHERE client_id = $1`, next.clientId) != 0 {
			t.Fatal("the rested new device's client was not reaped")
		}

		keeper := newTestSignedInApp(t, owner)
		admitted := []server.Id{keeper.sidecar.sidecarId, next.sidecarId}
		keeper.sidecar.requirePreview(t, "the log admits the rested new device", kept.sidecar.sidecarId, RemovalSignOut{Compromise: true}, admitted...)
		keeper.sidecar.removeAdmitting(t, keeper.sidecar.sidecarRevoke(t, owner.networkId, kept.sidecar.sidecarId, testReasonLost), admitted...)
		kept.requireSignedIn(t, "the log admits the rested new device", true)

		keeper.sidecar.requirePreview(t, "no log admits the rested new device", ended.sidecar.sidecarId, RemovalSignOut{Lost: true, Compromise: true}, admitted...)
		keeper.sidecar.removeAdmitting(t, keeper.sidecar.sidecarRevoke(t, owner.networkId, ended.sidecar.sidecarId, testReasonLost), admitted...)
		ended.requireSignedIn(t, "no log admits the rested new device", false)
	})
}

// A person who starts over on the same app has a new device there, and the old one's removal leaves them signed in where
// the signer's log admits the new one. One that no log admits keeps nothing: whoever holds the removed device can bind it.
// Nor does an admitted one after compromise.
func TestRemoveClientSignedLeavesWhatAnAdmittedDeviceLivesOn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		owner := newClientOwnerFixture(t)
		owner.pushPreview(t)
		defer session.Testing_SetSessionCreationEnabled(true)()
		keeper := newTestSignedInApp(t, owner)

		for _, one := range []struct {
			name     string
			reason   bridge.SidecarRevokeReason
			admitted bool
			signedIn bool
		}{
			{name: "the log admits the new device", reason: testReasonLost, admitted: true, signedIn: true},
			{name: "no log admits it", reason: testReasonLost},
			{name: "somebody may have used the old one", reason: testReasonCompromise, admitted: true},
		} {
			old := newTestSignedInApp(t, owner)
			next := newTestRemoveSignedDevice(t, owner.ctx, old.device, false)
			// what the list always holds: the signer, and here the removed device too, which it must not
			admitted := []server.Id{keeper.sidecar.sidecarId, old.sidecar.sidecarId}
			if one.admitted {
				admitted = append(admitted, next.sidecarId)
			}
			keeper.sidecar.requirePreview(t, one.name, old.sidecar.sidecarId, RemovalSignOut{Lost: !one.admitted, Compromise: true}, admitted...)
			// the new device itself signs neither removal out of its own app
			next.requirePreview(t, one.name+", asked on the new device", old.sidecar.sidecarId, RemovalSignOut{})
			keeper.sidecar.removeAdmitting(t, keeper.sidecar.sidecarRevoke(t, owner.networkId, old.sidecar.sidecarId, one.reason), admitted...)
			old.requireSignedIn(t, one.name, one.signedIn)
			if clientActive, _ := old.sidecar.standing(t, owner.ctx); clientActive {
				t.Errorf("%s: the removed sidecar's client is active", one.name)
			}
			if clientActive, _ := next.standing(t, owner.ctx); clientActive != one.signedIn {
				t.Errorf("%s: the new sidecar's client is active: %v", one.name, clientActive)
			}
		}
		keeper.requireSignedIn(t, "the device that removed them", true)
	})
}

// What tidies a list away signs nobody out, and a device that was taken out so and is then said to have been used by
// somebody else loses its sign-in.
func TestRemoveClientSignedSignsOutByItsReason(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		owner := newClientOwnerFixture(t)
		owner.pushPreview(t)
		defer session.Testing_SetSessionCreationEnabled(true)()
		keeper, stale := newTestSignedInApp(t, owner), newTestSignedInApp(t, owner)

		keeper.sidecar.remove(t, keeper.sidecar.sidecarRevoke(t, owner.networkId, stale.sidecar.sidecarId, testReasonRemoved))
		if clientActive, identityActive := stale.sidecar.standing(t, owner.ctx); clientActive || identityActive {
			t.Errorf("a tidied sidecar's client is active %v, its identity active %v", clientActive, identityActive)
		}
		stale.requireSignedIn(t, "tidied away", true)

		keeper.sidecar.remove(t, keeper.sidecar.sidecarRevoke(t, owner.networkId, stale.sidecar.sidecarId, testReasonCompromise))
		stale.requireSignedIn(t, "then said to have been used", false)
		keeper.requireSignedIn(t, "the device that removed it", true)
	})
}

// A device that came by an auth key removes no other one, whose approval nobody can check here, and takes itself out.
func TestRemoveClientSignedByAnAuthKeysDevice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		owner := newClientOwnerFixture(t)
		owner.pushPreview(t)
		defer session.Testing_SetSessionCreationEnabled(true)()
		person := newTestSignedInApp(t, owner)
		enrolled := newTestRemoveSignedDevice(t, owner.ctx, owner.root, false)
		server.Tx(owner.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(owner.ctx, `UPDATE network_client_owner SET auth_key_id = $2 WHERE client_id = $1`, enrolled.clientId, server.NewId()))
		})

		// api would refuse it, so nothing is told
		enrolled.requirePreview(t, "a device that came by an auth key", person.sidecar.sidecarId, RemovalSignOut{})
		if signOut, ok, err := PreviewRemovalSignOut(person.signIn, person.sidecar.sidecarId, nil); ok || err != nil {
			t.Errorf("a caller with no device was told %+v, %v", signOut, err)
		}
		requireRemoveSignedRefused(t, "the owner's device", &RemoveNetworkClientArgs{
			Signed: enrolled.sidecarRevoke(t, owner.networkId, person.sidecar.sidecarId, testReasonLost),
		}, enrolled.session, RemoveClientSignedCodeCallerAuthKey)
		if clientActive, identityActive := person.sidecar.standing(t, owner.ctx); !clientActive || !identityActive {
			t.Errorf("a refused removal left the client active %v, the identity active %v", clientActive, identityActive)
		}
		person.requireSignedIn(t, "after a refused removal", true)
		connect.AssertEqual(t, RefuseWaitingSidecar(owner.ctx, owner.networkId, enrolled.clientId, person.sidecar.sidecarId, true), SidecarWaitingRefusalCaller)

		enrolled.remove(t, enrolled.sidecarRevoke(t, owner.networkId, enrolled.sidecarId, testReasonRemoved))
		if clientActive, identityActive := enrolled.standing(t, owner.ctx); clientActive || identityActive {
			t.Errorf("it took itself out: the client active %v, the identity active %v", clientActive, identityActive)
		}
	})
}

// Loses the ends of the network's sessions alone, as a restore does whose older dump holds them and whose newer one holds
// the removals, with the sessions' store empty.
func testLoseSessionEnds(ctx context.Context, networkId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_session_operation WHERE network_id = $1`, networkId))
	})
	testingLoseRedis(ctx)
}

// Requires the session of the app's sign-in to stand in the stores, or to be over.
func (self *testSignedInApp) requireSession(t testing.TB, name string, stands bool) {
	t.Helper()
	byJwt := self.signIn.ByJwt
	if err := session.CheckSession(self.device.Ctx, byJwt.NetworkId, *byJwt.SessionId); (err == nil) != stands {
		t.Errorf("%s: the session: %v", name, err)
	}
}

// How many admin events the network has.
func testNetworkEventCount(ctx context.Context, networkId server.Id) int {
	return countRows(ctx, `SELECT COUNT(*) FROM network_admin_event WHERE network_id = $1`, networkId)
}

// A removal that the restored rows know, and whose session's end they lost, ends it again as its device sends it again,
// with no second event. Without a restore since it, the same bytes do nothing, and what was tidied away stays signed in.
func TestRemoveClientSignedEndsTheSessionAgainAfterARestore(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		owner := newClientOwnerFixture(t)
		owner.pushPreview(t)
		defer session.Testing_SetSessionCreationEnabled(true)()
		keeper, lost, stale := newTestSignedInApp(t, owner), newTestSignedInApp(t, owner), newTestSignedInApp(t, owner)
		lostSigned := keeper.sidecar.sidecarRevoke(t, owner.networkId, lost.sidecar.sidecarId, testReasonLost)
		staleSigned := keeper.sidecar.sidecarRevoke(t, owner.networkId, stale.sidecar.sidecarId, testReasonRemoved)
		keeper.sidecar.remove(t, lostSigned)
		keeper.sidecar.remove(t, staleSigned)
		lost.requireSession(t, "removed as lost", false)
		eventCount := testNetworkEventCount(owner.ctx, owner.networkId)

		restoredSince := func(since time.Time) func() {
			return server.Testing_PushSidecarConfig(fmt.Sprintf(
				"sidecar:\n  preview_networks: [%q]\n  restored_since: %s\n", owner.networkId, since.UTC().Format(time.RFC3339),
			))
		}
		testLoseSessionEnds(owner.ctx, owner.networkId)
		lost.requireSession(t, "as the older dump holds it", true)
		keeper.sidecar.remove(t, lostSigned)
		lost.requireSession(t, "sent again with no restore", true)
		func() {
			defer restoredSince(server.NowUtc().Add(time.Hour))()
			keeper.sidecar.remove(t, lostSigned)
			lost.requireSession(t, "sent again after a restore of a later backup", true)
		}()

		defer restoredSince(server.NowUtc().Add(-time.Hour))()
		keeper.sidecar.remove(t, lostSigned)
		keeper.sidecar.remove(t, staleSigned)
		lost.requireSession(t, "sent again after a restore", false)
		stale.requireSignedIn(t, "tidied away, and sent again after a restore", true)
		keeper.requireSignedIn(t, "the device that removed them", true)
		connect.AssertEqual(t, testNetworkEventCount(owner.ctx, owner.networkId), eventCount)
	})
}

// A log that our servers hold, whose sequencer names each new removal as api's does, and the network's owner signed in on
// the device that signs.
type testOwedLog struct {
	*testEffectsLog
	owner  *clientOwnerFixture
	keeper *testSignedInApp
	// the version of the log that admitted each device
	admitted map[server.Id]uint64
}

func newTestOwedLog(t testing.TB) *testOwedLog {
	t.Helper()
	installTestRevStore(t)
	t.Cleanup(session.Testing_SetSessionCreationEnabled(true))
	effects := newTestEffectsLog(t)
	byJwt := effects.removal.networkSession.ByJwt
	root := session.NewLocalClientSession(effects.ctx, "192.0.2.1:1", session.NewByJwt(byJwt.NetworkId, byJwt.UserId, byJwt.NetworkName, false, false))
	t.Cleanup(root.Cancel)
	self := &testOwedLog{
		testEffectsLog: effects,
		owner:          &clientOwnerFixture{ctx: effects.ctx, networkId: byJwt.NetworkId, userId: byJwt.UserId, root: root},
		admitted:       map[server.Id]uint64{},
	}
	self.owner.pushPreview(t)
	self.sequencer = self.process(self.cluster)
	_, signIn := self.owner.login(t, self.owner.authCode(t, root))
	device := newTestRemoveSignedAppClient(t, self.ctx, signIn)
	signer := bindTestRemoveSignedDevice(t, self.ctx, device, false, server.Id(self.world.OwnerSidecarId()), nil, 1, nil)
	self.keeper = &testSignedInApp{signIn: signIn, device: device, sidecar: signer}
	return self
}

// A fresh process over cluster, which names new removals.
func (self *testOwedLog) process(cluster sidecar.BlobCluster) *ConfigLogSequencer {
	settings := DefaultConfigLogSettings()
	settings.Clock = self.world.Clock()
	settings.OweRemoval = OweNetworkLogRemoval
	return NewConfigLogSequencer(cluster, settings, nil)
}

func (self *testOwedLog) admit(t testing.TB, device *testRemoveSignedDevice) {
	t.Helper()
	pin, err := self.post(self.ownerDeviceAdmit(t, sidecar.Id(device.sidecarId)))
	if err != nil {
		t.Fatalf("the admission: %v", err)
	}
	self.admitted[device.sidecarId] = pin.GetVersion()
}

// An app whose sidecar the log admits.
func (self *testOwedLog) app(t testing.TB) *testSignedInApp {
	t.Helper()
	app := newTestSignedInApp(t, self.owner)
	self.admit(t, app.sidecar)
	return app
}

// The owner's removal of the device. One for a compromise says since when, as it has to (DESIGN.md section 7.9's cascade):
// here since its admission.
func (self *testOwedLog) revoke(t testing.TB, device *testRemoveSignedDevice, reason bridge.SidecarRevokeReason) {
	t.Helper()
	var sinceN uint64
	if reason == testReasonCompromise {
		sinceN = self.admitted[device.sidecarId]
	}
	if _, err := self.post(self.world.SignAsOwner(bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
		Header: self.world.Header(), SidecarId: device.sidecarId.Bytes(), Reason: reason, SinceN: sinceN,
	})); err != nil {
		t.Fatalf("the removal: %v", err)
	}
}

// One run of the effects by sequencer, answering how many entries it applied.
func (self *testOwedLog) apply(t testing.TB, sequencer *ConfigLogSequencer) int {
	t.Helper()
	result, err := ApplyConfigLogEffects(self.ctx, sequencer, self.networkId, DefaultConfigLogEffectsSettings())
	if err != nil {
		t.Fatal(err)
	}
	return result.AppliedCount
}

// The removals whose effects are owed.
func (self *testOwedLog) owedCount(t testing.TB) (count int) {
	t.Helper()
	server.Db(self.ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(self.ctx, `SELECT COALESCE(SUM(cardinality(owed_removals)), 0) FROM network_log_hosted WHERE network_id = $1`, self.networkId).Scan(&count))
	})
	return
}

// A person starts over on an app: its old sidecar is removed while the log admits the new one, which later takes itself
// out, so the app is still signed in and nothing but the old entry could end that. The admin events are gone by then, as
// their retention leaves them.
func (self *testOwedLog) startedOver(t testing.TB) *testSignedInApp {
	t.Helper()
	app := self.app(t)
	next := newTestRemoveSignedDevice(t, self.ctx, app.device, false)
	self.admit(t, next)
	self.revoke(t, app.sidecar, testReasonLost)
	connect.AssertEqual(t, 0 < self.apply(t, self.sequencer), true)
	app.requireSignedIn(t, "the old device's removal", true)
	self.revoke(t, next, testReasonRemoved)
	self.apply(t, self.sequencer)
	app.requireSignedIn(t, "the new device's own leaving", true)
	connect.AssertEqual(t, self.owedCount(t), 0)
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, `DELETE FROM network_admin_event WHERE network_id = $1`, self.networkId))
	})
	return app
}

// A new removal signs its device out, also where the process that appended it is gone before its effects, and leaves the
// device that signed it. What tidies a list away doesn't, until the device is said to have been used by somebody else; and
// a removal for that spares no other device of the same app.
func TestAHostedRemovalSignsTheDeviceOut(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestOwedLog(t)
		lost, stale := self.app(t), self.app(t)
		connect.AssertEqual(t, self.owedCount(t), 0)

		self.revoke(t, lost.sidecar, testReasonLost)
		connect.AssertEqual(t, self.owedCount(t), 1)
		lost.requireSignedIn(t, "before its effects", true)
		self.apply(t, self.process(self.cluster))
		lost.requireSignedIn(t, "removed as lost", false)
		connect.AssertEqual(t, self.owedCount(t), 0)

		self.revoke(t, stale.sidecar, testReasonRemoved)
		self.apply(t, self.sequencer)
		if clientActive, identityActive := stale.sidecar.standing(t, self.ctx); clientActive || identityActive {
			t.Errorf("a tidied sidecar's client is active %v, its identity active %v", clientActive, identityActive)
		}
		stale.requireSignedIn(t, "tidied away", true)
		self.revoke(t, stale.sidecar, testReasonCompromise)
		self.apply(t, self.sequencer)
		stale.requireSignedIn(t, "then said to have been used", false)

		used := self.app(t)
		self.admit(t, newTestRemoveSignedDevice(t, self.ctx, used.device, false))
		self.revoke(t, used.sidecar, testReasonCompromise)
		self.apply(t, self.sequencer)
		used.requireSignedIn(t, "used by somebody else, with another device on the app", false)

		self.keeper.requireSignedIn(t, "the device that removed them", true)
		connect.AssertEqual(t, self.owedCount(t), 0)
	})
}

// A device that rested for more than 30 days is signed out here too.
func TestAHostedRemovalSignsOutARestedDevice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestOwedLog(t)
		rested := self.app(t)
		now := server.NowUtc()
		RemoveDisconnectedNetworkClients(self.ctx, now.Add(-time.Hour), now.Add(time.Hour), now.Add(-TopLevelClientIdleExpiration))
		if countRows(self.ctx, `SELECT COUNT(*) FROM network_client WHERE client_id = $1`, rested.sidecar.clientId) != 0 {
			t.Fatal("the rested sidecar's client was not reaped")
		}
		self.revoke(t, rested.sidecar, testReasonLost)
		self.apply(t, self.sequencer)
		rested.requireSignedIn(t, "removed after its rest", false)
	})
}

// A process that starts reads the whole log again, and an old removal whose admin event is gone signs nobody out.
func TestARestartSignsNobodyOut(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestOwedLog(t)
		app := self.startedOver(t)
		if self.apply(t, self.process(self.cluster)) == 0 {
			t.Fatal("the fresh process read no old entry again")
		}
		app.requireSignedIn(t, "after a restart", true)
	})
}

// Nor does a base that folds the removal, for the process that posted it or one that starts at it.
func TestABaseSignsNobodyOut(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestOwedLog(t)
		app := self.startedOver(t)
		if _, err := self.world.PostFold(testConfigLogSuiteSequencer{sequencer: self.sequencer}, nil); err != nil {
			t.Fatalf("the base: %v", err)
		}
		self.apply(t, self.sequencer)
		app.requireSignedIn(t, "after a base", true)
		self.apply(t, self.process(self.cluster))
		app.requireSignedIn(t, "after a base and a restart", true)
	})
}

// Has the rows stand as a backup from before the network's removals holds them, with nothing owed, and the sessions' store
// empty, as after the loss of a site.
func (self *testOwedLog) restoreBackup(t testing.TB) {
	t.Helper()
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, `UPDATE network_client SET active = true, deactivate_time = NULL WHERE network_id = $1`, self.networkId))
		server.RaisePgResult(tx.Exec(self.ctx, `UPDATE sidecar_identity SET status = $2, revoke_time = NULL WHERE network_id = $1`, self.networkId, SidecarIdentityStatusActive))
		server.RaisePgResult(tx.Exec(self.ctx, `DELETE FROM network_admin_event WHERE network_id = $1`, self.networkId))
		server.RaisePgResult(tx.Exec(self.ctx, `DELETE FROM network_session_operation WHERE network_id = $1`, self.networkId))
	})
	testingLoseRedis(self.ctx)
}

// Requires the app's own client and its session to stand in the stores, or to be over: past a process's own memory of
// what it refused before a restore.
func (self *testOwedLog) requireStands(t testing.TB, name string, app *testSignedInApp, stands bool) {
	t.Helper()
	if active := testEffectsClientActive(t, self.ctx, *app.device.ByJwt.ClientId); active != stands {
		t.Errorf("%s: the app's own client is active: %v", name, active)
	}
	if err := session.CheckSession(self.ctx, self.networkId, *app.signIn.ByJwt.SessionId); (err == nil) != stands {
		t.Errorf("%s: the session: %v", name, err)
	}
}

// The restore's walk of the log, with a backup made at since.
func (self *testOwedLog) reapply(t testing.TB, since time.Time) {
	t.Helper()
	settings := DefaultConfigLogEffectsSettings()
	settings.RestoredSince = since
	if _, err := ReapplyRemovalEffects(self.ctx, self.process(self.cluster), self.networkId, settings); err != nil {
		t.Fatal(err)
	}
}

// A removal from after the backup is a new one to the rows that came back: it ends its device's sign-in again, also where
// the sessions' store is empty. One from before the backup signs nobody out, and neither does a second walk.
func TestARestoredBackupEndsTheSignInsRemovedSince(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestOwedLog(t)
		// the sign-in that nothing but an old entry could end
		old := self.startedOver(t)
		self.world.Clock().Advance(time.Hour)
		backupTime := self.world.Clock().Now()
		self.world.Clock().Advance(time.Hour)
		since := self.app(t)
		self.revoke(t, since.sidecar, testReasonLost)
		self.apply(t, self.sequencer)
		self.requireStands(t, "removed after the backup", since, false)

		self.restoreBackup(t)
		self.requireStands(t, "as the backup holds it", since, true)
		self.reapply(t, backupTime)
		self.requireStands(t, "removed after the backup, applied again", since, false)
		self.requireStands(t, "removed before the backup", old, true)
		if clientActive, identityActive := old.sidecar.standing(t, self.ctx); clientActive || identityActive {
			t.Errorf("the sidecar removed before the backup: its client active %v, its identity active %v", clientActive, identityActive)
		}
		self.requireStands(t, "the device that removed them", self.keeper, true)
		self.reapply(t, backupTime)
		self.requireStands(t, "removed before the backup, walked again", old, true)

		// and the walks of the processes that start after the restore find every entry applied
		self.apply(t, self.process(self.cluster))
		self.requireStands(t, "after a restart", old, true)
	})
}

// The dump that holds the removals' events may be newer than the one that holds the sessions' ends. The restore's walk ends
// those sessions again, with no second event, and any other walk leaves an entry that was applied alone.
func TestARestoreEndsTheSessionsOfRemovalsItKnows(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestOwedLog(t)
		before := self.app(t)
		self.revoke(t, before.sidecar, testReasonLost)
		self.apply(t, self.sequencer)
		self.world.Clock().Advance(time.Hour)
		backupTime := self.world.Clock().Now()
		self.world.Clock().Advance(time.Hour)
		since := self.app(t)
		self.revoke(t, since.sidecar, testReasonLost)
		self.apply(t, self.sequencer)
		since.requireSession(t, "removed after the backup", false)
		eventCount := testNetworkEventCount(self.ctx, self.networkId)

		testLoseSessionEnds(self.ctx, self.networkId)
		self.apply(t, self.process(self.cluster))
		since.requireSession(t, "walked with no restore", true)
		self.reapply(t, backupTime)
		since.requireSession(t, "removed after the backup, applied again", false)
		before.requireSession(t, "removed before the backup", true)
		self.requireStands(t, "the device that removed them", self.keeper, true)
		connect.AssertEqual(t, testNetworkEventCount(self.ctx, self.networkId), eventCount)
	})
}

// While a restore holds api's routes the task applies nothing, so that the restore's own walk finds every entry new. Once
// the hold is cleared it applies what is left.
func TestTheEffectsTaskWaitsForTheRestore(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestOwedLog(t)
		defer InstallWorkerConfigLogSequencer(self.sequencer)()
		app := self.app(t)
		self.apply(t, self.sequencer)
		self.revoke(t, app.sidecar, testReasonLost)
		eventCount := testNetworkEventCount(self.ctx, self.networkId)
		run := func() error {
			_, err := ApplyConfigLogEffectsTask(&ApplyConfigLogEffectsArgs{NetworkId: self.networkId}, self.owner.root)
			return err
		}
		func() {
			defer server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  preview_networks: [%q]\n  restore_hold: true\n", self.networkId))()
			if err := run(); !errors.Is(err, errConfigLogEffectsRestoreHold) {
				t.Errorf("under the hold: %v", err)
			}
		}()
		connect.AssertEqual(t, testNetworkEventCount(self.ctx, self.networkId), eventCount)
		connect.AssertEqual(t, self.owedCount(t), 1)
		app.requireSignedIn(t, "under the hold", true)

		if err := run(); err != nil {
			t.Fatalf("after the hold: %v", err)
		}
		connect.AssertEqual(t, self.owedCount(t), 0)
		app.requireSignedIn(t, "after the hold", false)
	})
}

// A backup made between a removal and its effects names it as owed, whatever its time says. Restored, the removal takes
// the sidecar out and signs its app out, once.
func TestARestoredBackupEndsTheSignInsItOwes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestOwedLog(t)
		app := self.app(t)
		self.revoke(t, app.sidecar, testReasonLost)
		connect.AssertEqual(t, self.owedCount(t), 1)

		self.reapply(t, self.world.Clock().Now().Add(24*time.Hour))
		if clientActive, identityActive := app.sidecar.standing(t, self.ctx); clientActive || identityActive {
			t.Errorf("the restored sidecar's client is active %v, its identity active %v", clientActive, identityActive)
		}
		app.requireSignedIn(t, "after a restore", false)
		connect.AssertEqual(t, self.owedCount(t), 0)
	})
}

// A log that another store held brings its removals along. Here they take their sidecars out and sign nobody out, and a
// removal that lands after the move does.
func TestAMovedStoreSignsNobodyOut(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestOwedLog(t)
		// the store the log comes from names no removal: that is ours to do
		self.sequencer = self.freshSequencer()
		app, next := self.app(t), self.app(t)
		self.revoke(t, app.sidecar, testReasonLost)
		read, err := self.sequencer.Read(self.ctx, self.networkId, 0)
		if err != nil || read.More {
			t.Fatalf("the log to hand over: %v, more %v", err, read != nil && read.More)
		}

		here := self.process(testAdmissionFakeCluster(t))
		if _, err := here.Adopt(self.ctx, self.networkId, &ConfigLogAdoption{
			Genesis: read.SignedGenesis, Entries: read.Entries, Rows: read.Rows, ConfigPushes: self.world.ConfigPushes(0, 1),
		}, &ConfigLogAdoptCaller{SidecarId: self.world.OwnerSidecarId(), CheckGenesis: func(*bridge.Genesis) error { return nil }}); err != nil {
			t.Fatalf("the adoption: %v", err)
		}
		connect.AssertEqual(t, self.owedCount(t), 0)
		if self.apply(t, here) == 0 {
			t.Fatal("no entry of the adopted log had effects here")
		}
		if clientActive, identityActive := app.sidecar.standing(t, self.ctx); clientActive || identityActive {
			t.Errorf("the removed sidecar's client is active %v, its identity active %v", clientActive, identityActive)
		}
		app.requireSignedIn(t, "after the move", true)

		self.sequencer = here
		self.revoke(t, next.sidecar, testReasonLost)
		self.apply(t, here)
		next.requireSignedIn(t, "removed after the move", false)
	})
}
