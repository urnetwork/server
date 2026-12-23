// A disposable three-master Redis cluster for one test, so that a test of slot
// moves and of reads across shards runs wherever Docker does.
//
// The nodes run in one container of the local environment's Redis image. The
// test process holds each node's client port open on 127.0.0.1 and forwards it
// to the container: the process guard of a local test admits a loopback
// endpoint only while the test itself listens there
// (test_env_dial_guard.go), and a held port can't be lost to another process
// between choosing it and using it. In the container each node listens on the
// same number, so the address the cluster names is right on both sides, for a
// client's redirect and for a node's MIGRATE alike.
package server

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The local environment's Redis image (local/docker-compose.yml).
const testRedisClusterImage = "redis:8-alpine"

// Bounds the cluster's start and each docker command of it.
const testRedisClusterStartTimeout = time.Minute

// Starts one master a port argument, joins them, prints "ready" once every
// node reports the cluster ok, and ends with its stdin, which the test process
// holds: a test that is killed leaves no container behind.
const testRedisClusterScript = `
set -e
bus=17000
for port in "$@"; do
  bus=$((bus + 1))
  redis-server --port "$port" --protected-mode no --cluster-enabled yes \
    --cluster-port "$bus" --cluster-config-file "/tmp/nodes-$port.conf" \
    --cluster-announce-ip 127.0.0.1 --save "" --appendonly no --dir /tmp \
    --logfile "/tmp/redis-$port.log" --daemonize yes >/dev/null
done
nodes=
for port in "$@"; do
  until [ "$(redis-cli -p "$port" ping 2>/dev/null)" = PONG ]; do sleep 0.1; done
  nodes="$nodes 127.0.0.1:$port"
done
redis-cli --cluster create $nodes --cluster-yes >&2
for port in "$@"; do
  until redis-cli -p "$port" cluster info | grep -q '^cluster_state:ok'; do sleep 0.1; done
done
echo ready
exec cat >/dev/null
`

// The loopback host:port of one master of an empty cluster that is this test's
// alone and ends with it, or of the one WARP_TEST_REDIS_CLUSTER names. A
// machine without a running Docker skips the test. With one, a cluster that
// does not start fails it, a missing image included, which is never pulled.
func Testing_RedisCluster(t testing.TB) string {
	t.Helper()
	if authority := os.Getenv("WARP_TEST_REDIS_CLUSTER"); authority != "" {
		return authority
	}
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Skip("docker is not installed: the disposable Redis cluster needs a container runtime")
	}
	ctx, cancel := context.WithTimeout(context.Background(), testRedisClusterStartTimeout)
	defer cancel()
	if output, err := exec.CommandContext(ctx, docker, "info", "--format", "{{.ServerVersion}}").CombinedOutput(); err != nil {
		t.Skipf("the docker daemon is unreachable: %v %s", err, bytes.TrimSpace(output))
	}
	if output, err := exec.CommandContext(ctx, docker, "image", "inspect", "--format", "{{.Id}}", testRedisClusterImage).CombinedOutput(); err != nil {
		t.Fatalf("the image %s of the disposable Redis cluster is not on this machine; run `docker pull %s` once: %v %s",
			testRedisClusterImage, testRedisClusterImage, err, bytes.TrimSpace(output))
	}

	name := "urnetwork-test-redis-cluster-" + strings.ReplaceAll(NewId().String(), "-", "")
	args := []string{
		"run", "--rm", "--interactive", "--pull=never", "--name", name,
		"--memory", "256m", "--cpus", "1", "--pids-limit", "128",
	}
	listeners := []net.Listener{}
	ports := []string{}
	for range 3 {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { listener.Close() })
		Testing_AdmitTestEnvLoopbackListener(t, listener)
		port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
		listeners = append(listeners, listener)
		ports = append(ports, port)
		args = append(args, "--publish", "127.0.0.1::"+port)
	}
	args = append(args, testRedisClusterImage, "sh", "-c", testRedisClusterScript, "sh")
	args = append(args, ports...)

	command := exec.Command(docker, args...)
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		t.Fatalf("docker run %s: %v", testRedisClusterImage, err)
	}
	// ends the container and returns what it wrote to stderr
	stop := sync.OnceValue(func() string {
		stdin.Close()
		stopCtx, stopCancel := context.WithTimeout(context.Background(), testRedisClusterStartTimeout)
		defer stopCancel()
		// a container that is gone already is no error here
		exec.CommandContext(stopCtx, docker, "rm", "--force", "--volumes", name).Run()
		command.Wait()
		return stderr.String()
	})
	t.Cleanup(func() { stop() })

	ready := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		ready <- strings.TrimSpace(line)
	}()
	select {
	case line := <-ready:
		if line != "ready" {
			t.Fatalf("the disposable Redis cluster ended before it was ready: %q %s", line, stop())
		}
	case <-ctx.Done():
		t.Fatalf("the disposable Redis cluster was not ready in %s: %s", testRedisClusterStartTimeout, stop())
	}

	for i, listener := range listeners {
		output, err := exec.CommandContext(ctx, docker, "port", name, ports[i]+"/tcp").Output()
		if err != nil {
			t.Fatalf("docker port: %v", err)
		}
		published := strings.TrimSpace(strings.Split(string(output), "\n")[0])
		host, port, err := net.SplitHostPort(published)
		if err != nil || host != "127.0.0.1" {
			t.Fatalf("the cluster's port %q is not on loopback", published)
		}
		if portNumber, err := strconv.ParseUint(port, 10, 16); err != nil || testEnvLoopbackTunnelPort(uint16(portNumber)) {
			t.Fatalf("the cluster's port %q is a production data tunnel port", published)
		}
		testRedisClusterForward(t, listener, published)
	}
	return listeners[0].Addr().String()
}

// Forwards each connection to listener, for the rest of the test, to target:
// the port Docker published for the test's own container, which is no endpoint
// the process guard knows.
func testRedisClusterForward(t testing.TB, listener net.Listener, target string) {
	ctx, cancel := context.WithCancel(context.Background())
	var forwards sync.WaitGroup
	forward := func(client net.Conn) {
		defer client.Close()
		node, err := (&net.Dialer{}).DialContext(ctx, "tcp", target)
		if err != nil {
			return
		}
		defer node.Close()
		stopClose := context.AfterFunc(ctx, func() {
			client.Close()
			node.Close()
		})
		defer stopClose()
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			io.Copy(node, client)
			node.Close()
		}()
		io.Copy(client, node)
		client.Close()
		<-returned
	}
	forwards.Add(1)
	go func() {
		defer forwards.Done()
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			forwards.Add(1)
			go func() {
				defer forwards.Done()
				forward(client)
			}()
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		cancel()
		forwards.Wait()
	})
}
