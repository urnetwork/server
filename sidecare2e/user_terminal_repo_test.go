//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// Repositories and a burner for a person who has one computer, a new network and only `ur` (DESIGN.md §11.11, §11.12,
// §15.9; owner decisions 1148 and 1176): the real `ur` and its daemon found the network and sign every statement
// themselves. See user_terminal_mail_test.go for the computer and what it stands on.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

func TestE2eUserTerminalRepositoriesOnCommunity(t *testing.T) {
	testE2eUserTerminalRepositories(t, &userTerminalSettings{})
}

func TestE2eUserTerminalRepositoriesOnPro(t *testing.T) {
	testE2eUserTerminalRepositories(t, &userTerminalSettings{pro: true})
}

// Makes a repository, deletes it, brings it back and gives a site a burner, whose mail arrives.
func testE2eUserTerminalRepositories(t *testing.T, settings *userTerminalSettings) {
	binary, password := requireUserTerminal(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
		defer cancel()
		terminal := newUserTerminal(t, ctx, binary, password, settings)
		confirm := []userTerminalAnswer{{prompt: userTerminalConfirm, answer: "y"}}

		made := &sidecar.GitRepositoryView{}
		if err := json.Unmarshal([]byte(terminal.run(t, ctx, "repo", "create", "Field notes", "--json")), made); err != nil || made.Name != "Field notes" || made.Address == "" {
			t.Fatalf("ur repo create: %+v, %v", made, err)
		}
		if listed := terminal.run(t, ctx, "repo", "ls"); !strings.Contains(listed, made.Name) {
			t.Fatalf("ur repo ls doesn't list it: %q", listed)
		}
		repoId := made.RepoId.String()
		if deleted, _ := terminal.enter(t, ctx, confirm, "evs", "delete", repoId); !strings.Contains(deleted, "repo "+repoId+" is deleted") {
			t.Fatalf("ur evs delete: %q", deleted)
		}
		if listed := terminal.run(t, ctx, "repo", "ls"); strings.Contains(listed, made.Name) {
			t.Fatalf("ur repo ls lists the deleted repository: %q", listed)
		}
		if restored, _ := terminal.enter(t, ctx, confirm, "evs", "restore", repoId); restored != "repo "+repoId+" is restored\n" {
			t.Fatalf("ur evs restore: %q", restored)
		}
		if listed := terminal.run(t, ctx, "repo", "ls"); !strings.Contains(listed, made.Name) {
			t.Fatalf("ur repo ls doesn't list the restored repository: %q", listed)
		}

		address := terminal.addMailAddress(t, ctx, "dana")
		burner := terminal.makeBurner(t, ctx, "https://shop.example")
		const subject = "Your order"
		letter := terminal.file(t, "order.txt", "Two field guides, on their way.")
		if sent, shown := terminal.enter(t, ctx, confirm, "mail", "send", "--to="+burner, "--subject="+subject, "--file="+letter); sent != burner+": delivered\n" {
			t.Fatalf("ur mail send from %s to the burner: %q after %q", address, sent, shown)
		}
		if read := terminal.mail(t, ctx, "read", terminal.awaitMessage(t, ctx, subject)); !strings.Contains(read, burner) || !strings.Contains(read, "Two field guides") {
			t.Fatalf("the burner's message: %q", read)
		}
	})
}

// ur burner create, whose approval this computer's unlock gives, and its address.
func (self *userTerminal) makeBurner(t testing.TB, ctx context.Context, site string) string {
	t.Helper()
	command := self.ur.command(ctx, "burner", "create", site)
	stdout, err := command.Output()
	var exit *exec.ExitError
	_, rest, waits := bytes.Cut(stdout, []byte("run ur approve "))
	if !errors.As(err, &exit) || !waits {
		t.Fatalf("ur burner create should wait for an approval: %v: %q", err, stdout)
	}
	approvalId, _, _ := bytes.Cut(rest, []byte(" "))
	self.enter(t, ctx, []userTerminalAnswer{{prompt: userTerminalUnlock, answer: self.password}}, "approve", string(approvalId))
	address, _, _ := strings.Cut(self.run(t, ctx, "burner", "create", site), "\n")
	if localPart, domain, found := strings.Cut(address, "@"); !found || localPart == "" || domain == "" || strings.Contains(address, " ") {
		t.Fatalf("ur burner create printed %q", address)
	}
	return address
}
