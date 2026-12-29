//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The faults a chaos run adds to the cases of a computer's own programs: a host out of ur doctor's reach, a script cut on
// its way to the shell, and a file of ur update's that fails on its way.
package sidecare2e

import (
	"context"
	"slices"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// On a chaos run one host of the release's table, which the seed picks, is out of the computer's reach while Dana asks
// ur doctor. The report of a computer with nothing else wrong fails for that host alone, and nothing changes.
func (self *userOffComputer) DoctorWithoutHost(ctx context.Context, t testing.TB, run *userVariantRun) {
	t.Helper()
	if !run.Chaos {
		return
	}
	list, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	host := list.Hosts[run.Seed%uint64(len(list.Hosts))].Host
	self.World.Ingress.Reach(false, host)
	screen := self.DoctorIdle(ctx, t, 1)
	self.World.Ingress.Reach(true, host)
	want := "Cannot reach " + host + ". Check the network or proxy."
	requireUserDocFails(t, self, screen, want)
	if !slices.Contains(userDocLines(screen, "✗"), want) {
		t.Fatalf("%s: ur doctor did not meet the lost host", self.Name)
	}
	run.AddFaults(1)
	t.Logf("%s: ur doctor ran without %s", self.Name, host)
}

// On a chaos run whose seed picks this point, uninstall.sh, or on a Windows account uninstall.ps1, is cut half way on its
// way to Dana's shell. A script the shell has only a part of does nothing, so the computer stays as it was, and the case's
// own uninstall is her next try.
func (self *userOffComputer) CutUninstall(ctx context.Context, t testing.TB, run *userVariantRun, point, count uint64) {
	t.Helper()
	if !run.Picks(point, count) {
		return
	}
	site := self.World.kit.Site
	name, argv := "uninstall.sh", []string{"/bin/sh", "-c", userOffUninstall + " -s -- --yes"}
	if self.windows() {
		name, argv = "uninstall.ps1", inst19Shell("& ([scriptblock]::Create((irm "+inst19Script+"))) -Yes")
	}
	cut, err := site.AddFault(&computetest.FakeFileFault{
		Kind: computetest.FakeFileCut, Address: computetest.FakeReleaseScriptUrl + "/" + name, At: int64(len(self.World.release.Files[name]) / 2), Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	requireUserOffIdle(t, self, "a cut "+name, func() {
		result, err := self.Run(ctx, &computer.Command{Argv: argv, Env: self.Env})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: with %s cut the shell ends with %d:\n%s%s", self.Name, name, result.Exit, result.Stdout, result.Stderr)
	})
	if acted := cut.Acted(); acted != 1 {
		t.Fatalf("%s: %s was cut %d times, want once", self.Name, name, acted)
	}
	run.AddFaults(1)
}

// The files one ur update of a computer install.sh set up reads, in its order.
func updReads(version string) []string {
	return []string{computetest.FakeReleaseStatementName, "SHA256SUMS", "SHA256SUMS.sig", "SHA256SUMS.sigs", releaseKitArchive(version)}
}

// On a chaos run whose seed picks this point, one of files fails on its way to Dana's ur update: its host answers 503,
// or sends its beginning alone. She reads which file it was, nothing is changed or kept, and the case's own update is
// her next try. It answers the file's name, empty where none was lost.
func updLosesFile(ctx context.Context, t testing.TB, world *userDocWorld, on *userOffComputer, point, count uint64, files ...string) string {
	t.Helper()
	if !world.run.Picks(point, count) {
		return ""
	}
	draw := world.run.Seed / count
	name := files[draw%uint64(len(files))]
	fault := &computetest.FakeFileFault{Kind: computetest.FakeFileStatus, Address: world.kit.Site.Address(name), Count: 1}
	if draw/uint64(len(files))%2 == 1 {
		fault.Kind, fault.At = computetest.FakeFileCut, 16
	}
	fault, err := world.kit.Site.AddFault(fault)
	if err != nil {
		t.Fatal(err)
	}
	before, steps := releaseKitInstalled(world.t, on.FakeReleaseComputer), len(on.RootSteps())
	screen := on.At(ctx, t, 1, []string{"ur", "update"})
	what := "ur update with " + name + " lost"
	userDocShowed(on, what, screen)
	updSays(t, what, screen, "cannot download "+name+": ")
	updSaysNot(t, what, screen, userOffNoQuestion)
	if changes, ran := userOffChanges(before, releaseKitInstalled(world.t, on.FakeReleaseComputer)), on.RootSteps()[steps:]; len(changes) != 0 || len(ran) != 0 {
		t.Errorf("%s changed %q, and sudo ran %q", what, changes, ran)
	}
	for kept := range releaseKitCached(world.t, on.FakeReleaseComputer) {
		t.Errorf("%s: %s is kept", what, kept)
	}
	if acted := fault.Acted(); acted != 1 {
		t.Fatalf("%s: the fault acted %d times, want once", what, acted)
	}
	world.run.AddFaults(1)
	t.Logf("%s, %s:\n%s", what, fault.Kind, screen)
	return name
}
