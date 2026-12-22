//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Dana's own ChatGPT plan beside her imports (IMP-6): signed in at her desk, and never an import's.
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Adds the plan to the signed policy that already stands, whose other lines stay, before any device reads it.
func (self *userImportRoomWorld) addPlan(t testing.TB) {
	t.Helper()
	policy := *self.compute.policy.Policy
	self.plan = newCache21DeskPlan(t, self.compute)
	added := self.compute.policy.Policy
	line := added.Disclosure(sidecar.PlanDisclosureId(sidecar.PlanIdChatGpt))
	if line == nil {
		t.Fatal("the plan has no terms to read")
	}
	policy.Version = max(policy.Version, added.Version) + 1
	policy.Plans, policy.Disclosures = added.Plans, append(slices.Clone(policy.Disclosures), line)
	signed, err := self.compute.fakePolicy.Sign(&policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	self.compute.policy, self.enclaves.signed = signed, signed
	self.compute.tickets.Publish(signed)
}

// Fails unless the plan is signed in at the desk and one of its models is on her list there, so that an import's refusal
// of it says something.
func (self *userImportRoomWorld) requirePlanAtDesk(ctx context.Context, t testing.TB) {
	t.Helper()
	listing, err := self.desk.core.InferModels(ctx, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(listing.Entries, func(entry *sidecar.InferModelsEntry) bool { return entry.Name == cache21DeskPlanLow }) {
		t.Fatalf("Dana's plan is signed in and %s is not among her %d models", cache21DeskPlanLow, len(listing.Entries))
	}
}

// Every credential of the plan its company handed out or was shown.
func (self *userImportRoomWorld) planTokens(t testing.TB) [][]byte {
	t.Helper()
	tokens := map[string]bool{}
	for _, grant := range self.plan.issuer.Oauth().Grants() {
		tokens[grant.RefreshToken] = true
	}
	for _, presented := range self.plan.issuer.Oauth().Presentations() {
		tokens[presented.Token] = true
	}
	delete(tokens, "")
	if len(tokens) == 0 {
		t.Fatal("the plan's company issued no credential to look for")
	}
	list := [][]byte{}
	for token := range tokens {
		list = append(list, []byte(token))
	}
	return list
}

// Fails where the import's container or its sidecar holds anything of the plan, or its sidecar can read the login.
func (self *userImportRoom) requireNoPlan(ctx context.Context, t testing.TB) {
	t.Helper()
	tokens := self.world.planTokens(t)
	for _, entry := range self.env {
		for _, token := range tokens {
			if strings.Contains(entry, string(token)) {
				t.Error("the container's environment has a token of Dana's plan")
			}
		}
	}
	scanned := 0
	if err := filepath.WalkDir(self.root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() || strings.HasPrefix(name, self.path("bin")) {
			return err
		}
		data, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		scanned++
		for _, token := range tokens {
			if bytes.Contains(data, token) {
				t.Errorf("%s keeps a token of Dana's plan", strings.TrimPrefix(name, self.root))
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if scanned == 0 {
		t.Fatal("the container has no file to look through")
	}

	desk, err := self.world.desk.core.PlanStore()
	if err != nil {
		t.Fatal(err)
	}
	login, err := desk.Get(ctx, sidecar.PlanIdChatGpt)
	if err != nil {
		t.Fatal(err)
	}
	body := &bytes.Buffer{}
	read := &sidecar.EvsReadArgs{Path: "connection.json", Fresh: true, MaxByteCount: 1024 * 1024}
	if _, err := self.world.desk.core.EvsClient().Repo(login.RepoId).ReadHead(ctx, read, body); err != nil || body.Len() == 0 {
		t.Fatalf("Dana's desk reads %d bytes of her own login: %v", body.Len(), err)
	}
	body.Reset()
	if _, err := self.room.guest.Sidecar().EvsClient().Repo(login.RepoId).ReadHead(ctx, read, body); err == nil || errors.Is(err, context.DeadlineExceeded) || body.Len() != 0 {
		t.Errorf("the import's sidecar read %d bytes of Dana's login: %v", body.Len(), err)
	}
}
