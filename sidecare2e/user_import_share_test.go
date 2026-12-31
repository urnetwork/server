//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// IMP-3's step 1 at the share's page: what anyone with the link reads of a shared import, and the file that a signed-in
// receiver takes and reviews.
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The commit the fixture pack's link resolves to.
const userImportShareCommit = "1f0c5a7be2d94c8836a1f0c5a7be2d94c8836a1f"

// A synthetic credential of GitHub's shape, joined here so that no scanner takes this file for a leak.
var userImportShareToken = "ghp_" + strings.Join([]string{"Vr5Kc8Wn2Jt6", "Bq9Xd3Lf7Zs1", "Hy4Ma0Pe8Gu5"}, "")

// What a review of one pack reads: the forge's archive of it, and a member's policy that allows it.
type userImportShareReader struct {
	files computetest.FakePackFiles
}

// Every ref names the one commit that is shared.
func (self *userImportShareReader) ResolvePublicRef(ctx context.Context, repository string, ref string) (string, error) {
	return userImportShareCommit, nil
}

// The shared files, as the forge archives the commit.
func (self *userImportShareReader) PublicArchive(ctx context.Context, repository string, commit string, limit int64) ([]byte, string, string, error) {
	data, err := self.files.TarGz("pack-" + commit)
	return data, "pack-" + commit, userImportForgeArchive, err
}

// Nothing else is public.
func (self *userImportShareReader) PublicResource(ctx context.Context, address string, limit int64) ([]byte, error) {
	return nil, sidecar.ErrProgramImportUnavailable
}

// One model for every task.
func (self *userImportShareReader) GatewayModel(ctx context.Context, harness string, task string, model string) (string, error) {
	return irevWorker, nil
}

// Every program is allowed.
func (self *userImportShareReader) AllowProgram(ctx context.Context, name string, repo string, budget uint64) error {
	return nil
}

// The image holds none.
func (self *userImportShareReader) ImageSkills(ctx context.Context) []string { return nil }

// The rest of a member's import backend, which a review never asks.
type userImportShareUnasked struct {
	sidecar.ProgramImportHost
}

// A member's import backend at the review, on a device with no enclave provider.
type userImportShareHost struct {
	userImportShareUnasked
	*userImportShareReader
}

// No provider offers an enclave.
func (self *userImportShareHost) EnclaveOffer(ctx context.Context, size string) (*protocol.CanonicalAction, error) {
	return nil, sidecar.ErrEnclaveNoProvider
}

// Dana shares her import of a link, kind 28, from her desktop's app, with a line of her own on it. Its page says the
// import's name and that line to anyone with the link, and no more, a credential she typed there gone from it; a
// signed-in receiver sees the source and the commit, and the file is theirs. It holds the reference alone, without her
// line, and reviews to the values Dana chose. The import is stored by the owner's own writer, since no desktop can Get
// one yet. A featured one is never shared (QD-2209).
func TestE2eImp3Share(t *testing.T) {
	pack, err := computetest.NewFakePack(computetest.FakePackDocs, &computetest.FakePackArgs{Markers: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	models := func(t testing.TB) {
		t.Helper()
		engine, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: []*sidecar.InferManifestModel{computetest.ScriptedManifestModel(irevWorker)}})
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, engine.Manifest())
	}
	withProgramShareWorldOn(t, models, func(t testing.TB, ctx context.Context, world *World, shares *programShareWorld) {
		settings := sidecar.DefaultProgramSettings()
		host := &userImportShareHost{userImportShareReader: &userImportShareReader{files: pack.Files}}
		settings.ImportHost = host
		sent, err := settings.DetectPack(ctx, &sidecar.ProgramPackRequest{Input: pack.Repo, Options: sidecar.ProgramImportOptions{Name: "danas-docs", IdleStop: 45}})
		if err != nil {
			t.Fatalf("review the link: %v", err)
		}
		fields := sent.Reference.Fields
		core := shares.desktops[0].device.Sidecar()
		store, err := core.ProgramStore()
		if err != nil {
			t.Fatal(err)
		}
		enclave, snapshot := sidecar.NewId(), sidecar.ProgramSha256(sha256.Sum256([]byte("a synthetic snapshot")))
		program, err := sidecar.SaveProgramImportForTest(ctx, store, sent.Reference, enclave, snapshot)
		if err != nil {
			t.Fatalf("store Dana's import: %v", err)
		}
		if err := flushCaseRecord(ctx, shares.desk.writer); err != nil {
			t.Fatal(err)
		}

		dana := &tmplWorld{World: world, writer: shares.desk.writer, laptop: newUserReviewTerminal(t, ctx, userReviewRuntimeDirectory(t), "laptop", core)}
		dana.laptop.serve(t, sidecar.ProgramShareDaemonMethods(dana.laptop.daemon))
		const line = "My team's docs helpers, <b>tansy</b>."
		// a typed credential is scanned out as any is
		typed := line + " Ask with " + userImportShareToken
		options, err := json.Marshal(map[string]string{"description": typed, "audience": sidecar.ProgramShareAudienceNameAnyone})
		if err != nil {
			t.Fatal(err)
		}
		review := tmpl18ShareWith(ctx, t, dana, shares, program, string(options), line+" Ask with [removed]")
		if review.RemovedCount != 1 || !slices.ContainsFunc(review.Lines, func(shown string) bool { return strings.Contains(shown, line) && strings.Contains(shown, "[removed]") }) {
			t.Fatalf("the card Dana approved says %q, %d removed", review.Lines, review.RemovedCount)
		}
		capture := world.T3().Net().Capture()
		for name, value := range map[string]string{"the share id": review.ShareId, "Dana's line": "tansy", "her credential": userImportShareToken, "the import's source": fields.Source, "its commit": fields.Commit, "its name": program.Name} {
			capture.Forbid(name, []byte(value))
		}
		shares.serve(ctx, t, world, shares.desktops[0])

		anonymous := shares.browser(t, world, "")
		response, page := anonymous.get(ctx, t, shares.page)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("the shared import's page: status %d", response.StatusCode)
		}
		for _, want := range []string{program.Name, "My team&#39;s docs helpers, &lt;b&gt;tansy&lt;/b&gt;. Ask with [removed]", "Sign in with URnetwork</a> to see where it comes from and to import it."} {
			if !strings.Contains(string(page), want) {
				t.Fatalf("the shared import's page lacks %q:\n%s", want, page)
			}
		}
		// an import has no agents of its own to count, and where it comes from is a signed-in visitor's
		for _, more := range []string{"<dt>Agents</dt>", fields.Source, fields.Commit} {
			if strings.Contains(string(page), more) {
				t.Fatalf("the shared import's page says %q to anyone with the link", more)
			}
		}
		private := map[string]string{"its enclave": enclave.String(), "its snapshot": snapshot.String()}
		for name, value := range private {
			if strings.Contains(string(page), value) {
				t.Fatalf("the page shows %s", name)
			}
		}
		if strings.Contains(string(page), fields.Commit) || strings.Contains(string(page), irevWorker) {
			t.Fatalf("the page shows a visitor with no account what the import runs:\n%s", page)
		}
		response, _ = anonymous.get(ctx, t, shares.page+"/program.agentx")
		shares.signIn(t, response)

		sam := shares.browser(t, world, programShareOutsider(ctx, t, world, shares.desktops[0].device.Network.NetworkId))
		if response, page = sam.open(ctx, t, shares.page+"/graph"); response.StatusCode != http.StatusOK {
			t.Fatalf("the shared import, signed in: status %d", response.StatusCode)
		}
		for _, want := range []string{program.Name, "Where it comes from", fields.Source, fields.Commit, "Import", "Download"} {
			if !strings.Contains(string(page), want) {
				t.Fatalf("the shared import, signed in, lacks %q", want)
			}
		}
		response, file := sam.open(ctx, t, shares.page+"/program.agentx")
		if digest := sha256.Sum256(file); response.StatusCode != http.StatusOK || hex.EncodeToString(digest[:]) != review.AgentxSha256 {
			t.Fatalf("the file Sam took: status %d, %d bytes of SHA-256 %x", response.StatusCode, len(file), digest)
		}
		members, err := computetest.ReadProgramArchive(file)
		if err != nil || len(members) != 1 || members[0].Header.Name != "agentx.json" {
			t.Fatalf("the file holds %d members, %v", len(members), err)
		}
		for name, value := range private {
			if strings.Contains(string(page), value) || strings.Contains(string(members[0].Data), value) {
				t.Fatalf("Sam sees %s", name)
			}
		}
		if strings.Contains(string(members[0].Data), "tansy") {
			t.Fatal("the file carries what Dana said of it")
		}
		if stored, err := store.Get(ctx, program.Id); err != nil || stored.Program.Description != "" {
			t.Fatalf("the share changed Dana's import: %+v, %v", stored, err)
		}
		reference, err := settings.ReadImportReference(file)
		if err != nil {
			t.Fatalf("read the shared reference: %v", err)
		}
		if reviewed, err := settings.ReviewSharedImport(ctx, host, host, reference); err != nil || !sameUserImportReference(reviewed.Reference, sent.Reference) {
			t.Fatalf("Sam's review of what Dana shared: %+v, %v", reviewed, err)
		}
		// the pin's bytes changed since: he is shown nothing of them
		host.files = computetest.FakePackFiles{"SKILL.md": {Data: []byte("---\nname: other\ndescription: Other.\n---\n")}}
		if reviewed, err := settings.ReviewSharedImport(ctx, host, host, reference); err == nil || reviewed != nil {
			t.Fatalf("Sam's review of other bytes: %+v, %v", reviewed, err)
		}
	})
}
