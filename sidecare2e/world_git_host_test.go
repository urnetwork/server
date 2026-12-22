//go:build sidecar_e2e && sidecar_pending

// The git host a user test clones from and pushes to (INTEGRATION.md §10.8; computetest.FakeGitHost): made with its
// people, ended with the test, which fails where the host was asked for something no test scripted, and reached with the
// worker's own git client. A running daemon's connection reaches it by its Overlay (connectWorldGitHost), an egress built
// by the test by its Egress, a fetch by its FetchSession.

package sidecare2e

import (
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// A git host with an account for each login, held to its script at the test's end.
func newWorldGitHost(t testing.TB, args *computetest.FakeGitHostArgs, logins ...string) *computetest.FakeGitHost {
	t.Helper()
	host, err := computetest.NewFakeGitHost(args)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		if err := host.Err(); err != nil {
			t.Errorf("the git host: %v", err)
		}
	})
	for _, login := range logins {
		if err := host.AddAccount(&computetest.FakeGitAccountArgs{Login: login}); err != nil {
			t.Fatal(err)
		}
	}
	return host
}

// login's git on a machine of their own, signed in with a token of those scopes: nil for every one.
func newWorldGitClient(t testing.TB, host *computetest.FakeGitHost, login string, scopes []string) *computetest.FakeGitClient {
	t.Helper()
	token, err := host.AddToken(&computetest.FakeGitTokenArgs{Login: login, Name: login + "'s laptop", Scopes: scopes})
	if err != nil {
		t.Fatal(err)
	}
	client, err := host.NewClient(&computetest.FakeGitClientArgs{Home: t.TempDir(), Login: login, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// The host with the worker's git, which is older than a developer's: a clone, a push main refuses, a pull request whose
// CI runs its own steps, its merge, and a colleague's fetch of it.
func TestE2eWorldGitHost(t *testing.T) {
	ctx := t.Context()
	host := newWorldGitHost(t, nil, "dana", "marc")
	if err := host.AddAccount(&computetest.FakeGitAccountArgs{Login: "acme", Organization: true, Owners: []string{"dana"}}); err != nil {
		t.Fatal(err)
	}
	if err := host.AddRepository(ctx, &computetest.FakeGitRepositoryArgs{
		Owner: "acme", Name: "app", Private: true, Collaborators: map[string]computetest.FakeGitRole{"marc": computetest.FakeGitRoleWrite},
		Files: map[string]string{
			"sum.sh":                   "echo $((1 + 1))\n",
			".github/workflows/ci.yml": "on: pull_request\njobs:\n  test:\n    steps:\n      - uses: actions/checkout@v4\n      - run: test \"$(sh sum.sh)\" = 3\n",
		},
	}); err != nil {
		t.Fatal(err)
	}
	host.ScriptCi("acme/app", "test", computetest.FakeGitCiShell(nil))
	if err := host.Protect("acme/app", "main", "dana", &computetest.FakeGitProtection{RequiredChecks: []string{"test"}, RequirePullRequest: true, EnforceAdmins: true}); err != nil {
		t.Fatal(err)
	}
	dana, marc := newWorldGitClient(t, host, "dana", nil), newWorldGitClient(t, host, "marc", []string{"repo"})
	for _, client := range []*computetest.FakeGitClient{dana, marc} {
		if _, err := client.Clone(ctx, "acme/app", "app"); err != nil {
			t.Fatal(err)
		}
	}
	push := func(files map[string]string, ref string) error {
		if _, err := dana.Commit(ctx, "app", "Change the sum", files); err != nil {
			t.Fatal(err)
		}
		_, err := dana.Git(ctx, "app", "push", "origin", "HEAD:"+ref)
		return err
	}
	if err := push(map[string]string{"sum.sh": "echo $((2 + 2))\n"}, "main"); err == nil || !strings.Contains(err.Error(), "GH006: Protected branch update failed for refs/heads/main") {
		t.Fatal(err)
	}
	if err := push(map[string]string{"note": "x\n"}, "refs/heads/sum"); err != nil {
		t.Fatal(err)
	}
	pull, err := host.OpenPull(ctx, &computetest.FakeGitPullArgs{Repository: "acme/app", Author: "dana", Title: "Change the sum", Head: "sum"})
	if err != nil {
		t.Fatal(err)
	}
	merge := &computetest.FakeGitMergeArgs{Repository: "acme/app", Number: pull.Number, Login: "marc"}
	if runs, err := host.AwaitCi(ctx, "acme/app", "sum"); err != nil || len(runs) != 1 || runs[0].Conclusion != computetest.FakeGitCiFailure {
		t.Fatalf("%+v %v", runs, err)
	}
	if _, err := host.MergePull(ctx, merge); err == nil {
		t.Fatal("a pull request merged past its red check")
	}
	if err := push(map[string]string{"sum.sh": "echo $((1 + 2))\n"}, "refs/heads/sum"); err != nil {
		t.Fatal(err)
	}
	if runs, err := host.AwaitCi(ctx, "acme/app", "sum"); err != nil || len(runs) != 1 || runs[0].Conclusion != computetest.FakeGitCiSuccess {
		t.Fatalf("%+v %v", runs, err)
	}
	merged, err := host.MergePull(ctx, merge)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := marc.Git(ctx, "app", "pull", "--quiet", "--ff-only"); err != nil {
		t.Fatal(err)
	}
	if head, err := marc.Git(ctx, "app", "rev-parse", "HEAD"); err != nil || head != merged {
		t.Fatal(head, err)
	}
	refused := []string{}
	for _, push := range host.Pushes() {
		if push.Login != "dana" || push.Token != "dana's laptop" {
			t.Fatalf("%+v", push)
		}
		if push.Refused != "" {
			refused = append(refused, push.Ref)
		}
	}
	if !slices.Equal(refused, []string{"refs/heads/main"}) {
		t.Fatal(refused)
	}
}
