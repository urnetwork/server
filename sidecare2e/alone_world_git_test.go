//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_git_test.go -- a git host outside URnetwork, where a person has repositories and an SSH key: a real SSH
// handshake before the system git's own upload-pack and receive-pack. It takes a public key and nothing else, so an app that
// sends a password or a token gets nowhere, and it notes what each client did. Its control addresses are the host's own web
// page (a repository made there, a public key pasted there, the fingerprint it shows) and what a person sees there after.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"
)

const aloneGitHost = "git.journeys.dev"

// The host's second port (sdk cgo/alone/git_test.go names it too).
const aloneGitCarriedPort = "2222"

var aloneGitPath = regexp.MustCompile(`^[a-z0-9]+/[a-z0-9]+$`)

type aloneGit struct {
	root    string
	hostKey ssh.Signer
	workers sync.WaitGroup

	stateLock sync.Mutex
	// each public key's fingerprint, with the repositories it opens
	paths map[string][]string
	// what each client did, in order: "key <fingerprint>", "exec <command>", and the name of anything else it asked for
	events []string
}

func newAloneGit(t testing.TB) *aloneGit {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("the git host needs the system's git: %v", err)
	}
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostKey, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	self := &aloneGit{root: t.TempDir(), hostKey: hostKey, paths: map[string][]string{}}
	connsLock, conns, listeners := sync.Mutex{}, []net.Conn{}, []net.Listener{}
	// 22 is a device's own connection's alone; every way out carries the other, so a cloud computer gets there too
	for _, port := range []string{"22", aloneGitCarriedPort} {
		listener, err := net.Listen("tcp4", net.JoinHostPort(aloneServicesAddress, port))
		if err != nil {
			t.Fatalf("the container gives no port %s: %v", port, err)
		}
		listeners = append(listeners, listener)
	}
	for _, listener := range listeners {
		self.workers.Add(1)
		go func() {
			defer self.workers.Done()
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				connsLock.Lock()
				conns = append(conns, conn)
				connsLock.Unlock()
				self.workers.Add(1)
				go func() {
					defer self.workers.Done()
					defer conn.Close()
					self.serve(conn)
				}()
			}
		}()
	}
	t.Cleanup(func() {
		for _, listener := range listeners {
			listener.Close()
		}
		connsLock.Lock()
		for _, conn := range conns {
			conn.Close()
		}
		connsLock.Unlock()
		self.workers.Wait()
	})
	return self
}

func (self *aloneGit) note(event string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.events = append(self.events, event)
}

func (self *aloneGit) serve(netConn net.Conn) {
	// a host takes no SHA-1 signature
	config := &ssh.ServerConfig{PublicKeyAuthAlgorithms: []string{ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521, ssh.KeyAlgoRSASHA512},
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			fingerprint := ssh.FingerprintSHA256(key)
			self.stateLock.Lock()
			paths, held := self.paths[fingerprint]
			self.stateLock.Unlock()
			if !held {
				self.note("unknown key " + fingerprint)
				return nil, errors.New("not a key of this host")
			}
			self.note("key " + fingerprint)
			return &ssh.Permissions{Extensions: map[string]string{"paths": strings.Join(paths, "\n")}}, nil
		},
		AuthLogCallback: func(_ ssh.ConnMetadata, method string, _ error) {
			if method != "none" && method != "publickey" {
				self.note("tried " + method)
			}
		}}
	config.AddHostKey(self.hostKey)
	conn, channels, requests, err := ssh.NewServerConn(netConn, config)
	if err != nil {
		return
	}
	defer conn.Close()
	go func() {
		for request := range requests {
			self.note("asked " + request.Type)
			if request.WantReply {
				request.Reply(false, nil)
			}
		}
	}()
	sessions := sync.WaitGroup{}
	defer sessions.Wait()
	for opened := range channels {
		if opened.ChannelType() != "session" {
			self.note("opened " + opened.ChannelType())
			opened.Reject(ssh.UnknownChannelType, "")
			continue
		}
		channel, channelRequests, err := opened.Accept()
		if err != nil {
			return
		}
		sessions.Add(1)
		go func() {
			defer sessions.Done()
			defer channel.Close()
			self.session(channel, channelRequests, strings.Split(conn.Permissions.Extensions["paths"], "\n"))
		}()
	}
}

func (self *aloneGit) session(channel ssh.Channel, requests <-chan *ssh.Request, paths []string) {
	environment := []string{}
	for request := range requests {
		if variable := (struct{ Name, Value string }{}); request.Type == "env" && ssh.Unmarshal(request.Payload, &variable) == nil &&
			variable.Name == "GIT_PROTOCOL" && variable.Value == "version=2" {
			environment = append(environment, "GIT_PROTOCOL=version=2")
			continue
		}
		if request.Type != "exec" {
			self.note("asked " + request.Type)
			request.Reply(false, nil)
			continue
		}
		payload := &struct{ Command string }{}
		if err := ssh.Unmarshal(request.Payload, payload); err != nil {
			return
		}
		self.note("exec " + payload.Command)
		program, quoted, _ := strings.Cut(payload.Command, " ")
		path := strings.TrimSuffix(strings.TrimPrefix(strings.Trim(quoted, "'"), "/"), ".git")
		request.Reply(true, nil)
		exit := func(status uint32) {
			channel.CloseWrite()
			channel.SendRequest("exit-status", false, ssh.Marshal(&struct{ Status uint32 }{Status: status}))
		}
		if !slices.Contains(paths, path) || program != "git-upload-pack" && program != "git-receive-pack" {
			io.WriteString(channel.Stderr(), "no such repository")
			exit(1)
			return
		}
		command := self.git(context.Background(), strings.TrimPrefix(program, "git-"), filepath.Join(self.root, path))
		command.Env = append(command.Env, environment...)
		command.Stdout, command.Stderr = channel, channel.Stderr()
		stdin, err := command.StdinPipe()
		if err != nil || command.Start() != nil {
			exit(1)
			return
		}
		go func() {
			io.Copy(stdin, channel)
			stdin.Close()
		}()
		if err := command.Wait(); err != nil {
			exit(1)
			return
		}
		exit(0)
		return
	}
}

func (self *aloneGit) git(ctx context.Context, args ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, "git", args...)
	command.Env = []string{"HOME=" + self.root, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "LC_ALL=C", "PATH=" + os.Getenv("PATH"),
		"GIT_AUTHOR_NAME=Robin", "GIT_AUTHOR_EMAIL=robin@journeys.dev", "GIT_COMMITTER_NAME=Robin", "GIT_COMMITTER_EMAIL=robin@journeys.dev"}
	return command
}

// A repository at path with one commit of a colleague's: README.md that says text.
func (self *aloneGit) make(ctx context.Context, path string, text string) error {
	if !aloneGitPath.MatchString(path) {
		return fmt.Errorf("no repository's name: %q", path)
	}
	bare := filepath.Join(self.root, path)
	work, err := os.MkdirTemp(self.root, "work")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte(text+"\n"), 0o600); err != nil {
		return err
	}
	for _, args := range [][]string{{"init", "-q", "--bare", "--initial-branch=main", bare}, {"init", "-q", "--initial-branch=main", work}, {"-C", work, "add", "README.md"},
		{"-C", work, "commit", "-q", "-m", "The first line"}, {"-C", work, "push", "-q", bare, "main"}} {
		if said, err := self.git(ctx, args...).CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %w: %s", args[0], err, said)
		}
	}
	return nil
}

// An SSH key that the person has had for years, sealed with passphrase where it isn't "".
type aloneGitKey struct {
	Private     []byte `json:"private"`
	Public      string `json:"public"`
	Fingerprint string `json:"fingerprint"`
}

func newAloneGitKey(passphrase string) (*aloneGitKey, error) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(private, "dana@laptop")
	if passphrase != "" {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(private, "dana@laptop", []byte(passphrase))
	}
	if err != nil {
		return nil, err
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		return nil, err
	}
	return &aloneGitKey{Private: pem.EncodeToMemory(block), Public: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))), Fingerprint: ssh.FingerprintSHA256(key)}, nil
}

func (self *aloneGit) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	of("/git/repository", func(ctx context.Context, value func(name string) string) (string, error) {
		return aloneGitHost, self.make(ctx, value("path"), value("text"))
	})
	of("/git/own-key", func(ctx context.Context, value func(name string) string) (string, error) {
		key, err := newAloneGitKey(value("passphrase"))
		if err != nil {
			return "", err
		}
		encoded, err := json.Marshal(key)
		return string(encoded), err
	})
	of("/git/allow", func(ctx context.Context, value func(name string) string) (string, error) {
		key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(value("public")))
		if err != nil {
			return "", err
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		fingerprint := ssh.FingerprintSHA256(key)
		self.paths[fingerprint] = append(self.paths[fingerprint], value("path"))
		return fingerprint, nil
	})
	of("/git/fingerprint", func(ctx context.Context, value func(name string) string) (string, error) {
		return ssh.FingerprintSHA256(self.hostKey.PublicKey()), nil
	})
	of("/git/show", func(ctx context.Context, value func(name string) string) (string, error) {
		if !aloneGitPath.MatchString(value("path")) {
			return "", errors.New("no such repository")
		}
		log, err := self.git(ctx, "-C", filepath.Join(self.root, value("path")), "log", "--format=%an <%ae>|%s", "main", "--").Output()
		return string(log), err
	})
	of("/git/heard", func(ctx context.Context, value func(name string) string) (string, error) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		encoded, err := json.Marshal(self.events)
		return string(encoded), err
	})
}
