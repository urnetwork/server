//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The witness of case_close_witness_test.go on a real relay, with two apps (which only the build with the test hooks has).

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// Two devices of a hosted network draw what their comparisons do and no more: three megabytes that the laptop sends the
// phone over the relay, in a case that says nothing of them, are found between those two. The same case passes where
// nothing is sent (TestE2eUserStart4DevicesAgreeAtEachStart).
func TestE2eCaseCloseFindsWhatLeaksOverARelay(t *testing.T) {
	const leakCount, leakByteCount = 48, 64 * 1024
	requireUserSdkFixture(t)
	recorder := &caseCloseRecorder{}
	pair := caseClientPair{}
	closing := newCaseCloseFor(t, recorder, "HARNESS-4", defaultCaseCloseSettings("HARNESS-4"))
	closing.leaveOut("the close runs within the test, whose fixture still stands; START-4's own close holds the same case to them", sidecartest.CaseCheckLeftovers)
	runUserStart4Agree(t, &userVariantRun{}, closing,
		func(ctx context.Context, t testing.TB, laptop *userSdkPhone, phone *userSdkPhone) {
			laptopId, phoneId := laptop.app.Core().Identity().ClientId, phone.app.Core().Identity().ClientId
			pair = caseClientPairOf(server.Id(laptopId), server.Id(phoneId))
			dispatcher := registerNet6RpcOn(t, ctx, laptop.app.Core(), nil)
			for range leakCount {
				// the phone reads it whole, and refuses what is no comparison
				if _, err := dispatcher.Call(ctx, phoneId, protocol.MessageType_HEAD_CHECK, bytes.Repeat([]byte{0xff}, leakByteCount), nil); err == nil {
					t.Fatal("the phone took the laptop's file for a comparison")
				} else if ctx.Err() != nil {
					t.Fatal(err)
				}
			}
		})
	findings := recorder.end()
	found := fmt.Sprintf("bytes between %s and %s, whose starts account for", pair[0], pair[1])
	if !slices.ContainsFunc(findings, func(finding string) bool { return strings.Contains(finding, found) }) {
		t.Errorf("the close found nothing of the %d bytes that crossed the relay", leakCount*leakByteCount)
	}
	for _, finding := range findings {
		if !strings.HasPrefix(finding, "HARNESS-4: "+string(sidecartest.CaseCheckMoney)+": ") || !strings.Contains(finding, "relay") {
			t.Errorf("the close found what nobody planted: %s", finding)
		}
	}
	t.Logf("every finding:\n%s", strings.Join(findings, "\n"))
}
