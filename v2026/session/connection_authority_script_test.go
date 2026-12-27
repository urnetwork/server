package session

// The connection authority's scripts go by their digest (EVALSHA), and their
// text only to a node that does not hold them yet (server.RedisScript). The
// client here reaches a synthetic node through a hook and never dials; the
// scripts' effects on a real node are connection_authority_test.go's.

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
)

// A refusal in Redis's own error type, as a node answers.
type connectionAuthorityTestRedisError string

func (self connectionAuthorityTestRedisError) Error() string { return string(self) }
func (self connectionAuthorityTestRedisError) RedisError()   {}

// One command the node got: its name and its arguments, as sent.
type connectionAuthorityTestCommand struct {
	name      string
	arguments []string
}

// The bytes of the command's arguments, its name included: what a call puts
// on the wire, less the protocol's framing.
func (self connectionAuthorityTestCommand) byteCount() int {
	byteCount := len(self.name)
	for _, argument := range self.arguments {
		byteCount += len(argument)
	}
	return byteCount
}

// A node with a script cache. EVAL runs the script and stores it; EVALSHA of
// a script not stored answers NOSCRIPT and runs nothing. Every script answers
// 1, the read script an empty authority.
type connectionAuthorityTestNode struct {
	stateLock sync.Mutex
	scripts   map[string]bool
	commands  []connectionAuthorityTestCommand
}

// A client of a new node with an empty script cache.
func newConnectionAuthorityTestClient(t testing.TB) (*redis.Client, *connectionAuthorityTestNode) {
	t.Helper()
	node := &connectionAuthorityTestNode{scripts: map[string]bool{}}
	client := redis.NewClient(&redis.Options{
		Addr: "redis.example:6379",
		Dialer: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("the test node is reached through its hook only")
		},
	})
	client.AddHook(node)
	t.Cleanup(func() { _ = client.Close() })
	return client, node
}

func (self *connectionAuthorityTestNode) DialHook(next redis.DialHook) redis.DialHook {
	return next
}

func (self *connectionAuthorityTestNode) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		return errors.New("the connection authority sends no pipelines")
	}
}

func (self *connectionAuthorityTestNode) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		command := connectionAuthorityTestCommand{name: strings.ToLower(fmt.Sprint(cmd.Args()[0]))}
		for _, argument := range cmd.Args()[1:] {
			command.arguments = append(command.arguments, fmt.Sprint(argument))
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.commands = append(self.commands, command)
		hash := ""
		switch command.name {
		case "eval":
			digest := sha1.Sum([]byte(command.arguments[0]))
			hash = hex.EncodeToString(digest[:])
			self.scripts[hash] = true
		case "evalsha":
			hash = command.arguments[0]
			if !self.scripts[hash] {
				err := connectionAuthorityTestRedisError("NOSCRIPT No matching script. Please use EVAL.")
				cmd.SetErr(err)
				return err
			}
		default:
			err := fmt.Errorf("unexpected command %s", command.name)
			cmd.SetErr(err)
			return err
		}
		if hash == connectionAuthorityReadScript.Hash() {
			cmd.(*redis.Cmd).SetVal("")
		} else {
			cmd.(*redis.Cmd).SetVal(int64(1))
		}
		return nil
	}
}

// The commands since the last take.
func (self *connectionAuthorityTestNode) takeCommands() []connectionAuthorityTestCommand {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	commands := self.commands
	self.commands = nil
	return commands
}

// The three calls of an authority's life: its publication, a read of it, and
// its retirement, each through r.
type connectionAuthorityTestCall struct {
	description string
	hash        string
	call        func(ctx context.Context, r redis.Scripter) error
}

func connectionAuthorityTestCalls() []connectionAuthorityTestCall {
	clientId := server.NewId()
	generation := server.NewId()
	now := time.UnixMilli(1_800_000_000_000)
	value := ConnectionAuthority{ClientId: clientId, Generation: generation, NetworkId: server.NewId(), LeaseVersion: 1, Deadline: now.Add(AuthorizationLeaseDuration).UnixMilli()}
	encoded := []byte(fmt.Sprintf(`{"client_id":"%s","generation":"%s"}`, clientId, generation))
	return []connectionAuthorityTestCall{
		{
			description: "publish",
			hash:        connectionAuthorityPublishScript.Hash(),
			call: func(ctx context.Context, r redis.Scripter) error {
				return publishConnectionAuthority(ctx, r, value, encoded, now)
			},
		},
		{
			description: "read",
			hash:        connectionAuthorityReadScript.Hash(),
			call: func(ctx context.Context, r redis.Scripter) error {
				raw, err := readConnectionAuthority(ctx, r, clientId, &generation, now)
				if err == nil && raw != "" {
					err = fmt.Errorf("read %q from a node holding nothing", raw)
				}
				return err
			},
		},
		{
			description: "retire",
			hash:        connectionAuthorityRetireScript.Hash(),
			call: func(ctx context.Context, r redis.Scripter) error {
				return retireConnectionAuthority(ctx, r, clientId, generation, now)
			},
		},
	}
}

// On a node that holds the scripts, each call is one EVALSHA with its
// script's digest, and the script's text is not sent: the publication sends
// fewer bytes than its script's text alone. Before, every call sent EVAL with
// the whole text, about 600 bytes for the publication, which the node read and
// hashed every time.
func TestConnectionAuthorityScriptsSendTheirDigest(t *testing.T) {
	ctx := context.Background()
	client, node := newConnectionAuthorityTestClient(t)
	calls := connectionAuthorityTestCalls()
	// the node gains the scripts, the publication's text among them
	publicationText := ""
	for _, c := range calls {
		if err := c.call(ctx, client); err != nil {
			t.Fatalf("%s: %v", c.description, err)
		}
		for _, command := range node.takeCommands() {
			if command.name == "eval" && c.hash == connectionAuthorityPublishScript.Hash() {
				publicationText = command.arguments[0]
			}
		}
	}
	for _, c := range calls {
		if err := c.call(ctx, client); err != nil {
			t.Fatalf("%s: %v", c.description, err)
		}
		commands := node.takeCommands()
		if len(commands) != 1 || commands[0].name != "evalsha" || commands[0].arguments[0] != c.hash {
			t.Fatalf("%s sent %+v, want one EVALSHA of %s", c.description, commands, c.hash)
		}
		for _, argument := range commands[0].arguments {
			if strings.Contains(argument, "redis.call") {
				t.Fatalf("%s sent the script's text", c.description)
			}
		}
	}
	if err := calls[0].call(ctx, client); err != nil {
		t.Fatal(err)
	}
	publication := node.takeCommands()[0]
	if len(publicationText) <= publication.byteCount() {
		t.Fatalf("the publication sent %d bytes, its script's text alone is %d", publication.byteCount(), len(publicationText))
	}
}

// A node that does not hold a script yet answers NOSCRIPT and runs nothing;
// the call is sent once more as EVAL with the text, with the same keys and
// values, and the node holds the script for the next call.
func TestConnectionAuthorityScriptsSendTheTextOnceToANewNode(t *testing.T) {
	ctx := context.Background()
	client, node := newConnectionAuthorityTestClient(t)
	for _, c := range connectionAuthorityTestCalls() {
		if err := c.call(ctx, client); err != nil {
			t.Fatalf("%s: %v", c.description, err)
		}
		commands := node.takeCommands()
		if len(commands) != 2 || commands[0].name != "evalsha" || commands[1].name != "eval" {
			t.Fatalf("%s on a new node sent %+v, want EVALSHA then EVAL", c.description, commands)
		}
		if digest := sha1.Sum([]byte(commands[1].arguments[0])); hex.EncodeToString(digest[:]) != c.hash {
			t.Fatalf("%s sent a text whose digest is not the script's", c.description)
		}
		if strings.Join(commands[0].arguments[1:], " ") != strings.Join(commands[1].arguments[1:], " ") {
			t.Fatalf("%s sent other keys or values as text: %v, then %v", c.description, commands[0].arguments[1:], commands[1].arguments[1:])
		}
		if err := c.call(ctx, client); err != nil {
			t.Fatalf("%s: %v", c.description, err)
		}
		if commands := node.takeCommands(); len(commands) != 1 || commands[0].name != "evalsha" {
			t.Fatalf("%s after the node gained the script sent %+v, want one EVALSHA", c.description, commands)
		}
	}
}

// The bytes a publication sends to a node that holds its script, as a lease
// renews every authority.
func BenchmarkConnectionAuthorityPublish(b *testing.B) {
	ctx := context.Background()
	client, node := newConnectionAuthorityTestClient(b)
	publish := connectionAuthorityTestCalls()[0]
	if err := publish.call(ctx, client); err != nil {
		b.Fatal(err)
	}
	node.takeCommands()
	byteCount := 0
	b.ReportAllocs()
	for b.Loop() {
		if err := publish.call(ctx, client); err != nil {
			b.Fatal(err)
		}
		for _, command := range node.takeCommands() {
			byteCount += command.byteCount()
		}
	}
	b.ReportMetric(float64(byteCount)/float64(b.N), "sent-bytes/op")
}
