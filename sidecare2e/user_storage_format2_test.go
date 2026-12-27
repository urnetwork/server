//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// Storage format 2 in a store a device holds, turned on as the person who holds it does (DESIGN 11.13.1's Format 2
// table): at the terminal of a `ur` device with `ur storage format2 on`, or in the storage settings of an app that
// holds its own island. No world turns it on by itself: a held store takes format 1 until a case calls one of these.

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// The deletions `ur storage format2 on` takes.
const (
	userFormat2Purge = "--purge"
	userFormat2Drop  = "--drop"
)

// `ur storage format2 on` with Dana's yes, on the device that holds the store. The question names each of deletions as
// for good, and the status then says what is on.
func (self *userVariantNative) TurnOnFormat2(ctx context.Context, t testing.TB, deletions ...string) {
	t.Helper()
	terminal := self.Terminal(ctx, t, append([]string{"storage", "format2", "on"}, deletions...)...)
	if asked := terminal.Await("[y/N] "); strings.Count(asked, "deleted for good") != len(deletions) {
		t.Fatalf("%s asks for %v: %q", self.Name, deletions, asked)
	}
	terminal.Answer("yes")
	if said := terminal.Finish(); !strings.Contains(said, "storage format 2") {
		t.Fatalf("%s's format 2: %q", self.Name, said)
	}
	status := self.Terminal(ctx, t, "storage", "status").Finish()
	for _, deletion := range []struct{ word, line string }{
		{word: userFormat2Purge, line: "deleting replaced content"}, {word: userFormat2Drop, line: "removed history"},
	} {
		asked := strings.Contains(strings.Join(deletions, " "), deletion.word)
		if on := userFormat2Deletes(status, deletion.line); on != asked {
			t.Fatalf("%s's store deletes under %s: %t, asked %t: %q", self.Name, deletion.word, on, asked, status)
		}
	}
}

// Whether the status's format line says that the store deletes what.
func userFormat2Deletes(status string, what string) bool {
	for line := range strings.Lines(status) {
		if _, format, found := strings.Cut(line, "storage format 2"); found {
			deleted, _, _ := strings.Cut(format, ";")
			return strings.Contains(deleted, "deleting") && strings.Contains(deleted, what)
		}
	}
	return false
}

// The storage settings' switch in an app that holds its own store, once the person said yes there.
func turnOnUserIslandFormat2(ctx context.Context, t testing.TB, app *sdk.Sidecar, purge bool, drop bool) {
	t.Helper()
	userVariantResult(ctx, t, "turn on the island's storage format 2", func(callback sdk.SidecarResultCallback) {
		app.Storage().SetFormat2(true, purge, drop, callback)
	})
}

// Waits until core writes format 2 to the store it uses: from the holder's first answer after it was turned on.
func awaitUserFormat2(ctx context.Context, t testing.TB, name string, core *sidecar.Sidecar) {
	t.Helper()
	userRecoveryWait(ctx, t, name+" to write storage format 2", func() (bool, error) {
		client := core.EvsClient()
		if client == nil {
			return false, errors.New("it has no store client yet")
		}
		admitted, known := client.Format2Gate()
		return known && admitted, fmt.Errorf("the store takes format 2: %t, known: %t", admitted, known)
	})
}
