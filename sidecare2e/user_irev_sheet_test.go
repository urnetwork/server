//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What the person reads and answers when they choose a delivery reviewer:
// the sheet in the terminal and in the app, the models beside it, and the
// choice it left.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/urnetwork/sidecar"
)

// Reads the sheet for agent's next runs in the app and in the terminal, the
// same words in both, and answers it in the terminal. picked is the model
// Auto takes now, and note what the sheet adds before the cost. It returns the
// sheet as the app showed it.
func (self *userReviewTerminal) reviewer(t testing.TB, ctx context.Context, agent, model, picked, note, cost, answer string) string {
	t.Helper()
	shown := model
	if picked != "" {
		shown += ", now " + picked + ","
	}
	text := fmt.Sprintf("Use %s for independent review before delivery for new runs of agent %q? Only the task, the result and the evidence. Never the conversation. %s%s",
		shown, agent, note, cost)
	raw, err := self.view.ReviewerPreview(agent, "", model)
	preview := userReviewJson[sidecar.HarnessReviewerPreview](t, raw, err)
	if preview.Auto != picked || preview.SameFamily != (note != "") || !preview.Choice.On || preview.Choice.Model != model ||
		len(preview.Summary) < len(text) || preview.Summary[:len(text)] != text {
		t.Fatalf("the app's sheet for %s reads %q, want %q", model, preview.Summary, text)
	}
	self.confirm(t, ctx, text, answer, "harness", "reviewer", model, "--agent="+agent)
	return preview.Summary
}

// The reviewers the app shows as chosen.
func (self *userReviewTerminal) reviewers(t testing.TB) *sidecar.HarnessReviewers {
	t.Helper()
	raw, err := self.view.Reviewers()
	return userReviewJson[sidecar.HarnessReviewers](t, raw, err)
}

// Reads `ur models`, where every model of allowed can be used now and no
// other of all can.
func (self *userReviewTerminal) models(t testing.TB, ctx context.Context, allowed, all []string) {
	t.Helper()
	raw := self.run(t, ctx, "models", "--json")
	listing := &sidecar.InferModelsListing{}
	if err := json.Unmarshal([]byte(raw), listing); err != nil {
		t.Fatalf("ur models --json: %v", err)
	}
	usable := map[string]bool{}
	for _, entry := range listing.Entries {
		usable[entry.Name] = entry.Unavailable == ""
	}
	for _, name := range allowed {
		if !usable[name] {
			t.Fatalf("ur models does not offer %s", name)
		}
	}
	for _, name := range all {
		if usable[name] && !slices.Contains(allowed, name) {
			t.Fatalf("ur models still offers %s", name)
		}
	}
}
