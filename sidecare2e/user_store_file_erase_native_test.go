//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// Erasing one file at a terminal (§11.12's file and holders rows; feature 86, which STORE-4 and REC-5 need), with a
// stock ur on two laptops of a team: Ana, who administers the repo, and Cleo, who writes to it and holds every version.
//
//	dry run  ur evs erase --dry-run shows what would go and who would keep a copy, asks nothing and changes nothing
//	refusal  Cleo's laptop administers nothing and is refused; a wrong path typed on Ana's erases nothing
//	erase    Ana types the path and the word, and Cleo's laptop, which held both versions, opens neither
//	listed   ur evs erasures on Cleo's laptop names the file, Ana's laptop as its eraser, and never either of the two as
//	         a holder, beside the words that a copy made outside UR cannot be known

package sidecare2e

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

// What ur evs erase prints once the file is erased.
var userStoreFileErased = regexp.MustCompile(regexp.QuoteMeta(userStore4PlanPath) + ` is erased, erasure ([0-9a-f-]+): `)

// What of ur evs erasures --json the test reads.
type userStoreFileErasures struct {
	Erasures []struct {
		ErasureId    string `json:"erasure_id"`
		State        string `json:"state"`
		Path         string `json:"path"`
		EraserId     string `json:"eraser_id"`
		HoldersKnown bool   `json:"holders_known"`
		Holders      []struct {
			SidecarId string `json:"sidecar_id"`
		} `json:"holders"`
	} `json:"erasures"`
	UnknownCopies string `json:"unknown_copies"`
}

// See the file's comment.
func TestE2eFileEraseAtATerminal(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserVariantSettings(userVariantHosted)
		settings.Laptop = true
		settings.Configure = append(settings.Configure, func(settings *WorldSettings) {
			settings.SidecarYamlLines = slices.DeleteFunc(settings.SidecarYamlLines, func(line string) bool {
				return strings.HasPrefix(line, "  format2: ")
			})
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, userStoreRetentionFormat)
		})
		home := newUserVariantBase(t, settings)
		ctx, cancel := home.World.StepContext(t.Context(), 7*time.Minute)
		defer cancel()
		laptops := newUserStore4Laptops(ctx, t, home, nil)
		privacy := newUserVariantPrivacy(t)
		laptops.write(ctx, t)
		laptops.keepOnCleos(ctx, t, privacy)
		repoText, versions := laptops.repoId.String(), laptops.versions[userStore4PlanPath]

		counted := fmt.Sprintf("%s: the file and its history, %d version(s), destroyed for good", userStore4PlanPath, len(versions))
		dry := ""
		laptops.withDryRuns(ctx, t, func() {
			dry = laptops.onAnas.Terminal(ctx, t, "evs", "erase", repoText, userStore4PlanPath, "--dry-run").Finish()
		})
		for _, want := range []string{counted, laptops.onCleos.Binding.SidecarId.String(), sidecar.SidecarErasureUnknownCopies} {
			if !strings.Contains(dry, want) {
				t.Errorf("the dry run does not say %q:\n%s", want, dry)
			}
		}
		if words, err := laptops.onCleos.Terminal(ctx, t, "evs", "erase", repoText, userStore4PlanPath).End(); err == nil || !strings.Contains(words, "EVS_ERASE_REFUSED") {
			t.Errorf("Cleo, who is no admin of the repo, is asked to erase its file: %q, %v", words, err)
		}
		laptops.withDryRuns(ctx, t, func() {
			terminal := laptops.onAnas.Terminal(ctx, t, "evs", "erase", repoText, userStore4PlanPath)
			terminal.Await("type the file's path to erase it: ")
			terminal.Answer("archive/plan")
			if words, err := terminal.End(); err == nil || !strings.Contains(words, "nothing was erased") {
				t.Errorf("a wrong path typed: %q, %v", words, err)
			}
		})
		for _, version := range versions {
			if content, refusal := laptops.readOnCleos(ctx, t, privacy, version); !bytes.Equal(content, version.body) {
				t.Fatalf("before the erasure Cleo's laptop does not open version %d: %s", version.written.PathVersion, refusal)
			}
		}

		words := ""
		laptops.withDryRuns(ctx, t, func() {
			terminal := laptops.onAnas.Terminal(ctx, t, "evs", "erase", repoText, userStore4PlanPath)
			if shown := terminal.Await("type the file's path to erase it: "); !strings.Contains(shown, counted) || !strings.Contains(shown, sidecar.SidecarErasureUnknownCopies) {
				t.Errorf("what Ana is shown before she types:\n%s", shown)
			}
			terminal.Answer(userStore4PlanPath)
			terminal.Await("type " + sidecar.EvsFileEraseConfirmWord + " to go on: ")
			terminal.Answer(sidecar.EvsFileEraseConfirmWord)
			words = terminal.Finish()
		})
		erased := userStoreFileErased.FindStringSubmatch(words)
		if erased == nil {
			t.Fatalf("ur evs erase names no erasure: %q", words)
		}

		listed := userStoreFileErasures{}
		userRecoveryWait(ctx, t, "the erasure on Cleo's laptop", func() (bool, error) {
			output, err := laptops.onCleos.run(ctx, "evs", "erasures", repoText, "--json")
			if err != nil {
				return false, fmt.Errorf("%w: %s", err, output)
			}
			listed = userStoreFileErasures{}
			return json.Unmarshal([]byte(output), &listed) == nil && len(listed.Erasures) == 1, fmt.Errorf("listed: %s", output)
		})
		erasure := listed.Erasures[0]
		if erasure.ErasureId != erased[1] || erasure.Path != userStore4PlanPath || erasure.EraserId != laptops.onAnas.Binding.SidecarId.String() ||
			!erasure.HoldersKnown || listed.UnknownCopies != sidecar.SidecarErasureUnknownCopies {
			t.Errorf("the erasure %s as Cleo's laptop lists it: %+v", erased[1], listed)
		}
		for _, holder := range erasure.Holders {
			if holder.SidecarId == laptops.onAnas.Binding.SidecarId.String() || holder.SidecarId == laptops.onCleos.Binding.SidecarId.String() {
				t.Errorf("the eraser or the device that asks is listed as a holder: %+v", erasure.Holders)
			}
		}
		// evs's reads take the drop within the five seconds they cache a repo's drops for
		userRecoveryWait(ctx, t, "evs to read the drop", func() (bool, error) {
			content, refusal := laptops.readOnCleos(ctx, t, privacy, versions[0])
			return content == nil && strings.HasPrefix(refusal, "EVS_DROPPED"), errors.New(refusal)
		})
		for _, version := range versions {
			if content, refusal := laptops.readOnCleos(ctx, t, privacy, version); content != nil || !strings.HasPrefix(refusal, "EVS_DROPPED") {
				t.Errorf("Cleo's laptop opens %d bytes of the erased version %d: %q", len(content), version.written.PathVersion, refusal)
			}
		}
		for _, version := range laptops.versions[userStore4NotesPath] {
			if content, refusal := laptops.readOnCleos(ctx, t, privacy, version); !bytes.Equal(content, version.body) {
				t.Errorf("the file beside it lost version %d: %s", version.written.PathVersion, refusal)
			}
		}
		t.Logf("erasure %s at Ana's terminal, listed on Cleo's laptop with %d other devices that may hold a copy", erased[1], len(erasure.Holders))
	})
}
