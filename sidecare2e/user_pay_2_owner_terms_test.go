//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// PAY-2's terms on a network whose log is on its own devices, where api knows none of them: its owner reads the web
// search clause and accepts it on their laptop with their own sign-in (DESIGN-COMPUTE 14.3 and 21.9; D-CACL-9).

package sidecare2e

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/sidecar/handler"
	computemodel "github.com/urnetwork/sidecar/model"
)

// The owner's device reads that no clause is accepted and that the owner's own sign-in accepts it: api reads the terms to
// a device of a network that keeps its log, and can't tell whose it is. The owner reads the clause whole at the terminal,
// with no sign-in, and says yes there; the acceptance then takes one yes in their browser, which shows the clause's
// version and nothing else of it. The terms then name the acceptance, once, and `ur` asks for no second one. Its world
// needs installSite1DeviceGrant.
func checkUserPay2OwnersTerms(ctx context.Context, t testing.TB, world *userVariantWorld) {
	t.Helper()
	clause := computemodel.ComputeTermsClauseText{
		Clause: computemodel.ComputeTermsClauseWebSearch, Version: 4, Text: "Synthetic clause of a network that keeps its own log.",
	}
	defer handler.InstallComputeTermsPublicationForTest(nil, clause)()
	if words, err := world.Laptop.run(ctx, "compute", "terms"); err != nil || !strings.Contains(words, "clause version 4 not accepted") ||
		!strings.Contains(words, "accept      open to this network's owner, with their own sign-in") {
		t.Fatalf("ur compute terms before the clause is accepted says %q, %v", words, err)
	}

	world.Laptop.trustIngress()
	terminal := world.Laptop.Terminal(ctx, t, "compute", "terms", "accept", "--device")
	asked := terminal.Await("Accept this clause for the network, so its searches run under it? [y/N] ")
	if !strings.Contains(asked, clause.Text) || strings.Contains(asked, userVariantLoginShows) {
		t.Fatalf("ur asks without the clause's text, or after a sign-in: %q", asked)
	}
	terminal.Answer("yes")
	userCode, shown := terminal.awaitDeviceCodes()
	body := map[string]string{"clause": clause.Clause, "version": "4", "network": world.Network.NetworkId.String()}
	world.consentDevice(ctx, t, world.Laptop.Name, userCode, shown, func(command *oauth.UrcliConsent) bool {
		held := map[string]string{}
		return command.Method == http.MethodPost && command.Path == "/compute/terms" && json.Unmarshal(command.Body, &held) == nil && maps.Equal(held, body)
	})
	accepted := ""
	for line := range strings.SplitSeq(terminal.Finish(), "\r\n") {
		if strings.HasPrefix(line, "accepted ") {
			accepted = line
		}
	}
	if !strings.HasPrefix(accepted, "accepted    web_search version 4, by member ") {
		t.Fatalf("ur compute terms accept says %q", accepted)
	}

	if words, err := world.Laptop.run(ctx, "compute", "terms"); err != nil || strings.Count(words, accepted) != 1 ||
		!strings.Contains(words, "clause version 4 accepted") {
		t.Fatalf("ur compute terms after %q says %q, %v", accepted, words, err)
	}
	if words, err := world.Laptop.run(ctx, "compute", "terms", "accept"); err != nil || !strings.Contains(words, "version 4 stands accepted") {
		t.Fatalf("ur compute terms accept, once more, says %q, %v", words, err)
	}
}
