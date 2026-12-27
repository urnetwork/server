package model

import (
	"context"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/smtpedgeservice"

	"github.com/urnetwork/server"
)

// Any mail but the test network's is answered from memory, with no Redis in reach.
func TestSmtpTestAddressAsksNothingForOtherMail(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	hash := smtpedgeservice.SmtpMessageIdHash("aaaaaaaaaaaaaaaaaaaaaaaaaa@n1.root.example")
	settings := DefaultSmtpEdgeStoreSettings()
	settings.TestDomain = "test.root.example"
	for _, store := range []*SmtpEdgeStore{NewSmtpEdgeStore(nil), NewSmtpEdgeStore(settings)} {
		for _, domain := range []string{"n1.root.example", "est.root.example", "c1.test.root.example", ""} {
			if address, hold, err := store.TestSendingAddress(ctx, domain, hash); address.IsValid() || hold || err != nil {
				t.Fatalf("%q: %v, %t, %v", domain, address, hold, err)
			}
		}
	}
	// and the test network's own waits when Redis does not answer
	if _, _, err := NewSmtpEdgeStore(settings).TestSendingAddress(ctx, "test.root.example", hash); err == nil {
		t.Fatal("no answer from Redis let the message go")
	}
}

// The domain is that of the file that the monitor and cli/mailcheck read.
func TestSmtpTestDomainIsTheCheckFiles(t *testing.T) {
	for file, want := range map[string]string{
		"network_domain: Test.root.example\nsocket: /srv/x/s\n": "test.root.example",
		"socket: /srv/x/s\n":  "",
		"network_domain: [\n": "",
	} {
		pop := server.Config.PushSimpleResource(MailAuthFileName, []byte(file))
		domain := LoadSmtpTestDomain()
		pop()
		if domain != want {
			t.Errorf("%q gave %q", file, domain)
		}
	}
}

// A message waits for its address, takes the same one at each try, and says which one it took. One that nobody names
// an address for goes on by itself after the hold.
func TestSmtpTestAddressNamedAndTaken(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultSmtpEdgeStoreSettings()
		settings.TestDomain = "test.root.example"
		store := NewSmtpEdgeStore(settings)
		const messageId = "bbbbbbbbbbbbbbbbbbbbbbbbbb@test.root.example"
		hash := smtpedgeservice.SmtpMessageIdHash(messageId)
		if address, hold, err := store.TestSendingAddress(ctx, "test.root.example", hash); address.IsValid() || !hold || err != nil {
			t.Fatalf("before it is named: %v, %t, %v", address, hold, err)
		}
		if taken, err := SmtpTestSendingAddressTaken(ctx, messageId); taken.IsValid() || err != nil {
			t.Fatalf("taken before it is named: %v, %v", taken, err)
		}
		named := netip.MustParseAddr("192.0.2.11")
		if err := NameSmtpTestSendingAddress(ctx, messageId, named); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if address, hold, err := store.TestSendingAddress(ctx, "test.root.example", hash); address != named || hold || err != nil {
				t.Fatalf("once named: %v, %t, %v", address, hold, err)
			}
		}
		if taken, err := SmtpTestSendingAddressTaken(ctx, messageId); taken != named || err != nil {
			t.Fatalf("taken: %v, %v", taken, err)
		}
		if err := NameSmtpTestSendingAddress(ctx, "", named); err == nil {
			t.Error("an address for no message")
		}
		if err := NameSmtpTestSendingAddress(ctx, messageId, netip.Addr{}); err == nil {
			t.Error("no address for a message")
		}

		other := smtpedgeservice.SmtpMessageIdHash("cccccccccccccccccccccccccc@test.root.example")
		_, seen, _ := smtpTestAddressKeys(other)
		server.Redis(ctx, func(r server.RedisClient) {
			asked := server.NowUtc().Add(-smtpTestAddressHold - time.Second)
			if err := r.Set(ctx, seen, strconv.FormatInt(asked.UnixMilli(), 10), time.Minute).Err(); err != nil {
				t.Fatal(err)
			}
		})
		if address, hold, err := store.TestSendingAddress(ctx, "test.root.example", other); address.IsValid() || hold || err != nil {
			t.Fatalf("past the hold: %v, %t, %v", address, hold, err)
		}
	})
}
