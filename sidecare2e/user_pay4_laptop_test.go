//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// PAY-4 on Dana's laptop: the budgets ur lists, and a raise that waits for her yes on the phone.

package sidecare2e

import (
	"bufio"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
)

// PAY-4 on Dana's laptop: ur shows the device at $50 a day and an agent at $5, a raise filed there waits for Dana's yes
// on her phone, one approval lifts that agent's day alone, and the laptop still knows it after its daemon restarts.
func TestE2eUserPay4Laptop(t *testing.T) {
	run := readUserPayRun(t, "PAY-4", 3)
	closing := newCaseClose(t, "PAY-4", nil)
	binary, clientSettings, domain := userPayNativeHosts(t, "PAY-4's laptop")
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserPayDoorsWorld(clientSettings, domain)(t)
		defer world.Close()
		world.installLedgerKeys()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		settings := DefaultWorldTeamSettings()
		settings.Name = "pay4-laptop"
		settings.OwnerDeviceCount = 1
		settings.Tags = nil
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatal(err)
		}
		fixture := &computeLedgerStripeFixture{computeLedgerWorld: world}
		networkId := sidecar.Id(team.NetworkId)
		if rebuilt, err := computeledger.ComputeRebuild(world.env, ctx, world.settings, networkId, world.inferenceBudgets); err != nil || !rebuilt {
			t.Fatalf("create the network's budget projection: rebuilt=%t, %v", rebuilt, err)
		}
		phone := team.Owner.Devices()[0].Sidecar()
		createUserPayVault(ctx, world.World, team.WorldNetwork)
		phoneRecord := prepareUserBotFileRecord(ctx, t, phone)
		phoneApprovals := sdk.NewSidecarApprovalsForTest(t, phone)
		laptop := newUserPayDoors(ctx, fixture, binary, clientSettings, team.WorldNetwork, team.Owner.Root)
		defer laptop.close()

		agentId := sidecar.NewId()
		device := laptop.binding.SidecarId
		const day, month = "day", "month"
		requireUserPay4Budgets(ctx, laptop, map[userPay4BudgetKey]int64{
			{sidecar.ComputeBudgetNameCeiling, device, day}: 50, {sidecar.ComputeBudgetNameDevice, device, day}: 20,
			{sidecar.ComputeBudgetNameDevice, device, month}: 200,
		})
		if output, err := laptop.native.run(ctx, "compute", "budget", "raise", agentId.String(), "--day=4"); err == nil || !strings.Contains(output, "the agent's budget for a day is $5.00 already: ask for more than that") {
			t.Fatalf("ur filed a raise under the agent's $5: %v\n%s", err, output)
		}
		// An agent's tools have no raise over MCP, whatever it asks.
		if refusal, err := callUserStartSelectionMcp(ctx, laptop.native, laptop.native.dir, "compute_budget_raise",
			map[string]any{"period": day, "amount_usd": 10}, &struct{}{}); err == nil && refusal == nil {
			t.Fatal("an MCP client raised a budget")
		}

		restartBroker := func() { world.restartBlock(worldBlockComputeLedger) }
		run.at(0, restartBroker)
		approvalId, raised := startUserPay4Raise(ctx, laptop, agentId, "--day=10")
		id, err := sidecar.ParseId(approvalId)
		if err != nil {
			t.Fatal(err)
		}
		awaitPassiveVaultT3(t, ctx, "the raise on Dana's phone", func(ctx context.Context) (bool, error) {
			waiting := phoneApprovals.GetPending()
			if waiting == nil {
				return false, nil
			}
			for i := range waiting.Len() {
				if item := waiting.Get(i); item.ApprovalId != nil && item.ApprovalId.String() == approvalId {
					return true, nil
				}
			}
			return false, nil
		})
		// The laptop that asked shows its raise, since Dana asked for it there, and takes a yes to it only with the
		// computer's own unlock (owner decision 1151): not from a script, nor by a yes typed at its terminal, which says
		// nothing of who typed it. Nobody unlocks this computer.
		raise := fmt.Sprintf("Raise agent %x's budget to $10.00 a day, from $5.00", agentId.Bytes())
		if item := awaitUserRecordApprovalItem(ctx, t, laptop.app.GetApprovals(), id); item.Refused != "" || !strings.Contains(item.Text, raise) || !item.AsksUnlock {
			t.Fatalf("the desktop app does not show %q as one that this computer's unlock answers: %+v", raise, item)
		}
		if output, err := runUserCliWithoutTty(laptop.native.command(ctx, "approve", approvalId)); err == nil {
			t.Fatalf("the raise was approved with no person at the terminal:\n%s", output)
		}
		if output, err := answerUserCliPrompt(t, laptop.native.command(ctx, "approve", approvalId), raise, "Unlock only if the prompt shows that code.", "yes", nil); err == nil ||
			!strings.Contains(err.Error(), "nothing was approved") {
			t.Fatalf("the laptop that asked for the raise approved it with no unlock: %v\n%s", err, output)
		}
		requireComputeBudgetRaiseCount(ctx, t, world.env, networkId, 0)
		run.at(1, restartBroker)
		// The broker reads the hour Dana's devices do.
		world.clock.AdvanceTo(time.Now().UTC().Truncate(time.Millisecond))
		shown := awaitUserRecordApprovalItem(ctx, t, phoneApprovals, id)
		if shown.Kind != sdk.SidecarApprovalKindRequest || shown.Refused != "" || shown.Uses != 1 || !strings.Contains(shown.Text, raise) ||
			!shown.Decisions.Contains(sdk.SidecarDecisionApprove) {
			t.Fatalf("Dana's phone does not show %q for her answer: %+v", raise, shown)
		}
		s12SdkResult(ctx, t, "approve the raise on the phone", func(callback sdk.SidecarResultCallback) {
			userDecideShown(phoneApprovals, shown, sdk.SidecarDecisionApprove, callback)
		})
		if err := flushCaseRecord(ctx, phoneRecord); err != nil {
			t.Fatal(err)
		}
		select {
		case result := <-raised:
			if result.err != nil || !strings.Contains(result.output, "raised     the agent's day budget from $5.00 to $10.00") {
				t.Fatalf("the approved raise did not finish: %v\n%s", result.err, result.output)
			}
		case <-ctx.Done():
			t.Fatal("ur compute budget raise never saw Dana's approval")
		}
		requireComputeBudgetRaiseCount(ctx, t, world.env, networkId, 1)

		// The raise lifts the agent's day alone.
		run.at(2, restartBroker)
		want := map[userPay4BudgetKey]int64{
			{sidecar.ComputeBudgetNameCeiling, device, day}: 50, {sidecar.ComputeBudgetNameDevice, device, day}: 20,
			{sidecar.ComputeBudgetNameDevice, device, month}: 200,
			{sidecar.ComputeBudgetNameAgent, agentId, day}:   10, {sidecar.ComputeBudgetNameAgent, agentId, month}: 50,
		}
		requireUserPay4Budgets(ctx, laptop, want)
		if output, err := laptop.native.run(ctx, "compute", "budget", "raise", agentId.String(), "--day=10"); err == nil || !strings.Contains(output, "the agent's budget for a day is $10.00 already: ask for more than that") {
			t.Fatalf("ur filed the same raise twice: %v\n%s", err, output)
		}
		requireComputeBudgetRaiseCount(ctx, t, world.env, networkId, 1)

		laptop.restart(ctx)
		requireUserPay4Budgets(ctx, laptop, want)
		requireComputeBudgetRaiseCount(ctx, t, world.env, networkId, 1)

		// Nobody bought or spent anything: the raise lifts a limit alone.
		note := closing.tierNote(ctx, t, team.WorldNetwork)
		// the phone is the Team's first device
		note.versions[0].deviceName = "phone"
		closing.expectWallets(ctx, t, &payWallet{
			network: team.WorldNetwork, files: []*caseRepoFile{note}, statements: []string{"repo_create(directory) by phone", "sidecar_admit by phone", "repo_create by phone", "repo_grant by phone"},
			others: map[sidecar.Id]string{phone.Identity().SidecarId: "phone", laptop.deviceId(): "terminal"},
			status: func(ctx context.Context) (string, error) { return laptop.compute(ctx, "status"), nil },
		})
		closing.finish(ctx, t)
	})
	run.qualify(t, nil, false)
}

// One budget row's place.
type userPay4BudgetKey struct {
	subject   string
	subjectId sidecar.Id
	period    string
}

// Checks the rows ur compute budget lists, caps in dollars, all of each left that a device counts, and the text of each.
func requireUserPay4Budgets(ctx context.Context, laptop *userPayDoors, want map[userPay4BudgetKey]int64) {
	t := laptop.t
	t.Helper()
	rows := []*sidecar.ComputeBudgetRow{}
	laptop.computeJson(ctx, &rows, "budget")
	printed := laptop.compute(ctx, "budget")
	got := map[userPay4BudgetKey]int64{}
	for _, row := range rows {
		// a member's and the network's are the server's to count, so the device says nothing of what is left
		serverCounts := row.Subject == sidecar.ComputeBudgetNameMember || row.Subject == sidecar.ComputeBudgetNameNetwork
		if (row.LeftNanoUsd == nil) != serverCounts || row.LeftNanoUsd != nil && *row.LeftNanoUsd != row.CapNanoUsd {
			t.Fatalf("an unspent budget does not have its whole cap left: %+v", row)
		}
		got[userPay4BudgetKey{row.Subject, row.SubjectId, row.Period}] = row.CapNanoUsd
		// a line says in words whose budget it is, and an agent's by its id (DESIGN-COMPUTE 15.1)
		whose := map[string]string{
			sidecar.ComputeBudgetNameCeiling: "this device and all its agents",
			sidecar.ComputeBudgetNameDevice:  "this device, outside its agents",
			sidecar.ComputeBudgetNameAgent:   "agent " + row.SubjectId.String(),
		}[row.Subject]
		line := fmt.Sprintf("%s: %s a %s, %s left", whose, sidecar.ComputeMoneyText(row.CapNanoUsd), row.Period, sidecar.ComputeMoneyText(row.CapNanoUsd))
		if whose == "" || !strings.Contains("\n"+printed, "\n"+line) {
			t.Fatalf("ur compute budget does not print %q for %s:\n%s", line, row.Subject, printed)
		}
	}
	if len(got) != len(rows) || len(got) != len(want) {
		t.Fatalf("ur compute budget lists %+v, want %+v", rows, want)
	}
	for key, dollars := range want {
		if got[key] != dollars*computeLedgerCredit {
			t.Fatalf("the %s budget of %s a %s is %s, want $%d", key.subject, key.subjectId, key.period, sidecar.ComputeMoneyText(got[key]), dollars)
		}
	}
}

// What ur printed of a raise that waited for a yes.
type userPay4RaiseResult struct {
	output string
	err    error
}

// Files a raise of agentId's from the terminal, which waits for a decision. Returns the approval it names.
func startUserPay4Raise(ctx context.Context, laptop *userPayDoors, agentId sidecar.Id, amount string) (string, <-chan userPay4RaiseResult) {
	t := laptop.t
	t.Helper()
	command := laptop.native.command(ctx, "compute", "budget", "raise", agentId.String(), amount)
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	command.Stderr = command.Stdout
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	filed := make(chan string, 1)
	done := make(chan userPay4RaiseResult, 1)
	go func() {
		output := &strings.Builder{}
		lines := bufio.NewScanner(stdout)
		for lines.Scan() {
			output.WriteString(lines.Text() + "\n")
			if rest, ok := strings.CutPrefix(lines.Text(), "approval pending: run ur approve "); ok {
				filed <- strings.Fields(rest)[0]
			}
		}
		err := command.Wait()
		done <- userPay4RaiseResult{output: output.String(), err: err}
	}()
	select {
	case approvalId := <-filed:
		return approvalId, done
	case result := <-done:
		t.Fatalf("the raise ended with no approval filed: %v\n%s", result.err, result.output)
	case <-ctx.Done():
		t.Fatal("the raise filed no approval")
	}
	return "", nil
}
