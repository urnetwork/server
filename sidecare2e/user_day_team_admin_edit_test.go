//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Two DAY-2 administrators prepare edits from one signed policy. The second
// device needs a fresh preview after the first device's save lands.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"google.golang.org/protobuf/proto"
)

// Ana confirms her edit while Ben still holds a different confirmation. Cleo
// independently reads the winning signed policy after Ben's re-preview.
func verifyUserDayTeamAdminEdit(ctx context.Context, t testing.TB, team *WorldTeam, ana, ben, cleo *sidecart3.T3Device, benMemberId sidecar.Id) {
	t.Helper()
	base, source := readUserDayTeamAdminPolicy(ctx, t, ana)
	benBase, benSource := readUserDayTeamAdminPolicy(ctx, t, ben)
	if !proto.Equal(base.Pin(), benBase.Pin()) || !proto.Equal(base.Base(), benBase.Base()) || !bytes.Equal(source, benSource) {
		t.Fatal("Ana and Ben did not read the same signed policy before their edits")
	}

	anaId := ana.Sidecar().Identity().SidecarId
	benId := ben.Sidecar().Identity().SidecarId
	anaMemberId := team.Owner.MemberId
	if anaId == benId || anaMemberId == benMemberId ||
		base.Member(anaMemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_OWNER ||
		benBase.Member(benMemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_ADMIN ||
		!bytes.Equal(base.SidecarRow(anaId).GetMemberId(), anaMemberId.Bytes()) ||
		!bytes.Equal(benBase.SidecarRow(benId).GetMemberId(), benMemberId.Bytes()) {
		t.Fatal("the two edits must come from Acme's independently enrolled Owner and Admin")
	}

	destination := team.Owner.Devices()[1].Sidecar().Identity().SidecarId
	anaEdit := userDayTeamAdminPolicyEdit(t, source, anaId, destination)
	benEdit := userDayTeamAdminPolicyEdit(t, source, benId, destination)
	anaPlan := previewUserDayTeamAdminPolicy(ctx, t, ana, anaEdit)
	benPlan := previewUserDayTeamAdminPolicy(ctx, t, ben, benEdit)
	// The same proposal has the same confirmation digest when both devices
	// are looking at the same exact config ref and its effective changes.
	benCommon := previewUserDayTeamAdminPolicy(ctx, t, ben, anaEdit)
	if anaPlan.Digest != benCommon.Digest || anaPlan.Digest == benPlan.Digest ||
		!bytes.Equal(anaPlan.BaseHead.File(sidecar.ConfigHeadPolicyPath), source) ||
		!bytes.Equal(benPlan.BaseHead.File(sidecar.ConfigHeadPolicyPath), source) {
		t.Fatal("the two devices did not prepare distinct edits from one confirmed base")
	}

	winner, err := ana.Sidecar().SaveAclPolicy(ctx, anaEdit, anaPlan.Digest, sidecar.SidecarActConfirmed)
	if err != nil || winner == nil || winner.GetVersion() != base.Pin().GetVersion()+1 {
		t.Fatalf("Ana's confirmed policy did not land as the next signed base: %v", err)
	}
	if err := team.Sync(ctx, winner.GetVersion()); err != nil {
		t.Fatalf("sync Ana's signed ACL edit: %v", err)
	}
	winnerSource := anaPlan.Head.File(sidecar.ConfigHeadPolicyPath)
	benWinner, benWinnerSource := readUserDayTeamAdminPolicy(ctx, t, ben)
	if !proto.Equal(benWinner.Pin(), winner) || !bytes.Equal(benWinnerSource, winnerSource) {
		t.Fatal("Ben did not verify Ana's policy before confirming his earlier preview")
	}
	stale, err := ben.Sidecar().SaveAclPolicy(ctx, benEdit, benPlan.Digest, sidecar.SidecarActConfirmed)
	if stale != nil || !errors.Is(err, sidecar.ErrAclSaveUnconfirmed) {
		t.Fatalf("Ben's prior confirmation must require a fresh preview: %v", err)
	}

	fresh := previewUserDayTeamAdminPolicy(ctx, t, ben, benEdit)
	if fresh.Digest == benPlan.Digest || !bytes.Equal(fresh.BaseHead.File(sidecar.ConfigHeadPolicyPath), winnerSource) ||
		!bytes.Equal(fresh.Head.File(sidecar.ConfigHeadPolicyPath), benPlan.Head.File(sidecar.ConfigHeadPolicyPath)) {
		t.Fatal("Ben's fresh preview did not show his original edit against Ana's saved policy")
	}
	retained, retainedSource := readUserDayTeamAdminPolicy(ctx, t, cleo)
	if !proto.Equal(retained.Pin(), winner) || !proto.Equal(retained.Base(), benWinner.Base()) ||
		!bytes.Equal(retainedSource, winnerSource) {
		t.Fatal("Cleo did not read Ana's exact retained policy and signed base")
	}
	if !slices.ContainsFunc(sidecar.AclLog(retained), func(entry sidecar.AclLogEntry) bool {
		return entry.N == winner.GetVersion() && entry.ConfigVersion == retained.Base().GetConfigVersion() && entry.SignerSidecarId == anaId
	}) {
		t.Fatal("Cleo's verified ACL log did not attribute the retained policy to Ana")
	}
	t.Log("Ana's confirmed ACL edit stayed in force. Ben's earlier confirmation was refused and his next preview used Ana's base.")
}

// Reads the policy bytes named by the device's freshly followed signed base.
func readUserDayTeamAdminPolicy(ctx context.Context, t testing.TB, device *sidecart3.T3Device) (*sidecar.ConfigState, []byte) {
	t.Helper()
	follower := device.Follower()
	if err := follower.Client().CatchUp(ctx); err != nil {
		t.Fatalf("follow %s's signed policy: %v", device.Name, err)
	}
	state := follower.VerifiedState()
	if state == nil || state.Pin() == nil || state.Base() == nil {
		t.Fatalf("%s did not verify a signed config base", device.Name)
	}
	base := state.Base()
	head, err := follower.Heads().ReadConfigHead(ctx, base.GetConfigVersion(), base.GetConfigHeadSha256())
	if err != nil {
		t.Fatalf("read %s's signed config head: %v", device.Name, err)
	}
	source, err := head.ReadFile(sidecar.ConfigHeadPolicyPath)
	if err != nil || len(source) == 0 {
		t.Fatalf("read %s's signed ACL policy: %v", device.Name, err)
	}
	return state, source
}

// Each draft adds a rule for the same unserved Team-local fixture port. The
// existing CI, partner, and other policy entries are carried forward.
func userDayTeamAdminPolicyEdit(t testing.TB, source []byte, reader, destination sidecar.Id) []byte {
	t.Helper()
	var document map[string]json.RawMessage
	if err := json.Unmarshal(source, &document); err != nil || document == nil {
		t.Fatalf("read the existing Team ACL document: %v", err)
	}
	var grants []json.RawMessage
	if existing := document["grants"]; len(existing) != 0 {
		if err := json.Unmarshal(existing, &grants); err != nil {
			t.Fatalf("read the existing Team grants: %v", err)
		}
	}
	grant, err := json.Marshal(map[string][]string{
		"src":   {"sidecar:" + reader.String()},
		"dst":   {"sidecar:" + destination.String()},
		"allow": {"dial"},
		"ip":    {"tcp:41319"},
	})
	if err != nil {
		t.Fatal(err)
	}
	document["grants"], err = json.Marshal(append(grants, json.RawMessage(grant)))
	if err != nil {
		t.Fatal(err)
	}
	draft, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return draft
}

// Uses the public preview API on the current writer's verified config.
func previewUserDayTeamAdminPolicy(ctx context.Context, t testing.TB, device *sidecart3.T3Device, source []byte) *sidecar.AclSavePlan {
	t.Helper()
	plan, err := device.Sidecar().PlanAclPolicy(ctx, source)
	if err != nil || plan == nil {
		t.Fatalf("preview %s's ACL edit: %v", device.Name, err)
	}
	if err := plan.Tests.Err(); err != nil || plan.PreviewOnly {
		t.Fatalf("%s did not receive a confirmable ACL preview: %v", device.Name, err)
	}
	return plan
}
