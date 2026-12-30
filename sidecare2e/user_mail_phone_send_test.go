//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A mail from a phone to an address outside the network, the whole way (owner decisions 1197, 1214): the sdk's own host, as
// an app opens it and with the prover that each app's library has, makes the proofs, smtpedge checks each part with the
// program its image holds (UR_E2E_PROOF_CHECK), and the outside server takes the message. The network's computer turned
// mail on and has no prover, so nobody but the phone can have sent it. No real mail server, address or DNS takes part.

package sidecare2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server/session"
)

// Holds each action for a person, whom worldDeviceGate stands for.
type userMailAskingGate struct{}

func (userMailAskingGate) Authorize(context.Context, *sidecar.SidecarAction, *bridge.Signed) error {
	return &sidecar.ApprovalPendingError{ApprovalId: sidecar.NewId()}
}

func TestE2eUserPhoneMailsTheInternet(t *testing.T) {
	requireUserSdkFixture(t)
	verifier := e2eProofVerifier(t)
	smoke := defaultWorldSmokeMailSettings()
	// the phone measures itself first, and a part takes from a second to a minute
	mailSettings := *smoke.Mail
	mailSettings.Timeout = 10 * time.Minute
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockSmtpedge, WorldBlockDns, WorldBlockDnsedge}
			settings.SmtpFixtureVerifier = verifier
		})
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 18*time.Minute)
		defer cancel()
		network, err := world.AddProNetwork(ctx, "dana-phone-mail", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldAgeNetwork(ctx, network.NetworkId, smoke.SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		computer := network.Owner()
		if _, err := world.SaveAclPolicy(ctx, network, computer, worldAclPolicy(smoke.AclGrants...)); err != nil {
			t.Fatal(err)
		}
		if _, err := world.InstallDeviceGate(ctx, computer, sidecar.SidecarActionAliasCreate); err != nil {
			t.Fatal(err)
		}
		computerMail, err := world.StartMail(ctx, computer, false, &mailSettings)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.EnableMail(ctx, computer, computerMail, &mailSettings); err != nil {
			t.Fatal(err)
		}
		if err := worldAgeMailEnable(ctx, network.NetworkId, smoke.SenderMailAge); err != nil {
			t.Fatal(err)
		}
		alias, err := computerMail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "dana"})
		if err != nil || !alias.Known {
			t.Fatalf("make Dana's address: %v", err)
		}

		anchors, err := world.dnssec.Anchors()
		if err != nil {
			t.Fatal(err)
		}
		root := session.NewByJwt(network.NetworkId, network.OwnerUserId, "dana", false, false).Testing_Sign()
		phone := openUserSdkPhoneWithApp(ctx, t, space, root, func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			t.Helper()
			app, err := sdk.NewSidecarLocalWithMailForTest(t, phone.space, phone.keyStore, nil, phone.settings, func() *sidecar.MailSettings {
				settings := sidecar.DefaultMailSettings()
				sidecar.ApplyMobileMailSettings(settings, sidecar.MailHostProfileIos)
				settings.CheckInterval = mailSettings.CheckInterval
				settings.UnboundCheckInterval = mailSettings.UnboundCheckInterval
				settings.Receive.Enabled = false
				settings.Send.ResolverFactory = func() (*sidecar.MailSenderResolver, error) {
					// DialAuthority: a phone asks the zone's own name servers for its signing key before it signs with it
					return &sidecar.MailSenderResolver{Doh: world.dnssec, Anchors: anchors, DialAuthority: world.dnssec.DialAuthority}, nil
				}
				return settings
			})
			if err != nil {
				t.Fatalf("open the phone's app: %v", err)
			}
			return app
		}, sdk.SidecarComponentEvs, sdk.SidecarComponentSockets, sdk.SidecarComponentMail)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, computer, phone.app)
		core := phone.app.Core()
		awaitUserMailShopSdkMail(t, ctx, core)
		gate := &worldDeviceGate{next: userMailAskingGate{}, approved: []sidecar.SidecarActionKind{sidecar.SidecarActionMail}}
		defer core.InstallGate(gate)()
		client, err := core.Mail()
		if err != nil {
			t.Fatal(err)
		}
		userRecoveryWait(ctx, t, "the phone to be what sends its own mail", func() (bool, error) {
			sender, err := client.OutsideSender(ctx)
			if err != nil || sender == sidecar.MailOutsideSenderHere {
				return err == nil, err
			}
			// a wait that runs out says which gate holds the phone's own sender back
			status, err := client.Status(ctx)
			if err != nil {
				return false, err
			}
			return false, fmt.Errorf("its outside sender is %v, its own %+v", sender, status.Sender)
		})

		shop := world.dnssec.sender
		letter := &e2eProvenMail{to: []string{shop.Address("bookings")}, subject: "A table for two", text: "At eight, please."}
		draft := &sdk.SidecarDraft{From: alias.Address, To: sdk.NewStringList(), Subject: letter.subject, Body: letter.text}
		draft.To.Add(letter.to[0])
		var sendId sidecar.Id
		s12SdkResult(ctx, t, "send Dana's mail", func(callback sdk.SidecarResultCallback) {
			phone.app.GetMail().Send(draft, s12SdkCallback(func(result *sdk.SidecarResult, err error) {
				if err == nil && result != nil && result.Ok {
					sendId, err = sidecar.ParseId(result.Value)
				}
				callback.Result(result, err)
			}))
		})
		if gate.ApprovedCount() != 1 {
			t.Errorf("the phone asked its person %d times", gate.ApprovedCount())
		}
		started := time.Now()
		outcome := awaitUserPhoneSend(ctx, t, client, sendId, &mailSettings)
		if outcome.Outcome != sidecar.SmtpOutcomeSent || outcome.Domain != shop.Domain() {
			t.Fatalf("the phone's mail ended %+v", *outcome)
		}
		taken := shop.Mx().Transactions()
		if len(taken) != 1 {
			t.Fatalf("the outside server holds %d messages", len(taken))
		}
		if err := e2eTakenAsSent(taken[0], alias.Address, letter, outcome.Mode); err != nil {
			t.Fatal(err)
		}
		t.Logf("the phone's mail was measured for, proven, checked by smtpedge and taken by the outside server in %s", time.Since(started).Round(time.Second))
		if sending, _ := client.OutsideSending(); sending {
			t.Error("the phone still says that it's sending")
		}
	})
}

// Waits for the end of the phone's one send. Its host writes that with no hook a test sees.
func awaitUserPhoneSend(ctx context.Context, t testing.TB, client *sidecar.MailClient, sendId sidecar.Id, settings *WorldMailSettings) *sidecar.SmtpDomainOutcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	for {
		result, err := client.SendResult(ctx, sendId)
		if err == nil && len(result.Domains) == 1 {
			switch outcome := result.Domains[0]; outcome.Outcome {
			case sidecar.SmtpOutcomeQueued, sidecar.SmtpOutcomeDeferred:
			default:
				return outcome
			}
		}
		select {
		case <-ctx.Done():
			// what each domain waits for, and whether this device's own sender runs
			told := ""
			if result != nil {
				for _, outcome := range result.Domains {
					told += fmt.Sprintf(" %+v", *outcome)
				}
			}
			status, statusErr := client.Status(context.WithoutCancel(ctx))
			if status != nil {
				told += fmt.Sprintf("; its sender %+v", status.Sender)
			}
			t.Fatalf("the phone's mail never ended: %v;%s; %v", err, told, statusErr)
		case <-time.After(settings.RetryInterval):
		}
	}
}
