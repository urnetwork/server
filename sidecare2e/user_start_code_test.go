//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The person at Dana's computer, whom its daemon asks before it makes a recovery code.
type userStart5Person struct {
	stateLock sync.Mutex
	// what they were asked for, in order
	asked []sidecar.PersonUnlockPrompt
	// they close the prompt
	declines bool
}

// Answers the prompt.
func (self *userStart5Person) Unlock(ctx context.Context, prompt *sidecar.PersonUnlockPrompt) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.asked = append(self.asked, *prompt)
	if self.declines || prompt.Purpose != sidecar.PersonUnlockRecoveryCode {
		return &sidecar.PersonUnlockRefusal{Reason: sidecar.PersonUnlockDeclined}
	}
	return nil
}

// From here on the person closes each prompt, or gives their unlock.
func (self *userStart5Person) decline(declines bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.declines = declines
}

// How often they were asked, each time for the recovery code of the network of that name.
func (self *userStart5Person) askedFor(t testing.TB, network string) int {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, prompt := range self.asked {
		if prompt.Purpose != sidecar.PersonUnlockRecoveryCode || prompt.Network != network {
			t.Fatalf("Dana was asked for %+v", prompt)
		}
	}
	return len(self.asked)
}

// The three rows of four words that follow the header.
var userStart5ShownWords = regexp.MustCompile(regexp.QuoteMeta(userStart5NativeCodeHeader) + `\s+((?:[a-z]+\s+){11}[a-z]+)\s`)

// Dana makes her recovery code at her own terminal, on a computer that asks her for its unlock first (DESIGN 5.9's
// Recovery code; owner decisions 1151, 1230 and 1475). Whoever closes the prompt, or runs it where no terminal is, changes
// nothing. After her unlock the 12 words stand on that terminal once and nowhere else, and the code that counts in the
// network's log is theirs. The next one asks again and takes the first one's place. START-5's other cases run on a computer
// that can't ask, where ur makes none.
func TestE2eUserStart5CodeAtTerminal(t *testing.T) {
	run := newUserVariantRun(t, "START-5", userVariantHosted)
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "START-5", nil)
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Skip("set " + nativePublicTlsBinaryEnv + " to the private fixture's ur binary")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal(nativePublicTlsBinaryEnv + " must be absolute")
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space, _ := newUserRecoveryWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network := newUserRecoveryNetwork(ctx, t, world, "dana-code")
		core := network.Owner().Sidecar()
		config := core.ConfigFollower().Client()
		bound := func() []byte {
			t.Helper()
			if err := config.CatchUp(ctx); err != nil {
				t.Fatal(err)
			}
			return config.State().Member(network.MemberId()).GetRecoveryKeySha256()
		}
		if len(bound()) != 0 {
			t.Fatal("Dana has a recovery code before she makes one")
		}
		// a prompt names the network as our servers do
		named := model.GetNetworkNameOf(ctx, network.NetworkId)
		if named == "" {
			t.Fatal("Dana's network has no name")
		}

		ur, daemon := newUserModelPolicyDaemon(t, ctx, binary, core)
		for _, method := range daemon.RecoveryMethods() {
			if err := daemon.RegisterMethod(method); err != nil {
				t.Fatal(err)
			}
		}
		dana := &userStart5Person{declines: true}
		daemon.SetPersonUnlock(dana)
		rotate := func(ctx context.Context) *exec.Cmd {
			return ur.command(ctx, ur.executable, "keychain", "recovery-rotate")
		}
		yes := userStart5NativePrompt{prompt: "rotate the recovery code?", answer: []byte("y")}

		// no terminal: nobody is asked for anything
		if output, err := runUserCliWithoutTty(rotate(ctx)); err == nil || bytes.Contains(output, []byte(userStart5NativeCodeHeader)) {
			t.Fatalf("ur made a recovery code without a terminal: %v", err)
		}
		// at a terminal, and Dana closes the prompt
		stdio, terminal, err := runUserStart5OnTerminal(ctx, t, rotate, yes)
		if err == nil || bytes.Contains(terminal, []byte(userStart5NativeCodeHeader)) || !bytes.Contains(stdio, []byte("no recovery code was bound: ")) {
			clear(terminal)
			t.Fatalf("Dana closed the prompt, and ur said %q: %v", stdio, err)
		}
		closing.Screens().Showed("laptop", "closed prompt", string(stdio))
		closing.Screens().Says("laptop", "closed prompt", "no recovery code was bound: ")
		if asked := dana.askedFor(t, named); asked != 1 {
			t.Fatalf("Dana was asked %d times for one code", asked)
		}
		if len(bound()) != 0 {
			t.Fatal("a code counts that Dana didn't unlock for")
		}

		dana.decline(false)
		makeCode := func(want int) (words string, key []byte) {
			t.Helper()
			stdio, terminal, err := runUserStart5OnTerminal(ctx, t, rotate, yes)
			defer clear(terminal)
			shown := userStart5ShownWords.FindAllSubmatch(terminal, -1)
			if err != nil || len(shown) != 1 || !bytes.Contains(stdio, []byte("recovery code rotated")) && !bytes.Contains(stdio, []byte("recovery code change pending")) {
				t.Fatalf("Dana's terminal showed %d codes, and ur said %q: %v", len(shown), stdio, err)
			}
			words = strings.Join(strings.Fields(string(shown[0][1])), " ")
			const kind = "recovery code"
			closing.settings.Privacy.UnshownKindReasons[kind] = "ur writes it to the terminal once, which the case reads and no screen of the close's keeps"
			closing.Plant(closing.currentCapture(), kind, words)
			if bytes.Contains(stdio, []byte(words)) || containsUserStart5Row(stdio, words) {
				t.Fatal("ur wrote the words to its output beside the terminal")
			}
			rest := strings.Replace(string(terminal), string(shown[0][1]), "", 1)
			if strings.Contains(strings.Join(strings.Fields(rest), " "), words) || containsUserStart5Row([]byte(rest), words) {
				t.Fatal("Dana's terminal showed the words more than once")
			}
			closing.Screens().Showed("laptop", "recovery code", rest)
			closing.Screens().Says("laptop", "recovery code", userStart5NativeCodeHeader)
			if asked := dana.askedFor(t, named); asked != want {
				t.Fatalf("Dana was asked %d times for %d codes", asked, want)
			}
			key = userStart5SubmittedKeyHash(t, []byte(words))
			if !bytes.Equal(bound(), key) {
				t.Fatal("the code that counts isn't the one on Dana's terminal")
			}
			awaitUserStart5NativeWraps(t, ctx, network, key)
			return words, key
		}
		first, firstKey := makeCode(2)
		second, secondKey := makeCode(3)
		if first == second || bytes.Equal(firstKey, secondKey) {
			t.Fatal("the second code is the first one again")
		}

		closing.leaveOut("Dana makes two codes and keeps nothing that a balance pays for: TestE2eUserStart5 reads the ledger", sidecartest.CaseCheckMoney)
		closing.expect(&caseNetwork{
			network: network.T3Network, client: config, deviceNames: map[sidecar.Id]string{core.Identity().SidecarId: "laptop"},
			// the first code binds the member's recovery key, and each one after it takes the place of the last (DESIGN 5.9)
			statements: []string{"recovery_bind by laptop", "recovery_rebind by laptop"},
		})
		// one code counts, the one that Dana's terminal showed last
		const counts = "recovery code that counts"
		closing.Effects().Did(counts, hex.EncodeToString(secondKey))
		closing.Effects().Refused(counts, hex.EncodeToString(firstKey))
		closing.Effects().Read(counts, func(ctx context.Context) ([]string, error) {
			if err := config.CatchUp(ctx); err != nil {
				return nil, err
			}
			return []string{hex.EncodeToString(config.State().Member(network.MemberId()).GetRecoveryKeySha256())}, nil
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Whether output holds one of the rows of four in which ur writes words.
func containsUserStart5Row(output []byte, words string) bool {
	fields := strings.Fields(words)
	for row := 0; row+4 <= len(fields); row += 4 {
		if bytes.Contains(output, []byte(strings.Join(fields[row:row+4], " "))) {
			return true
		}
	}
	return false
}
