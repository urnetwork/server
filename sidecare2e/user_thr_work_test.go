//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What THR-10 to THR-13 share: a person's own repositories, made and judged by their stock git, and the review of what
// they left open as an app or a terminal shows it.
package sidecare2e

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// A repository of the person's, as their stock git reads and writes it.
type thrWorkRepo struct {
	dir string
}

// Runs stock git in dir with none of the host's settings, as the person does at their own prompt.
func thrWorkGit(t testing.TB, dir string, args ...string) string {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = dir
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "LC_ALL=C",
		"GIT_AUTHOR_NAME=Dana", "GIT_AUTHOR_EMAIL=dana@home.example", "GIT_COMMITTER_NAME=Dana", "GIT_COMMITTER_EMAIL=dana@home.example"}
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, output)
	}
	return strings.TrimSpace(string(output))
}

// Makes a repository at dir whose main branch holds files in one commit.
func newThrWorkRepo(t testing.TB, dir string, files map[string]string, options ...string) *thrWorkRepo {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	thrWorkGit(t, dir, append([]string{"init", "--quiet", "--initial-branch=main"}, options...)...)
	repo := &thrWorkRepo{dir: dir}
	repo.write(t, files)
	repo.commit(t, "Start "+filepath.Base(dir))
	return repo
}

// Runs stock git in the repository.
func (self *thrWorkRepo) git(t testing.TB, args ...string) string {
	t.Helper()
	return thrWorkGit(t, self.dir, args...)
}

// Writes files into the repository's folder.
func (self *thrWorkRepo) write(t testing.TB, files map[string]string) {
	t.Helper()
	thrWorkWrite(t, self.dir, files)
}

// Writes files beneath dir.
func thrWorkWrite(t testing.TB, dir string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		full := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// Commits everything in the folder and returns the commit.
func (self *thrWorkRepo) commit(t testing.TB, message string) string {
	t.Helper()
	self.git(t, "add", "--all")
	self.git(t, "commit", "--quiet", "--message", message)
	return self.git(t, "rev-parse", "HEAD")
}

// The review of open threads an app shows.
func thrWorkReview(t testing.TB, app *sdk.Sidecar) *sidecar.ThreadReview {
	t.Helper()
	raw, err := app.Threads().List()
	if err != nil {
		t.Fatalf("read the review of open threads: %v", err)
	}
	review := &sidecar.ThreadReview{}
	if err := json.Unmarshal([]byte(raw), review); err != nil {
		t.Fatal(err)
	}
	return review
}

// The rows of a review the person still has to deal with, or the closed ones among them where all is set, each with the
// kind of its group.
func thrWorkRows(review *sidecar.ThreadReview, all bool) map[string]*sidecar.ThreadReviewRow {
	rows := map[string]*sidecar.ThreadReviewRow{}
	for _, group := range review.Groups {
		if !all && (group.Kind == "closed" || group.Kind == "dropped") {
			continue
		}
		for _, row := range group.Rows {
			rows[row.Id] = row
		}
	}
	return rows
}

// The review's one row that found accepts; it fails where there is another number of them.
func thrWorkRow(t testing.TB, review *sidecar.ThreadReview, what string, found func(row *sidecar.ThreadReviewRow) bool) *sidecar.ThreadReviewRow {
	t.Helper()
	var held *sidecar.ThreadReviewRow
	count := 0
	for _, row := range thrWorkRows(review, true) {
		if found(row) {
			held = row
			count++
		}
	}
	if count != 1 {
		raw, _ := json.Marshal(review)
		t.Fatalf("the review has %d rows of %s, not 1: %s", count, what, raw)
	}
	return held
}

// Waits until the review an app shows satisfies ready, as a person looking at it does.
func thrWorkAwaitReview(ctx context.Context, t testing.TB, what string, app *sdk.Sidecar, publish *sidecar.SidecarRecord, ready func(review *sidecar.ThreadReview) bool) *sidecar.ThreadReview {
	t.Helper()
	var review *sidecar.ThreadReview
	awaitPassiveVaultT3(t, ctx, what, func(ctx context.Context) (bool, error) {
		if publish != nil {
			if err := publish.Flush(ctx); err != nil {
				return false, err
			}
		}
		raw, err := app.Threads().List()
		if err != nil {
			return false, err
		}
		review = &sidecar.ThreadReview{}
		if err := json.Unmarshal([]byte(raw), review); err != nil {
			return false, err
		}
		return ready(review), nil
	})
	return review
}

// One of Dana's agents and the folder the laptop gave it.
type thrWorkAgent struct {
	desk   *dueDesk
	id     string
	agent  sidecar.HarnessAgent
	role   *dueRole
	folder string
}

// Opens an agent in the laptop's app and finds the folder that opening it made.
func openThrWorkAgent(t testing.TB, desk *dueDesk, name, model string, tools []string) *thrWorkAgent {
	t.Helper()
	folders := func() []string {
		entries, err := agentFolders(desk.workspace)
		if err != nil {
			t.Fatal(err)
		}
		names := []string{}
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		return names
	}
	before := folders()
	spec, err := json.Marshal(map[string]any{"name": name, "model": model, "tools": tools})
	if err != nil {
		t.Fatal(err)
	}
	id, err := desk.view.NewAgent(string(spec))
	if err != nil {
		t.Fatalf("open %s in the laptop's app: %v", name, err)
	}
	agentId, err := sidecar.ParseId(id)
	if err != nil {
		t.Fatal(err)
	}
	agent, ok := desk.harness.Agent(agentId)
	if !ok {
		t.Fatalf("the laptop holds no agent %s", name)
	}
	made := slices.DeleteFunc(folders(), func(folder string) bool { return slices.Contains(before, folder) })
	if len(made) != 1 {
		t.Fatalf("opening %s made the folders %v, not one", name, made)
	}
	return &thrWorkAgent{desk: desk, id: id, agent: agent, role: desk.role(model), folder: filepath.Join(desk.workspace, made[0])}
}

// The sheet an app shows for one act on a thread, and the choice that confirms it. Anything the person cannot act on is an
// error.
func thrWorkSheet(app *sdk.Sidecar, id, verb string) (string, *sidecar.ThreadPreview, error) {
	choice, err := json.Marshal(map[string]string{"id": id, "verb": verb})
	if err != nil {
		return "", nil, err
	}
	raw, err := app.Threads().Preview(string(choice))
	if err != nil {
		return "", nil, err
	}
	sheet := &sidecar.ThreadPreview{}
	return string(choice), sheet, json.Unmarshal([]byte(raw), sheet)
}
