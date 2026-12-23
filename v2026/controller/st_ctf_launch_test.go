package controller

// st_ctf_launch_test.go — st.yml's ctf blocks as the launch's vault kit writes
// them (st_ctf_launch_db_test.go's ctfLaunchBlock) stand as the taskworker
// reads them. The database tests run the driver on them.

import (
	"bytes"
	"testing"

	"github.com/urfoundation/sn/v2026/amendment"
)

// §11.2: the kit's shadow block (a stand-in carry, the draw secret key and
// the configured version 3 line) and its live block (the created carry and
// the same key, no line) read back as written. The live block without the
// key stands too: the driver refuses the version 3 entry for it instead
// (TestStCtfLaunchLiveWithoutTheKeySendsNothing).
func TestStCtfLaunchKitBlocksParse(t *testing.T) {
	captureLedgerV2Alerts(t)
	line, err := amendment.NewCaptureTheFlagMixed(945, 25, ctfTestNoId, 11, ctfLaunchShadowCarry, ctfLaunchAwardCapAlpha).Line()
	if err != nil {
		t.Fatal(err)
	}
	shadow := ctfLaunchConfig(t, ctfLaunchShadowBlock(ctfLaunchShadowCarry, ctfTestDrawSecretKey, line))
	if shadow.Ctf.Mode != StCtfModeShadow || shadow.Ctf.CarryAddress != ctfLaunchShadowCarry || !bytes.Equal(shadow.Ctf.DrawSecretKey, ctfTestDrawSecretKey) ||
		len(shadow.Ctf.AmendmentLines) != 1 || shadow.Ctf.AmendmentLines[0] != line ||
		shadow.Ctf.PotCaptureAlertRao != stCtfDefaultPotCaptureAlertRao || len(shadow.Ctf.DrandUrls) != len(stCtfDefaultDrandUrls) {
		t.Fatalf("shadow block %+v", shadow.Ctf)
	}
	live := ctfLaunchConfig(t, ctfLaunchLiveBlock(ctfTestCarry, ctfTestDrawSecretKey))
	if live.Ctf.Mode != StCtfModeLive || live.Ctf.CarryAddress != ctfTestCarry || !bytes.Equal(live.Ctf.DrawSecretKey, ctfTestDrawSecretKey) || len(live.Ctf.AmendmentLines) != 0 {
		t.Fatalf("live block %+v", live.Ctf)
	}
	if keyless := ctfLaunchConfig(t, ctfLaunchLiveBlock(ctfTestCarry, nil)); keyless.Ctf.Mode != StCtfModeLive || keyless.Ctf.DrawSecretKey != nil {
		t.Fatalf("live block without the key %+v", keyless.Ctf)
	}
	// the same key derives the same secrets in both modes
	shadowSecret, _ := stCtfDrawSecret(shadow, 13)
	liveSecret, err := stCtfDrawSecret(live, 13)
	if err != nil || !bytes.Equal(shadowSecret, liveSecret) {
		t.Fatalf("the secrets differ between the blocks: %v", err)
	}
}
