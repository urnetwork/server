//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"google.golang.org/protobuf/proto"
)

// Run with sidecar_e2e, sidecar_pending, sidecar_localstack, and sidecar_testhooks,
// and UR_S12_PUBLIC_SDK=1. Use the attested portable test environment in a private
// loopback-only network namespace and map api, auth, evs, gkm, sockets, and dns
// under s12.localhost to 127.0.0.1 in its private hosts file. The test uses an
// ephemeral TLS listener and its own trusted CA.
func TestE2eSdkSearchMoreThroughDesignatedMember(t *testing.T) {
	if os.Getenv("UR_S12_PUBLIC_SDK") != "1" {
		t.Skip("requires the opt-in private SDK fixture")
	}
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Flags&net.FlagLoopback == 0 || interfaces[0].Flags&net.FlagUp == 0 {
		t.Fatal("the SDK fixture requires a network namespace with only loopback")
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 65*time.Second)
		defer cancel()

		const host = "s12.localhost"
		allowed := map[string]bool{"api." + host: true, "auth." + host: true, "evs." + host: true, "gkm." + host: true,
			"sockets." + host: true, "dns." + host: true}
		var api http.RoundTripper
		ingress := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			name, _, err := net.SplitHostPort(r.Host)
			if err != nil || !allowed[name] {
				http.NotFound(w, r)
				return
			}
			req := r.Clone(r.Context())
			req.RequestURI = ""
			req.URL.Scheme, req.URL.Host = "https", r.Host
			reply, err := api.RoundTrip(req)
			if err != nil {
				http.Error(w, "fixture API request failed", http.StatusBadGateway)
				return
			}
			defer reply.Body.Close()
			for name, values := range reply.Header {
				w.Header()[name] = values
			}
			w.WriteHeader(reply.StatusCode)
			if _, err := io.Copy(w, reply.Body); err != nil {
				t.Logf("fixture response write: %v", err)
			}
		}))
		t.Cleanup(ingress.Close)
		port := ingress.Listener.Addr().(*net.TCPAddr).Port
		domain := fmt.Sprintf("%s:%d", host, port)
		cert, root := s12SdkCertificate(t, allowed)
		t.Setenv(connect.ExtraRootCAFileEnv, root)
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		features := strings.Join(sidecar.AuthFeaturesImplemented().Names(), ", ")
		settings.SidecarYamlLines = []string{
			"  auth_features:",
			"    api: [" + features + "]",
			"    evs: [" + features + "]",
			"    gkm: [" + features + "]",
			"    mxedge: [" + features + "]",
		}
		settings.T3.Domain = domain
		settings.T3.Sidecar.ApiOrigin = "https://api." + domain
		settings.T3.Sidecar.AuthOrigin = "https://auth." + domain
		settings.T3.Sidecar.ServiceOriginFormat = "https://%s." + domain
		world := NewWorld(t, settings)
		defer world.Close()
		api = world.T3().Api().Transport()
		ingress.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
		ingress.StartTLS()

		network, err := world.AddNetwork(ctx, "sdksearch", 1, nil)
		if err != nil {
			t.Fatalf("the native owner's network: %v", err)
		}
		owner := network.Owner()
		rootCredential := session.NewByJwt(network.NetworkId, network.OwnerUserId, "sdksearch", false, false)
		caller := session.Testing_CreateClientSession(ctx, rootCredential)
		defer caller.Cancel()
		parent, err := model.AuthNetworkClient(&model.AuthNetworkClientArgs{Description: "SDK search phone", DeviceSpec: "synthetic phone"}, caller)
		if err != nil || parent == nil || parent.ByClientJwt == nil {
			t.Fatalf("minting the SDK device's parent client: %v", err)
		}
		dial := connect.DefaultClientStrategySettings()
		dial.EnableResilient = false
		space := sdk.NewNetworkSpaceWithUrls(ctx, settings.T3.Sidecar.ApiOrigin, world.T3().Exchange().PlatformUrl(), dial)
		defer space.Close()
		deviceSettings := sdk.DefaultDeviceLocalSettings()
		deviceSettings.AllowProvider, deviceSettings.ProvideExtenderEnabled, deviceSettings.EnableRpc = false, false, false
		device, err := sdk.NewDeviceLocal(space, *parent.ByClientJwt, "SDK search phone", "synthetic phone", "s12", sdk.NewId(), deviceSettings)
		if err != nil {
			t.Fatalf("opening the SDK device: %v", err)
		}
		defer device.Close()
		roleSettings := sdk.DefaultSidecarSettings()
		roleSettings.HostClass = sdk.SidecarHostClassIos
		roleSettings.StateDir = t.TempDir()
		roleSettings.Components.Add(sdk.SidecarComponentEvs)
		app, err := sdk.NewSidecarLocal(space, &s12SdkKeyStore{values: map[string]string{}}, nil, roleSettings)
		if err != nil {
			t.Fatalf("opening the SDK app: %v", err)
		}
		defer app.Close()
		s12SdkResult(ctx, t, "unlock", func(callback sdk.SidecarResultCallback) { app.Unlock("", callback) })
		s12SdkResult(ctx, t, "enroll", func(callback sdk.SidecarResultCallback) { app.EnrollWithDevice(device, callback) })
		identity := app.Core().Identity()
		if identity == nil || identity.NetworkId != sidecar.Id(network.NetworkId) {
			t.Fatal("the SDK app did not adopt its bound identity")
		}
		sdkSearch := app.GetSearch()
		if sdkSearch == nil {
			t.Fatal("the SDK app did not attach member search")
		}
		sdkSearch.SetForeground(true)
		sdkSearch.SetConditions(true, false, false)
		approval, err := owner.Sidecar().OpenAdmission(&sidecar.SidecarAdmissionRequest{
			SidecarId: identity.SidecarId, MemberId: owner.MemberId, IdentityPublicKey: identity.IdentityPublicKey,
		})
		if err != nil {
			t.Fatalf("the owner's app admission: %v", err)
		}
		if err := owner.Sidecar().DecideApproval(ctx, approval, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, nil); err != nil {
			t.Fatalf("the owner did not admit the SDK app: %v", err)
		}
		follower := app.Core().ConfigFollower()
		if _, err := follower.WaitStanding(ctx); err != nil {
			status := follower.Status()
			t.Fatalf("SDK config follower did not stand: state %s, reason %s, error %v", status.State, status.Reason, err)
		}
		if status := sdkSearch.GetStatus(nil); status == nil || status.Remote != sdk.SidecarSearchRemoteOn || !app.Core().Admitted() {
			t.Fatal("the verified app did not expose remote search")
		}
		t.Log("SDK device enrolled and adopted its verified T3 config")
		s12SdkSearchMore(ctx, t, network, app, sdkSearch)
	})
}

type s12SdkKeyStore struct {
	mu     sync.Mutex
	values map[string]string
}

func (self *s12SdkKeyStore) PutSecret(name, value string) int32 {
	self.mu.Lock()
	defer self.mu.Unlock()
	self.values[name] = value
	return sdk.SidecarKeyStoreOk
}

func (self *s12SdkKeyStore) GetSecret(name string) *sdk.SidecarSecret {
	self.mu.Lock()
	defer self.mu.Unlock()
	if value, ok := self.values[name]; ok {
		return &sdk.SidecarSecret{Status: sdk.SidecarSecretPresent, ValueBase64: value}
	}
	return &sdk.SidecarSecret{Status: sdk.SidecarSecretAbsent}
}

func (self *s12SdkKeyStore) DeleteSecret(name string) int32 {
	self.mu.Lock()
	defer self.mu.Unlock()
	delete(self.values, name)
	return sdk.SidecarKeyStoreOk
}

type s12SdkCallback func(*sdk.SidecarResult, error)

func (self s12SdkCallback) Result(result *sdk.SidecarResult, err error) {
	self(result, err)
}

func s12SdkResult(ctx context.Context, t testing.TB, phase string, call func(sdk.SidecarResultCallback)) {
	t.Helper()
	answer := make(chan error, 1)
	call(s12SdkCallback(func(result *sdk.SidecarResult, err error) {
		if err == nil && (result == nil || !result.Ok) {
			if result == nil {
				err = fmt.Errorf("no terminal result")
			} else {
				err = fmt.Errorf("%s (%s)", result.Message, result.Code)
			}
		}
		answer <- err
	}))
	select {
	case err := <-answer:
		if err != nil {
			t.Fatalf("SDK %s: %v", phase, err)
		}
	case <-ctx.Done():
		t.Fatalf("SDK %s did not complete: %v", phase, ctx.Err())
	}
}

func s12SdkCertificate(t testing.TB, hosts map[string]bool) (tls.Certificate, string) {
	t.Helper()
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	root := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	rootDer, err := x509.CreateCertificate(rand.Reader, root, root, &rootKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: root.NotBefore, NotAfter: root.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	for host := range hosts {
		leaf.DNSNames = append(leaf.DNSNames, host)
	}
	leafDer, err := x509.CreateCertificate(rand.Reader, leaf, root, &leafKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDer}), 0600); err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{leafDer, rootDer}, PrivateKey: leafKey}, path
}

// The designated indexer's dispatcher returns the index row for this fixture's real file.
func s12SdkSearchMore(ctx context.Context, t testing.TB, network *WorldNetwork, app *sdk.Sidecar, search *sdk.SidecarSearch) {
	t.Helper()
	const query, path = "orchard", "notes/survey.txt"
	content := []byte("orchard survey")
	owner := network.Owner()
	ownerSidecar := owner.Sidecar()
	ownerId := ownerSidecar.Identity().SidecarId
	repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := owner.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	repo := writer.Repo(repoId)
	wrote, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: bytes.NewReader(content), Size: int64(len(content))})
	if err != nil || wrote == nil {
		t.Fatalf("write the indexed fixture file: %v", err)
	}
	ref, err := repo.RefIdOf(ctx, sidecar.EvsMainRefName)
	if err != nil {
		t.Fatal(err)
	}
	docKey, err := sidecar.SearchTestEvsDocKey(ctx, repo, ref, path)
	if err != nil {
		t.Fatal(err)
	}
	config := owner.Follower().Client()
	configRepo := sidecar.Id(config.State().Genesis().GetConfigRepoId())
	if err := ownerSidecar.DesignateIndexer(ctx, protocol.IndexerScope_INDEXER_SCOPE_NETWORK,
		[]protocol.IndexerService{protocol.IndexerService_INDEXER_SERVICE_SEARCH}, false, func(ctx context.Context) (*sidecar.EvsRepoKey, error) {
			return owner.Gkm.CurrentRepoKey(ctx, configRepo)
		}, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("file the signed search designation: %v", err)
	}
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	pin := config.Pin().GetVersion()
	if err := network.Sync(ctx, pin); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Core().ConfigFollower().Client().WaitFor(ctx, pin); err != nil {
		t.Fatalf("wait for the app's signed designation: %v", err)
	}
	indexers := search.GetIndexers()
	if indexers == nil || indexers.Len() != 1 {
		t.Fatal("the app did not list the designated member indexer")
	}
	designated := indexers.Get(0)
	if designated == nil || designated.SidecarId == nil || designated.SidecarId.String() != ownerId.String() ||
		!designated.Own || designated.Name == "" {
		t.Fatalf("the app listed the wrong indexer: %+v", designated)
	}

	// Have the app independently read the file through the enrolled member's EVS client.
	var read bytes.Buffer
	client := app.Core().MemberReplica().Evs()
	if client == nil {
		t.Fatal("the admitted app lost its EVS client")
	}
	readInfo, err := client.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &read)
	if err != nil || readInfo == nil || !bytes.Equal(read.Bytes(), content) ||
		readInfo.RefId != ref || readInfo.Version != wrote.PathVersion || readInfo.SignerSidecarId != ownerId {
		t.Fatalf("the app did not read the indexed file: %v", err)
	}
	indexer := &s12SdkIndexer{
		ready: make(chan struct{}), requester: app.Core().Identity(), repo: repoId,
		query: query, ref: ref, refVersion: wrote.Version,
		hit: &protocol.SearchHit{
			RepoId: repoId.Bytes(), RefId: ref.Bytes(), DocKey: docKey[:], Locator: path,
			Version: wrote.PathVersion, TimeMs: readInfo.Time.UnixMilli(), Signer: ownerId.Bytes(), State: uint32(sidecar.SearchVerified),
			DocKind: uint32(sidecar.IndexDocFile), Partition: uint32(sidecar.SearchPartitionLatest), Snippet: string(content),
		},
	}
	remove, err := ownerSidecar.AddComponent(indexer)
	if err != nil {
		t.Fatal(err)
	}
	defer remove()
	select {
	case <-indexer.ready:
	case <-ctx.Done():
		t.Fatalf("the enrolled indexer never attached its dispatcher: %v", ctx.Err())
	}

	sdkRepo, err := sdk.IdFromBytes(repoId.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	repos := sdk.NewIdList()
	repos.Add(sdkRepo)
	result := make(s12SdkSearchResult, 1)
	handle := search.Search(&sdk.SidecarSearchQuery{Text: query, Scope: sdk.SidecarSearchScopeAll, RepoIds: repos}, result)
	defer handle.Cancel()
	select {
	case page := <-result:
		p := page.progress
		if p == nil || p.Remote != sdk.SidecarSearchRemoteStateAnswered || p.FallbackReason != "" || p.Waiting != "" ||
			p.Code != "" || p.RemoteBy == nil || p.RemoteBy.SidecarId == nil || p.RemoteBy.SidecarId.String() != ownerId.String() {
			t.Fatalf("the public SDK search did not finish with the designated indexer: %+v", p)
		}
		if page.hits == nil || page.hits.Len() != 1 {
			t.Fatal("the app did not return exactly one hit")
		}
		hit := page.hits.Get(0)
		if hit == nil || hit.RepoId == nil || hit.RepoId.String() != sdkRepo.String() || hit.Path != path ||
			hit.Version != int64(wrote.PathVersion) || hit.State != sdk.SidecarSearchHitVerified || hit.By != designated.Name ||
			hit.Snippet != string(content) || indexer.calls.Load() != 1 {
			t.Fatalf("the completed SDK hit did not match the enrolled indexer's row: %+v, calls %d", hit, indexer.calls.Load())
		}
		t.Log("public SDK Search completed with the designated indexer's verified hit")
	case <-ctx.Done():
		t.Fatalf("the public SDK search did not complete: %v", ctx.Err())
	}
}

type s12SdkPage struct {
	hits     *sdk.SidecarSearchHitList
	progress *sdk.SidecarSearchProgress
}

type s12SdkSearchResult chan s12SdkPage

func (self s12SdkSearchResult) SearchPage(hits *sdk.SidecarSearchHitList, progress *sdk.SidecarSearchProgress, done bool) {
	if done {
		self <- s12SdkPage{hits: hits, progress: progress}
	}
}

type s12SdkIndexer struct {
	ready      chan struct{}
	once       sync.Once
	calls      atomic.Int32
	requester  *sidecar.SidecarIdentity
	repo, ref  sidecar.Id
	refVersion uint64
	query      string
	hit        *protocol.SearchHit
}

func (self *s12SdkIndexer) Name() string { return "s12-member-indexer" }
func (self *s12SdkIndexer) Close()       {}

func (self *s12SdkIndexer) Attach(env *sidecar.SidecarEnv) error {
	if _, err := env.Subprotocol.Handle(protocol.MessageType_SEARCH, self.answer, nil); err != nil {
		return err
	}
	if err := env.Subprotocol.SetFeatures(sidecar.SubprotocolFeatureServesSearch, nil); err != nil {
		return err
	}
	self.once.Do(func() { close(self.ready) })
	return nil
}

func (self *s12SdkIndexer) answer(_ context.Context, message *sidecar.SubprotocolRequest) ([]byte, error) {
	self.calls.Add(1)
	request := &protocol.SearchRequest{}
	wire := sidecar.DefaultSearchWireSettings()
	if message.Peer == nil || message.Peer.SidecarId != self.requester.SidecarId ||
		!bytes.Equal(message.Peer.IdentityPublicKey, self.requester.IdentityPublicKey) ||
		len(message.Body) != wire.RequestByteCount || proto.Unmarshal(message.Body, request) != nil ||
		request.GetQuery() != self.query || request.GetPage() != 0 || request.GetSteps() != 1 ||
		len(request.Repos) != 1 || !bytes.Equal(request.Repos[0].GetRepoId(), self.repo.Bytes()) {
		return nil, fmt.Errorf("unexpected authenticated member search request")
	}
	reply := &protocol.SearchReply{
		SearchVersion: request.SearchVersion, SearchId: request.SearchId, Page: request.Page,
		Status: uint32(protocol.SearchStatus_SEARCH_OK), Complete: true, Phase: 1,
		Coverage: []*protocol.SearchCoverage{{
			RepoId: self.repo.Bytes(), RefId: self.ref.Bytes(), RefVersion: self.refVersion, Served: uint32(protocol.SearchServed_SERVED_TEXT),
		}},
		Hits: []*protocol.SearchHit{self.hit},
	}
	slack := wire.StepByteCount - proto.Size(reply)
	if slack < 4 {
		return nil, fmt.Errorf("fixture search reply exceeds its wire budget")
	}
	reply.Pad = make([]byte, slack)
	reply.Pad = reply.Pad[:slack-(proto.Size(reply)-wire.StepByteCount)]
	if proto.Size(reply) != wire.StepByteCount {
		return nil, fmt.Errorf("fixture search reply failed to fill its wire budget")
	}
	return proto.MarshalOptions{Deterministic: true}.Marshal(reply)
}
