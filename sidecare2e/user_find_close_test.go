//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The shared close of the FIND cases on Dana's devices (INTEGRATION.md 10.3): what her devices showed, the files each
// case wrote and their versions, what they drew and every statement of her network's log.

package sidecare2e

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/urnetwork/sidecar"
)

const (
	// The app on Dana's laptop, beside the laptop's own `ur` daemon.
	userFindDeskName = "the laptop's app"
	// The phone in acme, FIND-2's team.
	userFindSamDevice = "Sam's phone"
)

// What a FIND case left behind, for its close.
type userFindClose struct {
	// the repos whose files the close reads back, each file with every version the case wrote
	repos []*userFindRepo
	// devices beyond the ones every FIND case has
	natives []*userVariantNative
	// the least each meter drew beyond the files' bytes
	draws map[string]int64
	// the network's log, as caseNetwork.statements says
	statements []string
	// networks beside Dana's own
	others []*caseNetwork
}

// Tells the case's close what a device showed.
func showUserFind(device string, what string, text string) {
	if closing := caseCloseRunning.Load(); closing != nil {
		closing.Screens().Showed(device, what, text)
	}
}

// Holds the case's close to what it left behind. Call it last, while every device is open.
func (self *userFindWorld) finish(ctx context.Context, t testing.TB, closing *caseClose, left *userFindClose) {
	t.Helper()
	devices := map[sidecar.Id]string{
		self.phone.core.Identity().SidecarId: self.phone.device, self.desk.core.Identity().SidecarId: self.desk.device,
	}
	if self.Owner != nil {
		devices[self.Owner.Sidecar().Identity().SidecarId] = userStore1Owner
	}
	for _, native := range append([]*userVariantNative{self.Laptop, self.Nas}, left.natives...) {
		if native != nil {
			devices[native.Binding.SidecarId] = native.Name
		}
	}
	files := []*caseRepoFile{}
	for _, repo := range left.repos {
		for _, path := range slices.Sorted(maps.Keys(repo.written)) {
			files = append(files, &caseRepoFile{repo: self.phone.core.EvsClient().Repo(repo.id), path: path, versions: repo.written[path]})
		}
	}
	closing.expect(append([]*caseNetwork{{
		network: self.Network, client: self.phone.core.ConfigFollower().Client(), community: self.Settings.Variant == userVariantStore,
		deviceNames: devices, files: files, draws: left.draws, statements: left.statements,
	}}, left.others...)...)
	closing.finish(ctx, t)
}

// The log of Dana's network as every FIND case leaves it: her devices, then each repo her phone made and shared with her.
func userFindStatements(run *userVariantRun, repos ...string) []string {
	statements := slices.Repeat([]string{"sidecar_admit by " + userStore1Owner}, 3)
	if run.Variant == userVariantStore {
		// her NAS began the network, and says that it holds the store
		statements = append([]string{"indexer_set by nas"}, slices.Repeat([]string{"sidecar_admit by nas"}, 3)...)
	}
	for range repos {
		statements = append(statements, "repo_create by phone", "repo_grant by phone")
	}
	return statements
}
