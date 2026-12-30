package model

// The client side of the hot script calls, by their text (EVAL) and by their
// digest (EVALSHA): the work and the bytes a service sends per call. A
// synthetic node answers every call with one fixed reply. It is reached only
// through its dialer (net.Pipe), so it needs no Redis.

import (
	"bufio"
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
)

type scriptCostPeer struct {
	stateLock   sync.Mutex
	connections []net.Conn
	workers     sync.WaitGroup
	// the bytes of the commands read
	commandBytes atomic.Int64
}

func newScriptCostPeer(t testing.TB) *scriptCostPeer {
	p := &scriptCostPeer{}
	t.Cleanup(func() {
		func() {
			p.stateLock.Lock()
			defer p.stateLock.Unlock()
			for _, c := range p.connections {
				c.Close()
			}
		}()
		p.workers.Wait()
	})
	return p
}

func (p *scriptCostPeer) dial(context.Context, string, string) (net.Conn, error) {
	peer, client := net.Pipe()
	func() {
		p.stateLock.Lock()
		defer p.stateLock.Unlock()
		p.connections = append(p.connections, peer, client)
	}()
	p.workers.Add(1)
	go func() {
		defer p.workers.Done()
		defer peer.Close()
		r := bufio.NewReader(peer)
		for {
			line, err := r.ReadString('\n')
			if err != nil || !strings.HasPrefix(line, "*") {
				return
			}
			read := int64(len(line))
			n, err := strconv.Atoi(strings.TrimSpace(line[1:]))
			if err != nil || n < 1 || n > 64 {
				return
			}
			var command string
			for i := range n {
				head, err := r.ReadString('\n')
				if err != nil || !strings.HasPrefix(head, "$") {
					return
				}
				length, err := strconv.Atoi(strings.TrimSpace(head[1:]))
				if err != nil || length < 0 || length > 65536 {
					return
				}
				buf := make([]byte, length+2)
				if _, err := io.ReadFull(r, buf); err != nil {
					return
				}
				read += int64(len(head) + len(buf))
				if i == 0 {
					command = strings.ToLower(string(buf[:length]))
				}
			}
			p.commandBytes.Add(read)
			reply := "+OK\r\n"
			switch command {
			case "hello":
				reply = "*0\r\n"
			case "eval", "evalsha":
				reply = ":1\r\n"
			}
			if _, err := io.WriteString(peer, reply); err != nil {
				return
			}
		}
	}()
	return client, nil
}

// Asserts nothing but that each call is answered; logs the cost of each.
func TestRedisScriptClientCost(t *testing.T) {
	if testing.Short() {
		t.Skip("a measurement")
	}
	peer := newScriptCostPeer(t)
	client := redis.NewClient(&redis.Options{Addr: "192.0.2.1:6379", Protocol: 2, DisableIdentity: true, MaxRetries: -1,
		ReadTimeout: time.Second, WriteTimeout: time.Second, PoolTimeout: time.Second, DialTimeout: time.Second, PoolSize: 4, Dialer: peer.dial})
	defer client.Close()
	ctx := context.Background()
	source, destination, contract, balance := server.NewId(), server.NewId(), server.NewId(), server.NewId()
	holeKeys := contractHoleKeys(source, destination)
	type scriptCall struct {
		name   string
		script *server.RedisScript
		text   string
		keys   []string
		args   []any
	}
	for _, call := range []scriptCall{
		{name: "contract_hole_read", script: contractHoleReadRedisScript, text: contractHoleReadScript, keys: holeKeys[:2],
			args: []any{contractHoleMemberLimit, contractHoleMaximumTtl.Milliseconds()}},
		{name: "contract_hole_event", script: contractHoleEventRedisScript, text: contractHoleEventScript, keys: holeKeys,
			args: []any{"create", contract.String(), ContractHoleTtl.Milliseconds(), contractHoleMemberLimit, "+inf", contractHoleReplayTtl.Milliseconds()}},
		{name: "contract_reservation", script: redisContractReservationRedisScript, text: redisContractReservationScript, keys: redisContractReservationKeys(balance),
			args: []any{"reserve", contract.String(), "1024", "1024", redisContractReservationLease.Milliseconds()}},
	} {
		for _, digest := range []bool{false, true} {
			run := func() error {
				if digest {
					return client.EvalSha(ctx, call.script.Hash(), call.keys, call.args...).Err()
				}
				return client.Eval(ctx, call.text, call.keys, call.args...).Err()
			}
			if err := run(); err != nil {
				t.Fatalf("%s: %v", call.name, err)
			}
			bytesBefore := peer.commandBytes.Load()
			var calls atomic.Int64
			result := testing.Benchmark(func(b *testing.B) {
				b.ReportAllocs()
				for range b.N {
					run()
					calls.Add(1)
				}
			})
			t.Logf("%s digest=%t: %d ns/op %d allocs/op %d B/op, %d command bytes/call", call.name, digest, result.NsPerOp(),
				result.AllocsPerOp(), result.AllocedBytesPerOp(), (peer.commandBytes.Load()-bytesBefore)/max(1, calls.Load()))
		}
	}
}
