//go:build sidecar_e2e && sidecar_pending && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/mailworld"
)

const userSite4Origin = "https://shop.example"

// The browser fixture checks its own committed document origins before ever
// asking the laptop for a vault entry. The CLI SITE-4 companion checks the
// shipped host and daemon, which expose status and events to browser callers.
type userSite4Browser struct {
	read func(context.Context, sidecar.Id) (*protocol.VaultEntry, error)
}

var errUserSite4Scope = errors.New("the fixture browser refused this document or credential kind")

// Only the fixture's top-level shop document can request the synthetic
// login and code. Passkey UI and browser fill transport have no shipped seam.
func (self *userSite4Browser) fill(ctx context.Context, topOrigin string, frameOrigin string, nested bool, kind string, entryId sidecar.Id, at time.Time) (string, error) {
	if kind != "login" && kind != "code" {
		return "", errUserSite4Scope
	}
	if nested || topOrigin != userSite4Origin || frameOrigin != userSite4Origin {
		return "", errUserSite4Scope
	}
	entry, err := self.read(ctx, entryId)
	if err != nil {
		return "", err
	}
	if entry == nil || entry.GetState() != protocol.VaultEntryState_VAULT_ENTRY_LIVE ||
		!slices.Contains(entry.GetUrls(), userSite4Origin+"/signin") {
		return "", errUserSite4Scope
	}
	if kind == "login" {
		return entry.GetPassword(), nil
	}
	code, _, err := sidecar.MailTotpCode(entry.GetTotp(), at)
	return code, err
}

// The data an extension would fill, beside SITE-4's journey (user_site_native_host_test.go): the real mail vault and a
// second enrolled device. The browser's policy is fixture code, since the extension has none yet.
func TestE2eSiteVaultHoldsWhatAFillNeeds(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	net := sidecartest.NewNet(ctx, nil)
	t.Cleanup(net.Close)
	world := mailworld.NewM8World(t, net, nil)
	laptopMail := world.OwnerMail
	shopSite := userSite4Origin + "/signin"
	burner, err := laptopMail.CreateBurner(ctx, &sidecar.MailBurnerCreateArgs{Site: shopSite})
	if err != nil || burner == nil || burner.Address == "" || burner.EntryId == (sidecar.Id{}) {
		t.Fatalf("create the synthetic shop burner: %v", err)
	}
	password := "synthetic-shop-login-" + sidecar.NewId().String()
	shopUrls := []string{shopSite}
	// RFC 4226's public test vector is inert outside the fixture.
	totp := &protocol.VaultTotp{
		Secret: []byte("12345678901234567890"), Algorithm: protocol.VaultTotpAlgorithm_VAULT_TOTP_SHA1,
		Digits: 6, Period: 30,
	}
	if _, err := laptopMail.UpdateVaultEntry(ctx, &sidecar.MailVaultEntryUpdate{
		EntryId: burner.EntryId, Password: &password, Urls: &shopUrls, Totp: totp,
	}); err != nil {
		t.Fatal(err)
	}
	otherTitle := "https://books.example/signin"
	otherUrls := []string{otherTitle}
	otherPassword := "synthetic-unrelated-login"
	other, err := laptopMail.UpdateVaultEntry(ctx, &sidecar.MailVaultEntryUpdate{
		Address: &burner.Address, Title: &otherTitle, Password: &otherPassword, Urls: &otherUrls,
	})
	if err != nil || other == nil {
		t.Fatalf("create the unrelated synthetic site entry: %v", err)
	}
	otherId, err := sidecar.IdFromBytes(other.GetEntryId())
	if err != nil {
		t.Fatal(err)
	}

	groupId, generation, ok := world.Mail.Gkm.Newest(world.MailboxId)
	if !ok || generation != 1 {
		t.Fatalf("expected the original mailbox generation, got %d", generation)
	}
	// Admit a fresh phone after both entries exist. The M8 receiver remains a
	// separate deposit-only device. This phone has its own signer and EVS store.
	admission := world.Admission
	phone := admission.Device("owner phone", world.Owner.MemberId)
	admission.AdmitDevice(world.Owner, phone, 0)
	admission.MustLand(admission.Sign(world.Owner, bridge.SignedType_SIGNED_OWNER_CONFIRM, admission.OwnerConfirm(phone)))
	if phone.SidecarId == world.Owner.SidecarId || phone.SidecarId == world.Receiver.SidecarId {
		t.Fatal("the fresh phone shares another fixture identity")
	}
	world.Install()
	signer := &sidecartest.FakeGkmSigner{SidecarId: phone.SidecarId, PrivateKey: phone.Key}
	phoneEvs := world.Mail.Device(signer, false, sidecartest.NewFakeStore().Root(), nil)
	phoneMail := world.MailClient(phone.SidecarId, phoneEvs, world.Engine(phone.SidecarId), nil, nil)
	if _, err := phoneMail.VaultEntry(ctx, burner.EntryId); !errors.Is(err, sidecar.ErrGkmKeyMissing) {
		t.Fatalf("the phone should lack the historical key before its fixture authorization is installed: %v", err)
	}
	world.InstallConsentedMailboxReader(phone)
	entry, err := phoneMail.VaultEntry(ctx, burner.EntryId)
	if err != nil || entry == nil || !bytes.Equal(entry.GetEntryId(), burner.EntryId.Bytes()) ||
		entry.GetAddress() != burner.Address || entry.GetPassword() != password || entry.GetTitle() != shopSite ||
		entry.GetState() != protocol.VaultEntryState_VAULT_ENTRY_LIVE || !slices.Equal(entry.GetUrls(), shopUrls) {
		t.Fatalf("the fresh phone did not read the pre-enrollment live shop entry: %v", err)
	}
	if nextGroup, nextGeneration, ok := world.Mail.Gkm.Newest(world.MailboxId); !ok || nextGroup != groupId || nextGeneration != generation {
		t.Fatal("the phone read changed the historical mailbox group or generation")
	}

	reads := 0
	browser := &userSite4Browser{read: func(ctx context.Context, entryId sidecar.Id) (*protocol.VaultEntry, error) {
		reads++
		return laptopMail.VaultEntry(ctx, entryId)
	}}
	codeTime := time.Unix(59, 0)
	for _, expectation := range []struct {
		kind  string
		value string
	}{{"login", password}, {"code", "287082"}} {
		value, err := browser.fill(ctx, userSite4Origin, userSite4Origin, false, expectation.kind, burner.EntryId, codeTime)
		if err != nil || value != expectation.value {
			t.Fatalf("the matching document could not fill its synthetic %s: %v", expectation.kind, err)
		}
	}
	if reads != 2 {
		t.Fatalf("expected two scoped reads, got %d", reads)
	}
	for _, denied := range []struct {
		top    string
		frame  string
		nested bool
		kind   string
	}{
		{"https://shop.example.lookalike.example", "https://shop.example.lookalike.example", false, "login"},
		{userSite4Origin, "https://frame.example", true, "code"},
		{"https://attacker.example", userSite4Origin, true, "login"},
		{userSite4Origin, userSite4Origin, true, "login"},
		{"http://shop.example", "http://shop.example", false, "login"},
		{userSite4Origin, userSite4Origin, false, "passkey"},
	} {
		value, err := browser.fill(ctx, denied.top, denied.frame, denied.nested, denied.kind, burner.EntryId, codeTime)
		if value != "" || !errors.Is(err, errUserSite4Scope) || reads != 2 {
			t.Fatalf("the fixture read or filled a refused %s request from %q in %q", denied.kind, denied.frame, denied.top)
		}
	}
	value, err := browser.fill(ctx, userSite4Origin, userSite4Origin, false, "login", otherId, codeTime)
	if value != "" || !errors.Is(err, errUserSite4Scope) || reads != 3 {
		t.Fatal("the shop fixture filled an entry belonging to the unrelated site")
	}
	// An unavailable credential source may never trigger cached fills.
	unavailable := errors.New("fixture credential source disconnected")
	browser.read = func(context.Context, sidecar.Id) (*protocol.VaultEntry, error) { return nil, unavailable }
	value, err = browser.fill(ctx, userSite4Origin, userSite4Origin, false, "login", burner.EntryId, codeTime)
	if value != "" || !errors.Is(err, unavailable) {
		t.Fatal("the disconnected fixture filled from a previous credential read")
	}
	t.Log("M8 vault: independent phone live read, exact shop login and RFC code, frame/lookalike refusals, no stale fill")
}
