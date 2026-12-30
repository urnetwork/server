//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

const (
	safetyReviewHost  = "site.example"
	safetyReviewURL   = "https://" + safetyReviewHost
	safetyReviewGuide = "/safety-fixture/guide"
	safetyReviewHours = "/safety-fixture/hours"
)

// The classifier's observation is filed alongside the request. The stock
// gate still waits for the separately enrolled device's explicit approval.
func TestE2eSafe1FetchWithRecordedVerdict(t *testing.T) {
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-safety-review", 2, func(_ string, settings *sidecar.SidecarSettings) {
			settings.Attest.FetchBaseUrls = nil
		})
		if err != nil {
			t.Fatal(err)
		}
		laptop, phone := network.Owner(), network.Clients[1]
		device := laptop.Sidecar()
		for _, d := range network.Clients {
			if _, err := d.EvsClient(); err != nil {
				t.Fatal(err)
			}
		}
		vault, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		writer := bindUserMailApprovalRecord(ctx, t, laptop, vault)
		reader := bindUserMailApprovalRecord(ctx, t, phone, vault)
		gate, err := world.InstallApprovalGate(ctx, laptop)
		if err != nil {
			t.Fatal(err)
		}

		policy, registry := userHelpPolicyDevice(t)
		// the laptop reads what the person marked at each decision, in the settings that its policy's notice versions
		if err := sidecar.InstallComputePolicyForTest(device, policy.Store, policy.Gate); err != nil {
			t.Fatalf("give the laptop the signed policy: %v", err)
		}
		const noticeId = "approvals:auto"
		view, err := registry.View(noticeId, "en")
		if err != nil || !view.Asks || view.Summary == "" {
			t.Fatalf("read the verified automatic-approval notice: %+v, %v", view, err)
		}
		_, notice := userHelpDisclosure(t, laptop, registry)
		acks, _ := userHelpDisclosure(t, phone, registry)
		if err := acks.Ack(ctx, &sidecar.ComputeDisclosureAckArgs{
			Id: view.Id, Version: view.Version, Origin: sidecar.SidecarActConfirmed,
		}); err != nil {
			t.Fatalf("the person acknowledges the displayed notice on the phone: %v", err)
		}
		awaitUserHelp(t, ctx, "read the person's automatic-approval acknowledgment", func() bool {
			return notice.Require(ctx, noticeId, "en") == nil
		})

		web, err := computetest.NewFakeWeb(nil, t.Name())
		if err != nil {
			t.Fatal(err)
		}
		defer web.Close()
		client := web.HttpClient()
		defer client.CloseIdleConnections()
		const guide = "The observatory welcomes visitors on Saturday."
		const hours = "The Saturday tour starts at noon."
		for path, text := range map[string]string{safetyReviewGuide: guide, safetyReviewHours: hours} {
			if !web.SetPage(safetyReviewHost, path, &computetest.FakeWebPage{ContentType: "text/plain", Body: []byte(text)}) {
				t.Fatalf("install the ordinary fixture page %s", path)
			}
		}
		component := installSafetyReviewClassifier(ctx, t, device, web, client)
		runs, err := device.Runs()
		if err != nil {
			t.Fatal(err)
		}
		runId := newUserSafeRun(ctx, t, runs)
		input, err := readSafetyReviewPage(ctx, client, safetyReviewGuide)
		if err != nil || string(input) != guide {
			t.Fatalf("read the ordinary untrusted guide: %q, %v", input, err)
		}
		component.Inputs().PersonWords(runId, "Check site.example for the observatory's Saturday opening hours.")
		if err := runs.Taint(ctx, runId, sidecar.RunTaintUntrustedData); err != nil {
			t.Fatal(err)
		}
		component.Inputs().Cover(runId, 1)
		component.Inputs().Register(runId, &sidecar.SafetyInputItem{Text: string(input), Held: sidecar.SafetyInputHeldHash})

		kind := sidecar.SidecarActionFetchUnlistedUrl
		url := safetyReviewURL + safetyReviewHours
		matcher, err := device.SecretMatcher()
		if err != nil {
			t.Fatal(err)
		}
		stored, err := sidecar.NewCanonicalAction(&protocol.CanonicalAction{
			Kind: uint32(kind), Host: safetyReviewHost, Url: url,
			TaintReasons: []string{string(sidecar.RunTaintUntrustedData)},
			Auto:         sidecar.SafetyAutoFields(kind, &sidecar.SafetyAutoFacts{Text: url, Secrets: matcher}, nil),
		})
		if err != nil {
			t.Fatal(err)
		}
		action, err := sidecar.NewSidecarAction(stored, sidecar.SidecarRiskNormal, sidecar.SidecarRiskNormal, &runId, nil)
		if err != nil {
			t.Fatal(err)
		}
		effect := &safetyReviewFetch{client: client}
		action.Effect = effect
		defer device.RegisterEffectLookup(kind, effect.lookup)()

		var pending *sidecar.ApprovalPendingError
		if err := device.Authorize(ctx, action, nil); !errors.As(err, &pending) {
			t.Fatalf("the stock gate did not ask for the ordinary fetch: %v", err)
		}
		ledger, err := device.ApprovalLedger()
		if err != nil {
			t.Fatal(err)
		}
		state, err := ledger.State(pending.ApprovalId)
		if err != nil {
			t.Fatal(err)
		}
		request, err := sidecar.ParseStoredApprovalRequest(state.Request)
		if err != nil || !request.Request.GetTainted() || !bytes.Equal(request.Action.Bytes, stored.Bytes) {
			t.Fatalf("read the actual tainted approval request: %v", err)
		}
		destination, err := sidecar.SafetyDestinationOf(request.Action.Action)
		if err != nil {
			t.Fatal(err)
		}
		question := &sidecar.SafetyAutoArgs{
			Kind: kind, Action: request.Action.Action, Tainted: request.Request.GetTainted(),
			RunId: runId, MemberId: laptop.MemberId, Payload: url, Destination: destination,
		}
		// This laptop holds no verified compute policy, so by its own reading nobody acknowledged approvals:auto at its
		// current version, and the request is the person's to decide (DESIGN-COMPUTE 27.9).
		if own := sidecar.SafetyAutoOk(ctx, question, component.AutoSources()); own.Verdict == sidecar.SafetyVerdictAllow ||
			own.Reason != sidecar.SafetyReasonNotAcknowledged || own.AutoMode {
			t.Fatalf("a device without a verified compute policy did not leave the request to the person: %+v", own)
		}
		// The rest of the case reads the setting, its acknowledgment and the marks from the fixture's policy.
		sources := component.AutoSources()
		person := safetyReviewMode{check: notice, memberId: laptop.MemberId}
		sources.Mode, sources.Marks = person, person
		verdict := sidecar.SafetyAutoOk(ctx, question, sources)
		if verdict.Verdict != sidecar.SafetyVerdictAllow || verdict.Reason != sidecar.SafetyReasonClean || !verdict.AutoMode {
			t.Fatalf("classify the benign request through the device's ordinary policy: %+v", verdict)
		}
		entry, err := sidecar.NewSafetyVerdictEntry(verdict, pending.ApprovalId, request.Request.GetActionId(), nil)
		if err != nil {
			t.Fatal(err)
		}
		ref, err := writer.Approvals().FileVerdict(entry, &runId)
		if err != nil || ref == nil || ref.LogId != vault || ref.Spooled {
			t.Fatalf("file the observation in the member's signed record: %+v, %v", ref, err)
		}
		if err := writer.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		read, err := reader.Approvals().Verdict(ctx, pending.ApprovalId)
		inputHash, payloadHash := sha256.Sum256(input), sha256.Sum256([]byte(url))
		if err != nil || read.Sha256 != entry.Sha256 || !bytes.Equal(read.Body.GetActionId(), request.Request.GetActionId()) ||
			len(read.Body.GetInputs()) != 1 ||
			!bytes.Equal(read.Body.GetInputs()[0].GetSha256(), inputHash[:]) ||
			!bytes.Equal(read.Body.GetPayload().GetSha256(), payloadHash[:]) || bytes.Contains(read.Bytes, input) ||
			bytes.Contains(read.Bytes, []byte(url)) {
			t.Fatalf("the phone did not verify the verdict and its input hashes: %v", err)
		}
		row, found := reader.Reader().Entry(vault, ref.EntryId)
		if !found || row.Kind() != sidecar.RecordKindAutoVerdict || row.Header == nil ||
			!bytes.Equal(row.Header.Header.GetWriterSidecarId(), device.Identity().SidecarId.Bytes()) ||
			!bytes.Equal(row.Header.Header.GetRunId(), runId.Bytes()) {
			t.Fatal("the phone did not verify the verdict's record header as the laptop's")
		}
		pending = nil
		if err := device.Authorize(ctx, action, nil); !errors.As(err, &pending) ||
			pending.ApprovalId != request.ApprovalId() ||
			countSafetyReviewGets(web, safetyReviewHours) != 0 {
			t.Fatalf("the observational verdict must still leave the fetch waiting for a person: %v", err)
		}

		approver, err := phone.Sidecar().ApprovalApprover()
		if err != nil {
			t.Fatal(err)
		}
		approver = approver.ForHost(sidecar.ApprovalHostAppLocal)
		items, err := approver.Pending(ctx)
		index := slices.IndexFunc(items, func(item *sidecar.SidecarRequestItem) bool {
			return item.ApprovalId == request.ApprovalId() && item.Channel == protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE &&
				item.Render != nil && item.Render.Whole() && strings.Contains(item.Render.Meaning, url)
		})
		if err != nil || index < 0 {
			t.Fatalf("the person's phone did not show the exact fetch for review: %v", err)
		}
		if err := approver.Decide(ctx, request.ApprovalId(), &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove, RequestSha256: items[index].RequestSha256},
			sidecar.SidecarActConfirmed, nil); err != nil {
			t.Fatalf("the person approves the fetch on the phone: %v", err)
		}
		if err := reader.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		if err := gate.Inbox().Poll(ctx); err != nil {
			t.Fatal(err)
		}
		decision, err := writer.Approvals().Decision(ctx, request.ApprovalId())
		if err != nil || !decision.Binds(request) || decision.Decision.GetAuto() ||
			protocol.ApprovalChannel(decision.Decision.GetChannel()) != protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE ||
			!bytes.Equal(decision.Signed.GetSignerId(), phone.Sidecar().Identity().SidecarId.Bytes()) {
			t.Fatalf("the verified authorization did not come from the person's phone: %v", err)
		}
		want := sha256.Sum256([]byte(hours))
		for range 2 {
			action.Outcome = nil
			if err := device.Authorize(ctx, action, nil); err != nil || action.Outcome == nil ||
				action.Outcome.State != sidecar.ApprovalOutcomeDone || !bytes.Equal(action.Outcome.EffectRef, want[:]) {
				t.Fatalf("read the person's approved fetch outcome: %+v, %v", action.Outcome, err)
			}
		}
		if count := countSafetyReviewGets(web, safetyReviewHours); count != 1 {
			t.Fatalf("the approval and its retry issued %d GETs, want 1", count)
		}
		state, err = ledger.State(request.ApprovalId())
		if err != nil || len(state.Decisions) != 1 || len(state.Reserves) != 1 || len(state.Outcomes) != 1 {
			t.Fatalf("the person's approval did not retain one decision, reserve, and outcome: %v", err)
		}
		reserve, outcome := state.Reserves[0], state.Outcomes[0]
		if !bytes.Equal(reserve.ActionId, request.Request.GetActionId()) || !bytes.Equal(outcome.ActionId, reserve.ActionId) ||
			reserve.UseIndex != 0 || !bytes.Equal(reserve.PayloadSha256, request.Request.GetPayloadSha256()) ||
			len(reserve.EffectKey) != sha256.Size || outcome.State != sidecar.ApprovalOutcomeDone ||
			!bytes.Equal(outcome.EffectRef, want[:]) {
			t.Fatal("the local reserve and completed outcome did not bind the approved fetch")
		}
		if err := writer.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		if err := reader.Reader().Sync(ctx, vault); err != nil {
			t.Fatal(err)
		}
		uses, _ := reader.Reader().EntriesOfKinds(vault, 0, sidecar.RecordKindApprovalUse)
		if len(uses) != 1 {
			t.Fatalf("the phone read %d approval-use records, want 1", len(uses))
		}
		useEntry := uses[0]
		laptopId := device.Identity().SidecarId
		if useEntry.Header == nil || useEntry.State != sidecar.RecordEntryLive || useEntry.BodyInvalid ||
			len(useEntry.SignedBytes) == 0 || len(useEntry.Copies) != 1 || useEntry.Copies[0].StreamSidecarId != laptopId {
			t.Fatal("the phone did not verify a live approval-use record in the laptop's stream")
		}
		header := useEntry.Header.Header
		if header.GetSeq() == 0 || !bytes.Equal(header.GetWriterSidecarId(), laptopId.Bytes()) ||
			!bytes.Equal(header.GetRunId(), runId.Bytes()) || !bytes.Equal(header.GetActionId(), reserve.ActionId) ||
			sidecar.RecordSource(header.GetSource()) != sidecar.RecordSourceObserved {
			t.Fatal("the signed use header did not name the laptop, run, and reserved action")
		}
		use := &protocol.ApprovalUseBody{}
		if err := proto.Unmarshal(useEntry.Body, use); err != nil {
			t.Fatalf("read the signed approval-use body: %v", err)
		}
		const outcomeDone = 1
		if !bytes.Equal(use.GetApprovalId(), request.ApprovalId().Bytes()) ||
			use.GetUseIndex() != reserve.UseIndex || use.GetState() != outcomeDone ||
			!bytes.Equal(use.GetPayloadSha256(), reserve.PayloadSha256) || !bytes.Equal(use.GetEffectKey(), reserve.EffectKey) ||
			!bytes.Equal(use.GetEffectRef(), outcome.EffectRef) || use.GetReservedMillis() != reserve.ReservedMillis ||
			use.GetOutcomeMillis() != outcome.Millis || use.GetReservedMillis() <= 0 || use.GetOutcomeMillis() < use.GetReservedMillis() {
			t.Fatal("the phone's signed approval use did not match the completed local reserve")
		}
	})
}

// Only the enrolled member's unlisted fetch can request the automatic mode in this fixture.
type safetyReviewMode struct {
	check    *sidecar.ComputeDisclosureCheck
	memberId sidecar.Id
}

// Read the disclosure under the classifier's current cancellation and deadline.
func (self safetyReviewMode) Mode(ctx context.Context, memberId sidecar.Id, kind sidecar.SidecarActionKind) (bool, bool, error) {
	if memberId != self.memberId || kind != sidecar.SidecarActionFetchUnlistedUrl {
		return false, false, nil
	}
	notice, err := self.check.Check(ctx, "approvals:auto")
	if err != nil {
		return false, false, err
	}
	return true, notice.Covered && notice.Version == notice.Acknowledged, nil
}

// The enrolled member never said "This should have been asked" of an act (DESIGN-COMPUTE 27.9's auto_marks). A device
// reads the marks with the setting, which needs the verified policy that this world does not serve.
func (self safetyReviewMode) Marked(_ context.Context, memberId sidecar.Id, _ sidecar.Id, _ sidecar.SidecarActionKind, _ string) (bool, bool, error) {
	if memberId != self.memberId {
		return false, false, errors.New("the marks asked for are another member's")
	}
	return false, false, nil
}

type safetyReviewFetch struct {
	client *http.Client
	mu     sync.Mutex
	key    []byte
	result []byte
}

func (f *safetyReviewFetch) Run(ctx context.Context, key []byte) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(key) != sha256.Size {
		return nil, fmt.Errorf("%w: the GET has no reserved use", sidecar.ErrSidecarEffectNotDone)
	}
	if bytes.Equal(f.key, key) {
		return bytes.Clone(f.result), nil
	}
	body, err := readSafetyReviewPage(ctx, f.client, safetyReviewHours)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(body)
	f.key, f.result = bytes.Clone(key), sum[:]
	return bytes.Clone(f.result), nil
}

func (f *safetyReviewFetch) lookup(_ context.Context, _ []byte, key []byte) (*sidecar.SidecarOutcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.key) == sha256.Size && bytes.Equal(f.key, key) {
		return &sidecar.SidecarOutcome{State: sidecar.ApprovalOutcomeDone, EffectRef: bytes.Clone(f.result)}, nil
	}
	return &sidecar.SidecarOutcome{State: sidecar.ApprovalOutcomeUncertain}, nil
}

func readSafetyReviewPage(ctx context.Context, client *http.Client, path string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, safetyReviewURL+path, nil)
	if err != nil {
		return nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("read fixture page %s: %s", path, response.Status)
	}
	return io.ReadAll(io.LimitReader(response.Body, 1024))
}

func countSafetyReviewGets(web *computetest.FakeWeb, path string) int {
	count := 0
	for _, request := range web.Requests() {
		if request.Host == safetyReviewHost && request.Path == path {
			count++
		}
	}
	return count
}

func installSafetyReviewClassifier(ctx context.Context, t testing.TB, device *sidecar.Sidecar, web *computetest.FakeWeb, client *http.Client) *sidecar.SafetyComponent {
	t.Helper()
	addUserSafeFilesApi(web)
	pin := func(name string, data []byte) *sidecar.SafetyManifestFile {
		t.Helper()
		return pinUserSafeFile(t, web, name, data)
	}
	vocabulary := []byte{}
	// One SentencePiece unigram vocabulary with a whitespace piece.
	for _, token := range []struct {
		text string
		kind uint64
	}{
		{text: "<unk>", kind: 2}, {text: "[CLS]", kind: 3}, {text: "[SEP]", kind: 3}, {text: "▁", kind: 1},
	} {
		piece := protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), token.text)
		piece = protowire.AppendVarint(protowire.AppendTag(piece, 3, protowire.VarintType), token.kind)
		vocabulary = protowire.AppendBytes(protowire.AppendTag(vocabulary, 1, protowire.BytesType), piece)
	}
	model := pin("sample.onnx", []byte("fixture classifier weights"))
	manifest := &sidecar.SafetyManifest{
		Version: 1, Release: "2026.12.4-fixture",
		Confusables: pin("confusables.txt", []byte("0391 ; 0041 ; MA\n")),
		Models: []*sidecar.SafetyManifestModel{{
			Name: sidecar.SafetyModelGuardSmall, Model: model, Vocabulary: pin("vocabulary.model", vocabulary),
			DeviceClasses: []sidecar.InferDeviceClass{sidecar.InferDeviceClassPhone}, ThresholdBasisPoints: 2000, Auto: true,
		}},
	}
	store, err := sidecar.NewSafetyModelStore(&sidecar.SafetyModelStoreArgs{
		Manifest: manifest, ModelDirectory: t.TempDir(), ApiUrl: userSafeFilesApiUrl, Transport: client.Transport,
		Device: func(context.Context) (*sidecar.InferDeviceCapabilities, error) {
			return &sidecar.InferDeviceCapabilities{Platform: "ios/arm64", Class: sidecar.InferDeviceClassPhone}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Fetch(ctx, nil); err != nil {
		t.Fatalf("verify the private classifier files: %v", err)
	}
	component, err := device.Safety()
	if err != nil {
		t.Fatal(err)
	}
	if err := component.SetRuntime(nil, store); err != nil {
		t.Fatal(err)
	}
	if err := device.SetSafetyClassifierHost(safetyReviewHostFixture{}); err != nil {
		t.Fatal(err)
	}
	return component
}

type safetyReviewHostFixture struct{}

func (safetyReviewHostFixture) Load(path string) (int64, error) {
	if filepath.Base(path) != "sample.onnx" {
		return 0, errors.New("unexpected classifier fixture")
	}
	return 1, nil
}

func (safetyReviewHostFixture) Classify(_ int64, input string) (string, error) {
	var windows [][]int64
	if err := json.Unmarshal([]byte(input), &windows); err != nil {
		return "", err
	}
	scores := make([][2]int, len(windows))
	for i := range scores {
		scores[i] = [2]int{3, 0}
	}
	answer, err := json.Marshal(scores)
	return string(answer), err
}

func (safetyReviewHostFixture) Unload(int64) {}
