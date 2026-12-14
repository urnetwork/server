//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DAY-2 qualifies the existing private stack and, under full scheduling, verifies
// one additional availability event after the week's ordinary assertions.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

// The stock stack variant's evidence. The numeric seed selects the additional fault.
type userDay2Qualification struct {
	Case    string `json:"case"`
	Leg     string `json:"leg"`
	Variant string `json:"variant"`
	Seed    string `json:"seed"`
	Chaos   bool   `json:"chaos"`
	Faults  int    `json:"faults"`

	seed uint64
}

// A seed supplied without a variant still runs the ordinary private test.
func userDay2QualificationFor(t testing.TB) *userDay2Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") ||
		err != nil || seedText != strconv.FormatUint(seed, 10) {
		t.Fatal("the DAY-2 schedule requires the default stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	return &userDay2Qualification{Case: "DAY-2", Leg: leg, Variant: variant, Seed: seedText, Chaos: chaos == "1", seed: seed}
}

// Consecutive full seeds exercise both eligible services. The ordinary run adds no cut.
func (self *userDay2Qualification) extraBlock() string {
	if self == nil || !self.Chaos {
		return ""
	}
	blocks := [...]string{WorldBlockEvs, WorldBlockGkm}
	return blocks[self.seed%uint64(len(blocks))]
}

const userDay2ChildResultPrefix = "SIDECAR_E2E_DAY2_CHILD_RESULT "

// Carries completion through the Stripe child without supplying a stock marker itself.
type userDay2ChildResult struct {
	Seed           string `json:"seed"`
	RecoveredBlock string `json:"recovered_block"`
}

// The child responds only after its assertions and fixtures have finished.
// The parent reports that result only after the child process has exited successfully.
func finishUserDay2Qualification(t *testing.T, qualification *userDay2Qualification, childOutput []byte, ranChild, completed bool, recoveredBlock string) {
	t.Helper()
	if qualification == nil || t.Failed() || t.Skipped() {
		return
	}
	wantBlock := qualification.extraBlock()
	if !ranChild {
		if !completed || recoveredBlock != wantBlock {
			t.Fatal("the DAY-2 Stripe child did not finish the selected scenario and recovery")
		}
		result := userDay2ChildResult{Seed: qualification.Seed, RecoveredBlock: recoveredBlock}
		payload, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		// The isolated executable suppresses successful testing logs.
		fmt.Printf("%s%s\n", userDay2ChildResultPrefix, payload)
		return
	}

	var result userDay2ChildResult
	resultFound := false
	for _, line := range strings.Split(string(childOutput), "\n") {
		payload, ok := strings.CutPrefix(line, userDay2ChildResultPrefix)
		if !ok {
			continue
		}
		if resultFound || json.Unmarshal([]byte(payload), &result) != nil {
			t.Fatal("the successful DAY-2 Stripe child returned a duplicate or invalid completion record")
		}
		canonical, err := json.Marshal(result)
		if err != nil || string(canonical) != payload {
			t.Fatal("the DAY-2 Stripe child's completion fields were incomplete or unexpected")
		}
		resultFound = true
	}
	if !resultFound || result.Seed != qualification.Seed || result.RecoveredBlock != wantBlock {
		t.Fatal("the successful DAY-2 Stripe child did not report the selected seed and recovery")
	}
	if result.RecoveredBlock != "" {
		qualification.Faults++
		t.Logf("DAY-2 seed %s verified a separate %s cut and recovery of the signed Team report and key",
			result.Seed, result.RecoveredBlock)
	}
	payload, err := json.Marshal(qualification)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("SIDECAR_E2E_QUALIFICATION %s", payload)
}

// Dee uses her existing authorization and reads Ana's acknowledged Friday file
// on both sides of a real stop and restart of one service.
func checkUserDay2Availability(ctx context.Context, t testing.TB, world *World, block string, reader *sidecart3.T3Device,
	repo *sidecar.EvsRepo, path, body string, write *sidecar.EvsWriteResult, signerId sidecar.Id) {
	t.Helper()
	configId, err := sidecar.IdFromBytes(reader.Follower().VerifiedState().Genesis().GetConfigRepoId())
	if err != nil {
		t.Fatalf("open Dee's verified configuration repo for the availability probe: %v", err)
	}
	checkFile := func(ctx context.Context, available bool) error {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var received bytes.Buffer
		file, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &received)
		if !available {
			refusal, ok := sidecar.EvsErrorOf(err)
			if file != nil || received.Len() != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
				return fmt.Errorf("fresh Team read during the EVS cut did not return a typed availability refusal with zero bytes: %v", err)
			}
			return nil
		}
		if err != nil || file == nil || file.CommitVersion != write.Version || file.Version != write.PathVersion ||
			file.PushId != write.PushId || file.SignerSidecarId != signerId || received.String() != body {
			return fmt.Errorf("Dee did not read the acknowledged signed Friday file at commit %d: %v", write.Version, err)
		}
		return nil
	}
	checkUserDay4ExtraFault(ctx, t, world, block, checkFile, openUserDay4GkmProbe(t, reader, configId))
}
