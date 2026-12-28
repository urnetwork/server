// The operator's dedicated Unix socket accepts a UTC day and a freshness
// challenge. No operation can select a mailbox, message, IP or recipient.
// The two ends independently enumerate the same host inventory (QD-2238).
package monitor

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/urnetwork/sidecar/dnsservice"
)

// One idempotency key per day, sending address and provider. The mail comes from
// the test network's ordinary address. `ur` writes from a category's address only
// for a person, so no route has one: such mail leaves by the same senders, and
// sidecare2e's user_mail_category_parity_test.go holds it to an ordinary
// message's signature and alignment.
type MailAuthRoute struct {
	Address  netip.Addr `json:"address"`
	Provider string     `json:"provider"`
}

// Implemented only on the dark operator network with mail and replies on.
// Send a fixed test to the prebound mailbox once for (day, route), including
// after restarts. Return a handle restricted to that exact accepted delivery.
type MailAuthSender interface {
	SendOnce(ctx context.Context, day string, route MailAuthRoute) (MailAuthReceipt, error)
}

// Read just the provider-added, unfolded field for this receipt. No search
// by subject, general inbox access or sender-supplied header is admissible.
type MailAuthReceipt interface {
	Delivery() (day string, route MailAuthRoute)
	AuthenticationResults(ctx context.Context) (field string, pending bool, err error)
}

// Optional on a receipt, asked once its field was read: whether the provider
// put this message into its spam folder.
type MailAuthSpamReceipt interface {
	Spam() bool
}

// The fixed provider codes have no translation to a recipient on the monitor.
func mailAuthProviders() []string {
	return []string{"gmail", "outlook", "yahoo"}
}

// Every sending address at every provider.
func mailAuthRoutes(settings *dnsservice.DnsSettings) []MailAuthRoute {
	var routes []MailAuthRoute
	for _, sender := range settings.SendingAddresses {
		for _, provider := range mailAuthProviders() {
			routes = append(routes, MailAuthRoute{Address: sender.Address, Provider: provider})
		}
	}
	return routes
}

// Repeat observations use a new challenge and the same delivery keys.
type mailAuthQuery struct {
	Day       string   `json:"day"`
	Challenge [32]byte `json:"challenge"`
}

// A terminal failure has neither a pending flag nor a field.
type mailAuthDelivery struct {
	Route   MailAuthRoute `json:"route"`
	Pending bool          `json:"pending"`
	Results string        `json:"results"`
	// The message was read in the provider's spam folder. Only with Results.
	Spam bool `json:"spam"`
}

// Echo the exact request, so a saved report cannot clear a later observation.
type mailAuthReport struct {
	Query      mailAuthQuery      `json:"query"`
	Deliveries []mailAuthDelivery `json:"deliveries"`
}

// Both peers use this canonical JSON frame and end it with a half-close.
// Reject unknown or repeated fields, partial frames and trailing data.
func readMailAuthFrame(reader io.Reader, limit int64, frame any) bool {
	if limit <= 0 {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil || int64(len(data)) > limit || json.Unmarshal(data, frame) != nil {
		return false
	}
	canonical, err := json.Marshal(frame)
	return err == nil && bytes.Equal(data, canonical)
}

// Handle one accepted connection on the operator-only socket. The caller
// supplies the local UTC clock, site inventory and enrolled test sender.
// Never include underlying transport errors or mailbox details in a reply.
func ServeMailAuth(ctx context.Context, conn *net.UnixConn, now time.Time, settings *DnsCanarySettings, sender MailAuthSender) error {
	defer conn.Close()
	refused := errors.New("mail authentication test unavailable")
	if settings == nil || settings.MailAuth == nil || !settings.MailAuth.valid(settings) ||
		sender == nil || conn.LocalAddr().String() != settings.MailAuth.Socket ||
		!settings.MailAuth.privateSocket() || !mailAuthPeer(conn) {
		return refused
	}
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	var report mailAuthReport
	if !readMailAuthFrame(conn, settings.MailAuthMaxBytes, &report.Query) ||
		report.Query.Day != now.UTC().Format(time.DateOnly) || report.Query.Challenge == ([32]byte{}) {
		return refused
	}
	remaining := settings.MailAuthMaxBytes
	for _, route := range mailAuthRoutes(settings.Dns) {
		if ctx.Err() != nil {
			return refused
		}
		delivery := mailAuthDelivery{Route: route}
		receipt, err := sender.SendOnce(ctx, report.Query.Day, route)
		if err == nil && receipt != nil {
			// Verify the returned capability before exercising any read.
			day, delivered := receipt.Delivery()
			if day != report.Query.Day || delivered != route {
				report.Deliveries = append(report.Deliveries, delivery)
				continue
			}
			field, pending, err := receipt.AuthenticationResults(ctx)
			if err == nil && !pending {
				remaining -= int64(len(field))
				if remaining < 0 {
					return refused
				}
				delivery.Results = field
				if landed, ok := receipt.(MailAuthSpamReceipt); ok && field != "" {
					delivery.Spam = landed.Spam()
				}
			} else if err == nil && field == "" {
				delivery.Pending = true
			}
		}
		report.Deliveries = append(report.Deliveries, delivery)
	}
	data, err := json.Marshal(report)
	if err != nil || int64(len(data)) > settings.MailAuthMaxBytes || ctx.Err() != nil {
		return refused
	}
	if _, err := conn.Write(data); err != nil {
		return refused
	}
	return nil
}

// Check the directory and socket on both sides before requesting a delivery.
func (self *MailAuthSettings) privateSocket() bool {
	parent := filepath.Dir(self.Socket)
	canonical, err := filepath.EvalSymlinks(parent)
	var directory, socket unix.Stat_t
	return err == nil && canonical == parent && unix.Lstat(parent, &directory) == nil &&
		runAdmissionPrivateDirectory(&directory) && unix.Lstat(self.Socket, &socket) == nil &&
		socket.Mode&unix.S_IFMT == unix.S_IFSOCK && socket.Uid == uint32(os.Geteuid())
}

// Only a connected peer of the operator's own effective uid may exchange reports.
func mailAuthPeer(conn *net.UnixConn) bool {
	raw, err := conn.SyscallConn()
	if err != nil {
		return false
	}
	approved := false
	err = raw.Control(func(fd uintptr) {
		approved = mailAuthOperator(int(fd))
	})
	return err == nil && approved
}

// Restrict the monitor to a private directory owned by this operator. A
// connection cannot use HTTP redirects, a proxy, an executable or a TCP port.
func (self *MailAuthSettings) exchange(ctx context.Context, settings *DnsCanarySettings, day string) []mailAuthDelivery {
	if !self.privateSocket() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	dialer := &net.Dialer{}
	conn, err := dialer.DialContext(ctx, "unix", self.Socket)
	if err != nil {
		return nil
	}
	defer conn.Close()
	peer, ok := conn.(*net.UnixConn)
	if !ok || !mailAuthPeer(peer) {
		return nil
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	query := mailAuthQuery{Day: day}
	rand.Read(query.Challenge[:])
	data, err := json.Marshal(query)
	if err != nil {
		return nil
	}
	if _, err := conn.Write(data); err != nil || peer.CloseWrite() != nil {
		return nil
	}
	var report mailAuthReport
	if !readMailAuthFrame(conn, settings.MailAuthMaxBytes, &report) || report.Query != query || ctx.Err() != nil {
		return nil
	}
	return report.Deliveries
}
