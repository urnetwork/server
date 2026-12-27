//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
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

// Run with the tags and private environment of
// TestE2eSdkSearchMoreThroughDesignatedMember. Each branch enrolls its own app
// and two native member devices. Closing a peer preserves its designation.
func TestE2eSdkSearchMorePeerLoss(t *testing.T) {
	t.Run("alternate", func(t *testing.T) { runS12SdkPeerLoss(t, false) })
	t.Run("archive", func(t *testing.T) { runS12SdkPeerLoss(t, true) })
}

func runS12SdkPeerLoss(t *testing.T, withArchive bool) {
	if os.Getenv("UR_S12_PUBLIC_SDK") != "1" {
		t.Skip("requires the opt-in private SDK fixture")
	}
	requireLoopbackOnly(t, "the SDK fixture")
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
			req, err := caseIngressRequest(w, r)
			if err != nil {
				t.Errorf("answer while the request is read: %v", err)
				http.Error(w, "fixture API request failed", http.StatusInternalServerError)
				return
			}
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
			"  format2: {enabled: true, percent: 100, purge: observe, drop: observe}",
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

		network, err := world.AddNetwork(ctx, "sdksearch", 2, nil)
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
		exerciseS12SdkPeerLoss(ctx, t, network, app, sdkSearch, withArchive)
	})
}

func exerciseS12SdkPeerLoss(ctx context.Context, t testing.TB, network *WorldNetwork, app *sdk.Sidecar, search *sdk.SidecarSearch, withArchive bool) {
	t.Helper()
	const query, path, title = "orchard", "notes/orchard.txt", "Orchard inventory"
	const content = "orchard trees ready for inventory"
	const latestPath, latestText = "notes/weather.txt", "weather log"
	primary, alternate := network.Clients[0], network.Clients[1]
	primaryId, alternateId := primary.Sidecar().Identity().SidecarId, alternate.Sidecar().Identity().SidecarId
	repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := primary.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	if withArchive {
		awaitS12SdkFormat2(ctx, t, writer)
	}
	repo := writer.Repo(repoId)
	write, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(content), Size: int64(len(content))})
	if err != nil || write == nil {
		t.Fatalf("write the search fixture's committed file: %v", err)
	}
	file, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, io.Discard)
	if err != nil || file == nil || file.Version != write.PathVersion || file.SignerSidecarId != primaryId {
		t.Fatalf("verify the writer's committed file: %v", err)
	}
	docKey, err := sidecar.SearchTestEvsDocKey(ctx, repo, file.RefId, path)
	if err != nil {
		t.Fatal(err)
	}
	read := app.Core().MemberReplica().Evs()
	if read == nil {
		t.Fatal("the admitted SDK app has no EVS client")
	}
	var shard string
	var shardVersion uint64
	var shardDigest [sha256.Size]byte
	var archivePin *sidecar.EvsPin
	var latestVersion uint64
	indexedTime := file.Time.Truncate(time.Second)
	if withArchive {
		awaitS12SdkFormat2(ctx, t, read)
		isAdmin := func(signer sidecar.Id) bool { return signer == primaryId }
		uninstall, err := sidecar.InstallSearchTestIndexWriter(writer, &sidecar.SearchTestIndexWriterArgs{IsAdmin: isAdmin})
		if err != nil {
			t.Fatal(err)
		}
		latest, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: latestPath, Content: strings.NewReader(latestText), Size: int64(len(latestText))})
		uninstall()
		if err != nil || latest == nil {
			t.Fatalf("commit the recent searchable file next to the archive: %v", err)
		}
		latestVersion = latest.PathVersion
		latestKey, err := sidecar.SearchTestEvsDocKey(ctx, repo, file.RefId, latestPath)
		if err != nil {
			t.Fatal(err)
		}
		// Seed an old index row at a known age while keeping the actual file
		// commit and the service clocks at their ordinary current time.
		indexedTime = indexedTime.Add(-120 * 24 * time.Hour)
		document := &sidecar.SearchTestDocument{Path: path, Version: file.Version, Title: title, Text: content, Time: indexedTime}
		throughDay := sidecar.SearchTestBucketStartDay(indexedTime)
		if err := sidecar.WriteSearchTestEvsArchive(ctx, repo, nil, throughDay, []*sidecar.SearchTestDocument{document}); err != nil {
			t.Fatalf("commit sealed archive through EVS: %v", err)
		}
		reader, err := alternate.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		index, err := sidecar.ReadSearchTestEvsIndex(ctx, reader.Repo(repoId), nil, isAdmin)
		if err != nil || index == nil {
			t.Fatalf("independent reader could not verify the sealed archive: %v", err)
		}
		if len(index.Buckets) != 1 || index.AllShardCount != 1 || index.RolledThroughDay != throughDay ||
			len(index.Live) != 2 || index.Live[docKey] != file.Version || index.Live[latestKey] != latestVersion {
			t.Fatalf("the verified EVS index lacked the archive revision or recent marker: %+v", index)
		}
		held, err := sidecar.SearchTestEvsFilesHolding(ctx, reader.Repo(repoId), nil, path)
		if err != nil || len(held) != 1 || !held[0].Live || held[0].Version != file.Version {
			t.Fatalf("locate the archived revision in the signed EVS ref: %v, %v", held, err)
		}
		shard, shardVersion = held[0].Path, index.Files[held[0].Path]
		if shardVersion == 0 {
			t.Fatal("the archived revision had no verified shard version")
		}
		digest := sha256.New()
		signedShard, err := reader.Repo(repoId).ReadVersion(ctx, &sidecar.EvsReadArgs{RefId: &file.RefId, Path: shard, Version: shardVersion}, digest)
		if err != nil || signedShard == nil || signedShard.SignerSidecarId != primaryId || signedShard.CommitVersion != index.Version {
			t.Fatalf("open the exact archive shard signed by the fixture writer: %v", err)
		}
		copy(shardDigest[:], digest.Sum(nil))
		pinned, present, err := reader.Pins().Pin(repoId, file.RefId)
		if err != nil || !present || pinned == nil || pinned.Version != index.Version {
			t.Fatalf("independent reader did not pin the archive revision: %v", err)
		}
		archivePin = pinned
		t.Logf("independent EVS reader verified the signed archive at ref version %d", archivePin.Version)
	}
	var body bytes.Buffer
	fromApp, err := read.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &body)
	if err != nil || fromApp == nil || body.String() != content || fromApp.RefId != file.RefId ||
		fromApp.Version != file.Version || fromApp.SignerSidecarId != primaryId {
		t.Fatalf("the SDK app did not independently open the expected revision: %v", err)
	}
	pin, present, err := read.Pins().Pin(repoId, file.RefId)
	if err != nil || !present || pin == nil || pin.Version == 0 {
		t.Fatalf("the SDK reader did not verify a ref pin: %v", err)
	}
	if archivePin != nil && (pin.Version != archivePin.Version || pin.Chain != archivePin.Chain) {
		t.Fatal("the SDK and independent EVS reader did not verify the same archive ref")
	}
	sdkRepo, err := sdk.IdFromBytes(repoId.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	repos := sdk.NewIdList()
	repos.Add(sdkRepo)
	request := sdk.SidecarSearchQuery{Text: query, Scope: sdk.SidecarSearchScopeAll, RepoIds: repos}
	s12SdkResult(ctx, t, "archive policy", func(callback sdk.SidecarResultCallback) {
		search.SetPolicy(sdkRepo, sidecar.SearchPolicyOnDemand, callback)
	})
	if withArchive {
		s12SdkResult(ctx, t, "latest index sync", func(callback sdk.SidecarResultCallback) {
			search.RunBackgroundSync(8000, callback)
		})
		latestQuery := sdk.SidecarSearchQuery{Text: "weather", Scope: sdk.SidecarSearchScopeCached, Remote: sdk.SidecarSearchRemoteOff, RepoIds: repos}
		latest := s12SdkReadPeerLossSearch(ctx, t, search, &latestQuery)
		if latest.hits == nil || latest.hits.Len() != 1 {
			t.Fatalf("the stock SDK did not search the synced latest file: hits=%+v progress=%+v", latest.hits, latest.progress)
		}
		marker := latest.hits.Get(0)
		if marker == nil || marker.Path != latestPath || marker.Version != int64(latestVersion) ||
			marker.Partition != sdk.SidecarSearchPartitionLatest || marker.State != sdk.SidecarSearchHitConfirmed || marker.By != "" {
			t.Fatalf("the latest local file did not come from the synced index: %+v", marker)
		}
	}

	partition, wirePartition := sdk.SidecarSearchPartitionLatest, uint32(sidecar.SearchPartitionLatest)
	if withArchive {
		// The SEARCH wire encodes the all partition as 4.
		partition, wirePartition = sdk.SidecarSearchPartitionAll, 4
	}
	timeMillis := indexedTime.UnixMilli()
	hit := &protocol.SearchHit{
		RepoId: repoId.Bytes(), RefId: file.RefId.Bytes(), DocKey: docKey[:], Locator: path,
		Version: file.Version, TimeMs: timeMillis, Signer: primaryId.Bytes(), State: uint32(sidecar.SearchVerified),
		DocKind: uint32(sidecar.IndexDocFile), Partition: wirePartition, Snippet: content,
		Fields: []*protocol.SearchField{{Field: 4, Text: title}},
	}
	coverage := &protocol.SearchCoverage{
		RepoId: repoId.Bytes(), RefId: file.RefId.Bytes(), RefVersion: pin.Version, Chain: pin.Chain[:],
		Served: uint32(protocol.SearchServed_SERVED_TEXT), RefTimeMs: file.Time.UnixMilli(),
	}
	boundApp := app.Core().Identity()
	primaryReply := attachS12SdkPeerLossIndexer(ctx, t, primary, boundApp, query, hit, coverage)
	alternateReply := attachS12SdkPeerLossIndexer(ctx, t, alternate, boundApp, query, hit, coverage)
	designateS12SdkPeerLossIndexer(ctx, t, network, app, primary)
	primaryName := s12SdkDesignatedPeers(t, search, primaryId)[primaryId]

	type expectedHit struct{ state, by, snippet string }
	checkHit := func(page s12SdkPage, want expectedHit) {
		t.Helper()
		if page.hits == nil || page.hits.Len() != 1 {
			t.Fatalf("search did not return the exact one-file result: hits=%+v progress=%+v", page.hits, page.progress)
		}
		got := page.hits.Get(0)
		if got == nil || got.RepoId == nil || got.RepoId.String() != sdkRepo.String() ||
			got.Path != path || got.Version != int64(file.Version) || got.TimeMillis != timeMillis ||
			got.Title != title || got.Partition != partition || got.Snippet != want.snippet ||
			got.State != want.state || got.By != want.by || got.Correction != "" {
			t.Fatalf("search changed the expected file result: %+v, want state %s, source %q, partition %s", got, want.state, want.by, partition)
		}
	}
	checkAnswered := func(page s12SdkPage, peer sidecar.Id, name string) {
		t.Helper()
		p := page.progress
		if p.Remote != sdk.SidecarSearchRemoteStateAnswered || p.RemoteBy == nil || p.RemoteBy.SidecarId == nil ||
			p.RemoteBy.SidecarId.String() != peer.String() || p.FallbackReason != "" || p.FetchedByteCount != 0 {
			t.Fatalf("expected completed search answered by %s without an archive download: %+v", name, p)
		}
		checkHit(page, expectedHit{state: sdk.SidecarSearchHitVerified, by: name, snippet: content})
	}
	checkAnswered(s12SdkReadPeerLossSearch(ctx, t, search, &request), primaryId, primaryName)
	if primaryReply.replies.Load() != 1 || alternateReply.replies.Load() != 0 {
		t.Fatal("the healthy search did not reach only the signed primary member")
	}

	designateS12SdkPeerLossIndexer(ctx, t, network, app, alternate)
	peers := s12SdkDesignatedPeers(t, search, primaryId, alternateId)
	primary.Close()
	if !withArchive {
		checkAnswered(s12SdkReadPeerLossSearch(ctx, t, search, &request), alternateId, peers[alternateId])
		if primaryReply.replies.Load() != 1 || alternateReply.replies.Load() != 1 {
			t.Fatal("the live alternate did not return the replacement result")
		}
		t.Log("SDK search returned the verified hit from the alternate after closing the previously selected member")
		return
	}
	alternate.Close()
	s12SdkDesignatedPeers(t, search, primaryId, alternateId)
	cached := request
	cached.Scope, cached.Remote = sdk.SidecarSearchScopeCached, sdk.SidecarSearchRemoteOff
	cold := s12SdkReadPeerLossSearch(ctx, t, search, &cached)
	if cold.hits == nil || cold.hits.Len() != 0 || cold.progress.FetchedByteCount != 0 {
		t.Fatalf("the SDK app already held the archived result: hits=%+v progress=%+v", cold.hits, cold.progress)
	}
	cache, err := app.Core().SearchCache()
	if err != nil {
		t.Fatal(err)
	}
	cachedShard := func() *sidecar.SearchCacheFile {
		t.Helper()
		held, err := cache.Ref(repoId, file.RefId)
		if err != nil {
			t.Fatal(err)
		}
		if held == nil {
			return nil
		}
		for _, entry := range held.Files {
			if entry.Partition.All && entry.Key.Path == shard && entry.Key.Version == shardVersion {
				return &entry
			}
		}
		return nil
	}
	if cachedShard() != nil {
		t.Fatal("the expected archive shard was in the app cache before fallback")
	}
	fallback := s12SdkReadPeerLossSearch(ctx, t, search, &request)
	p := fallback.progress
	downloaded := cachedShard()
	if p.Remote != sdk.SidecarSearchRemoteStateFallback || p.FallbackReason != sdk.SidecarSearchFallbackOffline ||
		p.RemoteBy != nil || p.FetchedByteCount <= 0 || downloaded == nil || downloaded.ContentSha256 != shardDigest {
		t.Fatalf("closing all peers did not download the expected archive shard: %+v", p)
	}
	if primaryReply.replies.Load() != 1 || alternateReply.replies.Load() != 0 {
		t.Fatal("a closed member served the archive fallback request")
	}
	// The app opened this version before it searched, so its own text verifies the hit and gives the snippet around the
	// match, which is in the file's first line, its title beside its path (DESIGN 16.10's match row, 18.5's hit states).
	checkHit(fallback, expectedHit{state: sdk.SidecarSearchHitVerified, snippet: content + " " + path})
	t.Logf("SDK fallback fetched %d bytes and returned the archived revision after both designated members closed", p.FetchedByteCount)

	// Dropping the search cache takes that text with it, so the archive's own fields alone confirm the hit again
	// (DESIGN 11.14's confirm row), with no snippet and no fetch of the file.
	s12SdkResult(ctx, t, "search cache drop", func(callback sdk.SidecarResultCallback) {
		search.DropCache(sdkRepo, callback)
	})
	s12SdkResult(ctx, t, "index sync after the drop", func(callback sdk.SidecarResultCallback) {
		search.RunBackgroundSync(8000, callback)
	})
	if cachedShard() != nil {
		t.Fatal("the archive shard stayed in the app cache through its drop")
	}
	unopened := request
	unopened.Remote = sdk.SidecarSearchRemoteOff
	byFields := s12SdkReadPeerLossSearch(ctx, t, search, &unopened)
	downloaded = cachedShard()
	if byFields.progress.RemoteBy != nil || byFields.progress.FetchedByteCount <= 0 || downloaded == nil || downloaded.ContentSha256 != shardDigest {
		t.Fatalf("the search after the drop did not download the expected archive shard: %+v", byFields.progress)
	}
	checkHit(byFields, expectedHit{state: sdk.SidecarSearchHitConfirmed})
	t.Log("SDK search confirmed the archived revision by its fields once the app no longer held its text")
}

func awaitS12SdkFormat2(ctx context.Context, t testing.TB, client *sidecar.EvsClient) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		admitted, known := client.Format2Gate()
		if admitted && known {
			return
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("EVS client did not confirm format 2: gate known %t, admitted %t: %v", known, admitted, ctx.Err())
		}
	}
}

func designateS12SdkPeerLossIndexer(ctx context.Context, t testing.TB, network *WorldNetwork, app *sdk.Sidecar, device *sidecart3.T3Device) {
	t.Helper()
	config := device.Follower().Client()
	configRepo := sidecar.Id(config.State().Genesis().GetConfigRepoId())
	if err := device.Sidecar().DesignateIndexer(ctx, protocol.IndexerScope_INDEXER_SCOPE_NETWORK,
		[]protocol.IndexerService{protocol.IndexerService_INDEXER_SERVICE_SEARCH}, false, func(ctx context.Context) (*sidecar.EvsRepoKey, error) {
			return device.Gkm.CurrentRepoKey(ctx, configRepo)
		}, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("sign %s's indexer designation: %v", device.Name, err)
	}
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	pin := config.Pin().GetVersion()
	if err := network.Sync(ctx, pin); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Core().ConfigFollower().Client().WaitFor(ctx, pin); err != nil {
		t.Fatalf("verify %s's signed indexer designation at the app: %v", device.Name, err)
	}
}

func s12SdkDesignatedPeers(t testing.TB, search *sdk.SidecarSearch, want ...sidecar.Id) map[sidecar.Id]string {
	t.Helper()
	peers := search.GetIndexers()
	if peers == nil || peers.Len() != len(want) {
		t.Fatalf("the SDK did not list exactly %d signed members", len(want))
	}
	names := map[sidecar.Id]string{}
	for i := range peers.Len() {
		peer := peers.Get(i)
		if peer == nil || peer.SidecarId == nil || !peer.Own || peer.Name == "" {
			t.Fatalf("unexpected designated member: %+v", peer)
		}
		id, err := sidecar.ParseId(peer.SidecarId.String())
		if err != nil || !slices.Contains(want, id) || names[id] != "" {
			t.Fatalf("unexpected designated member: %+v", peer)
		}
		names[id] = peer.Name
	}
	return names
}

type s12SdkPeerLossListener chan s12SdkPage

func (self s12SdkPeerLossListener) SearchPage(hits *sdk.SidecarSearchHitList, progress *sdk.SidecarSearchProgress, done bool) {
	if done || (progress != nil && progress.Waiting != "") {
		select {
		case self <- s12SdkPage{hits: hits, progress: progress}:
		default:
		}
	}
}

func s12SdkReadPeerLossSearch(ctx context.Context, t testing.TB, search *sdk.SidecarSearch, query *sdk.SidecarSearchQuery) s12SdkPage {
	t.Helper()
	results := make(s12SdkPeerLossListener, 1)
	handle := search.Search(query, results)
	defer handle.Cancel()
	select {
	case page := <-results:
		if page.progress == nil || page.progress.Waiting != "" || page.progress.Code != "" {
			t.Fatalf("public SDK search did not finish: %+v", page.progress)
		}
		return page
	case <-ctx.Done():
		t.Fatalf("public SDK search did not complete: %v", ctx.Err())
		return s12SdkPage{}
	}
}

type s12SdkPeerLossIndexer struct {
	ready     chan struct{}
	once      sync.Once
	replies   atomic.Int32
	requester *sidecar.SidecarIdentity
	query     string
	hit       *protocol.SearchHit
	coverage  *protocol.SearchCoverage
}

func (self *s12SdkPeerLossIndexer) Name() string { return "s12-peer-loss-indexer" }
func (self *s12SdkPeerLossIndexer) Close()       {}

func (self *s12SdkPeerLossIndexer) Attach(env *sidecar.SidecarEnv) error {
	if _, err := env.Subprotocol.Handle(protocol.MessageType_SEARCH, self.answer, nil); err != nil {
		return err
	}
	if err := env.Subprotocol.SetFeatures(sidecar.SubprotocolFeatureServesSearch, nil); err != nil {
		return err
	}
	self.once.Do(func() { close(self.ready) })
	return nil
}

func (self *s12SdkPeerLossIndexer) answer(_ context.Context, message *sidecar.SubprotocolRequest) ([]byte, error) {
	var request protocol.SearchRequest
	wire := sidecar.DefaultSearchWireSettings()
	if message.Peer == nil || message.Peer.SidecarId != self.requester.SidecarId ||
		!bytes.Equal(message.Peer.IdentityPublicKey, self.requester.IdentityPublicKey) ||
		len(message.Body) != wire.RequestByteCount || proto.Unmarshal(message.Body, &request) != nil ||
		request.Query != self.query || request.Page != 0 || request.Steps != 1 ||
		len(request.Repos) != 1 || !bytes.Equal(request.Repos[0].GetRepoId(), self.hit.RepoId) {
		return nil, fmt.Errorf("unexpected authenticated member search request")
	}
	reply := &protocol.SearchReply{
		SearchVersion: request.SearchVersion, SearchId: request.SearchId, Page: request.Page,
		Status: uint32(protocol.SearchStatus_SEARCH_OK), Complete: true, Phase: 1,
		Coverage: []*protocol.SearchCoverage{self.coverage}, Hits: []*protocol.SearchHit{self.hit},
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
	replyBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(reply)
	if err == nil {
		self.replies.Add(1)
	}
	return replyBytes, err
}

func attachS12SdkPeerLossIndexer(ctx context.Context, t testing.TB, device *sidecart3.T3Device, app *sidecar.SidecarIdentity, query string,
	hit *protocol.SearchHit, coverage *protocol.SearchCoverage) *s12SdkPeerLossIndexer {
	t.Helper()
	indexer := &s12SdkPeerLossIndexer{ready: make(chan struct{}), requester: app, query: query, hit: hit, coverage: coverage}
	remove, err := device.Sidecar().AddComponent(indexer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remove)
	select {
	case <-indexer.ready:
	case <-ctx.Done():
		t.Fatalf("the signed member did not attach its search dispatcher: %v", ctx.Err())
	}
	return indexer
}
