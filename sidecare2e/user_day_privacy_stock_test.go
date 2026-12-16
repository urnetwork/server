//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The stock DAY-3 replay counts a separate file-listener withdrawal only
// after the scheduled NAS absence and sender retry have recovered.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

// The runner checks the exported fields. The other fields choose where the
// additional cut happens and which established file and reader witness it.
type userDay3StockQualification struct {
	Case    string `json:"case"`
	Leg     string `json:"leg"`
	Variant string `json:"variant"`
	Seed    string `json:"seed"`
	Chaos   bool   `json:"chaos"`
	Faults  int    `json:"faults"`

	afterExport bool
	reader      int
	object      int
}

// A seed alone does not qualify a direct run. The stock stack supplies the
// leg, variant, decimal seed and explicit chaos mode together.
func userDay3StockQualificationFor(t testing.TB) *userDay3StockQualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("the DAY-3 schedule requires the default stack variant, an explicit chaos mode and a decimal seed")
	}
	// Successive seeds exercise both sides of export and both admitted readers.
	return &userDay3StockQualification{
		Case: "DAY-3", Leg: leg, Variant: variant, Seed: seedText, Chaos: chaos == "1",
		afterExport: seed%2 == 0, reader: int(seed / 2 % 2), object: int(seed % 2),
	}
}

// Reports only after the whole fixture, including its privacy scan, passed.
func (self *userDay3StockQualification) report(t *testing.T, extraFaults int) {
	t.Helper()
	if self == nil || t.Failed() || t.Skipped() {
		return
	}
	wantFaults := 0
	if self.Chaos {
		wantFaults = 1
	}
	if extraFaults != wantFaults {
		t.Fatalf("the DAY-3 schedule verified %d extra faults for chaos=%t", extraFaults, self.Chaos)
	}
	self.Faults = extraFaults
	payload, err := json.Marshal(self)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("SIDECAR_E2E_QUALIFICATION %s", payload)
}

// One file an existing authorized device reads through the NAS socket.
type userDay3StockFile struct {
	reader  *sidecar.Sidecar
	key     *sidecar.EvsRepoKey
	object  *userHomeStoreObject
	content string
}

// Withdraws only the file listener. The same real MX registration and the
// already delivered signed mailbox file stay available through the cut.
func checkUserDay3StockFileCut(ctx context.Context, t testing.TB, nas, phone *sidecart3.T3Device,
	phoneMail *sidecar.MailClient, mailRetry *userDay3MailRetry, active *userHomeStoreHolder,
	reopen func() *userHomeStoreHolder, probe userDay3StockFile) *userHomeStoreHolder {
	t.Helper()
	nasCore := nas.Sidecar()
	identity := nasCore.Identity()
	beforeClient := newUserHomeStoreClient(probe.reader, identity)
	defer beforeClient.CloseIdleConnections()
	before := requireUserHomeStoreGet(ctx, t, beforeClient, probe.object)
	requireUserHomeStoreContent(t, probe.key, probe.object, before, probe.content)
	mailListenId := mailRetry.awaitReceiver(ctx, t, identity.ClientId)

	active.close(t)
	requireUserHomeStoreOffline(ctx, t, beforeClient, probe.object)
	if nas.Sidecar() != nasCore || mailRetry.awaitReceiver(ctx, t, identity.ClientId) != mailListenId {
		t.Fatal("the extra file fault interrupted the same NAS mail listener")
	}
	mailRetry.verifyRecovered(ctx, t, phone.Sidecar(), phoneMail)
	requireUserHomeStoreOffline(ctx, t, beforeClient, probe.object)

	restored := reopen()
	verified := false
	defer func() {
		if !verified {
			restored.close(t)
		}
	}()
	afterClient := newUserDay3StockRecoveredStoreClient(probe.reader, identity)
	defer afterClient.CloseIdleConnections()
	after := requireUserHomeStoreGet(ctx, t, afterClient, probe.object)
	requireUserHomeStoreContent(t, probe.key, probe.object, after, probe.content)
	if !bytes.Equal(after, before) || mailRetry.awaitReceiver(ctx, t, identity.ClientId) != mailListenId {
		t.Fatal("the extra recovery changed the original sealed file or mail listener")
	}
	verified = true
	return restored
}

// Retries only the missing-listener result while the real registration
// converges. The authenticated connection that succeeds serves the GET.
func newUserDay3StockRecoveredStoreClient(reader *sidecar.Sidecar, identity *sidecar.SidecarIdentity) *http.Client {
	client := newUserHomeStoreClient(reader, identity)
	transport := client.Transport.(*http.Transport)
	dial := transport.DialContext
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		wait, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		tick := time.NewTicker(150 * time.Millisecond)
		defer tick.Stop()
		for {
			conn, err := dial(wait, network, address)
			if !errors.Is(err, sidecar.ErrSocketNoListener) {
				return conn, err
			}
			select {
			case <-wait.Done():
				return nil, errors.Join(err, wait.Err())
			case <-tick.C:
			}
		}
	}
	return client
}
