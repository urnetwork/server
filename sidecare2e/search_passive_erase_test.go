//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"
)

// RECORD.md §5.4 and DESIGN.md D-MCP-25, through the real API, EVS, GKM
// and exchange. The reader first hears an ordinary note through its leased
// subscription. A later signed ERASE invalidates its held record and cursor.
func TestE2eSearchCursorExpiresAfterPassiveVaultErase(t *testing.T) {
	e2eTestEnv().Run(t, runE2ePassiveVaultErase)
}

func runE2ePassiveVaultErase(t testing.TB) {
	setup, cancelSetup := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancelSetup()
	clock := sidecartest.NewFakeClock(time.Now())
	follow, stopFollowing := context.WithCancel(setup)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-follow.Done():
				return
			case at := <-ticker.C:
				clock.AdvanceTo(at)
			}
		}
	}()
	defer func() {
		stopFollowing()
		<-stopped
	}()

	settings := DefaultWorldSettings()
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
	features := "[" + strings.Join(sidecar.AuthFeaturesImplemented().Names(), ", ") + "]"
	settings.SidecarYamlLines = []string{
		fmt.Sprintf("  auth_features: {api: %s, evs: %s, gkm: %s, mxedge: %s, compute: %s}", features, features, features, features, features),
	}
	settings.T3 = sidecart3.DefaultT3WorldSettings()
	settings.T3.Sidecar.DeviceClock = clock
	world := NewWorld(t, settings)
	defer world.Close()
	network, err := world.AddNetwork(setup, "passive-vault", 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	writer, reader := network.Owner(), network.Clients[1]
	writerId, readerIdentity := writer.Sidecar().Identity().SidecarId, reader.Sidecar().Identity()
	if readerIdentity.SidecarId == writerId || readerIdentity.ClientId == writer.Sidecar().Identity().ClientId {
		t.Fatal("the reader is not an independent enrolled device")
	}
	member := network.MemberId()

	// Verify the second device's ReaderKey at the real GKM host before the
	// writer forms the vault's first group at the already-admitted pin.
	writerState := writer.Follower().VerifiedState()
	if writerState == nil {
		t.Fatal("the writer has no verified config")
	}
	configRepo, err := sidecar.IdFromBytes(writerState.Genesis().GetConfigRepoId())
	if err != nil {
		t.Fatal(err)
	}
	args, err := writer.Sidecar().GkmApiArgs()
	if err != nil {
		t.Fatal(err)
	}
	gkm, err := sidecar.NewGkmApi(args)
	if err != nil {
		t.Fatal(err)
	}
	gkm.SetRepoScopes([]sidecar.GkmRepoScope{{RepoId: configRepo, Role: sidecar.GkmScopeRoleRead}})
	awaitPassiveVaultT3(t, setup, "the enrolled reader's uploaded ReaderKey", func(ctx context.Context) (bool, error) {
		signed, err := gkm.ReaderKey(ctx, readerIdentity.SidecarId)
		if err != nil || signed == nil {
			return false, err
		}
		_, err = sidecar.GkmAdmittedReaderKey(writerState, signed, readerIdentity.SidecarId, clock.Now().UnixMilli())
		return err == nil, err
	})

	writerEvs, err := writer.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	writerRepo, err := writerEvs.CreateRepo(setup, &sidecar.EvsCreateRepoArgs{
		Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &member, Confirmed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	vault := writerRepo.RepoId()
	state := reader.Follower().VerifiedState()
	if state == nil {
		t.Fatal("the reader has no verified config")
	}
	acl, err := state.Acl()
	if err != nil {
		t.Fatal(err)
	}
	row := acl.Repo(vault)
	rights := acl.EvsAccess(sidecar.AclSidecarSubject(readerIdentity.SidecarId), vault, sidecar.AclTokenAudienceEvs, clock.Now()).Rights
	if row.GetKind() != protocol.RepoKind_REPO_KIND_VAULT || !bytes.Equal(row.GetOwnerMemberId(), member.Bytes()) ||
		!acl.ConsentedFor(readerIdentity.SidecarId, member) || !rights.Has(sidecar.AclEvsRead|sidecar.AclEvsWrite) {
		t.Fatal("the reader lacks signed consented vault access")
	}
	writerKey, err := writer.Gkm.CurrentRepoKey(setup, vault)
	if err != nil || writerKey == nil {
		t.Fatalf("the writer has no vault generation: %v", err)
	}
	awaitPassiveVaultT3(t, setup, "the reader's matching vault generation", func(ctx context.Context) (bool, error) {
		held, err := reader.Gkm.CurrentRepoKey(ctx, vault)
		if errors.Is(err, sidecar.ErrGkmUnavailable) {
			return false, nil
		}
		if err != nil || held == nil {
			return false, err
		}
		if !proto.Equal(held.GenHead(), writerKey.GenHead()) {
			return false, errors.New("the reader opened a different vault generation")
		}
		return true, nil
	})
	t.Log("the independently enrolled reader opened the same signed vault generation on real GKM")

	record, err := writer.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.BindMemberReplica(writer.Follower().Client(), writerEvs); err != nil {
		t.Fatal(err)
	}
	if err := record.PrepareDirectWrites(setup); err != nil {
		t.Fatal(err)
	}
	file := func(ctx context.Context, text string) *sidecar.RecordEntryRef {
		t.Helper()
		refs, err := record.Writer().Append(&sidecar.RecordDraft{
			Kind: sidecar.RecordKindNote, Source: sidecar.RecordSourceAgent, NoSession: true,
			Body: &protocol.CoordinationBody{Text: text},
		})
		if err != nil || len(refs) != 1 || refs[0] == nil || refs[0].Spooled ||
			refs[0].LogId != vault || refs[0].EntryId == (sidecar.Id{}) {
			t.Fatalf("filing the synthetic note: %v", err)
		}
		if err := record.Land(ctx, refs); err != nil {
			t.Fatal(err)
		}
		return refs[0]
	}
	const targetText, controlText = "Redshank survey by the marsh", "Redshank survey by the inlet"
	target := file(setup, targetText)
	listing, err := writerRepo.ListRefs(setup, nil)
	if err != nil || listing == nil || listing.Format != sidecar.EvsRepoFormat2 {
		t.Fatalf("the writer did not land a format-2 vault: %v", err)
	}
	writerRefName := sidecar.RecordStreamRefName(writerId)
	writerRef, err := writerRepo.RefIdOf(setup, writerRefName)
	if err != nil || writerRef == (sidecar.Id{}) {
		t.Fatalf("deriving the writer's vault ref: %v", err)
	}
	readerEvs, err := reader.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	replica, err := reader.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := replica.BindMemberReplica(reader.Follower().Client(), readerEvs); err != nil {
		t.Fatal(err)
	}

	// Freeze the device clocks before the Record lease. The real publisher
	// and storage services continue on wall time. No lease safety reread,
	// timed device resync or cursor idle expiry can occur during this cut.
	stopFollowing()
	<-stopped
	now := clock.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	reader.Sidecar().BindMemberSearch(ctx, reader.EvsClient)
	redis := world.T3().Host().Redis
	changes := make(chan sidecar.EvsRepoChange, 16)
	remove := readerEvs.AddRepoChangeListener(&vault, func(change *sidecar.EvsRepoChange) {
		select {
		case changes <- *change:
		default:
		}
	})
	defer remove()
	removeRecord, err := reader.Sidecar().AddComponent(sidecar.NewRecordComponent(replica))
	if err != nil {
		t.Fatal(err)
	}
	defer removeRecord()

	awaitPassiveVaultT3(t, ctx, "the Record component's live whole-vault lease", func(ctx context.Context) (bool, error) {
		leases, err := evsservice.ReadLeases(ctx, redis, vault)
		return slices.ContainsFunc(leases, func(lease *evsservice.EvsLease) bool {
			return lease.SidecarId == readerIdentity.SidecarId && lease.ClientId == readerIdentity.ClientId &&
				lease.EveryRef && len(lease.Prefix) == 0 && clock.Now().Before(lease.ExpiresAt)
		}), err
	})
	read := replica.Reader()
	awaitLive := func(ref *sidecar.RecordEntryRef) {
		t.Helper()
		awaitPassiveVaultT3(t, ctx, "a signed note in the reader's held cache", func(context.Context) (bool, error) {
			entry, ok := read.Entry(vault, ref.EntryId)
			_, complete := read.Streams(vault)
			return complete && ok && entry != nil && entry.State == sidecar.RecordEntryLive && len(entry.Body) != 0, nil
		})
	}
	live := func(ref *sidecar.RecordEntryRef, text string) *sidecar.RecordEntryCopy {
		t.Helper()
		entry, ok := read.Entry(vault, ref.EntryId)
		body := &protocol.CoordinationBody{}
		if !ok || entry == nil || entry.Header == nil || entry.Kind() != sidecar.RecordKindNote ||
			entry.State != sidecar.RecordEntryLive || entry.BodyInvalid || entry.Header.Header.GetTainted() ||
			!bytes.Equal(entry.Header.Header.GetWriterSidecarId(), writerId.Bytes()) || len(entry.Salt) == 0 ||
			proto.Unmarshal(entry.Body, body) != nil || body.GetText() != text || entry.Leaf != ref.Leaf ||
			len(entry.Copies) != 1 || entry.Copies[0] == nil {
			t.Fatal("the independent reader did not hold the exact signed note and opened body")
		}
		copy := entry.Copies[0]
		if copy.StreamSidecarId != writerId || copy.Path == "" || copy.Version == 0 || copy.SlotId == (sidecar.Id{}) {
			t.Fatal("the held copy did not bind the writer's stream, version and body slot")
		}
		return copy
	}
	awaitChange := func(ref sidecar.Id, version uint64, pushId sidecar.Id) {
		t.Helper()
		for {
			select {
			case change := <-changes:
				if change.RefId != ref || change.Version != version {
					continue
				}
				if change.RepoId != vault || !change.WholeRef || change.Gap || change.SignerSidecarId != writerId ||
					change.PushId != pushId {
					t.Fatal("the subscriber did not verify the expected signed ref change")
				}
				return
			case <-ctx.Done():
				t.Fatalf("waiting for verified ref %s version %d: %v", ref, version, ctx.Err())
			}
		}
	}
	awaitLive(target)
	topic := sidecar.PushTopicEvs(vault)
	topicVersion := func() uint64 {
		t.Helper()
		fields, err := redis.HashGetAll(ctx, pushservice.HintVersionsKey(connect.Id(readerIdentity.ClientId)))
		if err != nil {
			t.Fatal(err)
		}
		return pushservice.ParseHintVersions(fields)[topic]
	}
	initialHint := topicVersion()
	control := file(ctx, controlText)
	awaitLive(control)
	targetCopy, controlCopy := live(target, targetText), live(control, controlText)
	if target.EntryId == control.EntryId || targetCopy.Path == controlCopy.Path ||
		(targetCopy.SlotId == controlCopy.SlotId && targetCopy.KeyIndex == controlCopy.KeyIndex) {
		t.Fatal("the two notes do not have independently held body keys")
	}
	history, err := writerRepo.History(ctx, &sidecar.EvsReadArgs{
		RefId: &writerRef, Path: controlCopy.Path, Fresh: true,
	})
	if err != nil || history == nil || len(history.Versions) != 1 || history.Versions[0] == nil ||
		history.Versions[0].CommitVersion != controlCopy.Version ||
		history.Versions[0].SignerSidecarId != writerId || history.Versions[0].PushId == (sidecar.Id{}) {
		t.Fatalf("verifying the control note's committed push: %v", err)
	}
	awaitChange(writerRef, history.Versions[0].CommitVersion, history.Versions[0].PushId)
	controlHint := topicVersion()
	if controlHint <= initialHint {
		t.Fatal("the ordinary control push did not advance the reader's actual hint topic")
	}
	t.Log("the real exchange delivered the ordinary signed control push to the Record lease")

	networkId := sidecar.Id(network.NetworkId)
	client, closeDaemon := dialPassiveVaultT3(t, ctx, networkId, reader.Sidecar())
	defer closeDaemon()
	call := func(args sidecar.SearchToolArgs) (*sidecar.SearchToolResult, error) {
		result := &sidecar.SearchToolResult{}
		params := struct {
			Network string `json:"network"`
			sidecar.SearchToolArgs
		}{Network: networkId.String(), SearchToolArgs: args}
		err := client.Call(ctx, sidecar.DaemonMethodSearch, &params, false, result)
		return result, err
	}
	wait := 0
	request := sidecar.SearchToolArgs{
		Query: "redshank", Scope: "repo", Repos: []string{vault.String()}, Ref: string(writerRefName), Verify: "local", WaitMs: &wait,
	}
	documents := map[string]*sidecar.RecordEntryCopy{targetText: targetCopy, controlText: controlCopy}
	checkHit := func(hit *sidecar.SearchToolHit) string {
		t.Helper()
		if hit == nil {
			t.Fatal("the reader returned an empty hit")
		}
		title := hit.Fields["title"]
		copy := documents[title]
		if copy == nil || hit.Network != networkId.String() || hit.RepoId != vault.String() || hit.Ref != writerRef.String() ||
			hit.Version != copy.Version || hit.Doc.Type != "entry" || len(hit.Doc.Key) != 32 || hit.Kind != "note" ||
			hit.Fields["writer"] != writerId.String() || hit.Match != "confirmed" || hit.Trust != "own" || hit.Stub ||
			hit.Source != "content" || hit.Open == nil || hit.Open.Tool != "record_query" ||
			hit.HitId == "" || hit.Open.Arguments["hit"] != hit.HitId {
			t.Fatal("search did not return the expected authenticated record hit")
		}
		return title
	}
	full, err := call(request)
	if err != nil || !full.Status.Complete || len(full.Hits) != 2 {
		t.Fatalf("the named search did not find both held notes: %v", err)
	}
	docKeys := map[string]string{}
	for _, hit := range full.Hits {
		docKeys[checkHit(hit)] = hit.Doc.Key
	}
	if len(docKeys) != 2 || docKeys[targetText] == docKeys[controlText] {
		t.Fatal("the search did not return two distinct document keys")
	}
	one := request
	one.Limit = 1
	firstPage := func() (string, string) {
		t.Helper()
		page, err := call(one)
		if err != nil || page.Status.Complete || page.Status.NextCursor == "" || len(page.Hits) != 1 {
			t.Fatalf("opening a cursor over both signed notes: %v", err)
		}
		title := checkHit(page.Hits[0])
		if page.Hits[0].Doc.Key != docKeys[title] {
			t.Fatal("the first page changed the signed document's identity")
		}
		return page.Status.NextCursor, title
	}
	open, first := firstPage()
	probe, probeFirst := firstPage()
	if open == probe || first != probeFirst {
		t.Fatal("the two cursors do not hold equivalent independent searches")
	}

	// the slot keys that the store itself holds, both notes' before the erasure
	blobs := world.T3().Host().Blobs
	firstCluster, err := blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	place, err := sidecar.ReadEvsRepoPlace(ctx, firstCluster, vault)
	if err != nil {
		t.Fatalf("reading where the vault is kept: %v", err)
	}
	cluster, err := blobs.Cluster(place.ClusterId)
	if err != nil {
		t.Fatal(err)
	}
	held := func(copy *sidecar.RecordEntryCopy) bool {
		t.Helper()
		return userStoreRetentionHasKey(ctx, t, cluster, vault, &sidecar.EvsErasedKey{SlotId: copy.SlotId, KeyIndex: uint16(copy.KeyIndex)})
	}
	if !held(targetCopy) || !held(controlCopy) {
		t.Fatalf("before the erasure the store holds the requested note's key: %t, and the other note's: %t", held(targetCopy), held(controlCopy))
	}

	eraseRef := sidecar.EvsErasureRefId(vault)
	barriers := world.T3().Net().Barriers()
	beforeHint := sidecartest.BarrierSite(evsservice.BarrierPushStep8Before, sidecar.EvsKeyId(vault)+":"+sidecar.EvsKeyId(eraseRef))
	beforeRecord := sidecartest.BarrierSite("record.erase.after", sidecar.EvsKeyId(vault))
	for _, site := range []string{beforeHint, beforeRecord} {
		if err := barriers.Arm(site, "", 0); err != nil {
			t.Fatal(err)
		}
	}
	eraseCtx, cancelErase := context.WithCancel(ctx)
	eraseDone := make(chan struct{})
	defer func() {
		cancelErase()
		select {
		case <-eraseDone:
			return
		default:
		}
		barriers.Close()
		select {
		case <-eraseDone:
		case <-time.After(5 * time.Second):
			t.Error("the erasure worker did not stop")
		}
	}()
	var eraseResult *sidecar.RecordEraseResult
	var eraseErr error
	go func() {
		defer close(eraseDone)
		eraseResult, eraseErr = record.Eraser().Erase(eraseCtx, &sidecar.RecordEraseArgs{
			LogId: vault, EntryIds: []sidecar.Id{target.EntryId}, Reason: sidecar.RecordErasureReasonPerson, Confirmed: true,
		})
	}()
	for _, site := range []string{beforeHint, beforeRecord} {
		if err := barriers.AwaitHeld(ctx, site, ""); err != nil {
			t.Fatalf("waiting for the signed erasure before delivery: %v", err)
		}
	}

	// Read the committed erasure through the writer's EVS client. The reader
	// only exposes held entries and the continuation of an already-open scan.
	erasures, err := writerRepo.ReadErasures(ctx, 0)
	if err != nil || len(erasures) != 1 || erasures[0] == nil {
		t.Fatalf("reading the sole durable erasure before hint delivery: %v", err)
	}
	erase := erasures[0]
	if erase.Version == 0 || erase.PushId == (sidecar.Id{}) || erase.ErasureId == (sidecar.Id{}) || erase.EraserSidecarId != writerId {
		t.Fatalf("the sole signed erasure is not the writer's own push: version %d, push %s, erasure %s, eraser %s",
			erase.Version, erase.PushId, erase.ErasureId, erase.EraserSidecarId)
	}
	if len(erase.Keys) != 1 || !passiveVaultErasureNames(erase, targetCopy) {
		t.Fatalf("the sole signed erasure names %d keys, want the requested note's alone; it names the other note's: %t",
			len(erase.Keys), passiveVaultErasureNames(erase, controlCopy))
	}
	// the note is a document of the vault's search index, so its key goes first and the erasure is complete only
	// after the CUT that lists the document (RECORD.md 8, DESIGN 11.12)
	if erase.Complete || erase.Completion {
		t.Fatalf("the first ERASE of an indexed note says complete=%t, completion=%t", erase.Complete, erase.Completion)
	}
	live(target, targetText)
	live(control, controlText)
	if topicVersion() != controlHint {
		t.Fatal("the reader's topic advanced before the erasure's hint was released")
	}
	// The cursor's one-hit internal page fills before it can report EOF. The
	// normal wait lets this continuation collect the terminal empty page too.
	stillOpen, err := call(sidecar.SearchToolArgs{Cursor: probe})
	if err != nil || !stillOpen.Status.Complete || len(stillOpen.Hits) != 1 {
		t.Fatalf("control cursor before delivery returned complete=%t with %d hits: %v", stillOpen.Status.Complete, len(stillOpen.Hits), err)
	}
	title := checkHit(stillOpen.Hits[0])
	if title == probeFirst || stillOpen.Hits[0].Doc.Key != docKeys[title] {
		t.Fatal("the control cursor did not retain the other original hit")
	}
	t.Log("the target erasure committed while both the cached body and control cursor remained live")
	if err := barriers.Release(beforeHint); err != nil {
		t.Fatal(err)
	}

	// The writer remains held before its later record publication. Observe
	// the verified commit and cached removal without a fresh reader query.
	awaitChange(eraseRef, erase.Version, erase.PushId)
	if topicVersion() <= controlHint {
		t.Fatal("the signed erasure did not advance the reader's actual hint topic")
	}
	awaitPassiveVaultT3(t, ctx, "passive erasure in the record cache", func(context.Context) (bool, error) {
		entry, ok := read.Entry(vault, target.EntryId)
		_, complete := read.Streams(vault)
		return complete && ok && entry != nil && entry.State == sidecar.RecordEntryErased, nil
	})
	erased, _ := read.Entry(vault, target.EntryId)
	if erased.Leaf != target.Leaf || erased.Header == nil || len(erased.SignedBytes) == 0 ||
		len(erased.Body) != 0 || len(erased.Salt) != 0 || len(erased.Sealed) != 0 || !read.Erased(vault, target.EntryId) {
		t.Fatal("the reader did not keep the signed header and discard the erased body material")
	}
	live(control, controlText)
	if !clock.Now().Equal(now) {
		t.Fatal("application time changed during the passive update")
	}
	stale, err := call(sidecar.SearchToolArgs{Cursor: open, WaitMs: &wait})
	var rpcErr *sidecar.DaemonRpcError
	if !errors.As(err, &rpcErr) || rpcErr.Code != sidecar.DaemonRpcFailed ||
		rpcErr.Message != sidecar.ErrSearchCursorExpired.Error() || len(stale.Hits) != 0 {
		t.Fatalf("continuing the cursor after passive erasure: %v", err)
	}
	fresh, err := call(request)
	if err != nil || !fresh.Status.Complete || len(fresh.Hits) != 1 ||
		checkHit(fresh.Hits[0]) != controlText || fresh.Hits[0].Doc.Key != docKeys[controlText] {
		t.Fatalf("a new search did not retain exactly the unaffected note: %v", err)
	}

	if err := barriers.Release(beforeRecord); err != nil {
		t.Fatal(err)
	}
	select {
	case <-eraseDone:
	case <-ctx.Done():
		t.Fatalf("waiting for the writer's finished erasure: %v", ctx.Err())
	}
	if eraseErr != nil || eraseResult == nil || eraseResult.LogId != vault || eraseResult.ErasureId != erase.ErasureId ||
		!slices.Equal(eraseResult.Erased, []sidecar.Id{target.EntryId}) || len(eraseResult.Missing) != 0 {
		t.Fatalf("the writer did not finish the same erasure: %+v, %v", eraseResult, eraseErr)
	}
	if index := eraseResult.Index; index == nil || index.DocumentCount != 1 || index.CardCount != 0 || !index.Fenced ||
		!index.Completed || index.Unproven || index.Waiting {
		t.Fatalf("the vault's search index did not take its part, the one document cut and the erasure completed: %+v", index)
	}
	// every ERASE of the finished erasure: the first alone destroyed the note's key, none names the other note's, and the
	// last alone says complete
	erasures, err = writerRepo.ReadErasures(ctx, 0)
	if err != nil || len(erasures) < 2 || erasures[0].PushId != erase.PushId {
		t.Fatalf("reading the %d ERASEs of the finished erasure: %v", len(erasures), err)
	}
	for index, one := range erasures {
		last := index == len(erasures)-1
		if one == nil {
			t.Fatalf("ERASE %d of %d is empty", index+1, len(erasures))
		}
		if one.ErasureId != erase.ErasureId || one.EraserSidecarId != writerId || one.Complete != last {
			t.Fatalf("ERASE %d of %d: erasure %s by %s, complete=%t", index+1, len(erasures), one.ErasureId, one.EraserSidecarId, one.Complete)
		}
		if passiveVaultErasureNames(one, controlCopy) {
			t.Fatalf("ERASE %d of %d names the other note's key", index+1, len(erasures))
		}
		if 0 < index && !one.Completion && passiveVaultErasureNames(one, targetCopy) {
			t.Fatalf("ERASE %d of %d destroys the requested note's key again", index+1, len(erasures))
		}
	}
	live(control, controlText)
	var body bytes.Buffer
	if _, err := writerRepo.ReadHead(ctx, &sidecar.EvsReadArgs{RefId: &writerRef, Path: controlCopy.Path, Fresh: true}, &body); err != nil || body.Len() == 0 {
		t.Fatalf("the store no longer serves the other note's file: %d bytes, %v", body.Len(), err)
	}
	// the erased note's signed file stays, and the store holds its body's key no more: only the key goes (RECORD.md 8)
	body.Reset()
	if _, err := writerRepo.ReadHead(ctx, &sidecar.EvsReadArgs{RefId: &writerRef, Path: targetCopy.Path, Fresh: true}, &body); err != nil ||
		body.Len() == 0 || bytes.Contains(body.Bytes(), []byte(targetText)) {
		t.Fatalf("the erased note's signed file did not stay, sealed: %d bytes, %v", body.Len(), err)
	}
	if held(targetCopy) || !held(controlCopy) {
		t.Fatalf("the store holds the erased note's key: %t, and the other note's: %t", held(targetCopy), held(controlCopy))
	}
	t.Log("verified the passive signed ERASE on real services, cursor expiry, and the surviving signed note")
}

// Whether erase names the key that copy's body is sealed under.
func passiveVaultErasureNames(erase *sidecar.EvsErasure, copy *sidecar.RecordEntryCopy) bool {
	return slices.ContainsFunc(erase.Keys, func(key *sidecar.EvsErasedKey) bool {
		return key != nil && key.SlotId == copy.SlotId && uint32(key.KeyIndex) == copy.KeyIndex
	})
}

func dialPassiveVaultT3(t testing.TB, ctx context.Context, network sidecar.Id, reader *sidecar.Sidecar) (*sidecar.DaemonClient, func()) {
	t.Helper()
	directory, err := os.MkdirTemp("/tmp", "ur-passive-")
	if err != nil {
		t.Fatal(err)
	}
	// The test name plus t.TempDir may exceed the Unix socket path length.
	t.Cleanup(func() { os.RemoveAll(directory) })
	socketPath := filepath.Join(directory, "s")
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: "test", StateDirectory: directory, SocketPath: socketPath, Home: directory,
		Local: sidecar.DefaultSidecarSettings().LocalSettings, Version: sidecar.Version,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	closeDaemon := func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("the control daemon did not stop cleanly: %v", err)
		}
	}
	handedOff := false
	defer func() {
		if !handedOff {
			closeDaemon()
		}
	}()
	if err := daemon.AddSidecar(network, reader); err != nil {
		t.Fatal(err)
	}
	for _, method := range sidecar.DaemonSearchMethods(nil) {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	client, err := sidecar.DialDaemon(ctx, socketPath, &sidecar.DaemonHello{
		Mode: sidecar.DaemonModeControl, Cwd: directory, Version: sidecar.Version,
	})
	if err != nil {
		t.Fatal(err)
	}
	handedOff = true
	return client, func() {
		client.Close()
		closeDaemon()
	}
}
