//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Dana's mail in the notice cases: her laptop, which receives it, and her phone, whose app shows it. NOTICE-11,
// NOTICE-12 and NOTICE-13 start here.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

// What a case changes of Dana's setup.
type notice11HomeSettings struct {
	// Her address's local part.
	LocalPart string
	// Her computers, the first the laptop that receives her mail. At least one.
	DeviceCount int
	// Every computer writes the search index beside what it saves, and the laptop may answer her other devices' searches.
	Searchable bool
	// What her laptop's gate lets through as if she had approved it there.
	LaptopApproves []sidecar.SidecarActionKind
	// The laptop's mail.
	Mail *WorldMailSettings
	// Opens her phone's app; nil opens it as a stock phone does.
	OpenApp func(testing.TB, *userSdkPhone) *sdk.Sidecar
	// Her phone's face or fingerprint, registered as she sets the phone up; nil for a phone with none.
	Face *userHumanAuthenticator
}

// The values the case runs with.
func defaultNotice11HomeSettings() *notice11HomeSettings {
	return &notice11HomeSettings{
		LocalPart: "dana", DeviceCount: 1, LaptopApproves: []sidecar.SidecarActionKind{sidecar.SidecarActionAliasCreate},
		Mail: DefaultWorldMailSettings(),
	}
}

// Dana's laptop and phone on one network, her mail on and her address known to the internet.
type notice11Home struct {
	world      *World
	settings   *notice11HomeSettings
	team       *WorldTeam
	laptop     *sidecart3.T3Device
	laptopGate *worldDeviceGate
	laptopMail *sidecar.MailClient
	phone      *userSdkPhone
	address    string
	mailboxId  sidecar.Id
	dns        *WorldMailDns
	delivered  int
}

// Opens Dana's network of her computers and her phone with mail on. The caller closes the phone.
func openNotice11Home(ctx context.Context, t testing.TB, world *World, space *sdk.NetworkSpace, settings *notice11HomeSettings) *notice11Home {
	t.Helper()
	teamSettings := DefaultWorldTeamSettings()
	teamSettings.Name, teamSettings.OwnerDeviceCount, teamSettings.Tags = "dana-mail", settings.DeviceCount, []string{"mail"}
	teamSettings.OwnerDeviceSettings = func(name string, deviceSettings *sidecar.SidecarSettings) {
		deviceSettings.Search.RemoteServe = settings.Searchable && name == teamSettings.Name+"-0"
	}
	teamSettings.Grants = defaultWorldSmokeMailSettings().AclGrants
	teamSettings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, teamSettings)
	if err != nil {
		t.Fatalf("open Dana's network: %v", err)
	}
	if err := worldAgeNetwork(ctx, team.NetworkId, defaultWorldSmokeMailSettings().SenderNetworkAge); err != nil {
		t.Fatal(err)
	}
	self := &notice11Home{world: world, settings: settings, team: team, laptop: team.Owner.Devices()[0]}
	if settings.Searchable {
		// before any mail arrives, so each message is filed with its own index rows
		for _, device := range team.Owner.Devices() {
			writer, err := device.EvsClient()
			if err != nil {
				t.Fatal(err)
			}
			awaitPassiveVaultT3(t, ctx, device.Name+"'s format-2 admission", func(context.Context) (bool, error) { return writer.Format2Admitted(), nil })
			if err := device.Sidecar().BindSearchWrites(writer); err != nil {
				t.Fatal(err)
			}
		}
	}
	go self.keepLog(ctx)
	self.laptopGate, err = world.InstallDeviceGate(ctx, self.laptop, settings.LaptopApproves...)
	if err != nil {
		t.Fatalf("the laptop's gate: %v", err)
	}
	self.laptopMail, err = world.StartMail(ctx, self.laptop, true, settings.Mail)
	if err != nil {
		t.Fatalf("start the laptop's mail: %v", err)
	}
	if _, err := world.EnableMail(ctx, self.laptop, self.laptopMail, settings.Mail); err != nil {
		t.Fatalf("turn Dana's mail on: %v", err)
	}
	if err := worldAgeMailEnable(ctx, team.NetworkId, defaultWorldSmokeMailSettings().SenderMailAge); err != nil {
		t.Fatal(err)
	}
	alias, err := self.laptopMail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: settings.LocalPart})
	if err != nil || alias == nil || !alias.Known {
		t.Fatalf("make Dana's address: %v", err)
	}
	self.address = alias.Address
	if _, err := world.AwaitMailReceiver(ctx, self.laptop, self.laptopMail, settings.Mail); err != nil {
		t.Fatal(err)
	}
	mailboxId, ok := worldMemberMailboxId(self.laptop)
	if !ok {
		t.Fatal("Dana's laptop has no mailbox")
	}
	self.mailboxId = mailboxId
	key, err := self.laptop.Sidecar().TlsDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	spki := key.SpkiSha256()
	self.dns, err = world.AwaitMailDns(ctx, self.address[strings.LastIndex(self.address, "@")+1:], [][]byte{spki[:]}, nil)
	if err != nil {
		t.Fatal(err)
	}
	openApp := settings.OpenApp
	if openApp == nil {
		openApp = openUserSdkApp
	}
	self.phone = openUserSdkPhoneWithApp(ctx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "), func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		if settings.Face != nil {
			phone.presence = settings.Face
		}
		return openApp(t, phone)
	}, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
	ready := false
	defer func() {
		if !ready {
			self.phone.close(t)
		}
	}()
	userFindAdmitPhone(ctx, t, self.laptop, self.phone.app)
	awaitUserMailShopSdkMail(t, ctx, self.phone.app.Core())
	if settings.Face != nil {
		(&userHumanWorld{phone: self.phone, owner: self.laptop, person: settings.Face}).registerPresence(ctx, t)
	}
	ready = true
	return self
}

// Waits until the laptop has looked through her mailbox's Trash as it stands from at on, by our server's time as its mail
// reads it. Its own store keeps when the last whole look ended.
func (self *notice11Home) awaitTrashLook(ctx context.Context, t testing.TB, at time.Time) {
	t.Helper()
	store, err := self.laptop.Sidecar().LocalStore().Directory("mail", "mail")
	if err != nil {
		t.Fatalf("open the laptop's own mail store: %v", err)
	}
	ended := map[int64]bool{}
	userRecoveryWait(ctx, t, "the laptop's look through Trash", func() (bool, error) {
		reader, err := store.Open("trash.json")
		if errors.Is(err, sidecar.ErrSidecarStoreAbsent) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		defer reader.Close()
		content, err := io.ReadAll(reader)
		if err != nil {
			return false, err
		}
		looks := &struct {
			ServerTimeMillis map[string]int64 `json:"shred_server_time_ms"`
		}{}
		if err := json.Unmarshal(content, looks); err != nil {
			return false, err
		}
		if last := looks.ServerTimeMillis[self.mailboxId.String()]; at.UnixMilli() <= last {
			ended[last] = true
		}
		// the first to end may have begun before at
		return 2 <= len(ended), nil
	})
}

// A message as the sender's MTA writes it: its fields, then the lines of its type and body as given.
func (self *notice11Home) message(from string, subject string, lines ...string) []byte {
	self.delivered++
	fields := []string{
		"From: " + from, "To: " + self.address, "Subject: " + subject,
		"Date: " + time.Now().UTC().Format(time.RFC1123Z),
		fmt.Sprintf("Message-ID: <%d.%s>", self.delivered, from), "MIME-Version: 1.0",
	}
	return []byte(strings.Join(append(fields, lines...), "\r\n") + "\r\n")
}

// The internet delivers message to Dana's laptop, and her phone's inbox shows it.
func (self *notice11Home) deliver(ctx context.Context, t testing.TB, from string, subject string, message []byte) *sidecar.MailInboxMessage {
	t.Helper()
	sender, source := self.world.dnssec.sender, *self.settings.Mail
	source.SenderAddress, source.SenderHelo = sender.Source(worldSenderAligned), sender.settings.MtaHost
	deliverOfflineMailBeforeDataRetries(t, ctx, self.world, &WorldMailDelivery{
		Dns: self.dns, From: from, To: []string{self.address}, Message: message,
	}, &source)
	if _, err := self.world.AwaitMailMessage(ctx, self.laptop, self.laptopMail, subject, nil, self.settings.Mail); err != nil {
		t.Fatal(err)
	}
	return awaitUserDecMessage(ctx, t, self.phone.app, "inbox", subject)
}

// A plain-text message delivered as deliver does.
func (self *notice11Home) deliverText(ctx context.Context, t testing.TB, local string, subject string, body string) *sidecar.MailInboxMessage {
	t.Helper()
	from := self.world.dnssec.sender.Address(local)
	return self.deliver(ctx, t, from, subject, self.message(from, subject, "Content-Type: text/plain; charset=utf-8", "", body))
}

// The UTF-16 code units of text, as an app's text view counts them.
func notice11UnitCount(text string) int {
	return len(utf16.Encode([]rune(text)))
}

// Waits until device holds the key of a repo it was just let into: the grant arrives first, and until the key does the
// device can open nothing there.
func awaitNoticeRepoKey(ctx context.Context, t testing.TB, who string, device *sidecar.Sidecar, repoId sidecar.Id) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, "the folder's key on the "+who, func(context.Context) (bool, error) {
		return device.GkmHeldKey(repoId, 1) != nil, nil
	})
}

// Keeps the laptop's log for the close, entry by entry until ctx ends. Its writer saves the settings again by itself
// some time after a change, and the laptop lets go of the older entries as the second such save lands, so how many the
// close could still read would depend on how long the case took.
func (self *notice11Home) keepLog(ctx context.Context) {
	closing, client := self.world.settings.CaseClose, self.laptop.Follower().Client()
	if closing == nil {
		return
	}
	for ctx.Err() == nil {
		// the close reads the log once more itself, and says there what it could not read
		closing.hearLog(ctx, client)
		if _, err := client.WaitForPin(ctx, client.Pin().GetVersion()+1); err != nil {
			return
		}
	}
}
