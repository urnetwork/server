//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The enrolled app shares its signed retention choice with the actual
// provider policy runner. The provider and all of its inputs are local.
package sidecare2e

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/urnetwork/sidecar"
)

// Enablement never follows a read error. Check the entire wording and
// read back the signed preference after the phone opts out.
func TestE2eUserCache16(t *testing.T) {
	withUserBot7Stack(t, func(t testing.TB, ctx context.Context, stack *userBot7Stack) {
		models := stack.app.Models()
		core := stack.app.Core()
		const expected = "Keeps a cached prompt at a provider up to an hour where that saves money. OpenAI may keep it up to 24 hours in GPU-local storage and Gemini up to 12 hours on SSD on their own; Off asks them for the shortest."
		verify := func(mode string) {
			t.Helper()
			raw, err := models.Settings()
			if err != nil {
				t.Fatal(err)
			}
			var state sidecar.InferModelsSettings
			if err := json.Unmarshal([]byte(raw), &state); err != nil || state.Unreadable || state.CacheLonger != mode || state.CacheLongerLine != expected || core.HarnessCacheLonger(ctx) != mode {
				t.Fatalf("the current retention line and choice were not readable: %v", err)
			}
			userCacheRetention(t, ctx, core.HarnessCacheLonger, mode == sidecar.HarnessCacheLongerAuto)
		}
		verify(sidecar.HarnessCacheLongerAuto)
		for _, change := range []string{`{"cache_longer":"yes"}`, `{"cache_longer":"off","tee_only":false}`} {
			if err := models.SetSettings(change); err == nil {
				t.Fatal("accepted an invalid or combined setting")
			}
		}
		if err := models.SetSettings(`{"cache_longer":"off"}`); err != nil {
			t.Fatal(err)
		}
		verify(sidecar.HarnessCacheLongerOff)
		store, err := core.MemberHarnessConfig()
		if err != nil {
			t.Fatal(err)
		}
		current, err := store.Read(ctx)
		if err != nil || current == nil || current.Source != sidecar.MemberHarnessConfigSourceFile || current.VaultId != stack.vaultId || current.WriterSidecarId != core.Identity().SidecarId {
			t.Fatalf("missing signed choice: %v", err)
		}
		if raw, found := current.Key("harness", "cache_longer"); !found || string(raw) != `"off"` {
			t.Fatal("member config lost the opt out")
		}
	})
}
