//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// MAIL-2 between two islands, a phone and a laptop that each keep a store of their own.

package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

const (
	userMail2LibraryHost = "reading-room.example"
	userMail2LibrarySite = "https://" + userMail2LibraryHost + "/join"
	userMail2LibraryCode = "417736"
	userMail2GardenSite  = "https://garden-seeds.example/join"
)

// MAIL-2 on a phone that keeps its own store. It is offline when Dana signs up, so she makes the category, its label
// and its password with no service to ask, and the site's mail reaches that address once the phone is back.
func TestE2eUserMail2Offline(t *testing.T) {
	requireUserSdkFixture(t)
	// the plan has one row for Community, store, and an island is Community before a device is made the network's store
	qualification := newUserVariantRun(t, "MAIL-2", userVariantStore)
	closing := newCaseClose(t, "MAIL-2", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserVariantSettings(userVariantIsland)
		settings.Blocks = userMailWorldBlocks()
		settings.PhoneComponents = []string{sdk.SidecarComponentEvs, sdk.SidecarComponentMail}
		settings.Configure = append(settings.Configure, func(settings *WorldSettings) {
			settings.Dnssec.Sender = defaultWorldInternetSenderSettings()
		}, closing.join)
		variant := newUserVariantBase(t, settings)
		ctx, cancel := variant.World.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		variant.SignUp(ctx, t)
		home := newUserMailHome(variant.World, variant.Space, &userMailHomeSettings{Receives: true})
		settings.OpenApp = userMailPhoneOpener(variant.World, userVariantPhone, home.settings)
		variant.OpenPhone(ctx, t)
		phone := variant.Phone
		core := phone.app.Core()
		identity := core.Identity()
		openUserMailVault(ctx, t, "Dana's phone", variant.Network.MemberId(), core)
		variant.AllowMail(ctx, t)
		home.address = makeUserStart1Address(ctx, t, phone.app, "dana")
		_, home.domain, _ = strings.Cut(home.address, "@")
		// the address above brings its own gate, and the receiver opens only behind the phone's
		_, ungate := gateUserDecPhone(ctx, t, core)
		defer ungate()
		awaitUserMailReceiver(ctx, t, phone.app)
		dana := newCasePerson(closing, "dana", nil)
		book, inbox := phone.app.GetMail().Book(), phone.app.GetMail().Inbox()
		capture := variant.World.T3().Net().Capture()
		cut := &userMailCut{run: qualification, world: variant.World, points: 1, blocks: []string{WorldBlockMxedge, WorldBlockSockets}}

		// The train has no signal. api answers the phone nothing from here to the end of the sign-up.
		variant.Ingress.SetOffline(userVariantPhone, true)
		made := makeUserMailCategory(ctx, t, dana, "Dana's phone", phone.app, userMail2LibrarySite, "readingroom")
		if made.Address != "readingroom@"+made.Label+"."+home.domain || made.EntryId == "" || made.NoVaultEntry {
			t.Fatalf("the category made offline is %+v", made)
		}
		closing.Plant(capture, "the category's address", made.Address)
		drawn := userMailBook(t, func() (string, error) {
			return book.GeneratePassword(`{"policy":{"length":24,"classes":["lowercase","uppercase","digits"]}}`)
		})
		if len(drawn.Password) != 24 {
			t.Fatalf("the phone drew no password offline: %+v", drawn)
		}
		closing.Plant(capture, "a site's password", drawn.Password)
		closing.Screens().Showed("Dana's phone", "a drawn password", drawn.Password)
		saved := userMailBook(t, func() (string, error) {
			return book.PutEntry(userMailJson(t, map[string]any{"entry_id": made.EntryId, "username": made.Address, "password": drawn.Password}))
		})
		if !saved.Ok {
			t.Fatalf("save the password offline: %+v", saved)
		}
		category := awaitUserMailCategory(ctx, t, phone.app, made.Label, 1)
		if category.CurrentAddress != made.Address || category.State != "live" || !category.Sites[0].HasPassword {
			t.Errorf("the phone shows the category made offline as %+v", category)
		}
		closing.Screens().Showed("Dana's phone", "the category", userMailJson(t, category))
		closing.Screens().Says("Dana's phone", "the category", made.Address, `"State":"live"`)

		// she had no signal: the phone asked api for its limits, and was answered nothing
		if calls := variant.Ingress.Calls(userVariantPhone, "api", ""); !slices.ContainsFunc(calls, func(call userVariantCall) bool { return call.Fault == "offline" }) {
			t.Error("the phone asked api nothing while it was offline, so the category's limits came from somewhere else")
		}
		variant.Ingress.SetOffline(userVariantPhone, false)
		cut.point(t)

		// The category Dana made is the one that receives: nothing was made again when the phone came back.
		route := home.route(ctx, t, core, made.Label+"."+home.domain)
		const subject = "Your reading room code"
		messageId := "join@" + variant.World.dnssec.sender.Domain()
		home.deliver(ctx, t, route, "account", made.Address, subject, messageId, "Your sign-in code is "+userMail2LibraryCode+".")
		closing.Effects().Did(userMail1ListEffect, messageId)
		row := awaitUserMailRow(ctx, t, inbox, userMailJson(t, map[string]any{"folder": "inbox", "burner_labels": []string{made.Label}}), subject)
		if row.Code != userMail2LibraryCode || row.Address != made.Address || row.BurnerLabel != made.Label {
			t.Errorf("the category's row is %+v", row)
		}
		if subjects := userMailSubjects(t, inbox, `{"folder":"inbox","inboxes":true}`); len(subjects) != 0 {
			t.Errorf("All inboxes shows %q", subjects)
		}
		if categories := userMailCategories(t, phone.app); len(categories) != 1 || categories[0].Label != made.Label || len(categories[0].AddressHistory) != 1 {
			t.Errorf("back online the phone shows %s", userMailJson(t, categories))
		}
		login := userMailBook(t, func() (string, error) {
			return book.FillCredential(userMailJson(t, map[string]any{"entry_id": made.EntryId, "origin": "https://" + userMail2LibraryHost}))
		})
		if !login.Ok || login.Credential == nil || login.Credential.Password != drawn.Password || login.Credential.Username != made.Address {
			t.Errorf("the login saved offline does not fill: %s", login.Code)
		}
		if tip := variant.HostedTip(ctx, t); tip != 0 {
			t.Errorf("api holds a log to %d of a phone that keeps its own", tip)
		}
		mail, err := core.Mail()
		if err != nil {
			t.Fatal(err)
		}
		closing.Effects().Read(userMail1ListEffect, userMailHeld(mail))
		closing.keepsItsOwnStore(variant.Network, []sidecar.Id{identity.SidecarId})
		leaveOutUserMailReads(closing)
		closing.finish(ctx, t)
		qualification.Complete()
	})
}

// One of the two islands' pairings as its app lists it now, nil for none.
func userMailPairing(ctx context.Context, t testing.TB, app *sdk.Sidecar, peerId sidecar.Id) *sdk.SidecarPairing {
	t.Helper()
	type listed struct {
		list *sdk.SidecarPairingList
		err  error
	}
	answers := make(chan listed, 1)
	app.Storage().Pairings().List(userMailCallback[*sdk.SidecarPairingList](func(list *sdk.SidecarPairingList, err error) { answers <- listed{list: list, err: err} }))
	select {
	case answer := <-answers:
		if answer.err != nil {
			t.Fatalf("list the pairings: %v", answer.err)
		}
		for i := range answer.list.Len() {
			if pairing := answer.list.Get(i); pairing.PeerId != nil && pairing.PeerId.String() == peerId.String() {
				return pairing
			}
		}
	case <-ctx.Done():
		t.Fatalf("list the pairings: %v", ctx.Err())
	}
	return nil
}

// A callback of the app's that hands its one answer to a func.
type userMailCallback[T any] func(result T, err error)

// Hands the answer to the function.
func (self userMailCallback[T]) Result(result T, err error) {
	self(result, err)
}

// Sam opens pairing on both devices, starts it on the phone and takes it on the NAS, compares the number the two show,
// and says yes on each.
func pairUserMailIslands(ctx context.Context, t testing.TB, phone, nas *sdk.Sidecar) {
	t.Helper()
	phoneId, nasId := phone.Core().Identity().SidecarId, nas.Core().Identity().SidecarId
	for name, app := range map[string]*sdk.Sidecar{"phone": phone, "NAS": nas} {
		userVariantResult(ctx, t, "open pairing on the "+name, app.Storage().Pairings().Open)
	}
	start := func(app *sdk.Sidecar, peer *sdk.Id) error {
		answers := make(chan error, 1)
		app.Storage().Pairings().Start(peer, userMailCallback[*sdk.SidecarPairing](func(_ *sdk.SidecarPairing, err error) { answers <- err }))
		select {
		case err := <-answers:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// the peer is one the sockets list shows online, which it does once its own listing is up
	userRecoveryWait(ctx, t, "the phone's offer to the NAS", func() (bool, error) {
		err := start(phone, nas.GetSidecarId())
		return err == nil, err
	})
	userRecoveryWait(ctx, t, "the NAS's yes to the phone's offer", func() (bool, error) {
		err := start(nas, phone.GetSidecarId())
		return err == nil, err
	})
	var onPhone, onNas *sdk.SidecarPairing
	userRecoveryWait(ctx, t, "a pairing number on both devices", func() (bool, error) {
		onPhone, onNas = userMailPairing(ctx, t, phone, nasId), userMailPairing(ctx, t, nas, phoneId)
		return onPhone != nil && onNas != nil && onPhone.Number != "" && onNas.Number != "", nil
	})
	if onPhone.Number != onNas.Number || len(strings.Join(strings.Fields(onPhone.Number), "")) != 60 {
		t.Fatalf("the phone shows %q and the NAS %q", onPhone.Number, onNas.Number)
	}
	userVariantResult(ctx, t, "the number is the same, on the phone", func(callback sdk.SidecarResultCallback) {
		phone.Storage().Pairings().Confirm(onPhone.PairingId, true, callback)
	})
	userVariantResult(ctx, t, "the number is the same, on the NAS", func(callback sdk.SidecarResultCallback) {
		nas.Storage().Pairings().Confirm(onNas.PairingId, true, callback)
	})
	defer func() {
		if t.Failed() {
			t.Logf("the phone last listed %+v, the NAS %+v", onPhone, onNas)
		}
	}()
	userRecoveryWait(ctx, t, "the pairing on both devices", func() (bool, error) {
		onPhone, onNas = userMailPairing(ctx, t, phone, nasId), userMailPairing(ctx, t, nas, phoneId)
		return onPhone != nil && onNas != nil && onPhone.State == sidecar.IslandPairingPaired && onNas.State == sidecar.IslandPairingPaired && onPhone.Receiver, nil
	})
}

// MAIL-2 on two of Sam's devices that each keep their own store. The NAS takes the network's mail, and the phone reads
// it only once Sam pairs them. A pairing is for reach, and no consent to the NAS's vault: the phone makes a category
// there and reads the code that comes to it, and no login of the NAS's fills on the phone, before the pairing, during
// it, with the NAS off or after it ends.
func TestE2eUserMail2Paired(t *testing.T) {
	requireUserSdkFixture(t)
	runUserMailStore(t, &userMailStoreCase{
		name: "MAIL-2", variant: userVariantIsland, points: 2, blocks: []string{WorldBlockMxedge, WorldBlockSockets}, home: &userMailHomeSettings{Receives: true},
	}, func(ctx context.Context, t testing.TB, closing *caseClose, cut *userMailCut, store *userMailStore) {
		home := store.home
		nas := store.keeper.app
		capture := home.world.T3().Net().Capture()

		// A login in the NAS's vault, which a paired phone may not read.
		const password = "paired-islands-nas-only-4417"
		closing.Plant(capture, "the NAS's password", password)
		kept, err := home.mail.CreateBurner(ctx, &sidecar.MailBurnerCreateArgs{Site: userMail2ShopSite})
		if err != nil {
			t.Fatalf("make a category on the NAS: %v", err)
		}
		if _, err := home.mail.PutVaultEntry(ctx, &protocol.VaultEntry{
			EntryId: kept.EntryId.Bytes(), Address: kept.Address, Title: userMail2ShopSite, Urls: []string{userMail2ShopSite}, Username: kept.Address, Password: password,
			State: protocol.VaultEntryState_VAULT_ENTRY_LIVE,
		}); err != nil {
			t.Fatalf("save a login on the NAS: %v", err)
		}
		if login, err := home.mail.FillCredential(ctx, &sidecar.MailFillSelection{EntryId: kept.EntryId, Origin: "https://" + userMail2ShopHost}); err != nil || login.Password != password {
			t.Fatalf("the NAS does not fill its own login: %v", err)
		} else {
			closing.Screens().Showed("Sam's NAS", "the login it fills", login.Username+" "+login.Password)
			closing.Screens().Says("Sam's NAS", "the login it fills", kept.Address)
		}
		labels := func() []string {
			t.Helper()
			burners, err := home.mail.Burners(ctx)
			if err != nil {
				t.Fatal(err)
			}
			labels := []string{}
			for _, burner := range burners {
				labels = append(labels, burner.Label)
			}
			slices.Sort(labels)
			return labels
		}

		store.Settings.OpenApp = nil
		store.Phone = store.AddPhone(ctx, t)
		phone := store.Phone.app
		store.sidecarIds = append(store.sidecarIds, phone.Core().Identity().SidecarId)
		openUserMailVault(ctx, t, "Sam's phone", store.Network.MemberId(), phone.Core())
		store.AllowMail(ctx, t)
		awaitUserMailApp(ctx, t, phone)
		_, ungate := gateUserDecPhone(ctx, t, phone.Core())
		defer ungate()
		sam := newCasePerson(closing, "sam", nil)
		book, inbox := phone.GetMail().Book(), phone.GetMail().Inbox()

		const onReceiver, notConsented, holderOffline = sidecar.MailOnReceiverCode, "MAIL_NOT_CONSENTED", sidecar.EvsHolderOfflineCode
		// No login of the NAS's fills on the phone, and nothing of it is in what the phone answers.
		withholds := func(when string, codes ...string) {
			t.Helper()
			for name, call := range map[string]func() (string, error){
				"logins": func() (string, error) {
					return book.FillLogins(userMailJson(t, map[string]any{"origin": "https://" + userMail2ShopHost, "max": 8}))
				},
				"credential": func() (string, error) {
					return book.FillCredential(userMailJson(t, map[string]any{"entry_id": kept.EntryId.String(), "origin": "https://" + userMail2ShopHost}))
				},
				"entry": func() (string, error) { return book.Entry(kept.EntryId.String()) },
			} {
				answer := &userMailBookAnswer{}
				text := userMailAnswer(t, answer, call)
				if answer.Ok || !slices.Contains(codes, answer.Code) || answer.Credential != nil || answer.Accounts != nil || answer.Entry != nil ||
					strings.Contains(text, password) || strings.Contains(text, kept.Address) {
					t.Errorf("%s the phone's %s answered %s", when, name, text)
				}
			}
			// the pair of the mailbox's own member is told which device takes the mail and the room it has, and nothing of
			// what it holds (D-ACL-29); without the pairing, or an answer of the NAS, nothing is offered
			offered := sidecarMailResult(ctx, t, phone.Storage().GetMailStoreReceiver)
			if !slices.Contains(codes, notConsented) {
				if offered.Ok || offered.Value != "" {
					t.Errorf("%s the phone is offered a store: %+v", when, offered)
				}
				return
			}
			candidate := &sidecar.MailStoreCandidate{}
			if err := json.Unmarshal([]byte(offered.Value), candidate); !offered.Ok || err != nil || candidate.SidecarId != nas.Core().Identity().SidecarId || candidate.FreeBytes <= 0 {
				t.Errorf("%s the phone is offered as the store %+v, not the NAS with its free space: %v", when, offered, err)
			}
		}
		// Tapping for a new category answers code and makes none, on either device.
		makesNone := func(when, code string) {
			t.Helper()
			refused := userMailBook(t, func() (string, error) {
				return book.CreateCategory(userMailJson(t, map[string]string{"site": userMail2BinderSite}))
			})
			if refused.Ok || refused.Code != code || refused.Address != "" || refused.ApprovalId != "" {
				t.Errorf("%s a new category answered %+v", when, refused)
			}
			var categories struct {
				Ready     bool
				Addresses []string
			}
			offered := userMailBook(t, func() (string, error) { return book.FillCategories(`{"max":8}`) })
			if !offered.Ok || json.Unmarshal(offered.Categories, &categories) != nil || categories.Ready || len(categories.Addresses) != 0 {
				t.Errorf("%s the provider offers %+v", when, offered)
			}
		}

		// the phone knows of the NAS's receiver once the sockets list shows it
		userRecoveryWait(ctx, t, "the phone's word that the mail is on the NAS", func() (bool, error) {
			answer := userMailInbox(t, func() (string, error) { return inbox.List(`{"folder":"inbox"}`) })
			return answer.Code == onReceiver, nil
		})
		withholds("before the pairing", onReceiver)
		makesNone("before the pairing", onReceiver)
		cut.point(t)

		pairUserMailIslands(ctx, t, phone, nas)
		userRecoveryWait(ctx, t, "the phone's reading of the mail on the NAS", func() (bool, error) {
			return userMailInbox(t, func() (string, error) { return inbox.List(`{"folder":"inbox"}`) }).Ok, nil
		})
		withholds("paired", notConsented)
		// Sam is asked for a category, thinks again and cancels: no address is made for it, now or later.
		canceled := userMailBook(t, func() (string, error) {
			return book.CreateCategory(userMailJson(t, map[string]string{"site": userMail2GardenSite}))
		})
		if canceled.Ok || canceled.ApprovalId == "" || canceled.Address != "" {
			t.Fatalf("the category Sam then cancels answered %+v", canceled)
		}
		sam.decline(ctx, t, "Sam's phone", phone, &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "alias_create", Reads: []string{"gardenseeds"}})
		made := makeUserMailCategory(ctx, t, sam, "Sam's phone", phone, userMail2BinderSite, "bindershop")
		if made.Address != "bindershop@"+made.Label+"."+home.domain {
			t.Fatalf("the paired phone's category is %+v", made)
		}
		closing.Plant(capture, "the category's address", made.Address)
		// the NAS holds this one and its own, and none for what Sam canceled
		want := []string{kept.Label, made.Label}
		slices.Sort(want)
		if got := labels(); !slices.Equal(got, want) {
			t.Errorf("the NAS holds the categories %q, want %q", got, want)
		}
		cut.point(t)
		const subject = "Your binder shop code"
		messageId := "binder@" + home.world.dnssec.sender.Domain()
		home.deliver(ctx, t, home.route(ctx, t, home.laptop.Sidecar(), made.Label+"."+home.domain), "account", made.Address, subject, messageId, "Your sign-in code is "+userMail2LibraryCode+".")
		closing.Effects().Did(userMail1ListEffect, messageId)
		row := awaitUserMailRow(ctx, t, inbox, userMailJson(t, map[string]any{"folder": "inbox", "burner_labels": []string{made.Label}}), subject)
		if row.Code != userMail2LibraryCode || row.Address != made.Address {
			t.Errorf("the paired phone's row is %+v", row)
		}
		codes := userMailBook(t, func() (string, error) { return book.Codes(0) })
		if !codes.Ok || len(codes.Codes) != 1 || codes.Codes[0].Code != userMail2LibraryCode {
			t.Errorf("the paired phone's code chips are %s", userMailJson(t, codes))
		}
		closing.Screens().Showed("Sam's phone", "the message with the code", userMailJson(t, row))
		closing.Screens().Says("Sam's phone", "the message with the code", made.Address, userMail2LibraryCode)

		// With the NAS off, no fill, no code of its and no address made in its place.
		expectUserMailKeeperRestart(t, closing)
		store.stopKeeper(ctx, t)
		userRecoveryWait(ctx, t, "the phone's word that the NAS is away", func() (bool, error) {
			answer := userMailBook(t, func() (string, error) { return book.FillCategories(`{"max":8}`) })
			var categories struct{ Ready bool }
			return answer.Ok && json.Unmarshal(answer.Categories, &categories) == nil && !categories.Ready, nil
		})
		withholds("with the NAS off", holderOffline)
		makesNone("with the NAS off", holderOffline)
		store.startKeeper(ctx, t)
		nas = store.keeper.app
		if got := labels(); !slices.Equal(got, want) {
			t.Errorf("after the NAS came back it holds the categories %q, want %q", got, want)
		}

		// Sam ends the pairing on the phone, and the phone has none of the mail.
		userVariantResult(ctx, t, "end the pairing", func(callback sdk.SidecarResultCallback) {
			phone.Storage().Pairings().Unpair(nas.GetSidecarId(), callback)
		})
		withholds("after the pairing", onReceiver)
		makesNone("after the pairing", onReceiver)
		if answer := userMailInbox(t, func() (string, error) { return inbox.List(`{"folder":"inbox"}`) }); answer.Ok || answer.Code != onReceiver || len(answer.Messages) != 0 {
			t.Errorf("after the pairing the phone's inbox answered %+v", answer)
		}
		if got := labels(); !slices.Equal(got, want) {
			t.Errorf("after the pairing the NAS holds the categories %q, want %q", got, want)
		}
		closing.Effects().Read(userMail1ListEffect, userMailHeld(home.mail))
		leaveOutUserMailReads(closing)
		home.finish(ctx, t, closing)
	})
}
