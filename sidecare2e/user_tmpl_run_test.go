//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-19's step 2 in the world of Dana's enclaves, whose rooms she launches at her desk and reaches over the attested
// link (user_enclave_world_test.go). TestE2eUserTmpl19Community holds step 1, TestE2eUserTmpl19Enclave step 3 and
// TestE2eUserTmpl19Kept the repository whose host no policy defines.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// The desk's provision source where templates are installed too.
type userEncTemplateSource struct {
	sidecar.EnclaveEgressHost
	*templateProvider
}

// TMPL-19. Dana launches build1 and installs Guardrails at her terminal, and `ur program run` starts a run of it: she
// says yes to it herself, it runs in build1 and nowhere else, and her desk starts no agent, no run and no checkout. A
// no, another enclave's name and a build1 that can't be reached each start nothing.
func TestE2eUserTmpl19(t *testing.T) {
	const (
		name, repository = "build1", "acme/api"
		files            = "File this template, its schedule and first run for approval?"
		runs             = "Run template Guardrails now, in the enclave its schedule names and within its budget?"
	)
	qualification := qualifyUserReview(t, "TMPL-19", 2)
	closing := closeTmpl(t, "TMPL-19", nil)
	settings := newUserEncSettings("dana-tmpl19")
	settings.ConfigureWorld = closing.join
	settings.Measured, settings.Timeout = newUserTeeEnclaves(t), 9*time.Minute
	host := newTemplateHost(t, userImportRoomModelName, map[string]*templateRepository{
		repository: {base: "1f0c", hosted: true, actions: true, files: map[string]string{"go.mod": "module api.example\n\ngo 1.27\n", "main.go": ""}},
	})
	settings.Templates = host
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		world.public.expectImportWindows(closing)
		desk := world.desk
		for _, method := range slices.Concat(sidecar.ProgramTemplateDaemonMethods(desk.daemon), sidecar.ProgramScheduleDaemonMethods(desk.daemon)) {
			if err := desk.daemon.RegisterMethod(method); err != nil {
				t.Fatalf("answer %s at the desk: %v", method.Name, err)
			}
		}
		// the daemon's follower runs the desk's record, which carries an approved schedule to its enclave
		if _, err := desk.core.AddComponent(sidecar.NewRecordComponent(desk.record)); err != nil {
			t.Fatalf("run the desk's record: %v", err)
		}
		room, _ := world.create(ctx, t, name, false, "--egress=auto")
		world.expectRoomEnds(closing, room)
		world.openEdge(ctx, t, room)
		world.measure(ctx, t, room)
		par15RegisterSsh(t, ctx, desk.core)
		link := world.reach(ctx, t, room, desk.core)
		guest := room.room.guest.Sidecar()
		host.runsIn(guest.Identity().SidecarId, name)
		// the image's daemon attaches this (sidecar/cli/daemon_clients.go), which hears what is new in Dana's vault
		if _, err := guest.AddComponent(sidecar.NewEvsComponent(guest.EvsClient())); err != nil {
			t.Fatalf("have %s hear Dana's vault: %v", name, err)
		}
		installTemplateHost(t, ctx, guest, host)
		func() {
			host.stateLock.Lock()
			defer host.stateLock.Unlock()
			host.hostsRuns = true
		}()
		hosted := &tmplEnclave{enclaveId: room.at().EnclaveId, noticed: make(chan struct{}, 1)}
		stop, err := guest.HostReportedEnclaveProgramsForTest(ctx, hosted.enclaveId, hosted.report)
		if err != nil {
			t.Fatalf("host %s's schedules: %v", name, err)
		}
		t.Cleanup(stop)
		defer func() {
			if t.Failed() {
				ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
				defer cancel()
				words, _ := hosted.reported(sidecar.Id{})
				t.Logf("%s's schedules reported:\n%s\nand it reads\n%s", name, words, guest.DescribeEnclaveProgramsForTest(ctx))
				t.Logf("the desk's record is sent with %v, and it reads\n%s", flushCaseRecord(ctx, desk.record), desk.core.DescribeEnclaveProgramsForTest(ctx))
			}
		}()

		// the install, from the terminal through the phone to the enclave's first run
		install := func() string {
			t.Helper()
			shown := desk.cli.converse(ctx, []userFlAnswer{{question: files, reply: "y"}}, "program", "new", "--template=guardrails", "--repo="+repository)
			if shown.err != nil {
				t.Fatalf("ur program new: %v\n%s", shown.err, shown.output)
			}
			return strings.ReplaceAll(shown.output, "\r", "")
		}
		asked := install()
		if !strings.Contains(asked, "Runs in "+name+"\n") || !strings.Contains(asked, "Waiting for approval ") {
			t.Fatalf("the install did not wait for Dana's phone:\n%s", asked)
		}
		card, err := world.awaitCard(ctx, func(item *sdk.SidecarApprovalItem) bool { return item.Action == "program_schedule" })
		if err != nil {
			t.Fatal(err)
		}
		approvalId, err := sidecar.ParseId(card.ApprovalId.String())
		if err != nil {
			t.Fatal(err)
		}
		// evs has her yes, and her phone never heard so: the install is approved once
		approved := qualification.disturb(t, world.World, tmplLostPush(world.phone.app.Core(), 1))
		if err := world.decideOnPhone(ctx, approvalId, sdk.SidecarDecisionApprove, func(item *sdk.SidecarApprovalItem) error {
			if !strings.Contains(item.Text, repository) || !strings.Contains(item.Text, "Guardrails") {
				return fmt.Errorf("the phone's card says %s", item.Text)
			}
			return nil
		}); err != nil {
			t.Fatalf("approve the install: %v", err)
		}
		approved()
		_, line, found := strings.Cut(install(), "\nProgram ")
		text, branch, _ := strings.Cut(line, ", branch ")
		program, err := sidecar.ParseId(text)
		if !found || err != nil || !strings.HasPrefix(branch, "ur/guardrails/install\n") {
			t.Fatalf("the approved install printed %q: %v", line, err)
		}
		delivered := host.delivered(repository)
		if len(delivered) != 1 {
			t.Fatalf("%d installs were delivered", len(delivered))
		}
		// she merges once the first run ended, which proves its checkout again after it delivered
		awaitPassiveVaultWithinT3(t, ctx, tmplChecksRunWait, name+" to end its first run", func(step context.Context) (bool, error) {
			words, _ := hosted.reported(sidecar.Id{})
			if strings.Contains(words, ": "+sidecar.ProgramScheduleStopped+" due ") {
				return false, fmt.Errorf("it ended as %s", words)
			}
			return strings.Contains(words, ": "+sidecar.ProgramScheduleCompleted+" due "), step.Err()
		})
		if record, err := guest.Record(); err != nil {
			t.Fatal(err)
		} else if err := flushCaseRecord(ctx, record); err != nil {
			t.Fatalf("send how %s's first run ended: %v", name, err)
		}
		host.merge(delivered[0])
		if devices := host.runDevices(); len(devices) != 0 {
			t.Fatalf("the install opened %d runs", len(devices))
		}

		// what starts nothing
		asks := func(reply string, more ...string) *userFlTerminal {
			t.Helper()
			// the template's id is enough where she has one program made from it
			question, named := runs, "guardrails"
			if len(more) != 0 {
				question, named = "Run program "+program.String()+" with these inputs on enclave build2?", program.String()
			}
			return desk.cli.converse(ctx, []userFlAnswer{{question: question, reply: reply}}, append([]string{"program", "run", named}, more...)...)
		}
		if declined := asks("n"); declined.err != nil || !strings.Contains(declined.output, "Nothing started.") {
			t.Fatalf("Dana's no: %v\n%s", declined.err, declined.output)
		}
		if other := asks("y", "--enclave=build2"); other.err == nil || !strings.Contains(other.output, name) {
			t.Fatalf("a Run in another enclave: %v\n%s", other.err, other.output)
		}
		link.leave()
		if away := asks("y"); away.err == nil {
			t.Fatalf("a Run with %s away:\n%s", name, away.output)
		}
		link.comeBack()
		if devices := host.runDevices(); len(devices) != 0 {
			t.Fatalf("what starts nothing opened %d runs", len(devices))
		}

		// her yes. build1 claims the run and hears no answer from evs, and starts it once
		claimed := qualification.disturb(t, world.World, tmplLostPush(guest, 1))
		started := asks("y")
		if started.err != nil || !strings.Contains(started.output, "Started template Guardrails on enclave "+name+", run ") {
			t.Fatalf("Dana's Run: %v\n%s", started.err, started.output)
		}
		// it proves the approval in Dana's vault before and after each of its checks, which took 26 s of an idle machine
		awaitPassiveVaultWithinT3(t, ctx, 2*time.Minute, name+" to end Dana's Run", func(step context.Context) (bool, error) {
			ended, _ := host.ran(repository, "golangci-lint")
			return len(ended) != 0, step.Err()
		})
		claimed()
		ended, versions := host.ran(repository, "golangci-lint")
		if len(ended) != 1 || len(versions) != 1 || ended[0].RunnerId != guest.Identity().SidecarId || !strings.Contains(started.output, ", run "+ended[0].RunId.String()+".") {
			t.Fatalf("%s ran %+v with %d checks, and the terminal said\n%s", name, ended, len(versions), started.output)
		}
		if devices := host.runDevices(); !slices.Equal(devices, []sidecar.Id{guest.Identity().SidecarId}) {
			t.Fatalf("the Run's checkout was opened by %v, not by %s alone", devices, name)
		}
		awaitPassiveVaultT3(t, ctx, "the desk to read how Dana's Run ended", func(step context.Context) (bool, error) {
			shown, _, err := desk.run(step, "program", "show", program.String(), "--json")
			if err != nil {
				return false, step.Err()
			}
			page := &sidecar.ProgramPage{}
			if err := json.Unmarshal([]byte(shown), page); err != nil {
				return false, err
			}
			return page.Schedule != nil && page.Schedule.LastOutcome == sidecar.ProgramScheduleCompleted, step.Err()
		})
		harness, err := desk.core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		local, err := desk.core.Runs()
		if err != nil {
			t.Fatal(err)
		}
		kept, err := local.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if agents := harness.Agents(); len(agents) != 0 || len(kept) != 0 {
			t.Fatalf("Dana's desk has %d agents and %d runs of its own", len(agents), len(kept))
		}
		userEncShowed(closing, "laptop", "ur program new", asked, map[string]string{"the repository": repository})
		// the scan for what no service may hold takes eight bytes or more, and the name alone has six
		userEncShowed(closing, "laptop", "ur program run", started.output, map[string]string{"the enclave's name": "enclave " + name})
		world.finishClose(ctx, t, closing, room)
		qualification.finish(t)
	})
}
