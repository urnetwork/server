//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// MAILDNS-9 at the laptop's terminal.

package sidecare2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// MAILDNS-9's Also (INTEGRATION.md section 7.14): `ur mail records fix` at the laptop's terminal shows what its app
// shows, the record as it stands and as it will, and changes nothing before Sam's yes there: "Apply this fix? [y/N]"
// for a key the zone lost, and a question of its own for a key that is not the laptop's.
func TestE2eUserMaildns9Terminal(t *testing.T) {
	run := newUserVariantRun(t, "MAILDNS-9", "hosted", "store")
	closing := newCaseClose(t, "MAILDNS-9 at the terminal", nil)
	requireUserSdkFixture(t)
	binary := os.Getenv("UR_S5_NATIVE_BINARY")
	if !filepath.IsAbs(binary) {
		t.Skip("set UR_S5_NATIVE_BINARY to the paired native ur binary")
	}
	closing.leaveOut("the case sends one message, which the shop takes once", sidecartest.CaseCheckOnce)
	closing.leaveOut("fixing a record moves no money", sidecartest.CaseCheckMoney)
	closing.leaveOut("the fix is in the network's admin log, not a device's record", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		fix := newMaildnsFix(t, run, closing, nil, WorldBlockSmtpedge, WorldBlockMxedge)
		world := fix.world
		defer world.Close()
		defer fix.space.Close()
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		fix.expectZoneAlarm(t)
		sam := fix.open(ctx, t, "sam", false, nil)
		sam.send(ctx, t, "Which day is the rehearsal")
		own := sam.selector(ctx, t, sam.domain)
		fix.awaitServed(ctx, t, own.Owner, own.Value)
		samId := sam.network.NetworkId
		fix.begin(ctx, t, samId)

		// what the laptop's daemon serves the terminal: its mail's own answers
		cli := newUserPay2Cli(t, ctx, binary, sam.laptop.Sidecar())
		for _, method := range []*sidecar.DaemonMethod{{Name: "mail.records"}, {Name: "mail.records.fix", Confirm: true}} {
			method.Handler = func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
				request := &sidecar.MailRecordsRequest{}
				if err := json.Unmarshal(call.Params, request); err != nil {
					return nil, err
				}
				return sam.client.MailRecords(ctx, request)
			}
			if err := cli.daemon.RegisterMethod(method); err != nil {
				t.Fatal(err)
			}
		}
		// runs the fix, answers each prompt it is to show, and returns what it printed
		terminal := func(shown string, prompt string, answer string) string {
			t.Helper()
			output, err := answerUserCliPrompt(t, cli.command(ctx, cli.executable, "mail", "records", "fix"), "", prompt, answer, nil)
			if err != nil {
				t.Fatalf("ur mail records fix: %v\n%s", err, output)
			}
			closing.Screens().Showed("laptop's terminal", "ur mail records fix", string(output))
			if !strings.Contains(string(output), shown) {
				t.Errorf("before %q the terminal did not show %q:\n%s", prompt, shown, output)
			}
			return string(output)
		}
		row := func() string {
			values, _ := maildnsFixRow(ctx, t, samId, own.Owner, dns.TypeTXT)
			return maildnsFixText(values)
		}

		// The key is gone, and the laptop could not look when the zone and the checks told it, so it stands missing.
		hold := sam.holdLaptop(own.Owner)
		sam.fault(ctx, t, own.Owner, dns.TypeTXT)
		fix.awaitServed(ctx, t, own.Owner, "")
		hold.awaitLook(ctx, t, 0)
		for range 2 {
			looked := hold.acted()
			fix.checkAfter(ctx, t, maildnsFixRetry, samId)
			hold.awaitLook(ctx, t, looked)
		}
		hold.release()
		const applyPrompt = "Apply this fix? [y/N]"
		lost := own.Owner + " TXT   → " + own.Value
		if output := terminal(lost, applyPrompt, "n"); !strings.Contains(output, "Nothing changed.") || row() != "" {
			t.Fatalf("after a no the terminal printed\n%s\nand the record is %q", output, row())
		}
		terminal(lost, applyPrompt, "y")
		fix.awaitServed(ctx, t, own.Owner, own.Value)
		fix.checkAfter(ctx, t, maildnsFixRetry, samId)

		// Another key at the same selector has a question of its own, which names the record.
		other := maildnsFixOtherKey(t)
		sam.fault(ctx, t, own.Owner, dns.TypeTXT, maildnsFixTxt(other))
		fix.awaitServed(ctx, t, own.Owner, other)
		replacePrompt := "Replace the key at " + own.Owner + " with this device's key? [y/N]"
		terminal(other+" → "+own.Value, replacePrompt, "n")
		if row() != other {
			t.Fatal("a no at the terminal replaced the planted key")
		}
		terminal(other+" → "+own.Value, replacePrompt, "y")
		fix.awaitServed(ctx, t, own.Owner, own.Value)
		fix.checkAfter(ctx, t, maildnsFixRetry, samId)
		if prompts := maildnsFixDeskPrompts(fix.desk(ctx, t, "laptop", sam.client, "read", "")); len(prompts) != 0 {
			t.Errorf("after both fixes the laptop prompts %v", prompts)
		}
		if run.Chaos {
			if err := world.Restart(WorldBlockDnsedge); err != nil {
				t.Fatal(err)
			}
			run.AddFaults(1)
			fix.awaitServed(ctx, t, own.Owner, own.Value)
		}
		closing.Screens().Says("laptop's terminal", "ur mail records fix", own.Owner, own.Value, "Separate approval required")
		run.Complete()
		closing.finish(ctx, t)
	})
}
