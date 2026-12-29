//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// Mail to and from the internet for a person who has one computer and only `ur` (DESIGN.md §14.5, §15.5, §15.10; owner
// decisions 1148 and 1151): a message in from an outside mail server through the lb and mxedge, its file saved, an
// answer out through smtpedge to that server, a sender blocked and an address removed. No real mail server, address or
// DNS takes part.
//
// The answer out is proven as a person's is (owner decision 1214): ur's own prover makes the proofs, on the network's only
// device, and smtpedge checks each part with the program its image holds, in a process of its own. ur is built with
// testdata/terminalmail added, for the test's DNS. A new receiver's key is trusted at once here, not after ten minutes,
// and the account and its mail are aged in the test's own database, not by waiting 7 days and 24 hours.

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/textproto"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
	"golang.org/x/net/dns/dnsmessage"
)

func TestE2eTerminalMailWithTheInternetOnCommunity(t *testing.T) {
	testE2eTerminalMailWithTheInternet(t, &userTerminalSettings{internet: true, proofVerifier: e2eProofVerifier(t)})
}

func TestE2eTerminalMailWithTheInternetOnPro(t *testing.T) {
	testE2eTerminalMailWithTheInternet(t, &userTerminalSettings{pro: true, internet: true, proofVerifier: e2eProofVerifier(t)})
}

func testE2eTerminalMailWithTheInternet(t *testing.T, settings *userTerminalSettings) {
	binary, password := requireUserTerminal(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 18*time.Minute)
		defer cancel()
		terminal := newUserTerminal(t, ctx, binary, password, settings)
		shop := terminal.world.dnssec.sender

		address := ""
		if !terminal.step(t, ctx, "make an address", func(t testing.TB, ctx context.Context) {
			address = terminal.addMailAddress(t, ctx, "dana")
		}) {
			// the address can stand though receiving was not approved
			listed, _ := terminal.ur.run(ctx, "mail", "address", "ls")
			for _, word := range strings.Fields(listed) {
				if strings.HasPrefix(word, "dana@") {
					address = word
				}
			}
			if address == "" {
				t.Fatalf("no later step can run without an address: %q", listed)
			}
		}
		if err := worldAgeMailEnable(ctx, terminal.network.NetworkId, 2*24*time.Hour); err != nil {
			t.Fatal(err)
		}

		// In: the shop's server delivers a message with a file.
		var mailDns *WorldMailDns
		mailSettings := *DefaultWorldMailSettings()
		mailSettings.SenderAddress = shop.Source(worldSenderAligned)
		mailSettings.SenderHelo = shop.settings.MtaHost
		from := shop.Address("bookings")
		delivery := func(subject string, body string) *WorldMailDelivery {
			return &WorldMailDelivery{Dns: mailDns, From: from, To: []string{address}, Message: userTerminalLetter(from, address, subject, body)}
		}
		const subject, body = "Your booking", "Table for two at eight. The menu is attached."
		message := ""
		receives := terminal.step(t, ctx, "get ready to receive", func(t testing.TB, ctx context.Context) {
			terminal.awaitReceiving(t, ctx)
			_, domain, _ := strings.Cut(address, "@")
			found, err := terminal.world.AwaitMailDns(ctx, domain, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			mailDns = found
		})
		if receives {
			terminal.step(t, ctx, "receive a message", func(t testing.TB, ctx context.Context) {
				if err := terminal.world.AwaitMailDelivery(ctx, delivery(subject, body), &mailSettings); err != nil {
					t.Fatalf("the shop's server could not deliver: %v", err)
				}
				message = terminal.awaitMessage(t, ctx, subject)
			})
		}
		if message != "" {
			terminal.step(t, ctx, "read it", func(t testing.TB, ctx context.Context) {
				read := terminal.mail(t, ctx, "read", message)
				for _, want := range []string{from, subject, body, userTerminalFileName} {
					if !strings.Contains(read, want) {
						t.Errorf("ur mail read lacks %q: %q", want, read)
					}
				}
			})
			terminal.step(t, ctx, "save its file", func(t testing.TB, ctx context.Context) {
				folder := filepath.Join(terminal.ur.dir, "saved")
				if err := os.Mkdir(folder, 0o700); err != nil {
					t.Fatal(err)
				}
				shown := terminal.mail(t, ctx, "save", message, "--into="+folder)
				saved, err := os.ReadFile(filepath.Join(folder, userTerminalFileName))
				if err != nil || strings.TrimSpace(string(saved)) != strings.TrimSpace(userTerminalFileText) {
					t.Fatalf("ur mail save printed %q and left %q (%v)", shown, saved, err)
				}
			})
			terminal.step(t, ctx, "find it", func(t testing.TB, ctx context.Context) {
				if found := terminal.mail(t, ctx, "search", "table"); !strings.Contains(found, message) {
					t.Fatalf("ur mail search doesn't find the message: %q", found)
				}
			})
		}

		// Out: the answer waits for this computer's unlock, then goes to the shop's server. With no message to answer the
		// test has failed already, and a new one with the answer's subject still shows whether mail goes out.
		const answer = "See you at eight."
		answers := []userTerminalAnswer{{prompt: userTerminalConfirm, answer: "y"}, {prompt: userTerminalUnlock, answer: terminal.password}}
		send := []string{"mail", "reply", message}
		if message == "" {
			send = []string{"mail", "send", "--to=" + from, "--subject=Re: " + subject}
		}
		if terminal.step(t, ctx, "send the answer", func(t testing.TB, ctx context.Context) {
			if _, shown := terminal.enter(t, ctx, answers, append(send, "--file="+terminal.file(t, "answer.txt", answer))...); !strings.Contains(shown, "send this to "+from) {
				t.Errorf("ur mail %s doesn't name who gets it: %q", send[1], shown)
			}
			if err := s5Wait(ctx, func() error { return userTerminalArrived(shop, address, from, "Re: "+subject, answer) }); err != nil {
				t.Fatal(err)
			}
		}) {
			terminal.step(t, ctx, "list what was sent", func(t testing.TB, ctx context.Context) {
				if sent := terminal.mail(t, ctx, "ls", "--folder=sent"); !strings.Contains(sent, "Re: "+subject) {
					t.Fatalf("ur mail ls --folder=sent lacks the answer: %q", sent)
				}
			})
		}

		// A blocked sender's next message is refused, and so is mail to a removed address.
		if message != "" {
			terminal.step(t, ctx, "block its sender", func(t testing.TB, ctx context.Context) {
				terminal.enter(t, ctx, []userTerminalAnswer{{prompt: userTerminalConfirm, answer: "y"}}, "mail", "block", message)
				terminal.awaitRefusal(t, ctx, delivery("Your next booking", "Again?"), &mailSettings)
				if listed := terminal.mail(t, ctx, "ls", "--folder=all"); strings.Contains(listed, "Your next booking") {
					t.Fatalf("a blocked sender's message arrived: %q", listed)
				}
			})
		}
		terminal.step(t, ctx, "remove the address", func(t testing.TB, ctx context.Context) {
			terminal.enter(t, ctx, answers, "mail", "address", "rm", "dana")
			if !receives {
				return
			}
			other := delivery("Hello", "Anyone there?")
			other.From = shop.Address("someone")
			other.Message = userTerminalLetter(other.From, address, "Hello", "Anyone there?")
			terminal.awaitRefusal(t, ctx, other, &mailSettings)
		})
	})
}

// Waits until this computer takes the network's mail.
func (self *userTerminal) awaitReceiving(t testing.TB, ctx context.Context) {
	t.Helper()
	if err := s5Wait(ctx, func() error {
		status := &struct {
			Serving bool   `json:"serving"`
			Problem string `json:"problem"`
		}{}
		shown := self.mail(t, ctx, "status", "--json")
		if err := json.Unmarshal([]byte(shown), status); err != nil {
			return err
		}
		if !status.Serving {
			return fmt.Errorf("ur doesn't receive: %s", shown)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Waits until the receiver refuses delivery for good. One it still takes is sent again: the receiver reads the change with
// no hook a test sees.
func (self *userTerminal) awaitRefusal(t testing.TB, ctx context.Context, delivery *WorldMailDelivery, settings *WorldMailSettings) {
	t.Helper()
	if err := s5Wait(ctx, func() error {
		err := self.world.DeliverMail(ctx, delivery, settings)
		var reply *textproto.Error
		if errors.As(err, &reply) && 500 <= reply.Code && reply.Code < 600 {
			return nil
		}
		return fmt.Errorf("the receiver did not refuse %s's message: %v", delivery.From, err)
	}); err != nil {
		t.Fatal(err)
	}
}

const (
	userTerminalFileName = "menu.txt"
	userTerminalFileText = "Soup, then fish.\r\n"
)

// A message with a text and one file, as an outside mail program writes it.
func userTerminalLetter(from string, to string, subject string, body string) []byte {
	const boundary = "terminal-letter"
	return []byte(strings.Join([]string{
		"From: <" + from + ">", "To: <" + to + ">", "Subject: " + subject, "Date: " + time.Now().Format(time.RFC1123Z),
		"Message-ID: <" + strconv.FormatInt(time.Now().UnixNano(), 10) + "@sender.example>", "MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="` + boundary + `"`, "",
		"--" + boundary, "Content-Type: text/plain; charset=utf-8", "", body,
		"--" + boundary, "Content-Type: text/plain", `Content-Disposition: attachment; filename="` + userTerminalFileName + `"`, "",
		userTerminalFileText + "--" + boundary + "--", "",
	}, "\r\n"))
}

// Whether the shop's server holds one message from address to to with subject and text, taken over TLS.
func userTerminalArrived(shop *worldInternetSender, address string, to string, subject string, text string) error {
	transactions := shop.Mx().Transactions()
	if len(transactions) == 0 {
		return errors.New("the shop's server has no message yet")
	}
	if len(transactions) != 1 || !transactions[0].Secure || len(transactions[0].Recipients) != 1 || transactions[0].Recipients[0] != "<"+to+">" {
		return fmt.Errorf("the shop's server holds %d messages, or the first isn't the answer", len(transactions))
	}
	message, err := mail.ReadMessage(strings.NewReader(string(transactions[0].Message)))
	if err != nil {
		return err
	}
	sender, err := mail.ParseAddress(message.Header.Get("From"))
	if err != nil || sender.Address != address || message.Header.Get("Subject") != subject || !strings.Contains(string(transactions[0].Message), text) {
		return fmt.Errorf("the shop's server holds another message than the answer: %q", transactions[0].Message)
	}
	return nil
}

// Serves the world's signed DNS to the test's ur over HTTP on loopback, and names it, its root and the way to its name
// servers in ur's environment.
func userTerminalDns(t testing.TB, world *World) []string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		qType, err := strconv.ParseUint(query.Get("type"), 10, 16)
		if err != nil {
			http.Error(w, "no type", http.StatusBadRequest)
			return
		}
		ask := world.dnssec.Forward
		if query.Get("do") == "true" {
			ask = world.dnssec.ForwardDnssec
		}
		answer, usable := ask(r.Context(), dnsmessage.Type(qType), query.Get("name"))
		if !usable {
			http.Error(w, "no answer", http.StatusBadGateway)
			return
		}
		w.Write(answer)
	}))
	t.Cleanup(server.Close)
	anchor := make([]byte, dns.Len(world.dnssec.anchor)+64)
	length, err := dns.PackRR(world.dnssec.anchor, anchor, 0, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	return []string{
		"UR_E2E_DOH=" + server.URL, "UR_E2E_DNS_ANCHOR=" + hex.EncodeToString(anchor[:length]),
		"UR_E2E_DNS_AUTHORITY=" + userTerminalAuthority(t, world),
	}
}

// A relay on loopback to the world's name servers, which ur asks whether they serve its own signing key: each connection
// names in one line the network and the endpoint ur would dial, and is then worldDnssec.DialAuthority's connection. A
// datagram is one write each way, at most 512 octets.
func userTerminalAuthority(t testing.TB, world *World) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	relay := func(conn net.Conn) {
		defer conn.Close()
		reader := bufio.NewReader(conn)
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		network, endpoint, _ := strings.Cut(strings.TrimSpace(line), " ")
		dialCtx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		authority, err := world.dnssec.DialAuthority(dialCtx, network, endpoint)
		cancel()
		if err != nil {
			return
		}
		defer authority.Close()
		go func() {
			defer authority.Close()
			io.Copy(authority, reader)
		}()
		io.Copy(conn, authority)
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go relay(conn)
		}
	}()
	return listener.Addr().String()
}
