package model

// What a network keeps after its plan's end, by kind of repo (network_plan_end_delete.go).

import (
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar/protocol"
)

// Every kind of repo either goes after a plan's end, as the mails say, or stays, and one that this binary doesn't know stays.
func TestPlanEndContentKinds(t *testing.T) {
	goes := map[protocol.RepoKind]bool{
		protocol.RepoKind_REPO_KIND_UNSPECIFIED: false,
		protocol.RepoKind_REPO_KIND_GENERAL:     true,
		protocol.RepoKind_REPO_KIND_RECORD:      true,
		protocol.RepoKind_REPO_KIND_CONFIG:      false,
		protocol.RepoKind_REPO_KIND_DIRECTORY:   false,
		protocol.RepoKind_REPO_KIND_TEAM_RECORD: true,
		protocol.RepoKind_REPO_KIND_MAILCFG:     false,
		protocol.RepoKind_REPO_KIND_VAULT:       true,
		protocol.RepoKind_REPO_KIND_MAILBOX:     true,
		protocol.RepoKind_REPO_KIND_SECRET:      true,
		protocol.RepoKind_REPO_KIND_AGENTS:      false,
		protocol.RepoKind_REPO_KIND_AGENT:       true,
		protocol.RepoKind_REPO_KIND_LISTENERS:   false,
	}
	values := protocol.RepoKind(0).Descriptor().Values()
	for index := range values.Len() {
		kind := protocol.RepoKind(values.Get(index).Number())
		want, known := goes[kind]
		if !known {
			t.Fatalf("%s neither goes nor stays: say which, and in the mails if it goes", kind)
		}
		if PlanEndContentKind(kind) != want {
			t.Fatalf("%s goes: %t", kind, !want)
		}
	}
	connect.AssertEqual(t, PlanEndContentKind(protocol.RepoKind(200)), false)
}
