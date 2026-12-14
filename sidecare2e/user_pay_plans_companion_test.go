//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

const (
	userPay6PaidWrite        = "Pro lifted the two caps and signed bytes were readable"
	userPay6PendingDowngrade = "signed downgrade preference kept Pro active"
	userPay6RefundRead       = "signed refund replay restored Community caps and retained signed bytes"
	userPay6ChildResult      = "SIDECAR_PAY6_COMPANION_CHILD "
	userPay6QuotaSetupRuns   = 4 // Initial EVS plus the three original quota refreshes.
)

var userPay6Checkpoints = [...]string{userPay6PaidWrite, userPay6PendingDowngrade, userPay6RefundRead}

// This diagnostic is distinct from the unscheduled PAY-6 row. It does not
// prove Team store billing, approved seat proration, four other service quotas,
// or standing-name suspension and renewal within the signed billing journey.
func TestPay6SyntheticHostedCompanion(t *testing.T) {
	companion := readUserPay6Companion(t)
	requireUserHomeDowngradePrivateNetwork(t)
	child, ranChild := runComputeLedgerStripeTestWithWorld(t, nil, newComputeLedgerWorld, func(ctx context.Context, world *computeLedgerStripeFixture) {
		runUserPay6Plans(ctx, world, companion)
		companion.evidence.EvsTotal = world.Block(WorldBlockEvs).RunCount()
	})
	companion.report(t, child, ranChild)
}

type userPay6Companion struct {
	seed       string
	chaos      bool
	checkpoint string
	evidence   userPay6Evidence
}

type userPay6Evidence struct {
	Seed        string   `json:"seed"`
	Checkpoint  string   `json:"checkpoint"`
	Stages      []string `json:"stages"`
	FileVersion uint64   `json:"file_version"`
	Faults      int      `json:"faults"`
	DuringHTTP  int      `json:"during_http"`
	EvsBefore   int      `json:"evs_before"`
	EvsAfter    int      `json:"evs_after"`
	EvsTotal    int      `json:"evs_total"`
}

func readUserPay6Companion(t testing.TB) *userPay6Companion {
	t.Helper()
	seedText, seeded := os.LookupEnv("SIDECAR_PAY6_COMPANION_SEED")
	mode, modeSet := os.LookupEnv("SIDECAR_PAY6_COMPANION_MODE")
	if !seeded && !modeSet {
		t.Skip("synthetic hosted companion requires the separate private fixture launcher")
	}
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if (mode != "steady" && mode != "evs-outage") || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("PAY-6 companion needs a canonical decimal seed and an explicit steady or evs-outage mode")
	}
	checkpoint := userPay6Checkpoints[seed%uint64(len(userPay6Checkpoints))]
	return &userPay6Companion{seed: seedText, chaos: mode == "evs-outage", checkpoint: checkpoint,
		evidence: userPay6Evidence{Seed: seedText, Checkpoint: checkpoint}}
}

func (self *userPay6Companion) stage(stage string) {
	if self != nil {
		self.evidence.Stages = append(self.evidence.Stages, stage)
	}
}

// The SDK talks to the same real mounted API as the replay, through a
// loopback-only HTTP forwarder limited to this single public purchase route.
func requireUserPay6SdkCredit(ctx context.Context, world *computeLedgerStripeFixture, bearer, proof, want string) {
	t := world.t
	t.Helper()
	origin, err := url.Parse(world.apiOrigin())
	if err != nil {
		t.Fatal(err)
	}
	forward := &httputil.ReverseProxy{Transport: world.T3().Api().Transport(),
		Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(origin) }}
	mux := http.NewServeMux()
	mux.Handle("POST "+userPayAppleReportPath, forward)
	ingress := httptest.NewServer(mux)
	defer ingress.Close()
	settings := connect.DefaultClientStrategySettings()
	settings.EnableResilient = false
	allowed := ingress.Listener.Addr().String()
	settings.DialContextSettings = &connect.DialContextSettings{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != allowed {
			return nil, errors.New("PAY-6 SDK may only reach the private purchase forwarder")
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}}
	strategy := connect.NewClientStrategy(ctx, settings)
	defer strategy.Close()
	api := sdk.NewApi(ctx, strategy, ingress.URL)
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := api.CloseAndWait(closeCtx); err != nil {
			t.Error(err)
		}
	}()
	api.SetByJwt(strings.TrimPrefix(bearer, "Bearer "))
	result, err := api.VerifyAppleTransactionSyncWithContext(ctx, &sdk.VerifyAppleTransactionArgs{SignedTransaction: proof})
	if err != nil || result == nil || result.Status != want || !sdk.IsPurchaseReportTerminal(result.Status) {
		t.Fatalf("the SDK did not receive the verified App Store purchase status %q: %v", want, err)
	}
}

// Exactly one outage is added at the seeded checkpoint. The same enrolled
// phone freshly verifies the laptop's exact signed revisions before and after.
func (self *userPay6Companion) checkpointAt(ctx context.Context, world *computeLedgerStripeFixture, checkpoint string,
	phone, laptop *sidecart3.T3Device, reader *sidecar.EvsRepo, path, contents string, ack *sidecar.EvsWriteResult, tier model.NetworkTier,
) {
	if self == nil || checkpoint != self.checkpoint {
		return
	}
	t := world.t
	t.Helper()
	if self.evidence.FileVersion != 0 {
		t.Fatal("PAY-6 reached its selected checkpoint twice")
	}
	instance := phone.Sidecar()
	phoneId, writer := instance.Identity(), laptop.Sidecar().Identity()
	if phoneId == nil || writer == nil || phoneId.NetworkId != writer.NetworkId || phoneId.SidecarId == writer.SidecarId ||
		!instance.Admitted() {
		t.Fatal("PAY-6 needs the independent admitted phone and the original laptop signer")
	}
	args := &sidecar.EvsReadArgs{Path: path, Fresh: true, MaxByteCount: int64(len(contents))}
	read := func() (*sidecar.EvsFileInfo, []byte, error) {
		current := phone.Sidecar().Identity()
		if phone.Sidecar() != instance || current == nil || current.SidecarId != phoneId.SidecarId ||
			current.ClientId != phoneId.ClientId || current.Generation != phoneId.Generation || !instance.Admitted() {
			t.Fatal("PAY-6 switched phone identity during the seeded checkpoint")
		}
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body bytes.Buffer
		open := reader.ReadHead
		if args.Version != 0 {
			open = reader.ReadVersion
		}
		file, err := open(window, args, &body)
		return file, body.Bytes(), err
	}
	before, body, err := read()
	if err != nil || before == nil || before.RefId == (sidecar.Id{}) || before.Path != path || before.Version == 0 ||
		before.Version != ack.PathVersion || before.CommitVersion != ack.Version || before.PushId != ack.PushId ||
		before.SignerSidecarId != writer.SidecarId || before.ClientId != writer.ClientId || string(body) != contents {
		t.Fatalf("PAY-6 could not independently verify the exact signed file at %s: %v", checkpoint, err)
	}
	self.evidence.FileVersion = before.Version
	evs, gkm, broker := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm), world.Block(worldBlockComputeLedger)
	self.evidence.EvsBefore = evs.RunCount()
	self.evidence.EvsAfter = self.evidence.EvsBefore
	if !self.chaos {
		return
	}
	gkmRuns, brokerRuns := gkm.RunCount(), broker.RunCount()
	args.RefId, args.Version = &before.RefId, before.Version
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop only the private PAY-6 EVS block: %v", err)
	}
	file, empty, err := read()
	refusal, ok := sidecar.EvsErrorOf(err)
	if file != nil || len(empty) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("PAY-6 did not observe a retryable EVS 503 and zero bytes during the outage: %v", err)
	}
	if _, ready := evs.Status(); ready || evs.RunCount() != self.evidence.EvsBefore || gkm.RunCount() != gkmRuns || broker.RunCount() != brokerRuns {
		t.Fatal("the PAY-6 fault must stop only the owned EVS block")
	}
	self.evidence.DuringHTTP = refusal.Status
	devices, storage := int64(userPay6ProDevices), int64(userPay6ProStorage)
	if tier == model.NetworkTierFree {
		devices, storage = userPay6FreeDevices, userPay6FreeStorage
	}
	requireUserPay6Limits(ctx, t, world.World, phone, tier, devices, storage)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart PAY-6 EVS on the same private stores: %v", err)
	}
	self.evidence.EvsAfter = evs.RunCount()
	if self.evidence.EvsAfter != self.evidence.EvsBefore+1 || gkm.RunCount() != gkmRuns || broker.RunCount() != brokerRuns {
		t.Fatal("PAY-6 did not start exactly one replacement for the owned EVS block")
	}
	after, recovered, err := read()
	if err != nil || after == nil || after.RefId != before.RefId || after.Path != before.Path ||
		after.Version != before.Version || after.CommitVersion != before.CommitVersion || after.PushId != before.PushId ||
		after.SignerSidecarId != before.SignerSidecarId || after.ClientId != before.ClientId || !bytes.Equal(recovered, body) {
		t.Fatalf("PAY-6 did not recover the same laptop-signed revision on the same phone: %v", err)
	}
	requireUserPay6Limits(ctx, t, world.World, phone, tier, devices, storage)
	self.evidence.Faults++
}

// The parent accepts exactly one valid completion record from its own child.
// This diagnostic does not emit a stock runner qualification.
func (self *userPay6Companion) report(t *testing.T, child []byte, ranChild bool) {
	t.Helper()
	if self == nil {
		return
	}
	faults, status := 0, 0
	if self.chaos {
		faults, status = 1, http.StatusServiceUnavailable
	}
	valid := func(evidence userPay6Evidence) bool {
		before := userPay6QuotaSetupRuns - 1
		if self.checkpoint == userPay6RefundRead {
			before++
		}
		return evidence.Seed == self.seed && evidence.Checkpoint == self.checkpoint && evidence.FileVersion > 0 &&
			evidence.Faults == faults && evidence.DuringHTTP == status && evidence.EvsBefore == before &&
			evidence.EvsAfter == before+faults && evidence.EvsTotal == userPay6QuotaSetupRuns+faults &&
			slices.Equal(evidence.Stages, []string{"community device and storage refusal", userPay6PaidWrite,
				userPay6PendingDowngrade, userPay6RefundRead, "stripe invoice replay", "UTC meter 3/5/4, then zero recent seats"})
	}
	if !ranChild {
		if !valid(self.evidence) {
			t.Fatalf("PAY-6 child did not verify its original assertions and the selected checkpoint: %+v", self.evidence)
		}
		payload, err := json.Marshal(self.evidence)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("%s%s\n", userPay6ChildResult, payload)
		return
	}
	var evidence userPay6Evidence
	found := false
	for line := range strings.SplitSeq(string(child), "\n") {
		if payload, ok := strings.CutPrefix(line, userPay6ChildResult); ok {
			if found || json.Unmarshal([]byte(payload), &evidence) != nil || !valid(evidence) {
				t.Fatal("PAY-6 Stripe child returned a duplicate or invalid completion record")
			}
			found = true
		}
	}
	if !found {
		t.Fatal("PAY-6 Stripe child did not report its selected checkpoint")
	}
	payload, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("SIDECAR_PAY6_COMPANION_WITNESS %s", payload)
}
