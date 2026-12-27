//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// REC-1 where Dana quits ur's daemon while her record still has entries to send.

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// How long after Dana quits it the laptop's daemon may still run: what its record may take to send (RECORD.md 5.3), and
// the rest of its end on a loaded machine.
var userRecQuitMost = sidecar.DefaultRecordIndexSettings().FlushTimeout + 10*time.Second

// REC-1 with a daemon that Dana quits while her record still has entries to send. With evs answering, her phone reads the
// session with the laptop off. With no network, with an evs that takes each call and answers none, and with a full disk,
// the daemon ends in time all the same, and what waited is on her phone once after its next start. That start comes while
// the disk is still full, and the daemon goes on by itself once there is room.
func TestE2eUserRec1Quits(t *testing.T) {
	run := newUserVariantRun(t, "REC-1", userVariantHosted)
	disk := newUserStoreSmallDisk(t)
	settings := DefaultUserRecDeskSettings()
	settings.Configure = func(settings *userVariantSettings) {
		settings.NativeParents = map[string]string{userVariantLaptop: disk.dir}
	}
	runUserRecDesk(t, run, settings, func(ctx context.Context, t testing.TB, desk *userRecDesk) {
		laptop := desk.laptop
		laptop.install(ctx, t, userFlClaude)
		folder := laptop.project(t, "quits")
		sessions, texts := []string{}, []string{}
		// one session that ends, and what it asked
		session := func(name string) (sessionId string, asked string) {
			sessionId, asked = "dana-quits-"+name, "Book the hall for "+name+". "+desk.canary(name+" prompt")
			session := laptop.open(ctx, t, userFlClaude, sessionId, folder)
			session.prompt(t, asked)
			session.finish(t)
			session.close(t)
			sessions, texts = append(sessions, sessionId), append(texts, asked)
			return sessionId, asked
		}

		sentId, sent := session("monday")
		desk.quit(t, "evs answering")
		desk.awaitPhoneRun(ctx, t, sentId, userRecPhoneHolds([]string{sent}, nil))
		if pids := laptop.daemons(); len(pids) != 0 {
			t.Fatalf("the laptop runs the daemons %v while her phone reads what it sent", pids)
		}

		for index, waits := range []struct {
			name string
			how  string
			// breaks what the daemon sends to, and answers what mends it and whether the daemon has met it
			before func() (mend func(), met func() bool)
			// breaks what the daemon keeps in, once the session is over, and answers what mends it
			after func() (mend func())
			// the next daemon starts before it is mended
			starts bool
		}{
			{
				name: "tuesday", how: "no network",
				before: func() (func(), func() bool) {
					desk.Ingress.SetOffline(laptop.Name, true)
					return func() { desk.Ingress.SetOffline(laptop.Name, false) }, func() bool {
						return slices.ContainsFunc(desk.Ingress.Calls(laptop.Name, "", ""), func(call userVariantCall) bool { return call.Fault == "offline" })
					}
				},
			},
			{
				name: "wednesday", how: "an evs that never answers",
				before: func() (func(), func() bool) {
					held := desk.Ingress.AddFault(userVariantFault{Device: laptop.Name, Service: "evs", Hangs: true})
					return func() { held.Stop() }, func() bool { return 0 < held.Acted() }
				},
			},
			{
				name: "thursday", how: "a full disk",
				after: func() func() {
					// for as long as it takes to end one daemon and start the next, whose jobs may or may not come due in it
					if err := desk.closing.Surprises().Expect("a full disk is an error of the laptop's own daemon", sidecartest.CaseSurpriseError,
						`^E.*\[[a-z_]+\].*no space left on device$`, 0, 8); err != nil {
						t.Fatal(err)
					}
					return disk.fill(t)
				},
				starts: true,
			},
		} {
			// a daemon is up before its surroundings break, as `ur` starts one by itself
			desk.export(ctx, t, laptop)
			mend, met := func() {}, func() bool { return true }
			if waits.before != nil {
				mend, met = waits.before()
			}
			sessionId, asked := session(waits.name)
			if waits.after != nil {
				mend = waits.after()
			}
			if err := s5Wait(ctx, func() error {
				if !met() {
					return errors.New("the laptop called nothing meanwhile")
				}
				return nil
			}); err != nil {
				t.Fatalf("with %s: %v", waits.how, err)
			}
			desk.quit(t, waits.how)
			started := []int{}
			if waits.starts {
				// a command starts the daemon, whatever it can answer with no room to write
				output, err := laptop.run(ctx, "record", "log", "status")
				if started = laptop.daemons(); len(started) != 1 {
					t.Fatalf("with %s the laptop runs the daemons %v after ur record log status: %v\n%s", waits.how, started, err, output)
				}
				t.Logf("with %s ur record log status answered %q, %v", waits.how, output, err)
			}
			mend()
			// and the first push of what waited is refused, or its answer lost
			disturbed := run.DisturbDevice(t, desk.userVariantWorld, uint64(index), 3, userVariantPushOf(laptop.Name))
			desk.awaitRun(ctx, t, laptop, sessionId, func(run *userRecRun) error {
				if !slices.Equal(run.prompts(), []string{asked}) {
					return fmt.Errorf("the laptop's record has the prompts %q", run.prompts())
				}
				return userRecClosed(run)
			})
			desk.awaitPhoneRun(ctx, t, sessionId, userRecPhoneHolds([]string{asked}, nil))
			if running := laptop.daemons(); waits.starts && !slices.Equal(running, started) {
				t.Errorf("the daemons %v sent what waited, not %v, which started with %s", running, started, waits.how)
			}
			disturbed()
		}

		lines := desk.export(ctx, t, laptop)
		requireUserRec1Chain(t, desk, lines)
		closeUserRec1(t, desk, sessions, texts)
	})
}

// Quits the laptop's daemon, as logging out or shutting it down does, and holds its end to userRecQuitMost.
func (self *userRecDesk) quit(t testing.TB, how string) {
	t.Helper()
	if len(self.laptop.daemons()) == 0 {
		t.Fatalf("with %s the laptop runs no daemon to quit", how)
	}
	began := time.Now()
	self.laptop.stopDaemons(t)
	took := time.Since(began)
	t.Logf("with %s the laptop's daemon ended %s after Dana quit it", how, took.Round(time.Millisecond))
	if userRecQuitMost < took {
		t.Errorf("with %s the laptop's daemon ran on for %s, more than %s", how, took, userRecQuitMost)
	}
}
