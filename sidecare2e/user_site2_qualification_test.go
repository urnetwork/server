//go:build sidecar_e2e && sidecar_pending && !windows

package sidecare2e

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
)

const site2NodeOutage = "TestPageDownloadResumesAfterModelApiUnavailable"

func checkSite2Node(t *testing.T) {
	t.Helper()
	names := []string{
		"TestPageDownloadResumesAfterConnectionDrop",
		"TestPageDownloadResumesAfterReload",
		"TestPageDownloadRefetchesAlteredChunk",
		"TestPageExplainsWhyADeviceCannotUseTheLocalModel",
		"TestPageClassifierWaitsForPassingBench",
	}
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant := os.Getenv("SIDECAR_E2E_VARIANT")
	mode, modeSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !modeSet {
		runSiteNode(t, false, names...)
		return
	}
	seedText := os.Getenv("SIDECAR_E2E_SEED")
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "node" || (mode != "0" && mode != "1") || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("SITE-2 scheduling requires the Node stack variant, a canonical decimal seed, and an explicit chaos mode")
	}
	chaos := mode == "1"
	if chaos {
		names = append(names, site2NodeOutage)
	}
	output := runSiteNode(t, false, names...)
	faults := 0
	if chaos {
		faults = checkSite2NodeOutage(t, seed, seedText, output)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"SITE-2","leg":"stack","variant":"node","seed":%q,"chaos":%t,"faults":%d}`, seedText, chaos, faults)
}

// Only the exact Node child can report the fixture's interrupted transfer.
func checkSite2NodeOutage(t *testing.T, seed uint64, seedText string, output []byte) int {
	t.Helper()
	const marker = "SIDECAR_E2E_SITE2_TRANSFER "
	const packageName = "github.com/urnetwork/sidecar/sidecartest/computetest"
	dec := json.NewDecoder(bytes.NewReader(output))
	var faults int
	for {
		var event struct{ Package, Test, Action, Output string }
		if err := dec.Decode(&event); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("read the Node transfer evidence: %v", err)
		}
		_, text, found := strings.Cut(event.Output, marker)
		if !found {
			continue
		}
		var proof struct {
			Seed       string `json:"seed"`
			Faults     int    `json:"faults"`
			Chunk      int    `json:"chunk"`
			HTTPStatus int    `json:"status"`
			Bytes      int64  `json:"bytes"`
			Model      string `json:"model_sha256"`
			Index      string `json:"index_sha256"`
		}
		if err := json.Unmarshal([]byte(text), &proof); err != nil || faults != 0 ||
			event.Package != packageName || event.Test != site2NodeOutage || event.Action != "output" || proof.Seed != seedText ||
			proof.Faults != 1 || proof.Chunk != 1+int(seed%3) || proof.HTTPStatus != http.StatusServiceUnavailable || proof.Bytes <= 0 {
			t.Fatalf("invalid Node transfer evidence: %q, %v", text, err)
		}
		for _, pin := range []string{proof.Model, proof.Index} {
			digest, err := hex.DecodeString(pin)
			if err != nil || len(digest) != 32 {
				t.Fatal("the recovered model and its index must have SHA-256 pins")
			}
		}
		faults = proof.Faults
		t.Logf("SITE-2 same Node page recovered the pinned model: %s", strings.TrimSpace(text))
	}
	if faults != 1 {
		t.Fatal("the full Node run did not prove one model transfer outage and recovery")
	}
	return faults
}
