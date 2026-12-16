//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The week's tagged CI device checks the actual shared Git commit and publishes a signed report to a separate repo.
package sidecare2e

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

const userDayTeamCiReportPath = "ci/result.txt"

// The expected bytes and receipt, paired with the Owner's independent reader.
type userDayTeamCiResult struct {
	repo     *sidecar.EvsRepo
	write    *sidecar.EvsWriteResult
	runnerId sidecar.Id
	body     string
}

// Admits one tagged device to Acme and runs a local Git job on Ed's signed handoff.
func runUserDayTeamCi(ctx context.Context, t testing.TB, team *WorldTeam, owner, source *sidecart3.T3Device,
	project *sidecar.EvsRepo, git, bundlePath, commit string) userDayTeamCiResult {
	t.Helper()
	tagId, ok := team.TagId("ci")
	if !ok {
		t.Fatal("Acme's signed policy did not name tag:ci")
	}
	report := createUserDayTeamRepo(ctx, t, team, owner, protocol.RepoKind_REPO_KIND_GENERAL)
	if _, err := team.Grant(ctx, owner, project.RepoId(), tagId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
		t.Fatalf("grant the runner read access to Acme's project: %v", err)
	}
	if _, err := team.Grant(ctx, owner, report.RepoId(), tagId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
		t.Fatalf("grant the runner write access to its report repo: %v", err)
	}
	devices, err := team.AddTagged(ctx, owner, "ci", 1)
	if err != nil || len(devices) != 1 {
		t.Fatalf("enroll and admit one tagged CI device on Acme: %v", err)
	}
	runner := devices[0]
	identity := runner.Sidecar().Identity()
	if identity == nil || identity.NetworkId != sidecar.Id(team.NetworkId) {
		t.Fatal("the runner did not enroll on Acme")
	}
	state := runner.Follower().VerifiedState()
	row := state.SidecarRow(identity.SidecarId)
	sponsorId, sponsored := state.Sponsor(identity.SidecarId)
	if row == nil || row.GetRevokedAt() != 0 || len(row.GetMemberId()) != 0 || len(row.GetTagIds()) != 1 ||
		!bytes.Equal(row.GetTagIds()[0], tagId.Bytes()) || !sponsored || sponsorId != team.Owner.MemberId {
		t.Fatal("the runner did not verify Ana's signed nonmember CI admission")
	}
	acl, err := state.Acl()
	if err != nil {
		t.Fatal(err)
	}
	subject, now := sidecar.AclSidecarSubject(identity.SidecarId), time.Now()
	input := acl.EvsAccess(subject, project.RepoId(), sidecar.AclTokenAudienceEvs, now).Rights
	output := acl.EvsAccess(subject, report.RepoId(), sidecar.AclTokenAudienceEvs, now).Rights
	if !input.Has(sidecar.AclEvsRead) || input.Has(sidecar.AclEvsWrite) || !output.Has(sidecar.AclEvsWrite) {
		t.Fatal("the signed CI scope did not distinguish project reads from report writes")
	}
	for _, repoId := range []sidecar.Id{project.RepoId(), report.RepoId()} {
		if _, err := worldKeysAwaitGeneration(ctx, runner, repoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("the tagged runner did not receive its authorized repo key: %v", err)
		}
	}
	evs, err := runner.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	worktree := openUserDayTeamBundle(ctx, t, git, evs.Repo(project.RepoId()), bundlePath, source)
	if head := runUserDayTeamGit(ctx, t, git, worktree, "rev-parse", "HEAD"); head != commit {
		t.Fatal("the CI checkout did not contain Ed's exact final commit")
	}
	runUserDayTeamGit(ctx, t, git, worktree, "fsck", "--strict", "--no-reflogs", "HEAD")
	runUserDayTeamGit(ctx, t, git, worktree, "diff", "--check", "HEAD^", "HEAD", "--", "demo.txt")

	body := "commit=" + commit + "\nchecks=git-fsck,git-diff-check\nstatus=passed\n"
	write, err := evs.Repo(report.RepoId()).Write(ctx, &sidecar.EvsWriteArgs{
		Path: userDayTeamCiReportPath, Content: strings.NewReader(body), Size: int64(len(body)),
	})
	if err != nil || write == nil {
		t.Fatalf("the tagged runner did not publish the passing CI report: %v", err)
	}
	return userDayTeamCiResult{repo: report, write: write, runnerId: identity.SidecarId, body: body}
}
