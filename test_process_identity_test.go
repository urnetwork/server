//go:build linux || darwin

package server

import (
	"context"
	"os/exec"
	"testing"
	"time"
)

// A test program that ends without its teardown, as at go test's time limit,
// cannot give its Redis database back. On 2026-12-25 eight of the fifteen were
// held that way on a Mac, where no holder's end was seen, for up to the lease's
// fifteen minutes, and the tests that waited for a database failed.
func TestRedisLeaseHolderEndIsSeen(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	local := testRedisLeaseLocalIdentity()
	if local.BootId == "" || local.PidNamespace == "" || local.StartTicks == 0 {
		t.Fatalf("this process has no complete identity: %+v", local)
	}
	if local.ended(local) {
		t.Fatal("this running process is taken for an ended one")
	}

	// cat runs until its input closes
	command := exec.CommandContext(ctx, "cat")
	input, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			cancel()
			command.Wait()
		}
	}()
	holder := local
	holder.Pid = command.Process.Pid
	if _, holder.StartTicks, err = readTestProcessStat(holder.Pid); err != nil {
		t.Fatalf("read the running holder: %v", err)
	}
	if holder.ended(local) {
		t.Fatal("a running holder is taken for an ended one")
	}

	// the PID now belongs to a process that started at another time
	reused := holder
	reused.StartTicks += 1
	if !reused.ended(local) {
		t.Fatal("a holder whose PID another process has taken over is not seen as ended")
	}
	// this process table says nothing of a holder it does not show
	for _, change := range []func(*testRedisLeaseOwner){
		func(owner *testRedisLeaseOwner) { owner.BootId = "another boot" },
		func(owner *testRedisLeaseOwner) { owner.PidNamespace = "another namespace" },
		func(owner *testRedisLeaseOwner) { owner.Uid += 1 },
		func(owner *testRedisLeaseOwner) { owner.StartTicks = 0 },
	} {
		foreign := reused
		change(&foreign)
		if foreign.ended(local) {
			t.Fatalf("a holder that this process cannot see is judged: %+v", foreign)
		}
	}

	// ended, and still a zombie until its parent waits for it
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for !holder.ended(local) {
		select {
		case <-ctx.Done():
			t.Fatal("the end of a holder that its parent has not waited for is not seen")
		case <-poll.C:
		}
	}
	waited = true
	if err := command.Wait(); err != nil {
		t.Fatal(err)
	}
	if !holder.ended(local) {
		t.Fatal("a holder that has left the process table is not seen as ended")
	}
}
