//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// HOME-8 exercises hosted retention and storage quota at a paid-tier exit.
// The personal exit uses a signed App Store preference and refund. The Team
// exit and renewal use the isolated paid-window fixture and the real grant
// writer. The NAS accepts sealed objects through a fixture for the pending
// Community storage protocol. The storage deadlines and lapse mail remain open.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

func requireUserHomeDowngradePrivateNetwork(t *testing.T) {
	t.Helper()
	requireLoopbackOnly(t, "the downgrade fixture")
}

func postUserHomeDowngradeAppleEvent(ctx context.Context, t testing.TB, world *World, notification *computetest.FakeStoreNotification) {
	t.Helper()
	if notification == nil {
		t.Fatal("FakeAppStore did not queue the signed notification")
	}
	status, _, err := world.T3().Api().Call(ctx, http.MethodPost, "/apple/notification", "", json.RawMessage(notification.Body))
	if err != nil || status != http.StatusOK {
		t.Fatalf("send App Store notification %q to the actual webhook: HTTP %d, %v", notification.Type, status, err)
	}
}

func requireUserHomeDowngradeTier(ctx context.Context, t testing.TB, networkId server.Id, want model.NetworkTier) {
	t.Helper()
	if actual := model.NetworkTierOfFresh(ctx, networkId); actual != want {
		t.Fatalf("network tier is %s, want %s", actual, want)
	}
}

func requireUserHomeDowngradeLimits(ctx context.Context, t testing.TB, world *World, device *sidecart3.T3Device, want model.NetworkTier) *sidecar.QuotaLimits {
	t.Helper()
	status, body, err := world.T3().Api().Call(ctx, http.MethodGet, "/sidecar/limits", device.Bearer(), nil)
	limits := &sidecar.QuotaLimits{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, limits) != nil || limits.Tier != string(want) || len(limits.Limits) == 0 {
		t.Fatalf("read the %s quota as the admitted device: HTTP %d, tier %q, %v", want, status, limits.Tier, err)
	}
	storage, exists := limits.Limits["storage"]
	if !exists || want == model.NetworkTierFree && storage != 0 {
		t.Fatalf("the %s hosted storage limit is %d (present %t)", want, storage, exists)
	}
	return limits
}

func requireUserHomeDowngradeReadScope(ctx context.Context, t testing.TB, device *sidecart3.T3Device, resource string, repoId sidecar.Id) string {
	t.Helper()
	scope := "repo:" + repoId.String() + ":r"
	scopes := []string{scope}
	device.Sidecar().ForgetServiceToken(resource, scopes)
	if token, granted, err := device.Sidecar().GrantedServiceToken(ctx, resource, scopes); err != nil || token == "" || !slices.Contains(granted, scope) {
		t.Fatalf("the authenticated device lost its signed hosted read grant: %v", err)
	}
	return scope
}

func requireUserHomeDowngradeExit(ctx context.Context, t testing.TB, networkId server.Id, want model.NetworkTier) time.Time {
	t.Helper()
	at, from, ok := model.NetworkDowngradeTime(ctx, networkId)
	if !ok || from != want || at.IsZero() || at.After(server.NowUtc()) {
		t.Fatalf("recorded paid-tier exit is (%s, %s, %t), want an ended %s window", at, from, ok, want)
	}
	return at
}

func userHomeDowngradeRepo(t testing.TB, device *sidecart3.T3Device, repoId sidecar.Id) *sidecar.EvsRepo {
	t.Helper()
	client, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	return client.Repo(repoId)
}

func requireUserHomeDowngradeWrite(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path string, text string) *sidecar.EvsWriteResult {
	t.Helper()
	ack, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(text), Size: int64(len(text))})
	if err != nil || ack == nil {
		t.Fatalf("write the real hosted file %q: %v", path, err)
	}
	return ack
}

func requireUserHomeDowngradeRead(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path string, want string, ack *sidecar.EvsWriteResult, signer sidecar.Id) string {
	t.Helper()
	var body bytes.Buffer
	file, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &body)
	if err != nil || file == nil || file.CommitVersion != ack.Version || file.Version != ack.PathVersion ||
		file.PushId != ack.PushId || file.SignerSidecarId != signer || body.String() != want {
		t.Fatalf("fresh signed readback of %q at commit %d: %v", path, ack.Version, err)
	}
	return body.String()
}

func requireUserHomeDowngradeTeamRoles(ctx context.Context, t testing.TB, team *WorldTeam, member *WorldTeamMember, reader *sidecart3.T3Device, grantPin *bridge.AuthPin) {
	t.Helper()
	state := reader.Follower().VerifiedState()
	if state == nil || !state.OnChain(grantPin) || state.Member(team.Owner.MemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_OWNER ||
		state.Member(member.MemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_MEMBER {
		t.Fatal("the independent device lost a verified Team role or signed repo grant")
	}
	admission := state.Sidecar(reader.Sidecar().Identity().SidecarId)
	if admission == nil || admission.MemberId != member.MemberId || admission.Row.GetRevokedAt() != 0 {
		t.Fatal("the independent device lost its active signed admission")
	}
	ownerRow := model.GetNetworkMember(ctx, server.Id(team.Owner.MemberId))
	memberRow := model.GetNetworkMember(ctx, server.Id(member.MemberId))
	if ownerRow == nil || ownerRow.Pending || ownerRow.Role != model.NetworkMemberRoleOwner ||
		memberRow == nil || memberRow.Pending || memberRow.Role != model.NetworkMemberRoleMember ||
		ownerRow.NetworkId != team.NetworkId || memberRow.NetworkId != team.NetworkId {
		t.Fatal("the service lost or changed an admitted Team membership")
	}
}

// The in-process World does not run taskworker. Supply the same verified
// ACL and production name translation that its downgrade worker reads.
// The in-process World does not run taskworker. Supply the same verified
// ACL and production name translation that its downgrade worker reads.
func installUserHome8PublishedNames(gate *sidecar.AclGateCache, networkId server.Id, minVersion uint64) func() {
	model.SetTlsPublishedNamesSource(func(ctx context.Context, id server.Id, at time.Time) ([]*model.TlsPublishedName, error) {
		if id != networkId {
			return nil, fmt.Errorf("HOME-8 downgrade requested published names for unexpected network %s", id)
		}
		snapshot, status := gate.State(sidecar.Id(id))
		if status != sidecar.AclGateLoaded || snapshot == nil || snapshot.Acl == nil || snapshot.Pin.GetVersion() < minVersion {
			return nil, fmt.Errorf("HOME-8 published names unavailable for %s at verified version %d or later (gate %v)", id, minVersion, status)
		}
		return model.TlsPublishedNamesOf(ctx, id, snapshot.Acl.PublishedNames(at)), nil
	})
	return func() { model.SetTlsPublishedNamesSource(nil) }
}
