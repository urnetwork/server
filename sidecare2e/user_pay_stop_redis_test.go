//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAY-7 with the ledger's Redis gone and an empty one in its place.

package sidecare2e

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
)

const (
	// The container's own redis-server, as its entry script starts it, and a port nothing else there uses.
	userPay7RedisDir     = "/opt/redis"
	userPay7RedisPort    = "56402"
	userPay7RedisBusPort = "56412"
)

// The ledger's Redis dies while the stop stands and Dana's call is in flight. The stop is the primary's, so it holds
// while Redis is gone and after an empty one replaces it, Dana's credit reads the same, and her call settles once.
func TestE2eUserPay7RedisLost(t *testing.T) {
	requireLoopbackOnly(t, "the PAY-7 Redis loss")
	if _, err := os.Stat(userPay7RedisDir + "/redis-server"); err != nil {
		t.Skipf("PAY-7's Redis loss starts and kills a Redis of its own: %v", err)
	}
	qualification := readTierQualification(t, "PAY-7", "default", 1)
	closing := newTierClose(t, "PAY-7", false)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newTierLedgerWorld(t, closing)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		redis := startUserPay7Redis(ctx, t)
		installComputeLedgerRedis(ctx, world, "127.0.0.1:"+userPay7RedisPort)
		network := world.addNetwork(ctx, "dana-redis-lost", 1, world.configureDevice)
		closing.tierNote(ctx, t, network)
		device := network.Owner()
		networkId := sidecar.Id(network.NetworkId)
		const credit, reserve = 10 * computeLedgerCredit, 2 * computeLedgerCredit
		world.paidLot(ctx, networkId, credit)
		call, err := world.prepareInference(ctx, device, reserve)
		if err != nil {
			t.Fatal(err)
		}
		client := world.client(device)
		funded, err := client.Balance(ctx)
		if err != nil || funded == nil || funded.BalanceNanoUsd != credit || funded.HeldNanoUsd != reserve || funded.AvailableNanoUsd != credit-reserve {
			t.Fatalf("Dana's wallet before the loss: %+v, %v", funded, err)
		}
		db, err := world.env.Db()
		if err != nil {
			t.Fatal(err)
		}
		stop := computeservice.NewComputeChainStop(db)
		config := userPayGammaConfig(t)
		incident, err := stop.Set(ctx, "operator-one", "private projection loss")
		if err != nil || incident == nil || incident.Revision%2 != 1 {
			t.Fatalf("set payment stop: %+v, %v", incident, err)
		}

		redis.kill()
		requireUserPayStopped(ctx, t, computeservice.NewComputeChainStop(db), config, incident)
		if answer, err := world.holdInference(ctx, device, computeLedgerCredit); err == nil && (answer == nil || answer.Admitted) {
			t.Fatalf("a paid call was admitted with no Redis: %+v", answer)
		}

		redis = startUserPay7Redis(ctx, t)
		if projection, err := computemodel.ComputeProjectionRead(world.env, ctx, networkId); err != nil || projection == nil || projection.Present {
			t.Fatalf("the replaced Redis holds the old projection: %+v, %v", projection, err)
		}
		requireUserPayStopped(ctx, t, computeservice.NewComputeChainStop(db), config, incident)
		after, err := client.Balance(ctx)
		if err != nil || after == nil || after.BalanceNanoUsd != funded.BalanceNanoUsd || after.HeldNanoUsd != funded.HeldNanoUsd ||
			after.AvailableNanoUsd != funded.AvailableNanoUsd {
			t.Fatalf("losing Redis moved Dana's wallet from %+v to %+v, %v", funded, after, err)
		}
		// The first admission rebuilds the projection with the call's hold in it, so this one does not fit beside it.
		hold, err := world.holdInference(ctx, device, credit-reserve+1)
		if err != nil || hold == nil || hold.Admitted || hold.Refusal == nil || hold.Refusal.Reason != computeledger.ComputeRefusalHeld {
			t.Fatalf("the rebuilt projection admitted credit the call holds: %+v, %v", hold, err)
		}
		if err := world.reportInference(ctx, call, true); err != nil {
			t.Fatalf("settle the call that was in flight: %v", err)
		}
		world.book(ctx, networkId, 1)
		world.book(ctx, networkId, 0)
		settled, err := client.Balance(ctx)
		if err != nil || settled == nil || settled.BalanceNanoUsd != credit-reserve || settled.AvailableNanoUsd != credit-reserve || settled.HeldNanoUsd != 0 {
			t.Fatalf("the call in flight did not settle once: %+v, %v", settled, err)
		}
		if qualification.chaos {
			// the second Redis goes too, with the call settled and the stop still standing
			redis.kill()
			startUserPay7Redis(ctx, t)
			requireUserPayStopped(ctx, t, computeservice.NewComputeChainStop(db), config, incident)
			if again, err := client.Balance(ctx); err != nil || again == nil || again.BalanceNanoUsd != settled.BalanceNanoUsd || again.HeldNanoUsd != 0 {
				t.Fatalf("losing the second Redis moved Dana's wallet from %+v to %+v, %v", settled, again, err)
			}
			qualification.faults++
		}
		keys, proof := clearUserPayIncident(ctx, t, stop, incident)
		if _, err := stop.Clear(ctx, keys, proof); err == nil {
			t.Fatal("an old approval was accepted after the stop cleared")
		}
		if hold, err := world.holdInference(ctx, device, computeLedgerCredit); err != nil || hold == nil || !hold.Admitted {
			t.Fatalf("a paid call after the clear: %+v, %v", hold, err)
		}
		closing.finish(ctx, t)
	})
	qualification.finish(t)
}

// A Redis process of this test's own.
type userPay7Redis struct {
	t   testing.TB
	cmd *exec.Cmd
}

// Starts an empty one-node Redis cluster on the test's port, as the ledger's client expects, and returns once it
// serves every slot.
func startUserPay7Redis(ctx context.Context, t testing.TB) *userPay7Redis {
	t.Helper()
	cmd := exec.CommandContext(ctx, userPay7RedisDir+"/ld.so", "--library-path", userPay7RedisDir+"/lib", userPay7RedisDir+"/redis-server",
		"--port", userPay7RedisPort, "--bind", "127.0.0.1", "--save", "", "--appendonly", "no",
		"--cluster-enabled", "yes", "--cluster-port", userPay7RedisBusPort, "--cluster-announce-ip", "127.0.0.1")
	cmd.Dir = t.TempDir()
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the ledger's Redis: %v", err)
	}
	self := &userPay7Redis{t: t, cmd: cmd}
	t.Cleanup(self.kill)
	ready := make(chan bool, 1)
	go func() {
		lines := bufio.NewScanner(output)
		accepting := false
		for lines.Scan() {
			if !accepting && strings.Contains(lines.Text(), "Ready to accept connections") {
				accepting = true
				ready <- true
			}
		}
		if !accepting {
			ready <- false
		}
	}()
	select {
	case accepting := <-ready:
		if !accepting {
			t.Fatal("the ledger's Redis ended before it accepted connections")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the ledger's Redis did not accept connections")
	case <-ctx.Done():
		t.Fatalf("wait for the ledger's Redis: %v", ctx.Err())
	}
	if answer, err := self.command(ctx, "CLUSTER ADDSLOTSRANGE 0 16383"); err != nil || answer != "+OK" {
		t.Fatalf("give the ledger's Redis every slot: %q, %v", answer, err)
	}
	userRecoveryWait(ctx, t, "the ledger's Redis to serve its slots", func() (bool, error) {
		answer, err := self.command(ctx, "CLUSTER INFO")
		return strings.Contains(answer, "cluster_state:ok"), err
	})
	return self
}

// Sends one inline command and answers its reply: a status line, or a bulk string's text.
func (self *userPay7Redis) command(ctx context.Context, line string) (string, error) {
	connection, err := (&net.Dialer{}).DialContext(ctx, "tcp4", "127.0.0.1:"+userPay7RedisPort)
	if err != nil {
		return "", err
	}
	defer connection.Close()
	if deadline, ok := ctx.Deadline(); ok {
		connection.SetDeadline(deadline)
	}
	if _, err := io.WriteString(connection, line+"\r\n"); err != nil {
		return "", err
	}
	reader := bufio.NewReader(connection)
	head, err := reader.ReadString('\n')
	if err != nil {
		return "", err
	}
	head = strings.TrimSpace(head)
	size, bulk := strings.CutPrefix(head, "$")
	if !bulk {
		return head, nil
	}
	count, err := strconv.Atoi(size)
	if err != nil || count < 0 {
		return "", fmt.Errorf("Redis answered %q", head)
	}
	text := make([]byte, count)
	_, err = io.ReadFull(reader, text)
	return string(text), err
}

// Ends the process as a crash would, with nothing written.
func (self *userPay7Redis) kill() {
	if self.cmd.ProcessState != nil {
		return
	}
	self.t.Helper()
	if err := self.cmd.Process.Kill(); err != nil {
		self.t.Errorf("kill the ledger's Redis: %v", err)
	}
	// the error is the kill's own signal
	_ = self.cmd.Wait()
}
