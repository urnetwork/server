package handlers

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/startifact"
)

const maximumSnEvidenceBytes = 64 * 1024 * 1024

const defaultSnHistoryPageObjects = 256

// Swappable boundaries let handler tests force exact storage interleavings
// while production uses the configured controller and blob store.
var (
	publishSnEvidence       = controller.StPublishEvidence
	loadSnEvidenceBlobStore = server.LoadBlobStore
	loadSnArtifactBlobStore = server.LoadBlobStore
)

// SnSetWallet backs `POST /sn/wallet` (sn/PLAN.md §5): sets the caller
// network's subnet claim coldkey. Network JWT auth; the ss58 format is
// validated in the controller.
func SnSetWallet(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.SnSetWallet, w, r)
}

// SnPoolClaim backs `GET /sn/pool/claim?epoch=N` (sn/PLAN.md §5): the
// caller network's merkle pool-payout claim. `epoch` is optional and
// defaults to the latest finalized epoch (epoch 0 is a real epoch, so only
// absence defaults). Provider JWT auth selects its original contribution. An explicit legacy_coldkey
// selects public committed legacy proof bytes, never current-wallet ownership.
func SnPoolClaim(w http.ResponseWriter, r *http.Request) {
	poolClaim := &controller.SnPoolClaimArgs{LegacyColdkey: r.URL.Query().Get("legacy_coldkey")}
	if epochStr := r.URL.Query().Get("epoch"); epochStr != "" {
		epoch, err := strconv.ParseUint(epochStr, 10, 64)
		if err != nil {
			http.Error(w, "Bad epoch.", http.StatusBadRequest)
			return
		}
		poolClaim.Epoch = &epoch
	}
	impl := func(clientSession *session.ClientSession) (*controller.SnPoolClaimResult, error) {
		return controller.SnPoolClaim(poolClaim, clientSession)
	}
	router.WrapRequireAuth(impl, w, r)
}

// SnEpoch backs `GET /sn/epoch`: the contract epoch clock mirrored from
// chain so clients do not need their own RPC. No auth by design (matching
// the connect binding) — the state is global chain-clock state with nothing
// per-caller in it.
func SnEpoch(w http.ResponseWriter, r *http.Request) {
	router.WrapNoAuth(controller.SnEpoch, w, r)
}

// SnArtifact serves immutable canonical bytes by their sha256 content hash.
// The hash is rechecked before any bytes are returned so a corrupt object
// store cannot silently provide a different payout tree.
//
// A hash the store holds no payout artifact under is 404. Only a store that
// fails to answer, or stored bytes that fail their recheck, are 502. On
// 2026-11-09..18 this route answered 350-750 502s a day and no 200, and every
// lookup sampled was of the v1 sweep record's hash, which vault1 commits as
// epoch 4's artifact hash: the sdk claim reader asks for it here, and the
// record is a ledger object, served by /sn/ledger/object.
func SnArtifact(w http.ResponseWriter, r *http.Request) {
	store, ok := loadSnArtifactBlobStore()
	if !ok {
		http.Error(w, "Artifact store unavailable.", http.StatusServiceUnavailable)
		return
	}
	hash := r.URL.Query().Get("hash")
	if _, err := startifact.ContentKey(store, hash); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	artifact, b, err := startifact.Read(r.Context(), store, hash)
	if err != nil {
		if server.IsBlobNotFound(err) {
			http.Error(w, "No payout artifact has this hash. A ledger object, such as the v1 sweep record, is read from /sn/ledger/object.", http.StatusNotFound)
			return
		}
		http.Error(w, "Artifact unavailable or failed integrity.", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ETag", `"`+artifact.ContentHash+`"`)
	w.Header().Set("Cache-Control", "public, immutable, max-age=31536000")
	_, _ = w.Write(b)
}

// SnLedgerObject backs `GET /sn/ledger/object?hash=sha256:<hex>`: an
// immutable settlement v2 ledger object (VERSION2-FINAL.md §8.3). Public.
func SnLedgerObject(w http.ResponseWriter, r *http.Request) {
	controller.SnLedgerObject(w, r)
}

// SnLedgerAccount backs `GET /sn/ledger/account?coldkey=<ss58|0x hex>`: the
// coldkey's settlement v2 account in every pool, with its claim proof
// (VERSION2-FINAL.md §8.3), per pool with partial=true, and otherwise without
// a capture the flag pool that cannot be read (sn/api/operator.yml). Public.
func SnLedgerAccount(w http.ResponseWriter, r *http.Request) {
	controller.SnLedgerAccount(w, r)
}

// SnClaimRelay backs `GET /sn/claim-relay[?partial=true]`: per account of the
// caller's network's coldkeys, in each of the operator's pools, what is
// pending, why, and whether Claim now can be tapped.
func SnClaimRelay(w http.ResponseWriter, r *http.Request) {
	partial, _ := strconv.ParseBool(r.URL.Query().Get("partial"))
	args := &controller.SnClaimRelayArgs{Partial: partial}
	impl := func(clientSession *session.ClientSession) (*controller.SnClaimRelayResult, error) {
		return controller.SnClaimRelayWithArgs(args, clientSession)
	}
	router.WrapRequireAuth(impl, w, r)
}

// SnClaimRelayClaimNow backs `POST /sn/claim-relay/claim-now`: queues one of the
// network's coldkeys for the relay's next pass.
func SnClaimRelayClaimNow(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.SnClaimRelayClaimNow, w, r)
}

// SnArtifactHistory lists immutable artifact keys under a deployment/netuid
// prefix. It intentionally returns public object identifiers, never signer or
// vault material.
func SnArtifactHistory(w http.ResponseWriter, r *http.Request) {
	store, ok := server.LoadBlobStore()
	if !ok {
		http.Error(w, "Artifact store unavailable.", http.StatusServiceUnavailable)
		return
	}
	epochRaw := r.URL.Query().Get("epoch")
	noIDRaw := r.URL.Query().Get("no_id")
	prefix, err := payoutArtifactHistoryPrefix(
		store.Prefix(),
		r.URL.Query().Get("deployment_id"),
		r.URL.Query().Get("netuid"),
		epochRaw,
		noIDRaw,
	)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	limit, startAfter, err := snHistoryPageQuery(r, prefix)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	pagedStore, ok := store.(server.PagedBlobStore)
	if !ok {
		http.Error(w, "Artifact history unavailable.", http.StatusServiceUnavailable)
		return
	}
	objects, more, err := pagedStore.ListPage(r.Context(), prefix, startAfter, limit)
	if err != nil {
		http.Error(w, "Artifact history unavailable.", http.StatusBadGateway)
		return
	}
	if err := validateSnArtifactHistoryPage(objects, more, prefix, startAfter, limit, epochRaw, noIDRaw); err != nil {
		http.Error(w, "Artifact history integrity failure.", http.StatusBadGateway)
		return
	}
	type historyObject struct {
		Key         string `json:"key"`
		Size        int64  `json:"size"`
		ContentHash string `json:"content_hash"`
	}
	publicObjects := make([]historyObject, len(objects))
	for i, object := range objects {
		hash := strings.TrimSuffix(filepath.Base(object.Key), filepath.Ext(object.Key))
		decoded, decodeErr := hex.DecodeString(hash)
		if decodeErr != nil || len(decoded) != 32 || hash != strings.ToLower(hash) || filepath.Ext(object.Key) != ".json" {
			http.Error(w, "Artifact history integrity failure.", http.StatusBadGateway)
			return
		}
		publicObjects[i] = historyObject{Key: object.Key, Size: object.Size, ContentHash: "sha256:" + strings.ToLower(hash)}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	nextAfter := ""
	if more && 0 < len(objects) {
		nextAfter = objects[len(objects)-1].Key
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"schema":     "urnetwork-payout-artifact-history-v1",
		"objects":    publicObjects,
		"more":       more,
		"next_after": nextAfter,
	})
}

func payoutArtifactHistoryPrefix(blobPrefix, deploymentRaw, netuidRaw, epochRaw, noIDRaw string) (string, error) {
	deployment := cleanArtifactSegment(deploymentRaw)
	if deployment == "" {
		return "", fmt.Errorf("deployment_id is required and must be one safe segment")
	}
	netuid, err := strconv.ParseUint(strings.TrimSpace(netuidRaw), 10, 16)
	if err != nil || netuid == 0 {
		return "", fmt.Errorf("netuid must be a nonzero uint16")
	}
	parts := []string{blobPrefix, "st", "v1", "history", deployment, strconv.FormatUint(netuid, 10)}
	if strings.TrimSpace(epochRaw) == "" {
		if strings.TrimSpace(noIDRaw) != "" {
			return "", fmt.Errorf("no_id requires epoch")
		}
		return filepath.ToSlash(filepath.Join(parts...)) + "/", nil
	}
	epoch, err := strconv.ParseUint(strings.TrimSpace(epochRaw), 10, 64)
	if err != nil {
		return "", fmt.Errorf("epoch must be a uint64")
	}
	parts = append(parts, strconv.FormatUint(epoch, 10))
	if strings.TrimSpace(noIDRaw) != "" {
		noID, noIDErr := strconv.ParseUint(strings.TrimSpace(noIDRaw), 10, 64)
		if noIDErr != nil || noID == 0 {
			return "", fmt.Errorf("no_id must be a nonzero uint64")
		}
		parts = append(parts, strconv.FormatUint(noID, 10))
	}
	return filepath.ToSlash(filepath.Join(parts...)) + "/", nil
}

// SnEvidence accepts and serves the generic signed release history envelope.
// POST authorization is the configured operator artifact signature, checked
// together with chain/deployment/netuid by the controller.
//
// GET answers 404 for a hash no stored object holds. A client-key
// registration is stored only once a validator observes its client
// (controller.StRegisterClientKey): until then its hash answers 404, and a
// registration may also be removed again once it is old (bringyourctl
// evidence move-flat --remove-created-before). No reader depends on finding
// one here first: validators receive registrations inline from the
// observation routes, which store every registration they answer with.
func SnEvidence(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		body, err := readSnEvidenceBytes(r.Body, maximumSnEvidenceBytes)
		if err != nil || len(body) == 0 {
			http.Error(w, "Evidence body is required.", http.StatusBadRequest)
			return
		}
		published, err := publishSnEvidence(r.Context(), body)
		if err != nil {
			if server.IsBlobCapacityError(err) {
				http.Error(w, "Evidence storage capacity exhausted; check bucket quota and disk headroom.", http.StatusInsufficientStorage)
				return
			}
			http.Error(w, "Evidence rejected.", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(published)
		return
	}
	store, ok := loadSnEvidenceBlobStore()
	if !ok {
		http.Error(w, "Artifact store unavailable.", http.StatusServiceUnavailable)
		return
	}
	hash := r.URL.Query().Get("hash")
	if _, err := startifact.EvidenceContentKey(store, hash); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// the sharded key, then the legacy flat key of evidence written before it
	reader, err := startifact.OpenEvidenceContent(r.Context(), store, hash)
	if err != nil {
		http.Error(w, "Evidence not found.", http.StatusNotFound)
		return
	}
	operation := &snEvidenceReadOperation{writer: w}
	defer operation.close()
	b, envelope, readErr := readSnEvidenceEnvelopeWithAdmission(r.Context(), reader, operation.admit)
	if readErr != nil {
		if errors.Is(readErr, errSnEvidencePlanReadBusy) {
			http.Error(w, "Large evidence read busy.", http.StatusTooManyRequests)
			return
		}
		// OpenEvidenceContent answers for the sharded key only; a remote store
		// reports the legacy key it fell back to missing at this read
		if server.IsBlobNotFound(readErr) {
			http.Error(w, "Evidence not found.", http.StatusNotFound)
			return
		}
		http.Error(w, "Evidence read failed.", http.StatusBadGateway)
		return
	}
	if !strings.EqualFold(envelope.ContentHash, hash) {
		http.Error(w, "Evidence integrity failure.", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ETag", `"`+envelope.ContentHash+`"`)
	w.Header().Set("Cache-Control", "public, immutable, max-age=31536000")
	_, _ = w.Write(b)
}

// readSnEvidenceBytes reads one byte beyond the accepted boundary so neither
// an HTTP request nor a corrupt object can be silently accepted after truncation.
func readSnEvidenceBytes(reader io.Reader, maximumBytes int64) ([]byte, error) {
	if maximumBytes <= 0 {
		return nil, errors.New("evidence byte limit must be positive")
	}
	b, err := io.ReadAll(io.LimitReader(reader, maximumBytes+1))
	if err != nil {
		return nil, err
	}
	if maximumBytes < int64(len(b)) {
		return nil, errors.New("evidence exceeds byte limit")
	}
	return b, nil
}

// SnEvidenceHistory exposes one signed run's bounded, lexically paged history.
// Both kind and run id are mandatory so public callers cannot enumerate other
// campaigns or turn a small verifier query into an unbounded deployment scan.
func SnEvidenceHistory(w http.ResponseWriter, r *http.Request) {
	store, ok := loadSnEvidenceBlobStore()
	if !ok {
		http.Error(w, "Artifact store unavailable.", http.StatusServiceUnavailable)
		return
	}
	deployment := r.URL.Query().Get("deployment_id")
	netuidValue, err := strconv.ParseUint(r.URL.Query().Get("netuid"), 10, 16)
	if err != nil || netuidValue == 0 {
		http.Error(w, "deployment_id and numeric netuid are required.", http.StatusBadRequest)
		return
	}
	kind := r.URL.Query().Get("kind")
	runID := r.URL.Query().Get("run_id")
	if kind == "" || runID == "" {
		http.Error(w, "kind and run_id are required.", http.StatusBadRequest)
		return
	}
	if !startifact.EvidenceHistoryIndexed(kind) {
		http.Error(w, "This evidence kind has no history index; read it by content hash from /sn/evidence?hash=.", http.StatusBadRequest)
		return
	}
	prefix, err := startifact.EvidenceHistoryRunPrefix(store, deployment, uint16(netuidValue), kind, runID)
	if err != nil {
		http.Error(w, "Bad evidence history identity.", http.StatusBadRequest)
		return
	}
	limit, startAfter, err := snHistoryPageQuery(r, prefix)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var objects []server.BlobObject
	more := false
	contentHash := r.URL.Query().Get("hash")
	if runID == startifact.EvidenceLegacyDeploymentHistoryRunID && contentHash == "" {
		http.Error(w, "legacy deployment history requires an exact evidence hash.", http.StatusBadRequest)
		return
	}
	if contentHash != "" {
		if startAfter != "" {
			http.Error(w, "after is not valid with an exact evidence hash.", http.StatusBadRequest)
			return
		}
		historyKey, keyErr := startifact.EvidenceHistoryKey(store, deployment, uint16(netuidValue), kind, runID, contentHash)
		if keyErr != nil {
			http.Error(w, "Bad evidence content hash.", http.StatusBadRequest)
			return
		}
		reader, getErr := store.Get(r.Context(), historyKey)
		if getErr != nil {
			http.Error(w, "Evidence history object not found.", http.StatusNotFound)
			return
		}
		operation := &snEvidenceReadOperation{writer: w}
		defer operation.close()
		b, envelope, readErr := readSnEvidenceEnvelopeWithAdmission(r.Context(), reader, operation.admit)
		if readErr != nil {
			if errors.Is(readErr, errSnEvidencePlanReadBusy) {
				http.Error(w, "Large evidence history read busy.", http.StatusTooManyRequests)
				return
			}
			// a remote store opens a missing key and reports it at the first read
			if server.IsBlobNotFound(readErr) {
				http.Error(w, "Evidence history object not found.", http.StatusNotFound)
				return
			}
			http.Error(w, "Evidence history object unavailable.", http.StatusBadGateway)
			return
		}
		expectedContentHash := "sha256:" + strings.TrimSuffix(filepath.Base(historyKey), ".json")
		if envelope.DeploymentID != deployment || envelope.Netuid != uint16(netuidValue) || envelope.Kind != kind ||
			envelope.ContentHash != expectedContentHash || !evidenceHistoryRunMatches(envelope.RunID, runID) {
			http.Error(w, "Evidence history object failed integrity.", http.StatusBadGateway)
			return
		}
		objects = []server.BlobObject{{Key: historyKey, Size: int64(len(b))}}
	} else {
		pagedStore, paged := store.(server.PagedBlobStore)
		if !paged {
			http.Error(w, "Evidence history unavailable.", http.StatusServiceUnavailable)
			return
		}
		objects, more, err = pagedStore.ListPage(r.Context(), prefix, startAfter, limit)
		if err != nil {
			http.Error(w, "Evidence history unavailable.", http.StatusBadGateway)
			return
		}
		if err := validateSnEvidenceHistoryPage(objects, more, prefix, startAfter, limit); err != nil {
			http.Error(w, "Evidence history integrity failure.", http.StatusBadGateway)
			return
		}
	}
	nextAfter := ""
	if more && 0 < len(objects) {
		nextAfter = objects[len(objects)-1].Key
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"schema":     "urnetwork-release-evidence-history-v1",
		"objects":    objects,
		"more":       more,
		"next_after": nextAfter,
	})
}

// evidenceHistoryRunMatches maps the collision-free empty-run namespace back
// to the signed envelope. The legacy word remains readable only by exact hash;
// new empty-run publications use the underscore sentinel.
func evidenceHistoryRunMatches(envelopeRunID string, historyRunID string) bool {
	if historyRunID == startifact.EvidenceDeploymentHistoryRunID {
		return envelopeRunID == ""
	}
	return envelopeRunID == historyRunID || (historyRunID == startifact.EvidenceLegacyDeploymentHistoryRunID && envelopeRunID == "")
}

// validateSnHistoryPage treats the paged store as an integrity boundary for
// ordering and scope. Namespace-specific validators then enforce key grammar.
func validateSnHistoryPage(objects []server.BlobObject, more bool, prefix string, startAfter string, limit int) error {
	if limit < len(objects) || (more && len(objects) != limit) {
		return errors.New("invalid history page cardinality")
	}
	previousKey := startAfter
	for _, object := range objects {
		if object.Size < 0 || object.Key <= previousKey || !strings.HasPrefix(object.Key, prefix) ||
			filepath.ToSlash(filepath.Clean(object.Key)) != object.Key || strings.ContainsAny(object.Key, "\\\r\n\x00") {
			return errors.New("invalid history page object")
		}
		previousKey = object.Key
	}
	return nil
}

// validateSnEvidenceHistoryPage permits exactly one canonical hash filename
// below the already exact deployment/netuid/kind/run prefix.
func validateSnEvidenceHistoryPage(objects []server.BlobObject, more bool, prefix string, startAfter string, limit int) error {
	if err := validateSnHistoryPage(objects, more, prefix, startAfter, limit); err != nil {
		return err
	}
	for _, object := range objects {
		if err := validateSnHistoryHashFilename(strings.TrimPrefix(object.Key, prefix)); err != nil {
			return err
		}
	}
	return nil
}

// validateSnArtifactHistoryPage permits the exact numeric suffix implied by
// optional epoch/no-id selectors before the canonical content hash filename.
func validateSnArtifactHistoryPage(objects []server.BlobObject, more bool, prefix string, startAfter string, limit int, epochRaw string, noIDRaw string) error {
	if err := validateSnHistoryPage(objects, more, prefix, startAfter, limit); err != nil {
		return err
	}
	numericSegmentCount := 2
	if strings.TrimSpace(epochRaw) != "" {
		numericSegmentCount--
	}
	if strings.TrimSpace(noIDRaw) != "" {
		numericSegmentCount--
	}
	for _, object := range objects {
		segments := strings.Split(strings.TrimPrefix(object.Key, prefix), "/")
		if len(segments) != numericSegmentCount+1 {
			return errors.New("invalid artifact history path depth")
		}
		for i := 0; i < numericSegmentCount; i++ {
			value, err := strconv.ParseUint(segments[i], 10, 64)
			if err != nil || segments[i] != strconv.FormatUint(value, 10) || (i == numericSegmentCount-1 && value == 0) {
				return errors.New("invalid artifact history numeric segment")
			}
		}
		if err := validateSnHistoryHashFilename(segments[len(segments)-1]); err != nil {
			return err
		}
	}
	return nil
}

// validateSnHistoryHashFilename accepts the one canonical filename emitted by
// immutable content-addressed evidence and payout artifact publishers.
func validateSnHistoryHashFilename(filename string) error {
	hash := strings.TrimSuffix(filename, ".json")
	decoded, err := hex.DecodeString(hash)
	if err != nil || len(decoded) != 32 || hash != strings.ToLower(hash) || filename != hash+".json" {
		return errors.New("invalid history page content key")
	}
	return nil
}

// snHistoryPageQuery validates the common bounded-list cursor before either
// public history handler reaches its backing store.
func snHistoryPageQuery(r *http.Request, prefix string) (int, string, error) {
	limit := defaultSnHistoryPageObjects
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 || server.MaximumBlobListPageObjects < parsed {
			return 0, "", errors.New("bad artifact history limit")
		}
		limit = parsed
	}
	startAfter := r.URL.Query().Get("after")
	if startAfter != "" && (!strings.HasPrefix(startAfter, prefix) || filepath.ToSlash(filepath.Clean(startAfter)) != startAfter || strings.ContainsAny(startAfter, "\\\r\n\x00")) {
		return 0, "", errors.New("bad artifact history cursor")
	}
	return limit, startAfter, nil
}

func cleanArtifactSegment(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || strings.ContainsAny(v, "/\\.") {
		return ""
	}
	return v
}

// SnGetWallet backs `GET /sn/wallet`: every coldkey attached inside the
// caller's network (network-level and per provider client) and the
// session's effective wallet.
func SnGetWallet(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(controller.SnGetWallet, w, r)
}

// SnValidateWallet backs `POST /sn/wallet/validate`: syntax, chain existence
// and ban-list checks for an address the user is about to attach. No auth —
// the connect flow runs it before the account has a wallet, and the answer
// carries nothing per-account.
func SnValidateWallet(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputNoAuth(controller.SnValidateWallet, w, r)
}

// SnWalletDisconnectCode backs `POST /sn/wallet/disconnect-code`: emails the
// network owner the code that confirms a payout wallet disconnect. Network
// credential only (route_authz.go); the controller refuses an API key.
func SnWalletDisconnectCode(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.SnWalletDisconnectCode, w, r)
}

// SnWalletDisconnect backs `POST /sn/wallet/disconnect`: with the emailed
// code, removes the network's payout wallet connected without a consent.
func SnWalletDisconnect(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.SnWalletDisconnect, w, r)
}

// SnHead backs `GET /sn/head`: the caller network's Top 200 head-tier
// standing (server estimate + binding status).
func SnHead(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(controller.SnHead, w, r)
}

// SnHeadBinding backs `POST /sn/head/binding`: stores a device's fleet
// binding consent and returns the calldata the operator submits themselves.
func SnHeadBinding(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.SnHeadBinding, w, r)
}

// SnFleetDevice backs `GET /sn/fleet/device`: what a device of a claiming network is
// asked to do, which is almost always nothing. Client tokens only: a device asks for
// its own work.
func SnFleetDevice(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	args := &controller.SnFleetDeviceArgs{NeedConsent: query.Get("need_consent") == "1", Coldkey: query.Get("coldkey"), Hotkey: query.Get("hotkey")}
	impl := func(clientSession *session.ClientSession) (*controller.SnFleetDeviceResult, error) {
		return controller.GetSnFleetDevice(args, clientSession)
	}
	router.WrapRequireClient(impl, w, r)
}

// SnFleetDeviceSignature backs `POST /sn/fleet/device/signature`: a device's signature
// on its own binding, or why it refused.
func SnFleetDeviceSignature(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireClient(controller.SnFleetDeviceSignature, w, r)
}

// SnFleetDeviceBinding backs `GET /sn/fleet/device/binding`: a device's own binding on
// chain, for leaving it.
func SnFleetDeviceBinding(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireClient(controller.GetSnFleetDeviceBinding, w, r)
}

// SnFleetDeviceLeave backs `POST /sn/fleet/device/leave`: a device's signed revocation
// of its own binding, sent through the relay.
func SnFleetDeviceLeave(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireClient(controller.SnFleetDeviceLeave, w, r)
}

// SnFleetClaim backs `GET /sn/fleet/claim`: the network's Top 200 claim.
func SnFleetClaim(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(controller.GetSnFleetClaim, w, r)
}

// SnFleetAuthorize backs `POST /sn/fleet/authorization`: the coldkey's signed
// authorization of a hotkey.
func SnFleetAuthorize(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.SnFleetAuthorize, w, r)
}

// SnFleetHotkeySignatures backs `POST /sn/fleet/hotkey-signatures`: the hotkey's
// signatures on the newest manifest's bindings.
func SnFleetHotkeySignatures(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.SnFleetHotkeySignatures, w, r)
}

// SnFleetTopUp backs `POST /sn/fleet/top-up`: the network's one top-up.
func SnFleetTopUp(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(controller.SnFleetTopUp, w, r)
}

// GetAccountEpochs backs `GET /account/epochs?limit=N`: the caller network's
// finalized epochs, newest first, with points and pool share.
func GetAccountEpochs(w http.ResponseWriter, r *http.Request) {
	args := &controller.AccountEpochsArgs{}
	if limitStr := r.URL.Query().Get("limit"); limitStr != "" {
		limit, err := strconv.Atoi(limitStr)
		if err != nil || limit < 0 {
			http.Error(w, "Bad limit.", http.StatusBadRequest)
			return
		}
		args.Limit = limit
	}
	impl := func(clientSession *session.ClientSession) (*controller.AccountEpochsResult, error) {
		return controller.AccountEpochs(args, clientSession)
	}
	router.WrapRequireAuth(impl, w, r)
}
