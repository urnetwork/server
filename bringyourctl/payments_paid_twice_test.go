package main

// `bringyourctl payments paid-twice` (payments_paid_twice.go): the list, a decision shown and one written, and what it
// refuses. Every network and subscription is synthetic.

import (
	"bytes"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

func paymentsPaidTwiceTestRun(t testing.TB, args ...string) (exit int, stdout string, stderr string) {
	t.Helper()
	opts, err := parseUpgradePlanArgs(append([]string{"payments", "paid-twice"}, args...))
	if err != nil {
		t.Fatal(args, err)
	}
	t.Cleanup(server.Testing_ReleasePgReadOnly)
	var out, errOut bytes.Buffer
	exit = paymentsPaidTwiceCommand(opts, &out, &errOut)
	server.Testing_ReleasePgReadOnly()
	return exit, out.String(), errOut.String()
}

// A decision needs its reason, and a commit needs a decision.
func TestPaymentsPaidTwiceCommandLine(t *testing.T) {
	for _, args := range [][]string{{"--decided=sub_synthetic"}, {"--reason=refunded"}, {"--commit"}} {
		if _, err := parseUpgradePlanArgs(append([]string{"payments", "paid-twice"}, args...)); err == nil {
			t.Errorf("%v parsed", args)
		}
	}
}

func TestPaymentsPaidTwiceListsAndDecides(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		requires := func(step string, want int, contains string, args ...string) {
			t.Helper()
			exit, stdout, stderr := paymentsPaidTwiceTestRun(t, args...)
			if exit != want || !strings.Contains(stdout+stderr, contains) {
				t.Fatalf("%s: exit %d, %q, %q, want %d and %q", step, exit, stdout, stderr, want, contains)
			}
		}
		requires("an empty list", 0, "0 waiting\n")
		paidTwice := &model.PaidTwice{
			NetworkId: server.NewId(), Plan: model.PaidTwicePlanCompute, SubscriptionId: "sub_synthetic_second", FirstSubscriptionId: "sub_synthetic_first",
			InvoiceId: "in_synthetic_second",
		}
		if err := model.AddPaidTwice(t.Context(), paidTwice); err != nil {
			t.Fatal(err)
		}
		line := "network_id=" + paidTwice.NetworkId.String() + " plan=compute second_subscription=sub_synthetic_second invoice=in_synthetic_second first_subscription=sub_synthetic_first\n"
		requires("the list", 0, line+"1 waiting\n")
		requires("a reason that is no tag", 2, "--reason", "--decided=sub_synthetic_second", "--reason=they asked for it")
		requires("another subscription", 1, "sub_synthetic_first", "--decided=sub_synthetic_first", "--reason=refunded")
		requires("a decision shown", 0, "nothing was written", "--decided=sub_synthetic_second", "--reason=refunded")
		requires("still on the list", 0, "1 waiting\n")
		requires("a decision written", 0, "decided sub_synthetic_second reason=refunded\n", "--decided=sub_synthetic_second", "--reason=refunded", "--commit")
		requires("decided", 0, "0 waiting\n")
		requires("decided again", 1, "sub_synthetic_second", "--decided=sub_synthetic_second", "--reason=kept", "--commit")
	})
}
