package controller

import (
	"context"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// Collects what this process writes to stderr while run executes. The
// descriptor is redirected rather than os.Stderr, so concurrent writers keep
// their file. glog writes synchronously, so every line run produced is
// captured when it returns. Under go test -json the testing package points
// os.Stderr at os.Stdout, so glog then writes through descriptor 1.
func captureControllerStderr(t testing.TB, run func()) string {
	t.Helper()
	capture, err := os.CreateTemp(t.TempDir(), "stderr-*")
	if err != nil {
		t.Fatal(err)
	}
	defer capture.Close()
	descriptor := 2
	if os.Stderr == os.Stdout {
		descriptor = 1
	}
	original, err := unix.Dup(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Dup2(int(capture.Fd()), descriptor); err != nil {
		unix.Close(original)
		t.Fatal(err)
	}
	var captured []byte
	func() {
		defer func() {
			// restore first, so a failing run still reports to the real stderr
			if err := unix.Dup2(original, descriptor); err != nil {
				t.Errorf("restore stderr: %v", err)
			}
			unix.Close(original)
			captured, _ = os.ReadFile(capture.Name())
		}()
		run()
	}()
	return string(captured)
}

// The line that records a data purchase names the product and the amounts,
// never the buyer: it used to log the buyer's email unmasked, with the line
// item's json and its stripe ids (owner 2026-12-08: "Make no logs true - logs
// should not include unhashed ids").
func TestStripeBalanceCodeLineLogsNoBuyerIdentifier(t *testing.T) {
	installSyntheticPro(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		messages := newOutboxTestSender()
		previousSender := GetAWSMessageSender()
		SetMessageSender(messages)
		defer SetMessageSender(previousSender)

		prevSkus := stripeSkusFunc
		stripeSkusFunc = func() map[string]*Sku {
			return map[string]*Sku{
				"prod_synthetic_1tib": {
					FeeFraction:                   0.3,
					BalanceByteCountHumanReadable: "1tib",
				},
			}
		}
		defer func() { stripeSkusFunc = prevSkus }()

		networkId := server.NewId()
		testingCreatePaymentNetworkRow(ctx, networkId)

		// the buyer requireDataPurchaseMessages expects
		purchaseEmail := "buyer@example.invalid"
		lineItemId := "li_syntheticbuyer0001"
		stripeSessionId := "cs_test_syntheticbuyer0001"
		lineItems := []*StripeLineItem{
			{
				Id:          lineItemId,
				AmountTotal: 300,
				Currency:    "usd",
				Quantity:    1,
				Price:       &StripeLineItemProduct{Product: "prod_synthetic_1tib"},
			},
		}

		logged := captureControllerStderr(t, func() {
			err := stripeFulfillCheckoutLineItems(ctx, stripeSessionId, lineItems, purchaseEmail, &networkId, "")
			connect.AssertEqual(t, err, nil)
		})
		requireDataPurchaseMessages(t, messages, 1)

		if !strings.Contains(logged, "[sub]create balance code: prod_synthetic_1tib x1 (300 usd)") {
			t.Fatalf("the data purchase was not logged as a product and amounts: %q", logged)
		}
		for _, raw := range []string{purchaseEmail, lineItemId, stripeSessionId} {
			if strings.Contains(logged, raw) {
				t.Errorf("the data purchase logged %q: %q", raw, logged)
			}
		}
	})
}
