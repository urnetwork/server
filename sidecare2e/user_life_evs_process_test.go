//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// LIFE-6's one-block rollback on the private World: real EVS revisions trade the same origin and stores.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	life6EvsOlderServer = "73813f4a7a388d2d201b43da9fe9e8199d7748bf"
	life6EvsNewerServer = "381f172bd74d549a79f1cbb01074b3c58f4293ac"
)

// Replaces one stock EVS process at a time. Each completed process leaves its acknowledged versions readable.
func TestE2eUserLife6HostedEvsProcessRollback(t *testing.T) {
	olderPath, newerPath := os.Getenv("UR_LIFE6_EVS_OLDER_BINARY"), os.Getenv("UR_LIFE6_EVS_NEWER_BINARY")
	olderDigest, newerDigest := os.Getenv("UR_LIFE6_EVS_OLDER_SHA256"), os.Getenv("UR_LIFE6_EVS_NEWER_SHA256")
	if olderPath == "" && newerPath == "" && olderDigest == "" && newerDigest == "" {
		t.Skip("requires the two pinned stock EVS binaries and their SHA-256 digests")
	}
	requireLoopbackOnly(t, "the EVS process fixture")
	if olderDigest == newerDigest {
		t.Fatal("the EVS process fixture needs two different binaries")
	}
	closing := newLife6EvsClose(t)
	older := copyLife6EvsArtifact(t, olderPath, olderDigest, life6EvsOlderServer)
	newer := copyLife6EvsArtifact(t, newerPath, newerDigest, life6EvsNewerServer)
	e2eTestEnv().Run(t, func(t testing.TB) {
		useLife6OlderAuthFeatures(t)
		var clusters []*server.FileClusterConfig
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockGkm}
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.Net = sidecart3.DefaultSettings()
		settings.T3.Net.ObserveFileClusters = func(configs []*server.FileClusterConfig) { clusters = configs }
		closing.join(settings)
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()

		process := newLife6EvsProcessFixture(ctx, t, world, clusters)
		block, err := world.newBlock(WorldBlockEvs)
		if err != nil {
			t.Fatal(err)
		}
		world.blocks = append(world.blocks, block)

		var network *WorldNetwork
		var writerRepo, readerRepo *sidecar.EvsRepo
		var writer *sidecar.SidecarIdentity
		var acks []life6EvsAck
		bodies := []string{"acknowledged by older EVS\n", "acknowledged by newer EVS\n", "acknowledged after EVS rollback\n"}
		for index, artifact := range []life6EvsArtifact{older, newer, older} {
			if index > 0 {
				if err := world.Stop(WorldBlockEvs); err != nil {
					t.Fatalf("drain and reap EVS before phase %d: %v", index+1, err)
				}
			}
			startup := &life6EvsStartupLog{}
			block.run = func(ctx context.Context, listeners *worldBlockListeners) error {
				return process.run(ctx, artifact, listeners, startup)
			}
			if err := world.Start(WorldBlockEvs); err != nil {
				t.Logf("Stock EVS phase %d observed startup stages %v and quota over-limit responses %s.",
					index+1, startup.stages(), process.quotaStartup.summary())
				t.Fatalf("start pinned EVS revision %.12s in phase %d: %v", artifact.revision, index+1, err)
			}
			if block.RunCount() != index+1 || world.Block(WorldBlockGkm).RunCount() != 1 {
				t.Fatalf("phase %d did not replace exactly one EVS process", index+1)
			}
			if index == 0 {
				network, writerRepo, readerRepo, writer = openLife6EvsRepos(ctx, t, world)
			} else {
				readLife6EvsAcks(ctx, t, readerRepo, writer, acks)
			}
			const path = "rollout/acknowledged.txt"
			body := bodies[index]
			got, err := writeUserDay4ClockContent(ctx, writerRepo, path, []byte(body))
			if err != nil || got == nil || got.PushId == (sidecar.Id{}) || got.PathVersion == 0 || got.Version == 0 {
				t.Fatalf("ordinary signed write in phase %d: %v", index+1, err)
			}
			if index > 0 {
				prior := acks[index-1].result
				if got.PushId == prior.PushId || got.Version != prior.Version+1 || got.PathVersion <= prior.PathVersion {
					t.Fatalf("EVS phase %d did not acknowledge exactly the next signed ref commit", index+1)
				}
			}
			acks = append(acks, life6EvsAck{path: path, content: body, result: *got})
			readLife6EvsAcks(ctx, t, readerRepo, writer, acks)
			t.Logf("Stock EVS revision %.12s, phase %d, acknowledged ref version %d; an independent reader verified all %d writes.",
				artifact.revision, index+1, got.Version, len(acks))
		}
		versions := []*caseFileWrite{}
		for index, body := range bodies {
			versions = append(versions, &caseFileWrite{deviceName: "writer", byteCount: len(body)})
			lifePlant(world, "reader", fmt.Sprintf("the file of phase %d", index+1), body)
		}
		closing.expect(&caseNetwork{
			network: network.T3Network, client: network.Owner().Follower().Client(),
			deviceNames: map[sidecar.Id]string{writer.SidecarId: "writer", network.Clients[1].Sidecar().Identity().SidecarId: "reader"},
			files:       []*caseRepoFile{{repo: writerRepo, path: acks[0].path, versions: versions}},
			statements:  []string{"sidecar_admit by writer", "repo_create by writer", "repo_grant by writer"},
			uncounted:   life6EvsUncounted,
		})
		closing.finish(ctx, t)
		// The last successful child must drain cleanly too.
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatalf("drain and reap rolled-back EVS: %v", err)
		}
	})
}

type life6EvsAck struct {
	path    string
	content string
	result  sidecar.EvsWriteResult
}

// Opens the same repo from two distinct enrolled devices with their own verified keys.
func openLife6EvsRepos(ctx context.Context, t testing.TB, world *World) (network *WorldNetwork, writerRepo, readerRepo *sidecar.EvsRepo, writer *sidecar.SidecarIdentity) {
	t.Helper()
	network, err := world.AddNetwork(ctx, "life6-evs-rollout", 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatal(err)
	}
	for _, device := range network.Clients {
		if _, err := worldKeysAwaitGeneration(ctx, device, repoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("%s did not receive the signed repo generation: %v", device.Name, err)
		}
	}
	writer = network.Owner().Sidecar().Identity()
	reader := network.Clients[1].Sidecar().Identity()
	if writer == nil || reader == nil || writer.SidecarId == reader.SidecarId || writer.ClientId == reader.ClientId {
		t.Fatal("the stock EVS fixture needs independently enrolled writer and reader devices")
	}
	writerEvs, err := network.Owner().EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	readerEvs, err := network.Clients[1].EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	return network, writerEvs.Repo(repoId), readerEvs.Repo(repoId), writer
}

// Why the close has no count of what crossed such an evs.
const life6EvsUncounted = "evs is an older release's own process, which reports its usage to the world's quota and counts nothing in this one"

// The close of a case whose evs is a separate process, stopped and started under the world's devices.
func newLife6EvsClose(t *testing.T) *caseClose {
	t.Helper()
	closing := newCaseClose(t, "LIFE-6", nil)
	closing.leaveOut("the case stops evs under its devices, and both sides say so in their logs", sidecartest.CaseCheckSurprises)
	return closing
}

// Reopens every acknowledged version after a process change and verifies the current signed ref and entire history.
func readLife6EvsAcks(ctx context.Context, t testing.TB, reader *sidecar.EvsRepo, writer *sidecar.SidecarIdentity, acks []life6EvsAck) {
	t.Helper()
	latest := acks[len(acks)-1]
	during, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	refs, err := reader.ListRefs(during, nil)
	// both pinned releases place a repo in format 1 and move it to format 2 by its first versionless write, and this one's
	// file keeps its versions
	if err != nil || refs == nil || refs.Format != sidecar.EvsRepoFormat1 {
		t.Fatalf("the acknowledged repo did not stay in the pair's format 1: %+v, %v", refs, err)
	}
	args := &sidecar.EvsReadArgs{Path: latest.path, Fresh: true, MaxByteCount: 1024}
	var clear bytes.Buffer
	head, err := reader.ReadHead(during, args, &clear)
	if err != nil || head == nil || head.RefId == (sidecar.Id{}) || head.HeadVersion != latest.result.Version ||
		head.Version != latest.result.PathVersion || head.CommitVersion != latest.result.Version ||
		head.PushId != latest.result.PushId || head.ClientId != writer.ClientId || head.SignerSidecarId != writer.SidecarId ||
		clear.String() != latest.content {
		t.Fatalf("the peer did not verify the latest acknowledged ref and file: %v", err)
	}
	history, err := reader.History(during, args)
	if err != nil || history == nil || !history.Whole || history.BelowUnknown || history.RefId != head.RefId ||
		history.HeadVersion != head.HeadVersion || len(history.Versions) != len(acks) {
		t.Fatalf("the peer did not verify exactly %d retained versions: %v", len(acks), err)
	}
	for index, ack := range acks {
		version := history.Versions[len(acks)-1-index]
		if version == nil || version.Removed || version.Version != ack.result.PathVersion ||
			version.CommitVersion != ack.result.Version || version.PushId != ack.result.PushId ||
			version.SignerSidecarId != writer.SidecarId || version.ClientId != writer.ClientId {
			t.Fatalf("signed history version %d differs from its acknowledgement", index+1)
		}
		clear.Reset()
		file, err := reader.ReadVersion(during, &sidecar.EvsReadArgs{
			Path: ack.path, Version: ack.result.PathVersion, Fresh: true, MaxByteCount: 1024,
		}, &clear)
		if err != nil || file == nil || file.RefId != head.RefId || file.Version != ack.result.PathVersion ||
			file.CommitVersion != ack.result.Version || file.PushId != ack.result.PushId ||
			file.SignerSidecarId != writer.SidecarId || file.ClientId != writer.ClientId || clear.String() != ack.content {
			t.Fatalf("acknowledged version %d did not reopen with its signed contents: %v", index+1, err)
		}
	}
}

type life6EvsArtifact struct {
	path     string
	revision string
}

// Copies a release artifact into private scratch while checking its complete digest and stock executable metadata.
func copyLife6EvsArtifact(t *testing.T, path, digest, revision string) life6EvsArtifact {
	t.Helper()
	if !filepath.IsAbs(path) || len(digest) != 2*sha256.Size {
		t.Fatal("an EVS artifact requires an absolute path and a complete SHA-256 digest")
	}
	input, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	source, err := input.Stat()
	if err != nil || !source.Mode().IsRegular() || source.Mode().Perm()&0o100 == 0 {
		t.Fatal("the EVS artifact is not a regular executable")
	}
	destination := filepath.Join(t.TempDir(), "evs")
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o500)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(output, hash), input)
	if err := errors.Join(copyErr, output.Close()); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", hash.Sum(nil)); got != digest {
		t.Fatal("the EVS artifact differs from its verified build digest")
	}
	info, err := buildinfo.ReadFile(destination)
	if err != nil || info.Path != "github.com/urnetwork/server/cli/evs" {
		t.Fatal("the artifact is not the stock server/cli/evs executable")
	}
	metadata := map[string]string{}
	for _, setting := range info.Settings {
		metadata[setting.Key] = setting.Value
	}
	if metadata["vcs.revision"] != revision || metadata["vcs.modified"] != "false" {
		t.Fatalf("the stock EVS artifact does not identify clean Server revision %.12s", revision)
	}
	return life6EvsArtifact{path: destination, revision: revision}
}

// Runs the stock executable behind the world's prebound loopback listener and joins its graceful drain.
func (self *life6EvsProcessFixture) run(ctx context.Context, artifact life6EvsArtifact, listeners *worldBlockListeners, startup *life6EvsStartupLog) error {
	defer listeners.close()
	reservation, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	address := reservation.Addr().String()
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		reservation.Close()
		return err
	}
	target := &url.URL{Scheme: "http", Host: address}
	command := exec.Command(artifact.path, "-port", "80", "-api_url", self.quotaUrl, "-chrony_address", self.clockAddress)
	command.Dir = self.home
	command.Env = append(append([]string{}, self.env...), "WARP_PORTS=80:"+port)
	command.Stdout, command.Stderr = startup, startup
	// Bound the diagnostic pipes after process exit.
	command.WaitDelay = 2 * time.Second
	if err := reservation.Close(); err != nil {
		return err
	}
	if err := command.Start(); err != nil {
		return err
	}
	childDone := make(chan error, 1)
	go func() { childDone <- command.Wait() }()

	router := httputil.NewSingleHostReverseProxy(target)
	clientTransport := &http.Transport{DisableCompression: true}
	defer clientTransport.CloseIdleConnections()
	router.Transport = clientTransport
	router.FlushInterval = -1
	proxy := &http.Server{Handler: router, ReadHeaderTimeout: 5 * time.Second}
	proxyDone := make(chan error, 1)
	go func() { proxyDone <- proxy.Serve(listeners.status) }()
	select {
	case err := <-childDone:
		proxy.Close()
		<-proxyDone
		return fmt.Errorf("stock EVS exited before its stop: %v", err)
	case err := <-proxyDone:
		return errors.Join(err, stopLife6EvsProcess(command.Process, childDone))
	case <-ctx.Done():
		// a push stream stays open until EVS ends it, so EVS drains first, behind the proxy as behind production's lb
		stopErr := stopLife6EvsProcess(command.Process, childDone)
		drain, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		drainErr := proxy.Shutdown(drain)
		cancel()
		if drainErr != nil {
			proxy.Close()
		}
		<-proxyDone
		return errors.Join(stopErr, drainErr)
	}
}

func stopLife6EvsProcess(process *os.Process, childDone <-chan error) error {
	signalErr := process.Signal(syscall.SIGTERM)
	if errors.Is(signalErr, os.ErrProcessDone) {
		signalErr = nil
	}
	timer := time.NewTimer(75 * time.Second)
	defer timer.Stop()
	select {
	case err := <-childDone:
		return errors.Join(signalErr, err)
	case <-timer.C:
		killErr := process.Kill()
		waitErr := <-childDone
		return errors.Join(errors.New("stock EVS did not drain within 75 seconds"), killErr, waitErr)
	}
}
