//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What IMP-11 to IMP-14 add to the world of user_import_room_world_test.go: a setup that reaches the hosts its review
// allowed, the source an update compares with, a room's next incarnation and the end of its snapshot; and beside the
// rooms, upstream's next commits and the featured list of each test release.
package sidecare2e

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Runs a featured skill's reviewed steps, none in the fixtures here, and never its repository's own script.
func (self *userImportRoomGuest) SetupFeatured(ctx context.Context, request *sidecar.ProgramImportSetup, tools []sidecar.ProgramFeaturedTool) ([]sidecar.ProgramSha256, error) {
	if len(tools) != 0 || request.Script != "" {
		return nil, errUserImportRoomUnbuilt
	}
	return nil, self.Setup(ctx, request)
}

// Opens a room's one way out: a proxy on its loopback that dials through the room's own exits. During a setup it asks the
// approved network for each name and each address, as the enclave daemon's resolver and connection gate do; with no
// network it is an installed import's, which has the network's default internet. Answers the program's environment.
func (self *userImportRoomGuest) openProxy(ctx context.Context, network *sidecar.ProgramImportNetwork) (map[string]string, func(), error) {
	resolve, permit := self.PublicAddresses, func(string, netip.AddrPort, uint64) bool { return true }
	if network != nil {
		resolve = network.Resolve
		permit = func(host string, target netip.AddrPort, count uint64) bool {
			return network.Permit(host, "tcp", target, count)
		}
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	var tunnels sync.WaitGroup
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, port, err := net.SplitHostPort(r.Host)
		if r.Method != http.MethodConnect || err != nil || port != "443" {
			http.Error(w, "a room reaches HTTPS alone", http.StatusForbidden)
			return
		}
		addrs, err := resolve(r.Context(), host)
		if err != nil || len(addrs) == 0 || !permit(host, netip.AddrPortFrom(addrs[0], 443), 0) {
			http.Error(w, "the review allowed no such host", http.StatusForbidden)
			return
		}
		target, err := self.Tunnel(ctx, host, addrs[:1])
		if err != nil {
			http.Error(w, "the host did not answer", http.StatusBadGateway)
			return
		}
		defer target.Close()
		client, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		tunnels.Add(1)
		defer tunnels.Done()
		defer client.Close()
		if _, err := io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
			return
		}
		go func() {
			io.Copy(target, buffered)
			target.Close()
		}()
		count, _ := io.Copy(client, target)
		permit(host, netip.AddrPortFrom(addrs[0], 443), uint64(count))
	})}
	served := make(chan struct{})
	go func() {
		defer close(served)
		server.Serve(listener)
	}()
	address := "http://" + listener.Addr().String()
	return map[string]string{"HTTPS_PROXY": address, "https_proxy": address, "CURL_CA_BUNDLE": os.Getenv("SSL_CERT_FILE")}, func() {
		server.Close()
		<-served
		tunnels.Wait()
	}, nil
}

// The installed pack of a room, for the comparison an update shows.
func (self *userImportRoomWorld) ImportArchive(ctx context.Context, target sidecar.EnclaveLifecycleTarget, _ sidecar.Id, snapshot sidecar.ProgramSha256, limit int64) ([]byte, error) {
	room := self.roomAt(target)
	if room == nil {
		return nil, errors.New("the import has no room")
	}
	files := computetest.FakePackFiles{}
	err := func() error {
		room.stateLock.Lock()
		defer room.stateLock.Unlock()
		if room.archive == nil || room.snapshot != snapshot || room.pack == nil {
			return errors.New("the room keeps no such snapshot")
		}
		for name, data := range room.pack.Pack {
			files[name] = computetest.FakePackFile{Data: data, Executable: slices.Contains(room.pack.Executable, name)}
		}
		return nil
	}()
	if err != nil {
		return nil, err
	}
	archive, err := files.TarGz("")
	if err == nil && limit < int64(len(archive)) {
		err = fmt.Errorf("the pack is %d bytes", len(archive))
	}
	return archive, errors.Join(err, ctx.Err())
}

// Drops an import's snapshot, once its enclave has ended.
func (self *userImportRoomWorld) EraseImport(ctx context.Context, target sidecar.EnclaveLifecycleTarget, snapshot sidecar.ProgramSha256) error {
	room := self.roomAt(target)
	if room == nil {
		return errors.New("the import has no room")
	}
	if room.room.state() != "deleted" {
		return errors.New("the import's room still runs")
	}
	room.stateLock.Lock()
	defer room.stateLock.Unlock()
	if room.snapshot != snapshot {
		return errors.New("the room keeps no such snapshot")
	}
	room.archive = nil
	return ctx.Err()
}

// Puts a snapshot's files in an import's next room and starts its harness there, with no setup.
func (self *userImportRoomWorld) RestoreImport(ctx context.Context, target sidecar.EnclaveLifecycleTarget, snapshot sidecar.ProgramSha256) (sidecar.ProgramSha256, error) {
	next := self.roomAt(target)
	prior := self.roomKeeping(target.EnclaveId, snapshot)
	if next == nil || prior == nil {
		return sidecar.ProgramSha256{}, errors.New("no room keeps this snapshot")
	}
	if err := next.await(ctx); err != nil {
		return sidecar.ProgramSha256{}, err
	}
	func() {
		prior.stateLock.Lock()
		defer prior.stateLock.Unlock()
		next.stateLock.Lock()
		defer next.stateLock.Unlock()
		next.claim, next.target = prior.claim, target
		next.install, next.trust, next.pack = prior.install, prior.trust, prior.pack
		next.archive, next.snapshot, next.seal = prior.archive, prior.snapshot, prior.seal
	}()
	reader := tar.NewReader(bytes.NewReader(next.archive))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return sidecar.ProgramSha256{}, err
		}
		data, err := io.ReadAll(reader)
		if err != nil {
			return sidecar.ProgramSha256{}, err
		}
		name := header.Name
		if !strings.HasPrefix(name, "home/") && !strings.HasPrefix(name, "etc/") {
			name = "trust/" + name
		}
		if err := writeUserImportRoomFile(next.path(name), data, 0o600); err != nil {
			return sidecar.ProgramSha256{}, err
		}
	}
	return snapshot, next.start(ctx)
}

func (self *userImportRoomWorld) roomKeeping(enclaveId sidecar.Id, snapshot sidecar.ProgramSha256) *userImportRoom {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, room := range self.rooms {
		if func() bool {
			room.stateLock.Lock()
			defer room.stateLock.Unlock()
			return room.claim.EnclaveId == enclaveId && room.snapshot == snapshot && room.archive != nil
		}() {
			return room
		}
	}
	return nil
}

// The room of the enclave a program's reference names.
func (self *userImportRoomWorld) roomNamed(t testing.TB, enclave string) *userImportRoom {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, room := range self.rooms {
		if func() bool {
			room.stateLock.Lock()
			defer room.stateLock.Unlock()
			return room.claim.EnclaveId.String() == enclave
		}() {
			return room
		}
	}
	t.Fatalf("no room is enclave %s's", enclave)
	return nil
}

// Every card an import's own acts put on the phone, in order, for how many approvals each took.
func (self *userImportRoomWorld) keepCard(item *sdk.SidecarApprovalItem) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.asked = append(self.asked, item)
	return nil
}

// Answers the cards asked since the last call, and fails where another one still waits.
func (self *userImportRoomWorld) takeCards(t testing.TB, want ...string) []*sdk.SidecarApprovalItem {
	t.Helper()
	cards := func() []*sdk.SidecarApprovalItem {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		cards := self.asked
		self.asked = nil
		return cards
	}()
	kinds := []string{}
	for _, card := range cards {
		kinds = append(kinds, card.Action)
	}
	if !slices.Equal(kinds, want) {
		t.Fatalf("the phone was asked for %v, want %v", kinds, want)
	}
	if items := self.phone.app.GetApprovals().GetPending(); items != nil && items.Len() != 0 {
		t.Fatalf("%d approvals still wait: %+v", items.Len(), items.Get(0))
	}
	return cards
}

// What the next Get is named, so its room is told apart.
func (self *userImportRoomWorld) importsNext(name string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.importing = name
}

// Gets another source at the desk once both notices were read, and answers the import's running room.
func (self *userImportRoomWorld) getMore(ctx context.Context, t testing.TB, name string, source string, flags ...string) *userImportRoom {
	t.Helper()
	self.importsNext(name)
	ended := self.desk.cli.converse(ctx, []userFlAnswer{{question: "Import " + name + " into its own enclave?", reply: "y"}},
		append([]string{"import", source}, flags...)...)
	if ended.err != nil || !strings.Contains(ended.output, "ready") {
		t.Fatalf("ur import %s: %v\n%s\n%s", source, ended.err, ended.output, self.enclaves.rooms.describe())
	}
	return self.roomNamed(t, self.installed(t, name).Reference.Enclave)
}

// The import as the desktop app's page reads it (T57).
func (self *userImportRoomWorld) installed(t testing.TB, name string) *sidecar.ProgramImportProgress {
	t.Helper()
	rows := []*sidecar.ProgramImportProgress{}
	raw, err := self.desk.app.Programs().InstalledPacks(name)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &rows)
	}
	if err != nil || len(rows) != 1 || rows[0].Reference == nil {
		t.Fatalf("the page of %s: %v\n%s", name, err, raw)
	}
	return rows[0]
}

func decodeUserImport[V any](t testing.TB, what string, raw string, err error) *V {
	t.Helper()
	value := new(V)
	if err == nil {
		err = json.Unmarshal([]byte(raw), value)
	}
	if err != nil {
		t.Fatalf("%s: %v\n%s", what, err, raw)
	}
	return value
}

// The runs of a fixture's own scripts so far, by script.
func (self *userImportRoomWorld) ran(t testing.TB, pack string, script string) int {
	t.Helper()
	markers, err := computetest.FakePackMarkers(self.markers)
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range markers {
		if marker.Pack == pack && marker.Script == script {
			return len(marker.Runs)
		}
	}
	return 0
}

// Pushes a fixture's next commits upstream, as its owner does, and answers each one's id.
func (self *userImportRoomWorld) push(ctx context.Context, t testing.TB, name string, from int, to int) []string {
	t.Helper()
	pack := self.pack(t, name)
	commits := []string{}
	for _, next := range pack.Upstream[from:to] {
		files, modes := next.Files.GitFiles()
		commit, err := self.git.Commit(ctx, &computetest.FakeGitCommitArgs{Repository: pack.Repo, Message: next.Message, Files: files, Modes: modes})
		if err != nil {
			t.Fatalf("push %q to %s: %v", next.Message, pack.Repo, err)
		}
		commits = append(commits, commit)
	}
	return commits
}

func (self *userImportRoomWorld) pack(t testing.TB, name string) *computetest.FakePack {
	t.Helper()
	pack, err := computetest.NewFakePack(name, &computetest.FakePackArgs{Markers: self.markers})
	if err != nil {
		t.Fatal(err)
	}
	return pack
}

func (self *userImportRoomWorld) head(ctx context.Context, t testing.TB, repository string) string {
	t.Helper()
	commit, err := self.git.Head(ctx, repository, "")
	if err != nil {
		t.Fatal(err)
	}
	return commit
}

// Has this process's devices run a release that features skills, until the next one. The release's own signature is
// IMP-23's and the release cases'; here the list is what the running ur carries.
func (self *userImportRoomWorld) release(t testing.TB, version string, skills ...*computetest.FakeFeaturedSkill) {
	t.Helper()
	release, err := computetest.NewFakeFeaturedRelease(&computetest.FakeFeaturedArgs{Release: version, ReadOn: time.Now().UTC(), Skills: skills})
	if err != nil {
		t.Fatal(err)
	}
	restore, err := release.Install()
	if err != nil {
		t.Fatalf("release %s: %v", version, err)
	}
	t.Cleanup(restore)
}

// Whether a snapshot's file still stands.
func (self *userImportRoom) kept() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.archive != nil
}

// Keeps what the approved commit holds, before its script can change a file of it.
func (self *userImportRoom) keepPack(request *sidecar.ProgramImportSetup) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.pack = request
}

// Every file under the room's folders whose bytes hold one of values, for what must not enter a container.
func (self *userImportRoom) holding(t testing.TB, values ...string) []string {
	t.Helper()
	found := []string{}
	for _, folder := range []string{"home", "work", "etc", "trust", "state", "config", "run"} {
		root := self.path(folder)
		if err := filepath.Walk(root, func(name string, info os.FileInfo, err error) error {
			if errors.Is(err, os.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
				return nil
			}
			if err != nil {
				return err
			}
			data, err := os.ReadFile(name)
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			for _, value := range values {
				if bytes.Contains(data, []byte(value)) {
					found = append(found, path.Join(folder, strings.TrimPrefix(filepath.ToSlash(name), filepath.ToSlash(root)+"/")))
				}
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	return found
}
