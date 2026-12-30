//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The switch at ur.io that lets the agents of one enclave use the person's own provider keys (DESIGN-COMPUTE 56.4, OWN-3), on
// the page's own build: the Bridge's view, the core in the page's Worker, and the key origin's sheet that asks before it goes on.
// The enclave is a device of the network that the person's first device admitted, as a launch does once its evidence passed. No
// machine is under it and no provider is called.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

const (
	siteKeysEnclave = "build1"
	siteKeysLife    = 24 * time.Hour

	// what the key origin's sheet says of the act, and of who could read the keys there
	siteKeysAct    = "Gives an enclave a copy of your provider keys, for its agents to use"
	siteKeysReader = "On Cathedral, URnetwork’s account key and Cathedral’s staff could read your provider keys."
)

// Sam's network with a provider key and an enclave, and ur.io open on the Bridge.
type siteKeys struct {
	*userSite3
	privacy *userVariantPrivacy
	// the key as Sam typed it, and the repo it is kept in
	secret string
	keyId  sidecar.Id
	// the enclave, and its own device
	enclaveId sidecar.Id
	enclave   *sidecart3.T3Device
	// the Bridge's view on the page
	view string
}

// What the Bridge shows of the enclave whose page is open.
type siteKeysCard struct {
	Id           string                         `json:"id"`
	Version      int64                          `json:"version"`
	Name         string                         `json:"name"`
	ProviderKeys *sdk.SidecarBridgeProviderKeys `json:"provider_keys"`
}

// Sam's network, his vault, and the page of a browser that he admitted.
func openSiteKeys(t testing.TB) (*siteKeys, context.Context) {
	t.Helper()
	settings, pageSettings := DefaultUserVariantSettings(userVariantHosted), DefaultSitePageSettings()
	settings.Configure = append(settings.Configure, admitSitePageOrigin)
	self := &siteKeys{privacy: newUserVariantPrivacy(t), userSite3: &userSite3{keep: pageSettings.keepCredentials(settings)}}
	self.userVariantWorld = newUserVariantWorld(t, settings)
	ctx, cancel := self.World.StepContext(t.Context(), 6*time.Minute)
	userVariantCleanup(t, cancel)
	self.awaitVault(ctx, t)
	self.openPage(ctx, t, pageSettings)
	return self, ctx
}

// Sam connects a provider's key on his phone. The provider isn't asked, so the phone keeps it as one that wasn't checked.
func (self *siteKeys) connect(ctx context.Context, t testing.TB) {
	t.Helper()
	core := self.Phone.app.Core()
	text, err := core.ProviderKeyText(ctx, sidecar.ProviderKeyAnthropic, "en")
	if err != nil {
		t.Fatal(err)
	}
	if err := core.AckComputeDisclosure(ctx, &sidecar.ComputeDisclosureAckArgs{Id: text.Id, Version: text.Version, Origin: sidecar.SidecarActConfirmed}); err != nil {
		t.Fatalf("say yes to what the provider reads: %v", err)
	}
	store, err := core.ProviderKeyStore()
	if err != nil {
		t.Fatal(err)
	}
	self.secret = "sk-ant-" + self.privacy.Canary("provider key")
	entry, err := store.Save(ctx, &sidecar.ProviderKeySaveArgs{Confirmed: true, Provider: sidecar.ProviderKeyAnthropic, Key: []byte(self.secret),
		Check: sidecar.ProviderKeyCheckUnchecked})
	if err != nil {
		t.Fatalf("connect the key on the phone: %v", err)
	}
	self.keyId = entry.RepoId
}

// An agents' enclave of Sam's at Cathedral, which his first device admits and his vault lists as running.
func (self *siteKeys) addEnclave(ctx context.Context, t testing.TB) {
	t.Helper()
	devices, err := self.Network.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Name: siteKeysEnclave, Count: 1, Settings: func(_ string, settings *sidecar.SidecarSettings) {
		settings.Attest.FetchBaseUrls = nil
	}})
	if err != nil {
		t.Fatalf("enroll the enclave: %v", err)
	}
	self.enclave, self.enclaveId = devices[0], sidecar.NewEnclaveId()
	identity := self.enclave.Sidecar().Identity()
	if _, err := self.Network.FileStatement(ctx, self.Owner, bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
		NetworkId: identity.NetworkId.Bytes(), SidecarId: identity.SidecarId.Bytes(), MemberId: self.Network.MemberId().Bytes(),
		IdentityPublicKey: identity.IdentityPublicKey, IdentityAlg: model.SidecarIdentityAlgDouble,
		TagIds:       [][]byte{sidecar.EnclaveTagAtom().Bytes(), sidecar.EnclaveIdTagAtom(self.enclaveId).Bytes()},
		Capabilities: uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_ENCLAVE),
		NotAfter:     time.Now().Add(siteKeysLife).UnixMilli(),
	}); err != nil {
		t.Fatalf("admit the enclave: %v", err)
	}
	if err := self.Network.Follow(ctx, devices); err != nil {
		t.Fatalf("follow the network in the enclave: %v", err)
	}
	// its daemon applies its way out before it runs anything, and knows itself for an enclave's by that
	remove, err := self.enclave.Sidecar().InstallWebFetchEnclaveEgress(userPlanEnclaveRoute{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remove)
	saveUserEnclave(t, ctx, self.Phone.app.Core(), identity.SidecarId, &sidecar.EnclaveSettingsFile{
		EnclaveId: self.enclaveId, Name: siteKeysEnclave, Role: "agents", Provider: sidecar.EnclaveProviderCathedral, Egress: string(sidecar.EnclaveEgressDirect),
	})
}

// One act on the Bridge's view, whose outcome its next state shows.
func (self *siteKeys) act(ctx context.Context, t testing.TB, action string, args map[string]any) {
	t.Helper()
	if reply := self.page.Request(ctx, t, "chat", "view_act", map[string]any{"view": self.view, "controller": "bridge", "action": action, "args": args}); !reply.Ok {
		t.Fatalf("%s on the Bridge at ur.io: %s\n%s", action, reply.raw, self.page.diagnosis())
	}
}

// Sam opens the Bridge at ur.io, and the enclave's page there.
func (self *siteKeys) openCard(ctx context.Context, t testing.TB) {
	t.Helper()
	opened := struct {
		View struct {
			Id string `json:"id"`
		} `json:"view"`
	}{}
	self.page.Do(ctx, t, "chat", "view_open", map[string]any{"controller": "bridge", "args": map[string]any{}}, &opened)
	self.view = opened.View.Id
	key, last := "", ""
	if err := self.page.await(ctx, func() bool {
		shown := struct {
			View struct {
				Snapshot struct {
					DeviceRows []*sdk.SidecarBridgeDeviceRow `json:"device_rows"`
				} `json:"snapshot"`
			} `json:"view"`
		}{}
		last = self.read(ctx, t, &shown)
		for _, row := range shown.View.Snapshot.DeviceRows {
			// the one enclave there is: this network's list has no names for devices
			if row.EnclaveStateId != "" {
				key = row.Key
			}
		}
		return key != ""
	}); err != nil {
		t.Fatalf("the Bridge at ur.io doesn't list the enclave: %v\n%s\n%s", err, last, self.page.diagnosis())
	}
	self.act(ctx, t, "openDevice", map[string]any{"device_id": key})
}

// Reads the view's whole state into shown, and answers it as it came.
func (self *siteKeys) read(ctx context.Context, t testing.TB, shown any) string {
	t.Helper()
	reply := self.page.Request(ctx, t, "chat", "view_read", map[string]any{"view": self.view})
	if !reply.Ok {
		t.Fatalf("the Bridge at ur.io: %s\n%s", reply.raw, self.page.diagnosis())
	}
	reply.into(t, shown)
	return string(reply.raw)
}

// The enclave's page once its switch stands as wanted.
func (self *siteKeys) awaitSwitch(ctx context.Context, t testing.TB, what string, wanted func(keys *sdk.SidecarBridgeProviderKeys) bool) *siteKeysCard {
	t.Helper()
	var card *siteKeysCard
	if err := self.page.await(ctx, func() bool {
		shown := struct {
			View struct {
				Snapshot struct {
					Enclave *siteKeysCard `json:"enclave"`
				} `json:"snapshot"`
			} `json:"view"`
		}{}
		self.read(ctx, t, &shown)
		card = shown.View.Snapshot.Enclave
		return card != nil && card.ProviderKeys != nil && wanted(card.ProviderKeys)
	}); err != nil {
		shown, _ := json.Marshal(card)
		t.Fatalf("%s: the enclave's page at ur.io shows %s: %v\n%s", what, shown, err, self.page.diagnosis())
	}
	return card
}

// Sam turns the switch on and says yes on the page, which brings the key origin's sheet. It names what is given, to which
// enclave, and who could read it there. He presses there, and the answer is what he read.
func (self *siteKeys) turnOn(ctx context.Context, t testing.TB, card *siteKeysCard, press string) *siteKeysCard {
	t.Helper()
	self.act(ctx, t, "setEnclaveProviderKeys", map[string]any{"id": card.Id, "version": card.Version, "on": true})
	asked := self.awaitSwitch(ctx, t, "the switch turned on", func(keys *sdk.SidecarBridgeProviderKeys) bool { return keys.StepId == sdk.SidecarBridgeStepConfirm })
	if asked.ProviderKeys.IsOn || asked.ProviderKeys.WarningId != sdk.SidecarBridgeProviderKeysCathedral {
		t.Errorf("the page asks about %+v", asked.ProviderKeys)
	}
	self.requireOn(ctx, t, "before Sam has said yes", false)
	self.act(ctx, t, "confirmEnclaveProviderKeys", map[string]any{"id": card.Id})
	sheet := self.page.PressSheet(ctx, t, "chat", press)
	for _, words := range []string{siteKeysAct, siteKeysEnclave, siteKeysReader} {
		if !strings.Contains(sheet.Words, words) {
			t.Errorf("the key origin's sheet doesn't say %q:\n%s", words, sheet.Words)
		}
	}
	return self.awaitSwitch(ctx, t, "after "+press, func(keys *sdk.SidecarBridgeProviderKeys) bool { return keys.StepId == "" })
}

// What another device of Sam's reads of the switch.
func (self *siteKeys) requireOn(ctx context.Context, t testing.TB, when string, on bool) {
	t.Helper()
	userRecoveryWait(ctx, t, when+", the switch on Sam's phone", func() (bool, error) {
		view, err := self.Phone.app.Core().ProviderKeyEnclave(ctx, self.enclaveId)
		return err == nil && view.On == on && view.KeyCount == 1, fmt.Errorf("%+v: %w", view, err)
	})
}

// What the enclave's daemon has of Sam's key for one call: the key as he typed it, or an error.
func (self *siteKeys) opened(ctx context.Context) (string, error) {
	store, err := self.enclave.Sidecar().ProviderKeyStore()
	if err != nil {
		return "", err
	}
	opened, err := store.Open(ctx, self.keyId, false)
	if err != nil {
		return "", err
	}
	defer opened.Clear()
	return string(opened.Key()), nil
}

// The enclave opens Sam's key, or is no device that holds it. Its copy is one that it asks his devices for: it and his
// phone sync what they keep sealed, as each does by itself every few minutes.
func (self *siteKeys) requireOpens(ctx context.Context, t testing.TB, when string, opens bool) {
	t.Helper()
	keepers := []*sidecar.DeviceSealKeeper{}
	for _, device := range []*sidecar.Sidecar{self.enclave.Sidecar(), self.Phone.app.Core()} {
		keeper, err := device.DeviceSealKeeper()
		if err != nil {
			t.Fatal(err)
		}
		keepers = append(keepers, keeper)
	}
	userRecoveryWait(ctx, t, when+", Sam's key in the enclave", func() (bool, error) {
		synced := []error{}
		for _, keeper := range keepers {
			_, err := keeper.SyncRepo(ctx, self.keyId)
			synced = append(synced, err)
		}
		key, err := self.opened(ctx)
		said := fmt.Errorf("a key of %d characters: %w", len(key), errors.Join(append(synced, err)...))
		if opens {
			return err == nil && key == self.secret, said
		}
		return errors.Is(err, sidecar.ErrProviderKeyDevice), said
	})
}

// Sam lets the agents of his enclave use his provider key, at ur.io. The enclave opens none while its switch is off. A yes on the
// page alone changes nothing: he cancels the key origin's sheet, and the switch stays off. With his passkey it goes on, his phone
// says so and the enclave opens the key. Turning it off again asks nothing, and the enclave opens it no more. The page is told
// nothing of the key.
func TestE2eSitePageLetsAnEnclaveUseKeys(t *testing.T) {
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		self, ctx := openSiteKeys(t)
		self.connect(ctx, t)
		self.addEnclave(ctx, t)
		self.openCard(ctx, t)
		card := self.awaitSwitch(ctx, t, "the enclave's page", func(keys *sdk.SidecarBridgeProviderKeys) bool {
			return keys.CanChange && !keys.IsOn && keys.StepId == ""
		})
		if card.Id != self.enclaveId.String() || card.Name != siteKeysEnclave {
			t.Fatalf("ur.io opened %+v for the enclave %s", card, self.enclaveId)
		}
		self.requireOpens(ctx, t, "with the switch off", false)

		card = self.turnOn(ctx, t, card, siteDialogCancel)
		if card.ProviderKeys.IsOn {
			t.Errorf("the switch is on though Sam cancelled: %+v", card.ProviderKeys)
		}
		self.requireOn(ctx, t, "after Sam cancelled", false)
		self.requireOpens(ctx, t, "after Sam cancelled", false)

		card = self.turnOn(ctx, t, card, siteDialogConfirm)
		if !card.ProviderKeys.IsOn {
			t.Fatalf("the switch is off though Sam's passkey confirmed it: %+v\n%s", card.ProviderKeys, self.page.diagnosis())
		}
		self.requireOn(ctx, t, "after his passkey", true)
		self.requireOpens(ctx, t, "after his passkey", true)

		card = self.awaitSwitch(ctx, t, "the switch that is on", func(keys *sdk.SidecarBridgeProviderKeys) bool { return keys.IsOn && keys.StepId == "" })
		self.act(ctx, t, "setEnclaveProviderKeys", map[string]any{"id": card.Id, "version": card.Version, "on": false})
		card = self.awaitSwitch(ctx, t, "the switch turned off", func(keys *sdk.SidecarBridgeProviderKeys) bool { return !keys.IsOn && keys.StepId == "" })
		if sheet := self.page.Sheet(ctx, t, "chat"); sheet.Words != "" {
			t.Errorf("turning it off asks:\n%s", sheet.Words)
		}
		self.requireOn(ctx, t, "once it is off", false)
		self.requireOpens(ctx, t, "once it is off", false)

		self.keep(self.page)
		self.page.RequireNoKey(ctx, t)
		self.privacy.Check(ctx, t)
	})
}
