package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The grant's log line names the validator by its receipt id whole, which the
// services' scrubber hashes, so nothing of it is left once the line is
// scrubbed (owner, 2026-12-08: "Make no logs true - logs should not include
// unhashed ids"). The line used to print the id's first 8 hex digits, a
// fragment no scrubber recognizes.
func TestGrantSnValidatorDataLogLeavesNoFragmentOfTheReceiptId(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "validator-grant-log", server.NewId())
		var hotkey [32]byte
		for i := range hotkey {
			hotkey[i] = 0x53 + byte(i)
		}
		config := model.Pro()
		previous := config.ValidatorDataGrant
		defer func() { config.ValidatorDataGrant = previous }()
		config.ValidatorDataGrant = model.DefaultValidatorDataGrantSettings()

		output := captureControllerStderr(t, func() {
			connect.AssertEqual(t, GrantSnValidatorData(ctx, networkId, hotkey, server.NowUtc()), SnValidatorDataGrantCreated)
		})
		lines := []string{}
		for _, line := range strings.Split(output, "\n") {
			if strings.Contains(line, "[sn]validator ") {
				lines = append(lines, line)
			}
		}
		if len(lines) != 1 {
			t.Fatalf("want one grant line, got %q", output)
		}
		hasher := connect.NewLogIdHasher(&connect.LogIdHashSettings{
			Key:            []byte("synthetic-log-id-key-for-tests-only-0123456789"),
			RotationPeriod: connect.DefaultLogIdHashSettings().RotationPeriod,
		})
		scrubbed := string(server.ScrubLogLine(hasher, []byte(lines[0]), time.Now()))
		receiptId := model.ValidatorDataGrantId(hotkey).String()
		for _, fragment := range []string{receiptId[:8], receiptId[24:]} {
			if strings.Contains(scrubbed, fragment) {
				t.Fatalf("the scrubbed line keeps %q of the receipt id: %q", fragment, scrubbed)
			}
		}
	})
}
