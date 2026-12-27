//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What the REC cases tell the shared close: what each device shows of the runs, and what the network's log holds of
// the vault.

package sidecare2e

import (
	"context"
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

// What the log of client's network holds of the laptop's vault for its member. Their phone, once open, may file one before
// it: the earlier stands, and the laptop takes its own away again (createWorldMemberVault).
func userRecordVaultSigned(ctx context.Context, t testing.TB, client *sidecar.ConfigClient, deviceNames map[sidecar.Id]string) []string {
	t.Helper()
	if err := client.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	state, err := client.State().Acl()
	if err != nil {
		t.Fatal(err)
	}
	standing, signed := 0, []string{"repo_create(vault) by laptop"}
	for _, repoId := range state.RepoIds() {
		repo := state.Repo(repoId)
		if repo.GetKind() != protocol.RepoKind_REPO_KIND_VAULT {
			continue
		}
		if repo.GetDeletion() == nil {
			standing += 1
			continue
		}
		signerId, err := sidecar.IdFromBytes(repo.GetDeletion().GetSigner())
		if err != nil {
			t.Fatal(err)
		}
		signed = append(signed, "repo_delete by "+deviceNames[signerId])
	}
	if standing != 1 {
		t.Errorf("the member has %d vaults", standing)
	}
	return signed
}
