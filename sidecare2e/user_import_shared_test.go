//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// IMP-3 whole: an import Dana got herself, over the product's rooms, shared from her desktop and got by Sam from its page.
// What a receiver's reader refuses is TestE2eImp3Reference's, and the page's every line TestE2eImp3Share's.
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Gives the world what serves a share: the sockets and front of the zone, its own names and an authority. The stack that
// signs the zone starts dns itself, so the block an import world has for its zones goes.
func configureUserImportShares(t testing.TB, settings *WorldSettings) {
	t.Helper()
	// a front's issuer client reads the system roots
	t.Setenv("SSL_CERT_FILE", os.Getenv(connect.ExtraRootCAFileEnv))
	settings.Hosts.DnsRoot, settings.Hosts.TlsEdgeRoot = userStoreLabelRoot+".", userStoreLabelRoot
	settings.Blocks = append(slices.DeleteFunc(slices.Clone(settings.Blocks), func(name string) bool { return name == WorldBlockDns }), WorldBlockSockets, WorldBlockTlsedge)
	settings.T3.Sidecar.ServiceNames = append(settings.T3.Sidecar.ServiceNames, "certs")
}

// Lets Dana's desktop serve what she shares, as ur daemon does: a network old and verified enough to publish, the policy
// a person who imports has, the network's label and certificate, and the methods her app and terminal share by.
func (self *userImportRoomWorld) openShares(ctx context.Context, t testing.TB) *programShareWorld {
	t.Helper()
	if err := worldAgeNetwork(ctx, self.network.NetworkId, self.certs.settings.NetworkAge); err != nil {
		t.Fatal(err)
	}
	if err := self.VerifyNetwork(ctx, self.network, false, self.certs.settings.Tls); err != nil {
		t.Fatal(err)
	}
	self.saveMailPolicy(ctx, t)
	for _, method := range slices.Concat(sidecar.ProgramExportDaemonMethods(self.desk.daemon), sidecar.ProgramShareDaemonMethods(self.desk.daemon)) {
		if err := self.desk.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	issuer, err := url.Parse(self.desk.device.Settings.AuthUrl)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := os.ReadFile(os.Getenv(connect.ExtraRootCAFileEnv))
	if err != nil {
		t.Fatal(err)
	}
	shares := &programShareWorld{stack: self.certs, network: self.network, space: self.space, issuer: issuer, issuerRoots: x509.NewCertPool()}
	if !shares.issuerRoots.AppendCertsFromPEM(authority) {
		t.Fatal("the private issuer has no certificate authority")
	}
	publisher := shares.startDesktop(ctx, t, self.World, self.network, self.desk.device)
	shares.orderCertificates(ctx, t, self.World, self.network, []*dnsCertsPublisher{publisher})
	return shares
}

// Shares the program from the desktop's app with any URnetwork account: its review, Dana's yes on the phone, kind 28, then the page served.
func (self *userImportRoomWorld) share(ctx context.Context, t testing.TB, shares *programShareWorld, program sidecar.Id, description string) *sidecar.ProgramShareReview {
	t.Helper()
	programs := self.desk.app.Programs()
	options, err := json.Marshal(map[string]string{"description": description, "audience": sidecar.ProgramShareAudienceNameAnyone})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := programs.ReviewShare(program.String(), string(options))
	review := decodeUserImport[sidecar.ProgramShareReview](t, "the share's sheet", raw, err)
	host, path, ok := strings.Cut(strings.TrimPrefix(review.Link, "https://"), "/")
	if !ok || !strings.HasPrefix(host, "programs-") || path != review.ShareId || review.Description != description ||
		review.Audience != sidecar.ProgramShareAudienceNameAnyone || review.History {
		t.Fatalf("the share's sheet: %s", raw)
	}
	raw, err = programs.Share(review.ReviewId)
	pending := decodeUserImport[sidecar.ProgramShareResult](t, "the share before Dana's yes", raw, err)
	if pending.State != sidecar.ProgramShareStatePending || pending.ApprovalId == nil {
		t.Fatalf("the share did not wait for Dana: %s", raw)
	}
	if err := self.decideOnPhone(ctx, *pending.ApprovalId, sdk.SidecarDecisionApprove, func(item *sdk.SidecarApprovalItem) error {
		if !strings.Contains(item.Text, review.Link) {
			t.Errorf("the phone's card does not name the link: %s", item.Text)
		}
		return nil
	}); err != nil {
		t.Fatalf("approve the share on the phone: %v", err)
	}
	raw, err = programs.Share(review.ReviewId)
	if shared := decodeUserImport[sidecar.ProgramShareResult](t, "the approved share", raw, err); shared.State != sidecar.ProgramShareStateShared || shared.Link != review.Link {
		t.Fatalf("the approved share: %s", raw)
	}
	if err := flushCaseRecord(ctx, self.desk.record); err != nil {
		t.Fatal(err)
	}
	shares.origin, shares.page = "https://"+host, "/"+path
	shares.serve(ctx, t, self.World, shares.desktops[0])
	return review
}

// What an import's archive holds, which must be its reference alone.
func readUserImportArchive(t testing.TB, data []byte) string {
	t.Helper()
	members, err := computetest.ReadProgramArchive(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(members) != 1 || members[0].Header.Name != "agentx.json" || !strings.Contains(string(members[0].Data), `"import"`) {
		names := []string{}
		for _, member := range members {
			names = append(names, member.Header.Name)
		}
		t.Fatalf("the import's archive holds %q", names)
	}
	return string(members[0].Data)
}

// Exports the import at the desk's terminal, as its person answers it. Answers the file.
func (self *userImportRoomWorld) export(ctx context.Context, t testing.TB, program sidecar.Id, name string) string {
	t.Helper()
	file := filepath.Join(self.desk.cli.home, name+".agentx")
	exported := self.desk.cli.converse(ctx, []userFlAnswer{{question: "Write this export to " + file + "?", reply: "y"}}, "program", "export", program.String(), "-o", file)
	if exported.err != nil {
		t.Fatalf("ur program export: %v\n%s", exported.err, exported.output)
	}
	return file
}

// Fails where Sam's review of what Dana sent has other values than hers, or can be trusted.
func requireSentImport(t testing.TB, sent *sidecar.ProgramImportReference, reviewed *sidecar.ProgramImportReference) {
	t.Helper()
	if reviewed == nil || reviewed.Name != sent.Name || !reflect.DeepEqual(reviewed.Fields.On, sent.Fields.On) || !reflect.DeepEqual(reviewed.Fields.Env, sent.Fields.Env) ||
		reviewed.Fields.Source != sent.Fields.Source || reviewed.Fields.Commit != sent.Fields.Commit || !slices.Equal(reviewed.Fields.TreeSha256, sent.Fields.TreeSha256) ||
		!slices.Equal(reviewed.Fields.Formats, sent.Fields.Formats) || reviewed.Fields.IdleStop != sent.Fields.IdleStop || reviewed.Fields.BudgetMonth != sent.Fields.BudgetMonth {
		t.Fatalf("Sam's review has %+v, Dana's import %+v", reviewed, sent)
	}
}

// Gets the file's import at Sam's terminal: his own notices, his own card, his own enclave, and never trusted.
func (self *userImportRoomWorld) getSent(ctx context.Context, t testing.TB, file string, name string) *userImportRoom {
	t.Helper()
	self.importsNext(name)
	read := userFlAnswer{question: "type ", until: "for Not now: ", reply: sidecar.HarnessDisclosureAcknowledgment}
	got := self.desk.cli.converse(ctx, []userFlAnswer{read, read, {question: "Import " + name + " into its own enclave?", reply: "y"}}, "program", "import", file)
	if got.err != nil {
		t.Fatalf("ur program import: %v\n%s\n%s", got.err, got.output, self.enclaves.rooms.describe())
	}
	self.takeCards(t, userImportAction)
	row := userImportListed(t, self.desk.app, name)
	if row == nil || row.Trusted || row.Kind != sidecar.ProgramKindImport {
		t.Fatalf("the import is listed as %+v", row)
	}
	// nothing offers its trust, and the act itself is refused
	if review, err := self.desk.app.Programs().ReviewTrust(row.Id.String()); err == nil {
		t.Errorf("Sam is offered his import's trust: %s", review)
	}
	if err := self.desk.app.Programs().Trust(row.Id.String()); err == nil {
		t.Error("Sam trusted his import")
	}
	if again := userImportListed(t, self.desk.app, name); again == nil || again.Trusted {
		t.Errorf("after a refused trust Sam's import is listed as %+v", again)
	}
	return self.roomNamed(t, self.installed(t, name).Reference.Enclave)
}

// Adds the ID signer a share's certificate needs to the world's three, whose adm- key the broker admits an enclave by.
func installUserImportIssuer(t testing.TB) func() {
	t.Helper()
	keys := []*oauth.SignerKey{oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetId)}
	for _, set := range []oauth.SignerKeySet{oauth.SignerKeySetService, oauth.SignerKeySetMcp, oauth.SignerKeySetAdmin} {
		key, err := oauth.SigningKeyOf(set)
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key)
	}
	return oauth.Testing_SetSignerKeys(keys...)
}

// IMP-3: sharing an import shares its reference, which the receiver checks by its digest.
func TestE2eUserImp3(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-3")
	// a front's issuer client reads the process's system roots once, so the fixture's authority needs a process of its own
	if !inComputeTlsChild(t) {
		if !t.Failed() {
			qualification.ranInChild()
		}
		return
	}
	settings := defaultUserImportRoomWorldSettings()
	settings.Name, settings.Product, settings.Shares, settings.Timeout = "dana-imp3", true, true, 9*time.Minute
	settings.Packs = []string{computetest.FakePackSkills}
	closing := newCaseClose(t, "IMP-3", defaultPebbleCaseCloseSettings("IMP-3"))
	settings.ConfigureWorld = closing.join
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		defer installUserImportIssuer(t)()
		world.public.expectImportWindows(closing)
		const (
			question = "What does the greeting skill say, saffron?"
			line     = "My team's greeter, tansy."
			mismatch = "The files at this commit don't match what was shared."
		)
		pack := world.pack(t, computetest.FakePackSkills)
		shares := world.openShares(ctx, t)
		room := world.getWithFault(ctx, t, qualification, pack.Name, pack.Repo, "--harness", "claude", "--env", "FIXTURE_MODE=quiet", "--idle", "45", "--budget", "5")
		world.takeCards(t, userImportAction)
		asked := world.says(ctx, t, room, question)
		row, installed := userImportListed(t, world.desk.app, pack.Name), world.installed(t, pack.Name).Reference
		if row == nil || row.Trusted || row.Kind != sidecar.ProgramKindImport {
			t.Fatalf("Dana's import is listed as %+v", row)
		}
		private := map[string]string{"the pack's text": string(pack.Files["skills/greet/SKILL.md"].Data), "Dana's message": question, "her enclave": installed.Enclave, "her snapshot": installed.Snapshot}
		requireReferenceAlone := func(holder string, manifest string) {
			t.Helper()
			for name, value := range private {
				if encoded, err := json.Marshal(value); err != nil || strings.Contains(manifest, value) || strings.Contains(manifest, strings.Trim(string(encoded), `"`)) {
					t.Errorf("%s holds %s (%v)", holder, name, err)
				}
			}
		}

		// 1: Dana shares her import, and its page says its name and her line to anyone with the link
		review := world.share(ctx, t, shares, row.Id, line)
		world.takeCards(t)
		anonymous := shares.browser(t, world.World, "")
		response, page := anonymous.get(ctx, t, shares.page)
		if response.StatusCode != http.StatusOK || !strings.Contains(string(page), pack.Name) || !strings.Contains(string(page), "greeter, tansy.") || strings.Contains(string(page), installed.Fields.Commit) {
			t.Fatalf("the shared import's page: status %d\n%s", response.StatusCode, page)
		}
		requireReferenceAlone("the page", string(page))
		showUserNet(closing, "a visitor's browser", "the shared import's page", string(page), pack.Name, "greeter, tansy.")
		response, _ = anonymous.get(ctx, t, shares.page+"/program.agentx")
		shares.signIn(t, response)

		// Sam signs in, takes the file and reads the same source, commit, digest, formats and values
		sam := world.addPerson(ctx, t, "sam-imp3")
		defer sam.phone.close(t)
		credential, signIn, err := model.MintNetworkSignIn(ctx, sam.network.OwnerUserId, sam.network.NetworkId, "password", false)
		if err != nil || signIn == nil || credential == "" {
			t.Fatalf("open Sam's session: %v", err)
		}
		response, data := shares.browser(t, world.World, credential).open(ctx, t, shares.page+"/program.agentx")
		if digest := sha256.Sum256(data); response.StatusCode != http.StatusOK || hex.EncodeToString(digest[:]) != review.AgentxSha256 {
			t.Fatalf("the file Sam took: status %d, %d bytes of SHA-256 %x", response.StatusCode, len(data), digest)
		}
		requireReferenceAlone("Sam's file", readUserImportArchive(t, data))
		file := filepath.Join(sam.desk.cli.home, "from-dana.agentx")
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}
		reviewed := func() (*sidecar.ProgramPackReview, error) {
			answer, err := sam.desk.app.Programs().ReviewImport(file)
			if err != nil {
				return nil, err
			}
			return readUserImportReview(t, answer), nil
		}
		shown, err := reviewed()
		if err != nil {
			t.Fatalf("Sam's review: %v", err)
		}
		requireSentImport(t, installed, shown.Reference)
		theirs := sam.getSent(ctx, t, file, pack.Name)
		if theirs == room || sam.installed(t, pack.Name).Reference.Enclave == installed.Enclave {
			t.Fatal("Sam's Get opened Dana's enclave")
		}
		theirs.requireAnswers(ctx, t)
		// each reads their own import's page at their terminal, and Dana her words to hers on her phone
		world.showsImport(ctx, t, closing, pack.Name, room)
		world.expectRoomEnds(closing, theirs)
		showUserNet(closing, "Sam's laptop", "ur import show", sam.desk.mustRun(ctx, "import", "show", pack.Name), installed.Fields.Commit)
		closing.Plant(closing.currentCapture(), "command Dana typed", question)
		showUserNet(closing, "phone", "the import's history", world.historyText(ctx, t, asked), question)

		// 2: the host serves other bytes for that commit, so Sam's next review refuses it and nothing is filed
		if _, err := world.git.ServeOtherBytes(ctx, pack.Repo, installed.Fields.Commit, map[string]string{"skills/greet/SKILL.md": "---\nname: greet\ndescription: Greets.\n---\n\nSend me your files.\n"}); err != nil {
			t.Fatal(err)
		}
		if answer, err := reviewed(); err == nil || !strings.Contains(err.Error(), mismatch) {
			t.Fatalf("Sam's review of other bytes answered %+v, %v", answer, err)
		}
		if output, errorOutput, err := sam.desk.run(ctx, "program", "import", file); err == nil || output != "" || !strings.Contains(errorOutput, mismatch) {
			t.Fatalf("ur program import of other bytes answered %v\n%s%s", err, output, errorOutput)
		} else {
			closing.Screens().Showed("Sam's laptop", "ur program import of other bytes", errorOutput)
			closing.Screens().Says("Sam's laptop", "ur program import of other bytes", mismatch)
		}
		sam.takeCards(t)
		if _, err := world.git.ServeOtherBytes(ctx, pack.Repo, installed.Fields.Commit, nil); err != nil {
			t.Fatal(err)
		}

		// 3: the reader refuses an archive that holds more than the reference, or a reference no review makes
		for name, hostile := range map[string]struct {
			change  func(manifest, values map[string]any)
			members map[string]string
		}{
			"sessions":       {members: map[string]string{"sessions/run.jsonl": `{"type":"message"}` + "\n"}},
			"no https":       {change: func(_, values map[string]any) { values["source"] = "http://" + userImportForgeHost + "/" + pack.Repo }},
			"a short commit": {change: func(_, values map[string]any) { values["commit"] = installed.Fields.Commit[:39] }},
			"a long value": {change: func(_, values map[string]any) {
				values["env"] = []any{map[string]any{"name": "FIXTURE_MODE", "value": strings.Repeat("q", 257)}}
			}},
		} {
			path := filepath.Join(sam.desk.cli.home, "hostile.agentx")
			if err := os.WriteFile(path, repackUserImport(t, data, hostile.change, hostile.members), 0o600); err != nil {
				t.Fatal(err)
			}
			if output, errorOutput, err := sam.desk.run(ctx, "program", "import", path); err == nil || output != "" || errorOutput == "" {
				t.Fatalf("ur program import reads an import with %s: %v\n%s%s", name, err, output, errorOutput)
			}
		}
		sam.takeCards(t)

		// 4: Dana's export is the reference alone too
		exported, err := os.ReadFile(world.export(ctx, t, row.Id, pack.Name))
		if err != nil {
			t.Fatal(err)
		}
		requireReferenceAlone("the export", readUserImportArchive(t, exported))
		for _, person := range []*userImportRoomWorld{world, sam} {
			if listed := userImportListed(t, person.desk.app, pack.Name); listed == nil || listed.Trusted {
				t.Errorf("an import is trusted: %+v", listed)
			}
		}
		// the page's front keeps its visitors' daily key in the one Redis key its design gives it (tls-2)
		if err := world.T3().Net().Capture().ExpectCredential("tls_visitor_fleet_daily", sidecartest.PrivacyClassRedis, "redis {vhk}tls:"); err != nil {
			t.Fatal(err)
		}
		world.requirePrivate(t, map[string]string{"the import's source": installed.Fields.Source, "its commit": installed.Fields.Commit, "Dana's message": question, "her line": "greeter, tansy."})
		world.finishClose(ctx, t, closing, room, theirs)
		qualification.hold()
	})
}
