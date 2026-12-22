//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// FL-4 and FL-5 on Community: one person is her whole network, its store is
// her NAS, a stock `ur daemon`, and her laptop and phone each run the SDK's
// app. The laptop's coding agents and their relay are the hosted variant's.
package sidecare2e

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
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
	// Every canary of the case, which the wire's capture looks for too.
	capture *sidecartest.PrivacyCapture
	privacy *userVariantPrivacy
}

// Runs one case over her NAS, her laptop, her phone, the broker and Chutes.
func runUserFlStore(t *testing.T, texts []*sidecar.ComputePolicyDisclosure, run func(testing.TB, context.Context, *userFlStoreHome)) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		// it keeps the log from before the first service starts
		privacy := newUserVariantPrivacy(t)
		home := &userFlStoreHome{privacy: privacy}
		var opened *sidecar.SidecarSettings
		hostClass := sdk.SidecarHostClassDesktop
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Blocks = userMailWorldBlocks()
		settings.PhoneComponents = []string{sdk.SidecarComponentEvs, sdk.SidecarComponentMail}
		settings.Configure = append(settings.Configure, func(settings *WorldSettings) { configureComputeLedgerWorld(settings, "") })
		settings.OpenApp = func(t testing.TB, device *userSdkPhone) *sdk.Sidecar {
			t.Helper()
			device.settings.HostClass = hostClass
			app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, device.space, device.keyStore, nil, device.settings,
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
		home.compute = newUserFlComputeWorld(t, ctx, ledger, texts)
		home.SignUp(ctx, t)
		home.OpenNas(ctx, t)
		device := func(name string, phone *userSdkPhone) *userFlDevice {
			return &userFlDevice{Name: name, MemberId: home.Network.MemberId(), core: phone.app.Core(), settings: opened}
		}
		home.laptop = device("laptop", home.AddPhone(ctx, t))
		hostClass = sdk.SidecarHostClassIos
		home.OpenPhone(ctx, t)
		home.phone = device("phone", home.Phone)
		run(t, ctx, home)

		// Her NAS held all of it: api keeps no log of her network and no block of hers a file or a key.
		content := append(home.Ingress.Calls("", "evs", ""), home.Ingress.Calls("", "gkm", "")...)
		if tip := home.HostedTip(ctx, t); tip != 0 || len(content) != 0 {
			t.Fatalf("api holds a log to %d, and evs and gkm took %+v", tip, content)
		}
	})
}

// Tells the case's own scan of the stores and the log what the wire's looks for.
func (self *userFlStoreHome) keep(kindTexts map[string]string) {
	for kind, text := range kindTexts {
		self.privacy.Capture.AddSecret(kind, []byte(text))
	}
}

// Where the case runs, once her devices hold her vault.
func (self *userFlStoreHome) place(t testing.TB, ctx context.Context) *userFlPlace {
	t.Helper()
	return &userFlPlace{world: self.compute, store: &userPlanNasStore{home: self.userVariantWorld}, networkId: self.NetworkId(),
		member: setUpUserFlMember(t, ctx, self.compute, nil, self.laptop, self.phone),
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
		checkPrivacy: func(t testing.TB, ctx context.Context) {
			t.Helper()
			self.privacy.Check(ctx, t)
			for _, finding := range self.capture.Scan() {
				t.Errorf("the wire carried %s in %s as %s", finding.Needle, finding.Class, finding.Form)
			}
		},
	}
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

func runUserFl4Store(t *testing.T, executable string, texts []*sidecar.ComputePolicyDisclosure, qualification *userFlQualification) {
	t.Helper()
	runUserFlStore(t, texts, func(t testing.TB, ctx context.Context, home *userFlStoreHome) {
		content := newUserFl4Content(home.capture)
		home.keep(map[string]string{"a file's text": content.file, "a message's text": content.mail})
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
		address := makeUserStart1Address(ctx, t, home.Phone.app, "dana")
		runUserFl4(t, ctx, executable, qualification, place, content,
			home.deliver(t, ctx, address, userFl4Subject, content.mail), home.deliver(t, ctx, address, userFl4CodeSubject, content.codeMail))
	})
}

func runUserFl5Store(t *testing.T, executable string, texts []*sidecar.ComputePolicyDisclosure, qualification *userFlQualification) {
	t.Helper()
	runUserFlStore(t, texts, func(t testing.TB, ctx context.Context, home *userFlStoreHome) {
		cli := newUserModelPolicyCli(t, ctx, executable, home.phone.Sidecar(), userFlAclMethods()...)
		runUserFl5(t, ctx, executable, qualification, home.place(t, ctx), home.capture, home.phone, func(floor string) {
			t.Helper()
			pushUserFlPolicy(t, ctx, cli, home.phone, floor, []string{"*"}, home.laptop)
		})
	})
}
