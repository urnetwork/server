//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// Mail to an outside mail server with real Groth16 proofs on the production circuits, the whole way: a network's
// device assembles and signs a message, smtpproof's Prover proves each part and speaks TLS to the outside server
// through smtpedge, smtpproof's Verifier, made from an smtpedge.yml that lists the key set, checks each part before
// anything it covers goes on, and the outside server, the world's own (world_mail_dns_test.go), takes the message.
// Beside it, a sender whose proofs were made for something else: the outside server reads none of its commands.
//
// The keys are a throwaway set, which one process made and could forge under, so it says nothing of a real set's
// secrecy. smtpproof's TestMakeThrowawayKeySet makes one in half an hour or more, and these tests run where
// UR_E2E_THROWAWAY_KEYS names its directory.

package sidecare2e

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/smtpedgeservice"
	"github.com/urnetwork/sidecar/smtpproof"

	"github.com/urnetwork/server/smtpedgehost"
)

const e2eThrowawayKeysEnv = "UR_E2E_THROWAWAY_KEYS"

// The throwaway key set's directory and id.
func e2eThrowawayKeys(t *testing.T) (string, []byte) {
	t.Helper()
	directory := os.Getenv(e2eThrowawayKeysEnv)
	if directory == "" {
		t.Skipf("set %s to a directory smtpproof's TestMakeThrowawayKeySet filled", e2eThrowawayKeysEnv)
	}
	encoded, err := os.ReadFile(filepath.Join(directory, "throwaway-key-set-id"))
	if err != nil {
		t.Fatal(err)
	}
	id, err := hex.DecodeString(strings.TrimSpace(string(encoded)))
	if err != nil {
		t.Fatal(err)
	}
	return directory, id
}

// The edge's verifier as a block makes it: from an smtpedge.yml that lists the key set.
func e2eProofVerifier(directory string, id []byte) (*smtpproof.Verifier, error) {
	config, err := smtpedgeservice.LoadSmtpEdgeConfig([]byte(fmt.Sprintf(
		"root: root.example\nreport_host: rpt.report.example\nhelo_domain: out.report.example\nsending_addresses:\n  - {address: 192.0.2.10, helo: o1.out.report.example}\nproof_key_sets:\n  - {id: %x, directory: %s}\n",
		id, filepath.Join(directory, "keys", hex.EncodeToString(id)))), 0)
	if err != nil {
		return nil, err
	}
	return smtpedgehost.NewProofVerifier(config, directory, time.Now())
}

// The prover of a release that pins the set, every shape checked against this build's circuits and its speed measured.
func e2eProver(ctx context.Context, directory string, id []byte) (*smtpproof.Prover, error) {
	prover := smtpproof.NewProver(smtpproof.DefaultProverSettings(), smtpproof.DefaultKeySettings(), [][]byte{id}, directory)
	for {
		readiness, err := prover.PrepareKeys(ctx)
		if err != nil {
			return nil, err
		}
		if readiness.Done {
			return prover, nil
		}
	}
}

// A prover that counts what it sends and, for a dishonest sender, changes a part before the edge gets it.
type e2eWatchedProver struct {
	sidecar.SmtpProver

	stateLock sync.Mutex
	parts     int
	change    func(part *sidecar.SmtpProofPart, before *sidecar.SmtpProofPart)
	refused   []error
}

type e2eWatchedChannel struct {
	sidecar.SmtpProofChannel
	prover *e2eWatchedProver
	before *sidecar.SmtpProofPart
}

func (self *e2eWatchedProver) SendSmtp(ctx context.Context, conn net.Conn, job *sidecar.SmtpProofJob, channel sidecar.SmtpProofChannel) (*sidecar.SmtpProofResult, error) {
	return self.SmtpProver.SendSmtp(ctx, conn, job, &e2eWatchedChannel{SmtpProofChannel: channel, prover: self})
}

func (self *e2eWatchedChannel) SubmitPart(ctx context.Context, part *sidecar.SmtpProofPart) error {
	honest := *part
	sent := honest
	change := func() func(part *sidecar.SmtpProofPart, before *sidecar.SmtpProofPart) {
		self.prover.stateLock.Lock()
		defer self.prover.stateLock.Unlock()
		self.prover.parts += 1
		return self.prover.change
	}()
	if change != nil {
		change(&sent, self.before)
	}
	self.before = &honest
	err := self.SmtpProofChannel.SubmitPart(ctx, &sent)
	if err != nil {
		self.prover.stateLock.Lock()
		defer self.prover.stateLock.Unlock()
		self.prover.refused = append(self.prover.refused, err)
	}
	return err
}

func (self *e2eWatchedProver) setChange(change func(part *sidecar.SmtpProofPart, before *sidecar.SmtpProofPart)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.change = change
}

func (self *e2eWatchedProver) counts() (int, int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.parts, len(self.refused)
}

// One message, and what the outside server takes of it.
type e2eProvenMail struct {
	name    string
	to      []string
	cc      []string
	subject string
	text    string
}

func TestE2eMailUnderRealProofsToAServerOnTls13WithChunking(t *testing.T) {
	testE2eMailUnderRealProofs(t, sidecar.SmtpModeBdat, nil, nil)
}

// An older server: TLS 1.2 alone and no CHUNKING, so that every octet of the message is proven.
func TestE2eMailUnderRealProofsToAServerOnTls12WithDataAlone(t *testing.T) {
	script := sidecartest.DefaultMxScript()
	script.Keywords = []string{"PIPELINING", "8BITMIME"}
	mxTls := sidecartest.DefaultScriptedMxSettings()
	mxTls.MaxVersion = tls.VersionTLS12
	testE2eMailUnderRealProofs(t, sidecar.SmtpModeData, script, mxTls)
}

func testE2eMailUnderRealProofs(t *testing.T, mode sidecar.SmtpMode, script *sidecartest.MxScript, mxTls *sidecartest.ScriptedMxSettings) {
	directory, id := e2eThrowawayKeys(t)
	settings := defaultWorldSmokeSettings()
	mailSettings := *settings.Mail.Mail
	// a part takes from seconds to a minute, and a DATA message several
	mailSettings.Timeout = 20 * time.Minute
	e2eTestEnv().Run(t, func(t testing.TB) {
		started := time.Now()
		real, err := e2eProver(t.Context(), directory, id)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("the prover checked the key set's shapes in %s", time.Since(started).Round(time.Second))
		prover := &e2eWatchedProver{SmtpProver: real}

		worldSettings := DefaultWorldSettings()
		worldSettings.NetworkCount = 1
		worldSettings.ClientsPerNetwork = 1
		worldSettings.Dnssec.Sender.MxScript, worldSettings.Dnssec.Sender.MxTls = script, mxTls
		worldSettings.SmtpFixtureVerifier = func(context.Context) sidecar.SmtpProofVerifier {
			verifier, err := e2eProofVerifier(directory, id)
			if err != nil {
				t.Errorf("the edge's verifier: %v", err)
				return sidecartest.NewFakeSmtpProofVerifier(nil)
			}
			return verifier
		}
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Minute)
		defer cancel()
		networks, err := world.AddNetworks(ctx, nil)
		if err != nil {
			world.FailProgress(t, "the enrollment", err, nil)
		}
		network := networks[0]
		if err := worldAgeNetwork(ctx, network.NetworkId, settings.Mail.SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, network, false, settings.Tls); err != nil {
			t.Fatal(err)
		}
		if _, err := world.SaveAclPolicy(ctx, network, network.Owner(), worldAclPolicy(settings.Mail.AclGrants...)); err != nil {
			world.FailProgress(t, "the mail grants", err, nil)
		}
		owner := network.Owner()
		if _, err := world.InstallDeviceGate(ctx, owner, sidecar.SidecarActionAliasCreate, sidecar.SidecarActionMail); err != nil {
			t.Fatal(err)
		}
		client, err := world.StartMail(ctx, owner, false, &mailSettings)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.EnableMail(ctx, owner, client, &mailSettings); err != nil {
			world.FailProgress(t, "the network's mail", err, nil)
		}
		if err := worldAgeMailEnable(ctx, network.NetworkId, settings.Mail.SenderMailAge); err != nil {
			t.Fatal(err)
		}
		zone, err := worldDeviceZone(ctx, owner)
		if err != nil {
			t.Fatal(err)
		}
		from := settings.Mail.SendAlias + "@" + strings.TrimSuffix(zone.Apex(), ".")
		if _, err := client.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: settings.Mail.SendAlias}); err != nil {
			world.FailProgress(t, "the alias", err, nil)
		}
		senderSettings := DefaultWorldMailSenderSettings()
		senderSettings.Proofs = prover
		sender, err := world.StartMailSender(ctx, owner, client, senderSettings)
		if err != nil {
			t.Fatal(err)
		}
		if measure := sender.Host.Measure(); measure == nil {
			t.Fatal("the prover host has no measure of its own")
		} else {
			t.Logf("this host proves a unit in %s and %d octets of DATA a second", measure.UnitTime.Round(time.Millisecond), measure.DataBytesPerSecond)
		}

		shop := world.dnssec.sender
		mails := []*e2eProvenMail{
			{name: "one line", to: []string{shop.Address("bookings")}, subject: "Table for two", text: "At eight, please."},
			{name: "three recipients", to: []string{shop.Address("bookings"), shop.Address("kitchen")}, cc: []string{shop.Address("door")}, subject: "Re: Table for two \u2014 caf\u00e9", text: "Now three of us.\n.\nQUIT\nMAIL FROM:<x@y.example>\n"},
		}
		if mode == sidecar.SmtpModeBdat {
			mails = append(mails, &e2eProvenMail{name: "a long letter", to: []string{shop.Address("bookings")}, subject: "The whole story", text: strings.Repeat("We came by the ferry and left on foot, which took the longer half of a day.\n", 4000)})
		}
		send := func(each *e2eProvenMail) (*sidecar.SmtpDomainOutcome, error) {
			sent, err := client.Send(ctx, &sidecar.MailSendArgs{From: from, To: each.to, Cc: each.cc, Subject: each.subject, Text: each.text})
			if err != nil {
				return nil, err
			}
			result, err := world.AwaitMailSendResult(ctx, sender, client, sent.SendId, func(result *sidecar.SmtpSendResult) bool {
				return len(result.Domains) == 1 && result.Domains[0].Outcome != sidecar.SmtpOutcomeQueued
			}, &mailSettings)
			if err != nil {
				return nil, err
			}
			return result.Domains[0], nil
		}
		for i, each := range mails {
			parts, _ := prover.counts()
			started := time.Now()
			outcome, err := send(each)
			if err != nil {
				world.FailProgress(t, each.name, err, nil)
			}
			after, refused := prover.counts()
			if outcome.Outcome != sidecar.SmtpOutcomeSent || outcome.Mode != mode || refused != 0 {
				t.Fatalf("%s ended %+v, with %d parts refused", each.name, *outcome, refused)
			}
			taken := shop.Mx().Transactions()
			if len(taken) != i+1 {
				t.Fatalf("%s: the outside server holds %d messages", each.name, len(taken))
			}
			if err := e2eTakenAsSent(taken[i], from, each, mode); err != nil {
				t.Fatalf("%s: %v", each.name, err)
			}
			t.Logf("%s: %d octets, %d parts proven, checked by smtpedge and taken by the outside server in %s", each.name, len(taken[i].Message), after-parts, time.Since(started).Round(time.Second))
		}

		// a sender without a proof of its message: each part after the first goes with the part before's own proof
		commands := len(e2eSecureCommands(shop.Mx()))
		connections := shop.Mx().Connections()
		prover.setChange(func(part *sidecar.SmtpProofPart, before *sidecar.SmtpProofPart) {
			if before != nil {
				part.Proof = slices.Clone(before.Proof)
			}
		})
		outcome, err := send(&e2eProvenMail{to: []string{shop.Address("bookings")}, subject: "Not proven", text: "Never read."})
		if err != nil {
			world.FailProgress(t, "the send without a proof", err, nil)
		}
		if _, refused := prover.counts(); outcome.Outcome == sidecar.SmtpOutcomeSent || refused == 0 {
			t.Errorf("the send without a proof ended %+v, with %d parts refused", *outcome, refused)
		}
		if taken := shop.Mx().Transactions(); len(taken) != len(mails) {
			t.Errorf("the outside server took a message without a proof")
		}
		if shop.Mx().Connections() == connections {
			t.Error("the send without a proof never reached the outside server, so nothing held it back there")
		}
		for _, command := range e2eSecureCommands(shop.Mx())[commands:] {
			if !strings.HasPrefix(command, "EHLO ") {
				t.Errorf("the outside server read %q of a send without a proof", command)
			}
		}
		t.Logf("a send whose second part carries the first part's proof ended with outcome %d; the outside server read its EHLO alone", outcome.Outcome)
	})
}

// The commands the outside server read inside TLS.
func e2eSecureCommands(mx *sidecartest.ScriptedMx) []string {
	commands := []string{}
	for _, event := range mx.Events() {
		if event.Secure {
			commands = append(commands, event.Command)
		}
	}
	return commands
}

// Whether the outside server holds each's message: its envelope, From, subject and text.
func e2eTakenAsSent(taken *sidecartest.MxTransaction, from string, each *e2eProvenMail, mode sidecar.SmtpMode) error {
	recipients := []string{}
	for _, address := range append(slices.Clone(each.to), each.cc...) {
		recipients = append(recipients, "<"+address+">")
	}
	slices.Sort(recipients)
	if got := slices.Sorted(slices.Values(taken.Recipients)); !taken.Secure || taken.Mode != mode || !slices.Equal(got, recipients) {
		return fmt.Errorf("the outside server took it for %v, TLS %t, mode %d", taken.Recipients, taken.Secure, taken.Mode)
	}
	message, err := mail.ReadMessage(strings.NewReader(string(taken.Message)))
	if err != nil {
		return err
	}
	sender, err := mail.ParseAddress(message.Header.Get("From"))
	if err != nil || sender.Address != from {
		return fmt.Errorf("it is from %q", message.Header.Get("From"))
	}
	for _, line := range strings.Split(strings.TrimSpace(each.text), "\n") {
		if !strings.Contains(string(taken.Message), line) {
			return errors.New("its text is another")
		}
	}
	return nil
}
