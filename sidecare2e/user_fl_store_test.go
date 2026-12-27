//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// FL-4 and FL-5 on Community: one person is her whole network, its store is
// her NAS, a stock `ur daemon`, and her laptop and phone each run the SDK's
// app. The laptop's coding agents and their relay are the hosted variant's.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/computehost"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Her network, with the laptop and the phone enrolled on the NAS's store.
type userFlStoreHome struct {
	*userVariantWorld
	compute *teeComputeWorld
	laptop  *userFlDevice
	phone   *userFlDevice
	// The phone's own passkey check, which her yes to its own request takes.
	person  *userHumanAuthenticator
	capture *sidecartest.PrivacyCapture
	closing *caseClose
}

// Runs one case over her NAS, her laptop, her phone, the broker and Chutes.
func runUserFlStore(t *testing.T, closing *caseClose, texts []*sidecar.ComputePolicyDisclosure, run func(testing.TB, context.Context, *userFlStoreHome)) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		home := &userFlStoreHome{closing: closing, person: newUserHumanAuthenticator(t)}
		var opened *sidecar.SidecarSettings
		hostClass := sdk.SidecarHostClassDesktop
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Blocks = userMailWorldBlocks()
		settings.PhoneComponents = []string{sdk.SidecarComponentEvs, sdk.SidecarComponentMail}
		settings.Configure = append(settings.Configure, func(settings *WorldSettings) { configureComputeLedgerWorld(settings, "") }, closing.join)
		settings.OpenApp = func(t testing.TB, device *userSdkPhone) *sdk.Sidecar {
			t.Helper()
			device.settings.HostClass = hostClass
			var presence sdk.SidecarPresenceSigner
			if hostClass == sdk.SidecarHostClassIos {
				presence = home.person
			}
			app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, device.space, device.keyStore, presence, device.settings,
				func(settings *sidecar.SidecarSettings) {
					home.compute.configureDirectDevice("", settings)
					opened = settings
				})
			if err != nil {
				t.Fatalf("open the SDK app: %v", err)
			}
			hearCaseApp(t, app)
			return app
		}
		home.userVariantWorld = newUserVariantBase(t, settings)
		ctx, cancel := home.World.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		home.capture = home.World.T3().Net().Capture()
		ledger := attachComputeLedgerWorld(t, home.World)
		if err := ledger.Start(worldBlockComputeLedger); err != nil {
			t.Fatal(err)
		}
		// The broker reads who calls as its block does. The compute world's own gate looks for every network's
		// configuration at api, which holds none of a Community network (D-CACL-9).
		callers, closeCallers, err := computehost.NewHostAuthState(home.World.T3().Context(), home.World.T3().Host(),
			computeservice.DefaultComputeEngineSettings(), nil, &computehost.HostDeps{ServiceTokens: home.World.T3().ServiceTokens()})
		if err != nil {
			t.Fatal(err)
		}
		home.World.T3().OnClose(closeCallers)
		home.compute = newUserFlComputeWorld(t, ctx, ledger, texts, func(deps *computeservice.ComputeEngineDeps) { deps.AuthState = callers })
		home.SignUp(ctx, t)
		home.OpenNas(ctx, t)
		device := func(name string, phone *userSdkPhone) *userFlDevice {
			return &userFlDevice{Name: name, MemberId: home.Network.MemberId(), core: phone.app.Core(), settings: opened}
		}
		home.laptop = device("laptop", home.AddPhone(ctx, t))
		hostClass = sdk.SidecarHostClassIos
		home.OpenPhone(ctx, t)
		home.phone = device("phone", home.Phone)
		userRecoveryWait(ctx, t, "the broker to know her network", func() (bool, error) {
			_, answer := callers.Features(home.NetworkId())
			return answer == computeservice.ComputeAuthAllowed, fmt.Errorf("the broker answers %d", answer)
		})
		closing.keepsItsOwnStore(home.Network, []sidecar.Id{home.Nas.Binding.SidecarId, home.laptop.Sidecar().Identity().SidecarId, home.phone.Sidecar().Identity().SidecarId})
		run(t, ctx, home)

		// Her NAS held all of it: api keeps no log of her network, and evs and gkm were asked for nothing.
		content := append(home.Ingress.Calls("", "evs", ""), home.Ingress.Calls("", "gkm", "")...)
		if tip := home.HostedTip(ctx, t); tip != 0 || len(content) != 0 {
			t.Fatalf("api holds a log to %d, and evs and gkm took %+v", tip, content)
		}
	})
}

// Dana's NAS as the store the case takes away, with her devices beside it.
type userFlNasStore struct {
	*userPlanNasStore
	member *userFlMember
}

// See userPlanStore. Each device found the NAS away and asks for it again on its own time (§11.11), the phone that only
// lay there too, and what she makes on one is refused until then.
func (self *userFlNasStore) start(t testing.TB, ctx context.Context) {
	t.Helper()
	self.userPlanNasStore.start(t, ctx)
	for _, device := range self.member.devices {
		awaitUserParStoreBack(ctx, t, device.Sidecar(), self.member.vaultId, self.home.Nas)
	}
}

// Where the case runs, once her devices hold her vault.
func (self *userFlStoreHome) place(t testing.TB, ctx context.Context) *userFlPlace {
	t.Helper()
	member := setUpUserFlMember(t, ctx, self.compute, nil, self.laptop, self.phone)
	return &userFlPlace{world: self.compute, networkId: self.NetworkId(), member: member,
		store: &userFlNasStore{userPlanNasStore: &userPlanNasStore{home: self.userVariantWorld}, member: member},
		share: func(t testing.TB, ctx context.Context) sidecar.Id {
			t.Helper()
			created := userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
				self.Phone.app.GetEvs().CreateRepo("general", "rehearsals", false, callback)
			})
			repoId, err := sdk.ParseId(created)
			if err != nil {
				t.Fatal(err)
			}
			self.Grant(ctx, t, repoId, self.phone.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
			shared, err := sidecar.IdFromBytes(repoId.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			awaitUserFlKeys(t, ctx, []*userFlDevice{self.phone, self.laptop}, shared)
			return shared
		},
		charges: self.charges,
		closing: self.closing,
	}
}

// What each of the network's charges came to, as Dana's own sign-in reads them.
// api holds no roles of a Community network, so it shows its charges to no
// device, and to its one member as she signs in (D-CACL-9).
func (self *userFlStoreHome) charges(t testing.TB, ctx context.Context) []int64 {
	t.Helper()
	api := self.Space.GetApi()
	previous := api.GetByJwt()
	api.SetByJwt(self.Credential)
	answer, err := api.ComputeChargesSyncWithContext(ctx, "")
	api.SetByJwt(previous)
	if err != nil {
		t.Fatalf("Dana reads her network's charges: %v", err)
	}
	var page handler.ComputeChargesAnswer
	if err := json.Unmarshal([]byte(answer.Json), &page); err != nil || page.NextCursor != "" {
		t.Fatalf("Dana's charges do not read: %v\n%s", err, answer.Json)
	}
	amounts := []int64{}
	for _, charge := range page.Charges {
		amounts = append(amounts, charge.AmountNanoUsd)
	}
	return amounts
}

// Sends one message from Dana's phone to her own address and answers it as her
// laptop's mailbox shows it. It is a member's: mail from outside would need the
// NAS's receiver, whose key an outside sender takes only once it has stood in
// DNS for ten minutes, twice this case's time.
func (self *userFlStoreHome) deliver(t testing.TB, ctx context.Context, address, subject, body string) *userFlMail {
	t.Helper()
	to := sdk.NewStringList()
	to.Add(address)
	userVariantResult(ctx, t, "send "+subject, func(callback sdk.SidecarResultCallback) {
		self.Phone.app.GetMail().Send(&sdk.SidecarDraft{From: address, To: to, Subject: subject, Body: body}, callback)
	})
	mail, err := self.laptop.Sidecar().Mail()
	if err != nil {
		t.Fatalf("open the laptop's mail: %v", err)
	}
	var found *sidecar.MailViewEntry
	userRecoveryWait(ctx, t, subject+" in the laptop's mailbox", func() (bool, error) {
		// the sender's own copy is labelled, so the inbox leaves it out
		page, err := mail.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderInbox})
		if err != nil {
			return false, err
		}
		index := slices.IndexFunc(page.Entries, func(entry *sidecar.MailViewEntry) bool { return !entry.Waiting && entry.Entry.GetSubject() == subject })
		if index < 0 {
			return false, nil
		}
		found = page.Entries[index]
		return true, nil
	})
	return newUserFlMail(t, found.RepoId, found.Entry, mcp.McpTrustMember)
}

// FL-4 on Community: Dana's own policy, saved from her phone, over a store of her own.
func runUserFl4Store(t *testing.T, closing *caseClose, executable string, texts []*sidecar.ComputePolicyDisclosure, qualification *userFlQualification) {
	t.Helper()
	runUserFlStore(t, closing, texts, func(t testing.TB, ctx context.Context, home *userFlStoreHome) {
		content := newUserFl4Content(home.capture)
		source := userFl4Policy(t, defaultWorldSmokeMailSettings().AclGrants)
		plan, err := home.phone.Sidecar().PlanAclPolicy(ctx, source)
		if err != nil {
			t.Fatalf("preview Dana's policy: %v", err)
		}
		pin, err := home.phone.Sidecar().SaveAclPolicy(ctx, source, plan.Digest, sidecar.SidecarActConfirmed)
		if err != nil {
			t.Fatalf("save Dana's policy: %v", err)
		}
		for _, device := range []*userFlDevice{home.phone, home.laptop} {
			if _, err := device.Sidecar().ConfigFollower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
				t.Fatalf("%s follows Dana's policy: %v", device.Name, err)
			}
		}
		place := home.place(t, ctx)
		(&userHumanWorld{phone: home.Phone, owner: &sidecart3.T3Device{MemberId: home.phone.MemberId}, person: home.person}).registerPresence(ctx, t)
		address := makeUserStart1Address(ctx, t, home.Phone.app, "dana")
		runUserFl4(t, ctx, executable, qualification, place, content,
			home.deliver(t, ctx, address, userFl4Subject, content.mail), home.deliver(t, ctx, address, userFl4CodeSubject, content.codeMail))
	})
}

// FL-5 on Community, where Dana sets the floor herself.
func runUserFl5Store(t *testing.T, closing *caseClose, executable string, texts []*sidecar.ComputePolicyDisclosure, qualification *userFlQualification) {
	t.Helper()
	runUserFlStore(t, closing, texts, func(t testing.TB, ctx context.Context, home *userFlStoreHome) {
		cli := newUserModelPolicyCli(t, ctx, executable, home.phone.Sidecar(), userFlAclMethods()...)
		// The hosted world founds its networks with this policy. No TEE model is offered before it: nothing proves
		// where her network is, which only its Owner may accept (QD-2143).
		pushUserFlPolicy(t, ctx, cli, home.phone, "none", []string{"*"}, home.laptop)
		runUserFl5(t, ctx, executable, qualification, home.place(t, ctx), home.capture, home.phone, func(floor string) {
			t.Helper()
			pushUserFlPolicy(t, ctx, cli, home.phone, floor, []string{"*"}, home.laptop)
		})
	})
}
