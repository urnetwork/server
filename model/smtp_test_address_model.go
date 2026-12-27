package model

import (
	"context"
	"encoding/hex"
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/sidecar/smtpedgeservice"

	"github.com/urnetwork/server"
)

// The sending address of one message of the daily delivery test (§15.9.1's canary; QD-2238). An edge dials from the
// address with the fewest connections, so the test could not prove every address. cli/mailcheck names the address of a
// message here once the test network queued it, and smtpedge asks before it dials (smtpedgeservice's
// test_sending_address.go).
//
// Only mail from the domain in config's mail_auth.yml is ever looked up, URnetwork's own test network's, and the
// edge's gate has held the domain to the ticket's network by then. For any other mail the answer comes from memory and
// asks Redis nothing. Nobody but a holder of the platform's Redis can name an address, and the edge takes it only out
// of its own sending set. A key holds an address of ours and a Message-ID's hash.
//
//	{smt_<hash>}         the address cli/mailcheck named
//	{smt_<hash>}_seen    when an edge first asked, in Unix milliseconds
//	{smt_<hash>}_taken   the address an edge took, which the test reads before it believes a result
//
// A message nobody names an address for, as one a person writes from the test network, waits smtpTestAddressHold and
// then goes as any mail does.

// The file under config/<env> that the site's monitor, cli/mailcheck and smtpedge all read.
const MailAuthFileName = "mail_auth.yml"

const (
	// Past the day of the test, and past its mail's last look.
	smtpTestAddressTimeout = 48 * time.Hour
	// How long a message waits for its address. cli/mailcheck names it within a second of the send.
	smtpTestAddressHold = 5 * time.Minute
	// One question's bound.
	smtpTestAddressCallTimeout = 5 * time.Second
)

var errSmtpTestAddress = errors.New("the test mail's sending address can't be named")

// The domain the test network's mail comes from, of mail_auth.yml, in lower case; "" where the file is absent or doesn't
// read, and then no mail is the test's.
func LoadSmtpTestDomain() string {
	resource, err := server.Config.SimpleResource(MailAuthFileName)
	if err != nil {
		return ""
	}
	var file struct {
		NetworkDomain string `yaml:"network_domain"`
	}
	if resource.UnmarshalYamlE(&file) != nil {
		return ""
	}
	return strings.ToLower(file.NetworkDomain)
}

// The keys of one message, in one slot.
func smtpTestAddressKeys(messageIdHash []byte) (named string, seen string, taken string) {
	named = "{smt_" + hex.EncodeToString(messageIdHash) + "}"
	return named, named + "_seen", named + "_taken"
}

// Names the sending address of the test network's message messageId, for smtpTestAddressTimeout.
func NameSmtpTestSendingAddress(ctx context.Context, messageId string, address netip.Addr) error {
	hash := smtpedgeservice.SmtpMessageIdHash(messageId)
	if len(hash) == 0 || !address.IsValid() {
		return errSmtpTestAddress
	}
	callCtx, cancel := context.WithTimeout(ctx, smtpTestAddressCallTimeout)
	defer cancel()
	named, _, _ := smtpTestAddressKeys(hash)
	return server.RedisWithDeadline(callCtx, func(r server.RedisClient) error {
		return r.Set(callCtx, named, address.Unmap().String(), smtpTestAddressTimeout).Err()
	})
}

// The address an edge took for messageId, and the zero address while none did.
func SmtpTestSendingAddressTaken(ctx context.Context, messageId string) (netip.Addr, error) {
	callCtx, cancel := context.WithTimeout(ctx, smtpTestAddressCallTimeout)
	defer cancel()
	_, _, taken := smtpTestAddressKeys(smtpedgeservice.SmtpMessageIdHash(messageId))
	var text string
	err := server.RedisWithDeadline(callCtx, func(r server.RedisClient) error {
		var err error
		text, err = r.Get(callCtx, taken).Result()
		return err
	})
	if errors.Is(err, redis.Nil) {
		return netip.Addr{}, nil
	}
	if err != nil {
		return netip.Addr{}, err
	}
	return netip.ParseAddr(text)
}

// See smtpedgeservice.SmtpTestSendingAddresses.
func (self *SmtpEdgeStore) TestSendingAddress(ctx context.Context, headerFromDomain string, messageIdHash []byte) (address netip.Addr, hold bool, err error) {
	if self.settings.TestDomain == "" || headerFromDomain != self.settings.TestDomain || len(messageIdHash) == 0 {
		return netip.Addr{}, false, nil
	}
	callCtx, cancel := self.callContext(ctx)
	defer cancel()
	named, seen, taken := smtpTestAddressKeys(messageIdHash)
	err = server.RedisWithDeadline(callCtx, func(r server.RedisClient) error {
		text, err := r.Get(callCtx, named).Result()
		if errors.Is(err, redis.Nil) {
			now := server.NowUtc()
			if err := r.SetNX(callCtx, seen, strconv.FormatInt(now.UnixMilli(), 10), smtpTestAddressTimeout).Err(); err != nil {
				return err
			}
			first, err := r.Get(callCtx, seen).Int64()
			if err != nil {
				return err
			}
			hold = now.Sub(time.UnixMilli(first)) < smtpTestAddressHold
			return nil
		}
		if err != nil {
			return err
		}
		if address, err = netip.ParseAddr(text); err != nil {
			return errSmtpTestAddress
		}
		return r.Set(callCtx, taken, address.String(), smtpTestAddressTimeout).Err()
	})
	if err != nil {
		return netip.Addr{}, false, err
	}
	return address, hold, nil
}
