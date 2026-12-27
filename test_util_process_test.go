package server

import (
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

// A test process that go test's time limit or a signal ended cannot give back
// its Redis database. The next setup takes the lease back once the holder's
// process has ended, and never while it runs.
func TestRedisLeaseHolderIsEndedOnceItsProcessIs(t *testing.T) {
	const roleEnv = "URNETWORK_REDIS_LEASE_HOLDER_TEST_ROLE"
	if os.Getenv(roleEnv) != "" {
		// runs until the parent closes the input
		io.Copy(io.Discard, os.Stdin)
		return
	}

	local := testRedisLeaseLocalIdentity()
	if local.BootId == "" || local.PidNamespace == "" || local.StartTicks == 0 {
		t.Fatalf("this process cannot be recognized as a lease holder: %+v", local)
	}
	if local.ended(local) {
		t.Fatal("this process is taken for ended while it runs")
	}

	child := exec.Command(os.Args[0], "-test.run=^TestRedisLeaseHolderIsEndedOnceItsProcessIs$")
	child.Env = append(os.Environ(), roleEnv+"=holder")
	input, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		input.Close()
		if !waited {
			child.Wait()
		}
	}()

	_, start, err := readTestProcessStat(child.Process.Pid)
	if err != nil {
		t.Fatalf("read the running holder: %v", err)
	}
	holder := local
	holder.Pid = child.Process.Pid
	holder.StartTicks = start
	if holder.ended(local) {
		t.Fatal("a running holder is taken for ended, and its lease would be taken from it")
	}
	reused := holder
	reused.StartTicks = start - 1
	if !reused.ended(local) {
		t.Fatal("a holder whose PID another process has now is taken for running")
	}
	otherBoot := reused
	otherBoot.BootId = "another boot"
	if otherBoot.ended(local) {
		t.Fatal("a holder of another boot, whose process is not visible here, is taken for ended")
	}

	// exited and not waited for yet: a zombie holds no lease either
	input.Close()
	for endTime := time.Now().Add(30 * time.Second); !holder.ended(local); {
		if endTime.Before(time.Now()) {
			t.Fatal("a holder that exited is taken for running")
		}
		select {
		case <-time.After(10 * time.Millisecond):
		}
	}
	waited = true
	if err := child.Wait(); err != nil {
		t.Fatalf("the holder failed: %v", err)
	}
	if !holder.ended(local) {
		t.Fatal("a holder whose process is gone is taken for running")
	}
}
