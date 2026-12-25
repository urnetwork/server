//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A template on the product's own provider (DESIGN-COMPUTE §41.29), in the world of TMPL-6 to TMPL-10: Dana's repository
// is one of hers in EVS, her enclave fetches each pinned tool through its own way out and runs it in its container, and
// its scheduler does the first run by itself. The test supplies what is outside the product: the tools' host with one
// stand-in program for every tool, and a release whose cut recorded their checksums.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Where the stand-in release says its tools are.
const tmplOwnTools = "tools.example"

// The checks' world where the enclave gets the tools of a language from a host of the test's.
type tmplOwnWorld struct {
	*tmplChecksWorld
	// What lies beyond the enclave's way out.
	web *computetest.FakeWeb
	// The language whose tools the release pins, "" for every one, and what the tools' host serves for one of them.
	language string
	artifact func(tool, version string) []byte
}

// Runs body with no provider of the test's own on any device.
func withTmplOwnWorld(t *testing.T, name string, body func(context.Context, testing.TB, *tmplOwnWorld)) {
	t.Helper()
	runTmplChecksWorld(t, name, nil, true, func(ctx context.Context, t testing.TB, world *tmplChecksWorld) {
		body(ctx, t, newTmplOwnWorld(t, world, name))
	})
}

// Puts the tools' host outside build1.
func newTmplOwnWorld(t testing.TB, world *tmplChecksWorld, name string) *tmplOwnWorld {
	t.Helper()
	web, err := computetest.NewFakeWeb(nil, name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(web.Close)
	web.AddSite(&computetest.FakeWebSite{Name: tmplOwnTools, Answers: [][]netip.Addr{{netip.MustParseAddr("203.0.113.70")}}, Pages: map[string]*computetest.FakeWebPage{}})
	if err := sidecar.InstallWebFetchOutsideForTest(world.room.Sidecar(), web.RootCAs(), func(context.Context) (sidecar.FetchSession, error) {
		return &userHumanWebSession{web: web}, nil
	}); err != nil {
		t.Fatalf("put the tools' host outside the enclave: %v", err)
	}
	// build1 is an enclave, whose fetches leave by the mode it was launched with and by no other way. Its launch left its
	// settings in Dana's vault, where an enclave with a way out reads whose models it works with.
	saveUserEnclave(t, t.Context(), world.laptop.core, world.room.Sidecar().Identity().SidecarId, &sidecar.EnclaveSettingsFile{
		EnclaveId: world.enclaveId, Name: tmplChecksRunner, Role: "agents", Provider: sidecar.EnclaveProviderReference, Egress: string(sidecar.EnclaveEgressDirect),
	})
	_, remove, err := installUserImportEgress(t.Context(), world.room.Sidecar(), sidecar.EnclaveEgressDirect)
	if err != nil {
		t.Fatalf("apply the enclave's egress mode: %v", err)
	}
	t.Cleanup(remove)
	if err := world.room.Sidecar().InstallEnclaveDirectDialerForTest(&tmplOwnRoute{web: web}); err != nil {
		t.Fatalf("lead the enclave's own route to the tools' host: %v", err)
	}
	return &tmplOwnWorld{tmplChecksWorld: world, web: web, language: "Go", artifact: tmplChecksArtifact}
}

// The last hop of build1's own route: whatever it resolves and dials is the stand-in web's.
type tmplOwnRoute struct {
	web *computetest.FakeWeb
}

// See sidecar.ServiceEgressDialer.
func (self *tmplOwnRoute) Session(context.Context, *sidecar.ServiceEgressDialArgs) (sidecar.ServiceEgressDialSession, error) {
	return &tmplOwnSession{userHumanWebSession: &userHumanWebSession{web: self.web}}, nil
}

// One connection over that route, whose names and hosts are the stand-in web's.
type tmplOwnSession struct {
	*userHumanWebSession
}

// See sidecar.ServiceEgressDialSession: its own route has no exit.
func (self *tmplOwnSession) Exit() (sidecar.Id, string) { return sidecar.Id{}, "" }

// Makes a repository of Dana's with these files on main, which her devices read. Her enclave may not open it yet.
func (self *tmplOwnWorld) repository(ctx context.Context, t testing.TB, files map[string]string) sidecar.Id {
	t.Helper()
	laptop := self.network.Owner()
	repo, err := self.network.CreateRepo(ctx, laptop, protocol.RepoKind_REPO_KIND_GENERAL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := self.network.Grant(ctx, laptop, repo.RepoId(), self.network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, self.World, self.network, repo.RepoId())
	for _, name := range slices.Sorted(maps.Keys(files)) {
		self.save(ctx, t, repo.RepoId(), name, files[name])
	}
	return repo.RepoId()
}

// Dana's own change on main, from her laptop.
func (self *tmplOwnWorld) save(ctx context.Context, t testing.TB, repository sidecar.Id, name, text string) {
	t.Helper()
	written, err := self.laptop.core.EvsClient().Repo(repository).Write(ctx, &sidecar.EvsWriteArgs{Path: name, Content: strings.NewReader(text), Size: int64(len(text))})
	if err != nil || written.Queued != nil {
		t.Fatalf("save %s from the laptop: %v", name, err)
	}
}

// Dana lets her enclave write to the repository, as she does for any device.
func (self *tmplOwnWorld) admit(ctx context.Context, t testing.TB, repository sidecar.Id) {
	t.Helper()
	room := self.room.Sidecar()
	pin, err := self.network.Grant(ctx, self.network.Owner(), repository, room.Identity().SidecarId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatal(err)
	}
	for _, core := range []*sidecar.Sidecar{self.laptop.core, self.phone.core, room} {
		if _, err := core.ConfigFollower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := worldKeysAwaitGeneration(ctx, self.room, repository, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("give the enclave the repository's key: %v", err)
	}
}

// The command a check's tool brings: the repository's own wrapper starts the installed Gradle, and what a check runs in
// a shell is the tool's own command, never the shell.
func tmplOwnCommand(check sidecar.ProgramTemplateCheck) string {
	switch check.Command[0] {
	case "./gradlew":
		return "gradle"
	case "sh":
		return strings.ToLower(strings.ReplaceAll(check.Tool, " ", "-"))
	}
	return check.Command[0]
}

// The shipped release with every tool of the world's language pinned at the tools' host, which serves it. One program
// answers for all the checks that name its command, as a linter's own rules and a toolchain's subcommands do: the
// enclave takes no two artifacts with one command. A CI runner has them too.
func (self *tmplOwnWorld) release(t testing.TB, edit func(map[string]*templateArchive)) fs.FS {
	t.Helper()
	release := newTemplateRelease(t, func(archives map[string]*templateArchive) {
		if edit != nil {
			edit(archives)
		}
		owners := map[string]string{"gradle": "Gradle", "swift": "Swift", "uv": "pytest"}
		for tool, command := range tmplChecksPrograms {
			owners[command] = tool
		}
		programs, served := map[string]sidecar.ProgramTemplateCheck{}, map[string]*sidecar.ProgramTemplateTool{}
		for _, id := range slices.Sorted(maps.Keys(archives)) {
			for _, check := range archives[id].checks(t) {
				if command := tmplOwnCommand(check); check.Tool == owners[command] {
					programs[command] = check
				}
			}
		}
		for _, id := range slices.Sorted(maps.Keys(archives)) {
			tools, seen := []*sidecar.ProgramTemplateTool{}, map[string]bool{}
			for _, check := range archives[id].checks(t) {
				if self.language != "" && check.Language != self.language || seen[check.Tool+"@"+check.Version] {
					continue
				}
				seen[check.Tool+"@"+check.Version] = true
				self.host.release(check.Tool + "@" + check.Version)
				command, program := tmplOwnCommand(check), check
				if owner, ok := programs[command]; ok {
					program = owner
				}
				key := command + "-" + program.Version
				artifact := served[key]
				if artifact == nil {
					body := self.artifact(program.Tool, program.Version)
					if !self.web.SetPage(tmplOwnTools, "/"+key, &computetest.FakeWebPage{ContentType: "application/octet-stream", Body: body}) {
						t.Fatal("the tools' host took no artifact")
					}
					artifact = &sidecar.ProgramTemplateTool{Platform: "linux/amd64", Url: "https://" + tmplOwnTools + "/" + key,
						Sha256: fmt.Sprintf("%x", sha256.Sum256(body)), Format: sidecar.ProgramTemplateToolFile, Commands: map[string]string{command: ""}}
					if command == self.lacks {
						// the tool's own program alone, which its check runs by the command the image would bring
						artifact.Commands = map[string]string{program.Tool: ""}
					}
					served[key] = artifact
				}
				tool := *artifact
				tool.Tool, tool.Version = check.Tool, check.Version
				tools = append(tools, &tool)
			}
			if len(tools) != 0 {
				archives[id].files["install/manifest.json"] = tmplOwnCanonical(t, tools)
			}
		}
	})
	self.host.equip(self.host.ci)
	return release
}

// value as the release's packer writes it, its names in order.
func tmplOwnCanonical(t testing.TB, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var ordered any
	if err := json.Unmarshal(raw, &ordered); err != nil {
		t.Fatal(err)
	}
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(ordered); err != nil {
		t.Fatal(err)
	}
	return bytes.TrimSuffix(encoded.Bytes(), []byte("\n"))
}

// The branches of a repository as evs lists them to the laptop.
func (self *tmplOwnWorld) refs(ctx context.Context, t testing.TB, repository sidecar.Id) int {
	t.Helper()
	listing, err := self.laptop.core.EvsClient().Repo(repository).ListRefs(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	return len(listing.Refs)
}

// One file of a branch as the laptop reads and verifies it, and the device that signed its push. False where the branch
// or the file is not there.
func (self *tmplOwnWorld) read(ctx context.Context, t testing.TB, repository sidecar.Id, branch, name string) (string, sidecar.Id, bool) {
	t.Helper()
	var text bytes.Buffer
	info, err := self.laptop.core.EvsClient().Repo(repository).ReadHead(ctx, &sidecar.EvsReadArgs{RefName: []byte(branch), Path: name, Fresh: true}, &text)
	if err != nil {
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		return "", sidecar.Id{}, false
	}
	return text.String(), info.SignerSidecarId, true
}

// Waits for the branch the enclave's first run writes, and answers the device that signed it.
func (self *tmplOwnWorld) awaitBranch(ctx context.Context, t testing.TB, repository sidecar.Id, branch, name string) sidecar.Id {
	t.Helper()
	signer := sidecar.Id{}
	awaitPassiveVaultT3(t, ctx, "the enclave's first run to write "+branch, func(context.Context) (bool, error) {
		_, by, ok := self.read(ctx, t, repository, branch, name)
		signer = by
		if words, refused := self.reports.words(); !ok && refused {
			return false, fmt.Errorf("%s gave the schedule up: %s", tmplChecksRunner, words)
		}
		return ok, nil
	})
	return signer
}

// Dana's words at the end of what a program tells its first agent, saved by the app over the version she read.
func tmplEdits(t testing.TB, device *userReviewTerminal, program sidecar.Id, words string) *sidecar.ProgramInstructionsResult {
	t.Helper()
	programs := device.app.Programs()
	raw, err := programs.ReviewTrust(program.String())
	review := userReviewJson[sidecar.ProgramTrustReview](t, raw, err)
	if len(review.Agents) == 0 {
		t.Fatal("the program has no agent to tell anything")
	}
	raw, err = programs.SetInstructions(program.String(), review.Version.String(), "", review.Agents[0].Instructions+words, true)
	result := userReviewJson[sidecar.ProgramInstructionsResult](t, raw, err)
	if !result.Changed || result.ProgramId != program || result.Version == review.Version {
		t.Fatalf("the app saved %+v over version %s", result, review.Version)
	}
	return result
}
