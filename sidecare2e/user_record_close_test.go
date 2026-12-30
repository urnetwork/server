//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What the REC cases tell the shared close: what each device shows of the runs, and what the network's log holds of
// the vault.

package sidecare2e

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// What a device's reader shows of the runs in a vault: each prompt, and each tool call's input and answer.
func userRecordShown(t testing.TB, reader *sidecar.RecordReader, vaultId sidecar.Id) string {
	t.Helper()
	shown := []string{}
	for _, entry := range reader.Entries(vaultId) {
		switch entry.Kind() {
		case sidecar.RecordKindContext:
			body := &protocol.ContextBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatalf("read the run's context: %v", err)
			}
			shown = append(shown, body.GetPrompts()...)
		case sidecar.RecordKindToolCall:
			body := &protocol.ToolCallBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatalf("read the run's tool call: %v", err)
			}
			shown = append(shown, string(body.GetInput()), string(body.GetOutput()))
		}
	}
	return strings.Join(shown, "\n")
}

// The ids of the entries of kind that a device's reader holds of the runs in a vault, by what name makes of each.
func userRecordNames(reader *sidecar.RecordReader, vaultId sidecar.Id, kind sidecar.RecordKind, name func(entry *sidecar.RecordReadEntry) (string, error)) func(ctx context.Context) ([]string, error) {
	return func(ctx context.Context) ([]string, error) {
		if err := reader.Sync(ctx, vaultId); err != nil {
			return nil, err
		}
		names := []string{}
		for _, entry := range reader.Entries(vaultId) {
			if entry.Kind() != kind {
				continue
			}
			named, err := name(entry)
			if err != nil {
				return nil, err
			}
			names = append(names, named)
		}
		return names, nil
	}
}

// What a case states of the vault of its network's one member, having seen in the log that one stands, made by one of their
// devices: the first of those to stand makes it, the laptop's ur or their phone's app (DESIGN 11.12). Of two that file one,
// the earlier stands, and the other takes its own away again (createWorldMemberVault), which the case states. No device
// makes more than one, and each takes away its own.
func userRecordVaultSigned(ctx context.Context, t testing.TB, client *sidecar.ConfigClient, deviceNames map[sidecar.Id]string) []string {
	t.Helper()
	if err := client.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	state, err := client.State().Acl()
	if err != nil {
		t.Fatal(err)
	}
	named := func(signer []byte) string {
		signerId, err := sidecar.IdFromBytes(signer)
		if err != nil {
			t.Fatal(err)
		}
		if deviceNames[signerId] == "" {
			t.Errorf("the vault was signed by %s, none of the member's devices", signerId)
		}
		return deviceNames[signerId]
	}
	standing, signed, made := 0, []string{}, map[string]int{}
	for _, repoId := range state.RepoIds() {
		repo := state.Repo(repoId)
		if repo.GetKind() != protocol.RepoKind_REPO_KIND_VAULT {
			continue
		}
		// the repo's first admin row is of the statement that made it, and its signer the maker
		first := slices.MinFunc(repo.GetAdmins(), func(a, b *protocol.AclRepoAdminRow) int { return cmp.Compare(a.GetAt(), b.GetAt()) })
		maker := named(first.GetSigner())
		if made[maker] += 1; 1 < made[maker] {
			t.Errorf("the member's %s made %d vaults", maker, made[maker])
		}
		if repo.GetDeletion() == nil {
			// made at whichever time that device first stood, so the close takes it wherever it is, once (expect)
			standing += 1
			continue
		}
		deleter := named(repo.GetDeletion().GetSigner())
		if deleter != maker {
			t.Errorf("the member's %s took away the vault that the %s made", deleter, maker)
		}
		signed = append(signed, "repo_create(vault) by "+maker, "repo_delete by "+deleter)
	}
	if standing != 1 {
		t.Errorf("the member has %d vaults", standing)
	}
	return signed
}
