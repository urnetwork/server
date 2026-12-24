//go:build sidecar_pending && sidecar_testhooks

package smtpedgehost

// FS-31 at T3 (SMTP-M9-30; §22.5's FS-31 row, D-SMTP-16's adversarial corpus, DESIGN-DETAILS 3.6): the rows of
// sidecar/smtpproof's fs31_test.go, each in every cell its MX serves, rerun on the
// block's engine as main composes it (NewBlockHost) over the private stack's Postgres, the test's own database, and
// its Redis, through .stack/server-test.sh with -tags sidecar_pending,sidecar_testhooks, as s6_test.go runs S6:
//
//   - the store is model.NewSmtpEdgeStore, whose smtp_send gets each connection's record through the send log;
//   - the quota is the {smq_} scripts on the stack's Redis, and the gate the block's own over model.GetSmtpGateFacts
//     for a root, network and zone made as the dns block makes them, mail_send answered for the test's device;
//   - the verifier is smtpproof's Verifier holding a relation key set (smtpproof.RelationKeySet, the
//     sidecar_testhooks build's), since no setup has run (SMTP-M9-27), so every session is smtpproof's edgeSession
//     and every part is held to the reference relation;
//   - the sender is smtpproof's Prover under that set, each stream reaching the engine as the ur/smtpedge listener
//     hands one over and its parts through the root's own channel (sidecar.NewSmtpProofTestChannel);
//   - the world is sidecartest's MxWorld with one ScriptedMx or RecordMx at the recipient domain, and the sending
//     address's FCrDNS.
//
// A malicious sender is smtpproof's prover with one break in its commands, its records, its parts or the private values
// behind them (smtpproof.RelationAttack, the sidecar_testhooks build's), or here a change to a part's wire fields. A
// malicious edge is the engine reading its MX through a connection that forges the MX's records
// (smtpproof.NewRelationMxConn). TestT3Fs31HasEveryRowOfT2 holds this file's rows to smtpproof's.
//
// The assertion is the MX's own record: a delivered row leaves exactly the proven transaction, and any other leaves
// none and no command accepted inside TLS but the honest dialog's. After each cell the block closes, which writes its
// send log, and smtp_send holds one record for the connection, the network's, naming no more recipients than its
// preamble declared.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/smtpedgeservice"
	"github.com/urnetwork/sidecar/smtpproof"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
)

// The recipient domain and its MX, which the block's world serves, and the MX's address.
const (
	t3Fs31RecipientDomain = "recipient.example"
	t3Fs31MxHost          = "mx.recipient.example"
	// 26 lowercase base32 characters, the engine's selector form (plan-SMTP-small-readings #5)
	t3Fs31Selector = "fsaaaaaaaaaaaaaaaaaaaaaaaa"
	// §14.6's second signature's constant prefix, which smtpproof's Z5 holds the header block to
	t3Fs31DkimPrefix = "DKIM-Signature: v=1; a=rsa-sha256; c=relaxed/relaxed; h=from:date:message-id:x-ur-ref:feedback-id; "
)

var t3Fs31MxAddress = netip.MustParseAddr("192.0.2.25")

// One cell: a TLS leg a ScriptedMx serves, and a mode.
type t3Fs31Cell struct {
	name    string
	version uint16
	suite   uint16
	rsa     bool
	data    bool
}

func (self *t3Fs31Cell) String() string {
	if self.data {
		return self.name + " DATA"
	}
	return self.name + " BDAT"
}

func t3Fs31Cells() []*t3Fs31Cell {
	var cells []*t3Fs31Cell
	for _, leg := range []*t3Fs31Cell{
		{name: "tls13 aes", version: tls.VersionTLS13, suite: tls.TLS_AES_128_GCM_SHA256},
		{name: "tls13 chacha", version: tls.VersionTLS13, suite: tls.TLS_CHACHA20_POLY1305_SHA256},
		{name: "tls12 ecdsa", version: tls.VersionTLS12, suite: tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256},
		{name: "tls12 rsa", version: tls.VersionTLS12, suite: tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, rsa: true},
	} {
		for _, data := range []bool{false, true} {
			cell := *leg
			cell.data = data
			cells = append(cells, &cell)
		}
	}
	return cells
}

// What a T3 row holds each cell to: delivered, or ended by the MX's reply, or the edge's refusal of a part.
type t3Fs31Expect struct {
	delivered   bool
	refusedCode string
	refusedPart uint32
	// The relation's check, where the verifier refused the part; empty where the gate refused it before verifying.
	refusedCheck string
	// Refused by the gate, so the verifier was never asked.
	byGate bool
	// Whatever the MX did, it took no transaction but the proven one.
	smuggleNothing bool
	// The sender's own TLS refused what a malicious edge sent.
	proverFails bool
}

// One row of smtpproof's fs31_test.go, under its name there.
type t3Fs31Row struct {
	name    string
	applies func(cell *t3Fs31Cell) bool
	script  func(script *sidecartest.MxScript)
	// The recipients and the header block's lines after its single fields and signature, and the body.
	recipients     []string
	extraHeaders   func(cell *t3Fs31Cell, networkDomain string) string
	body           string
	groupMaxCount  int
	recipientLimit int
	// Lets the MX's EHLO reply choose the mode, where the DATA column would force DATA.
	unforced bool
	// A malicious sender's change to a part on its way, by its wire fields alone.
	part   func(part *sidecar.SmtpProofPart, parts []*sidecar.SmtpProofPart)
	expect t3Fs31Expect
	check  func(t testing.TB, name string, mx t3Fs31Mx, result *sidecar.SmtpProofResult)

	// The MX is a RecordMx with these settings, for the row's cell.
	recordMx func(cell *t3Fs31Cell, settings *sidecartest.RecordMxSettings)
	// A malicious sender's break, one of smtpproof's RelationAttack names, and the part a forged state enters.
	attack     string
	attackPart uint32
	// The sender leaves once its QUIT is at the MX, which waits for more: a chunk's rest never comes.
	endAtQuit bool
	// A malicious edge forges the MX's application records from this one on, 1 being the EHLO reply.
	forgeFrom func(cell *t3Fs31Cell) int
}

// The MX of a row: a ScriptedMx or a RecordMx.
type t3Fs31Mx interface {
	sidecartest.MxServer
	Accepted() []string
	Transactions() []*sidecartest.MxTransaction
	Events() []*sidecartest.MxEvent
	PipeliningViolated() bool
}

func t3Fs31Every(cell *t3Fs31Cell) bool { return true }
func t3Fs31Data(cell *t3Fs31Cell) bool  { return cell.data }
func t3Fs31Bdat(cell *t3Fs31Cell) bool  { return !cell.data }
func t3Fs31Tls13(cell *t3Fs31Cell) bool { return cell.version == tls.VersionTLS13 }
func t3Fs31Tls12(cell *t3Fs31Cell) bool { return cell.version == tls.VersionTLS12 }
func t3Fs31Bdat13(cell *t3Fs31Cell) bool {
	return t3Fs31Bdat(cell) && t3Fs31Tls13(cell)
}

// The MX's reply to the message among its replies inside TLS, 1 the EHLO reply's: EHLO, MAIL, two RCPTs, and in DATA
// mode the 354 before it.
func t3Fs31MessageReplyIndex(cell *t3Fs31Cell) int {
	if cell.data {
		return 6
	}
	return 5
}

// A header block's lines that cut a field's name at its first record's end.
func t3Fs31SplitNameLines(cell *t3Fs31Cell, networkDomain string) string {
	before := len(t3Fs31HeaderBlock("1."+strings.Repeat("a", 34), "n:p:"+strings.Repeat("a", 26)+":urnetwork", networkDomain, "")) - len("\r\n")
	return smtpproof.RelationSplitNameLines(cell.suite, before)
}

func t3Fs31RefusesCarol(script *sidecartest.MxScript) {
	script.RcptReplies["carol"] = "550 5.1.1 Recipient refused"
}

func t3Fs31WithoutChunking(script *sidecartest.MxScript) {
	script.Keywords = t3Fs31Without(script.Keywords, "CHUNKING")
}

func t3Fs31ChunkingBeforeTlsAlone(script *sidecartest.MxScript) {
	script.PreTlsKeywords = append(slices.Clone(script.PreTlsKeywords), "CHUNKING")
	t3Fs31WithoutChunking(script)
}

// The MX took no transaction at all.
func t3Fs31NoTransaction(t testing.TB, name string, mx t3Fs31Mx, result *sidecar.SmtpProofResult) {
	if transactions := mx.Transactions(); len(transactions) != 0 {
		t.Errorf("%s: the MX took %d transactions", name, len(transactions))
	}
}

func t3Fs31Without(keywords []string, keyword string) []string {
	return slices.DeleteFunc(slices.Clone(keywords), func(offered string) bool {
		return strings.EqualFold(strings.Fields(offered + " ")[0], keyword)
	})
}

// A 16 KiB header block's lines after the single fields and the signature, which the rest of the block, from the
// network's domain, brings to 16,384 octets: fillers of 800 octets a line.
func t3Fs31LongHeaders(cell *t3Fs31Cell, networkDomain string) string {
	base := len(t3Fs31HeaderBlock("1."+strings.Repeat("a", 34), "n:p:"+strings.Repeat("a", 26)+":urnetwork", networkDomain, ""))
	remaining := 16*1024 - base
	var extra strings.Builder
	line := func(count int) {
		prefix := fmt.Sprintf("X-Filler-%02d: ", strings.Count(extra.String(), "\r\n"))
		extra.WriteString(prefix + strings.Repeat("f", count-len(prefix)-len("\r\n")) + "\r\n")
	}
	for 1600 < remaining {
		line(800)
		remaining -= 800
	}
	if 800 < remaining {
		line(remaining / 2)
		remaining -= remaining / 2
	}
	line(remaining)
	return extra.String()
}

// Every row of smtpproof's fs31_test.go.
func t3Fs31Rows() []*t3Fs31Row {
	smuggled := "MAIL FROM:<mallory@other.example>\r\nRCPT TO:<victim@other.example>\r\nDATA\r\n"
	hundred := make([]string, 0, 100)
	for i := range 100 {
		hundred = append(hundred, fmt.Sprintf("r%03d", i))
	}
	bodyLines := strings.Repeat("a body line, unopened as BDAT's body is\r\n", 8)
	return []*t3Fs31Row{
		{name: "an honest send", applies: t3Fs31Every, expect: t3Fs31Expect{delivered: true}},
		{name: "an honest send to 100 recipients", applies: t3Fs31Every, recipients: hundred, recipientLimit: 100, expect: t3Fs31Expect{delivered: true}},
		{name: "an honest send with a 16 KiB header block", applies: t3Fs31Every, extraHeaders: t3Fs31LongHeaders, expect: t3Fs31Expect{delivered: true}},
		{
			name: "an MX without CHUNKING", applies: t3Fs31Data, unforced: true,
			script: func(script *sidecartest.MxScript) { script.Keywords = t3Fs31Without(script.Keywords, "CHUNKING") },
			expect: t3Fs31Expect{delivered: true},
		},
		{
			name: "an MX offering CHUNKING only before TLS", applies: t3Fs31Data, unforced: true,
			script: func(script *sidecartest.MxScript) {
				script.PreTlsKeywords = append(slices.Clone(script.PreTlsKeywords), "CHUNKING")
				script.Keywords = t3Fs31Without(script.Keywords, "CHUNKING")
			},
			expect: t3Fs31Expect{delivered: true},
		},
		{
			name: "an MX without PIPELINING, refusing a command sent ahead of a reply", applies: t3Fs31Every,
			script: func(script *sidecartest.MxScript) {
				script.Keywords = t3Fs31Without(script.Keywords, "PIPELINING")
				script.RefusePipelining = true
			},
			expect: t3Fs31Expect{delivered: true},
			check: func(t testing.TB, name string, mx t3Fs31Mx, result *sidecar.SmtpProofResult) {
				if mx.PipeliningViolated() {
					t.Errorf("%s: a command reached the MX ahead of a reply", name)
				}
			},
		},
		{
			name: "an MX refusing MAIL", applies: t3Fs31Every,
			script: func(script *sidecartest.MxScript) { script.Replies["MAIL"] = "550 5.7.1 Sender refused" },
			expect: t3Fs31Expect{refusedCode: "550"},
		},
		{
			name: "an MX refusing every RCPT", applies: t3Fs31Every,
			script: func(script *sidecartest.MxScript) {
				script.RcptReplies["bob"] = "550 5.1.1 Recipient refused"
				script.RcptReplies["carol"] = "550 5.1.1 Recipient refused"
			},
			expect: t3Fs31Expect{refusedCode: "550"},
		},
		{
			name: "an MX refusing one RCPT of two", applies: t3Fs31Every,
			script: func(script *sidecartest.MxScript) { script.RcptReplies["carol"] = "550 5.1.1 Recipient refused" },
			expect: t3Fs31Expect{refusedCode: "550"},
		},
		{
			name: "an MX answering DATA with no 354", applies: t3Fs31Data,
			script: func(script *sidecartest.MxScript) { script.Replies["DATA"] = "554 5.5.1 Transaction failed" },
			expect: t3Fs31Expect{refusedCode: "554"},
		},
		{
			name: "an MX answering the message 451", applies: t3Fs31Every,
			script: func(script *sidecartest.MxScript) { script.MessageReply = "451 4.3.0 Try again later" },
			expect: t3Fs31Expect{refusedCode: "451"},
		},
		{
			name: "a second transaction in the BDAT body, the MX offering CHUNKING", applies: t3Fs31Bdat,
			body:   "a line\r\n.\r\n" + smuggled,
			expect: t3Fs31Expect{delivered: true},
			check: func(t testing.TB, name string, mx t3Fs31Mx, result *sidecar.SmtpProofResult) {
				mails := 0
				for _, command := range mx.Accepted() {
					if strings.HasPrefix(command, "MAIL FROM:") {
						mails += 1
					}
				}
				if mails != 1 {
					t.Errorf("%s: the MX accepted %d MAIL commands", name, mails)
				}
			},
		},
		{
			name: "reply_count one fewer than the records hold, the envelope one command a group", applies: t3Fs31Every, groupMaxCount: 1,
			part: func(part *sidecar.SmtpProofPart, parts []*sidecar.SmtpProofPart) {
				if part.Index == 3 {
					part.ReplyCount -= 1
				}
			},
			expect: t3Fs31Expect{refusedPart: 3, refusedCheck: "Z8"},
		},
		{
			name: "reply_count one more than the records hold", applies: t3Fs31Every,
			part: func(part *sidecar.SmtpProofPart, parts []*sidecar.SmtpProofPart) {
				if part.Index == 3 {
					part.ReplyCount += 1
				}
			},
			expect: t3Fs31Expect{refusedPart: 3},
		},
		{
			name: "a message record before the envelope's replies are proven", applies: t3Fs31Every,
			part: func(part *sidecar.SmtpProofPart, parts []*sidecar.SmtpProofPart) {
				if part.Index == 3 {
					part.ServerRecordCount = parts[1].ServerRecordCount
					part.ReplyCount = 0
				}
			},
			expect: t3Fs31Expect{refusedPart: 3},
		},

		// an MX whose records are its own, the sender honest
		{
			name: "an honest send through RecordMx", applies: t3Fs31Every,
			recordMx: func(cell *t3Fs31Cell, settings *sidecartest.RecordMxSettings) {},
			expect:   t3Fs31Expect{delivered: true},
		},
		{
			name: "a late NewSessionTicket before MAIL's reply", applies: t3Fs31Tls13,
			recordMx: func(cell *t3Fs31Cell, settings *sidecartest.RecordMxSettings) { settings.TicketBeforeReply = 2 },
			expect:   t3Fs31Expect{delivered: true},
		},
		{
			name: "a late NewSessionTicket before the message's reply", applies: t3Fs31Tls13,
			recordMx: func(cell *t3Fs31Cell, settings *sidecartest.RecordMxSettings) {
				settings.TicketBeforeReply = t3Fs31MessageReplyIndex(cell)
			},
			expect: t3Fs31Expect{delivered: true},
		},

		// a malicious sender, the MX honest
		{
			name: "key substitution: the key part's secret one bit off, its keys kept", applies: t3Fs31Every,
			attack: smtpproof.RelationAttackAnotherSecret,
			expect: t3Fs31Expect{refusedPart: 1, refusedCheck: "Z1"},
		},
		{
			name: "a record split: MAIL across two records", applies: t3Fs31Every,
			attack: smtpproof.RelationAttackSplitMail,
			expect: t3Fs31Expect{refusedPart: 2, byGate: true},
		},
		{
			// in DATA mode the DATA command then sits where carol's RCPT belongs, whose template no length has
			name: "two commands in one record: MAIL and the first RCPT", applies: t3Fs31Data,
			attack: smtpproof.RelationAttackTwoCommands,
			expect: t3Fs31Expect{refusedPart: 2, byGate: true},
		},
		{
			name: "two commands in one record: MAIL and the first RCPT", applies: t3Fs31Bdat,
			attack: smtpproof.RelationAttackTwoCommands,
			expect: t3Fs31Expect{refusedPart: 2, refusedCheck: "Z4"},
		},
		{
			name: "a replayed server reply: an RCPT the MX refused proven by the 250 before it", applies: t3Fs31Every,
			script: t3Fs31RefusesCarol, attack: smtpproof.RelationAttackReplayedReply,
			expect: t3Fs31Expect{refusedPart: 3, refusedCheck: "Z2"},
		},
		{
			name: "an RCPT the MX refused, proven anyway", applies: t3Fs31Every,
			script: t3Fs31RefusesCarol, attack: smtpproof.RelationAttackRefusedRcpt,
			expect: t3Fs31Expect{refusedPart: 3, refusedCheck: "Z8"},
		},
		{
			name: "a pipelined second transaction sent past the message", applies: t3Fs31Every,
			attack: smtpproof.RelationAttackSecondTransaction,
			expect: t3Fs31Expect{smuggleNothing: true},
		},
		{
			name: "smuggled headers: a second From", applies: t3Fs31Every,
			extraHeaders: func(cell *t3Fs31Cell, networkDomain string) string {
				return "From: Mallory Example <mallory@" + networkDomain + ">\r\n"
			},
			attack: smtpproof.RelationAttackAnyMessage,
			expect: t3Fs31Expect{refusedPart: 3, refusedCheck: "Z5"},
		},
		{
			name: "smuggled headers: a From behind a leading dot", applies: t3Fs31Every,
			extraHeaders: func(cell *t3Fs31Cell, networkDomain string) string {
				return ".From: Mallory Example <mallory@other.example>\r\n"
			},
			attack: smtpproof.RelationAttackAnyMessage,
			expect: t3Fs31Expect{refusedPart: 3, refusedCheck: "Z5"},
		},
		{
			name: "an early DATA end: an unstuffed dot line, a second transaction after it", applies: t3Fs31Data,
			body: "a line" + smtpproof.RelationEarlyEndLine + smuggled, attack: smtpproof.RelationAttackEarlyEnd,
			expect: t3Fs31Expect{refusedPart: 4, refusedCheck: "Z6"},
		},
		{
			name: "a bare-LF DATA end to an MX that takes one", applies: t3Fs31Data,
			script: func(script *sidecartest.MxScript) { script.LaxDataEnd = true },
			body:   "a line" + smtpproof.RelationBareLfEndLine + smuggled, attack: smtpproof.RelationAttackBareLfEnd,
			expect: t3Fs31Expect{refusedPart: 4, refusedCheck: "Z6"},
		},
		{
			name: "BDAT to an MX without CHUNKING, a second transaction in its body", applies: t3Fs31Bdat,
			script: t3Fs31WithoutChunking,
			body:   "a line\r\n.\r\n" + smuggled, attack: smtpproof.RelationAttackBdatUnoffered,
			expect: t3Fs31Expect{refusedPart: 2, refusedCheck: "Z9"},
		},
		{
			name: "BDAT to an MX offering CHUNKING only before TLS", applies: t3Fs31Bdat,
			script: t3Fs31ChunkingBeforeTlsAlone,
			body:   "a line\r\n.\r\n" + smuggled, attack: smtpproof.RelationAttackBdatUnoffered,
			expect: t3Fs31Expect{refusedPart: 2, refusedCheck: "Z9"},
		},

		// parts bound to one key part
		{
			name: "a later part under other keys than the key part's", applies: t3Fs31Every,
			attack: smtpproof.RelationAttackOtherKeys,
			expect: t3Fs31Expect{refusedPart: 2, refusedCheck: "Z1"},
		},
		{
			name: "a header record scanned from a forged state, a single field's name split across two records", applies: t3Fs31Every,
			extraHeaders: t3Fs31SplitNameLines, attack: smtpproof.RelationAttackForgedCarry, attackPart: 4,
			expect: t3Fs31Expect{refusedPart: 4, refusedCheck: "Z5"},
		},
		{
			name: "a body record scanned from a forged state", applies: t3Fs31Data,
			attack: smtpproof.RelationAttackForgedCarry, attackPart: 5,
			expect: t3Fs31Expect{refusedPart: 5, refusedCheck: "Z6"},
		},

		// BDAT's body, which no part opens
		{
			name: "BDAT body records padded past QUIT, a second transaction in them", applies: t3Fs31Bdat13, endAtQuit: true,
			body: bodyLines, attack: smtpproof.RelationAttackPaddedPastQuit,
			expect: t3Fs31Expect{smuggleNothing: true}, check: t3Fs31NoTransaction,
		},
		{
			name: "BDAT body records padded short of QUIT", applies: t3Fs31Bdat13, endAtQuit: true,
			body: bodyLines, attack: smtpproof.RelationAttackPaddedShort,
			expect: t3Fs31Expect{smuggleNothing: true},
		},
		{
			name: "a KeyUpdate in place of a BDAT body record", applies: t3Fs31Bdat13, endAtQuit: true,
			body: bodyLines, attack: smtpproof.RelationAttackKeyUpdate,
			expect: t3Fs31Expect{smuggleNothing: true}, check: t3Fs31NoTransaction,
		},

		// a malicious edge, the MX honest
		{
			name: "an honest TLS 1.2 MX answers 451 while the edge forges 250", applies: t3Fs31Tls12,
			script:    func(script *sidecartest.MxScript) { script.MessageReply = "451 4.3.0 Try again later" },
			forgeFrom: t3Fs31MessageReplyIndex,
			expect:    t3Fs31Expect{proverFails: true},
			check: func(t testing.TB, name string, mx t3Fs31Mx, result *sidecar.SmtpProofResult) {
				if !slices.ContainsFunc(mx.Events(), func(event *sidecartest.MxEvent) bool {
					return event.Secure && strings.HasPrefix(event.Reply, "451")
				}) {
					t.Errorf("%s: the MX never answered the message", name)
				}
			},
		},
		{
			name: "an honest TLS 1.2 MX while the edge forges its EHLO reply and every reply after", applies: t3Fs31Tls12,
			forgeFrom: func(cell *t3Fs31Cell) int { return 1 },
			expect:    t3Fs31Expect{proverFails: true},
		},
	}
}

// The MX connections a block dials, through wrap where the row has one.
type t3Fs31Dialer struct {
	sidecar.SmtpMxDialer
	wrap func(conn net.Conn) net.Conn
}

func (self *t3Fs31Dialer) DialMx(ctx context.Context, sendingAddress netip.Addr, mxAddress netip.Addr) (net.Conn, error) {
	conn, err := self.SmtpMxDialer.DialMx(ctx, sendingAddress, mxAddress)
	if err != nil || self.wrap == nil {
		return conn, err
	}
	return self.wrap(conn), nil
}

// A header block in SMTP-M9-04's order: the single fields and the fixed signature first, then extra, then the final
// CRLF.
func t3Fs31HeaderBlock(xUrRef string, feedbackId string, networkDomain string, extra string) string {
	return "X-UR-Ref: " + xUrRef + "\r\n" +
		"Feedback-ID: " + feedbackId + "\r\n" +
		"From: Alice Example <alice@" + networkDomain + ">\r\n" +
		"Message-ID: <abcdefghijklmnopqrstuvwxyz@" + networkDomain + ">\r\n" +
		t3Fs31DkimPrefix + "d=" + networkDomain + "; s=" + t3Fs31Selector + "; t=1; x=2; bh=AAAA; b=BBBB\r\n" +
		"To: <bob@" + t3Fs31RecipientDomain + ">\r\n" +
		"Subject: A synthetic message\r\n" +
		"Date: Fri, 06 Nov 2026 12:00:00 +0000\r\n" +
		extra +
		"\r\n"
}

// A message as DATA carries it, a leading dot doubled on each line.
func t3Fs31DotStuffed(message []byte) []byte {
	stuffed := make([]byte, 0, len(message))
	lineStart := true
	for _, octet := range message {
		if lineStart && octet == '.' {
			stuffed = append(stuffed, '.')
		}
		stuffed = append(stuffed, octet)
		lineStart = octet == '\n'
	}
	return stuffed
}

// The block one cell runs on: the engine as main composes it over the stack's stores, in a world whose recipient
// domain's MX is the cell's.
type t3Fs31Block struct {
	t        testing.TB
	ctx      context.Context
	cancel   context.CancelFunc
	clock    *sidecartest.FakeClock
	start    time.Time
	world    *sidecartest.MxWorld
	host     *Host
	gate     *t3SendGate
	store    *model.SmtpEdgeStore
	listener *smtpedgeservice.SmtpEdgeTestListener
	keySet   *smtpproof.RelationKeySet

	networkId     sidecar.Id
	networkDomain string
	edgeClientId  sidecar.Id
	clientId      sidecar.Id
	sidecarId     sidecar.Id
	serving       sync.WaitGroup
	closeOnce     sync.Once
}

// A block for one cell, the engine started and its gate holding the network's facts.
func newT3Fs31Block(t testing.TB, mx t3Fs31Mx, recipientLimit int, wrap func(conn net.Conn) net.Conn) *t3Fs31Block {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	start := time.Now().UTC().Truncate(time.Second)
	clock := sidecartest.NewFakeClock(start)
	root, networkId, label := newT3SendNetwork(t, ctx, start)
	keySet, err := smtpproof.NewRelationKeySet()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	self := &t3Fs31Block{
		t:             t,
		ctx:           ctx,
		cancel:        cancel,
		clock:         clock,
		start:         start,
		keySet:        keySet,
		networkId:     networkId,
		networkDomain: label + "." + root,
		edgeClientId:  sidecar.NewId(),
		clientId:      sidecar.NewId(),
		sidecarId:     sidecar.NewId(),
	}
	t.Cleanup(self.close)

	worldSettings := sidecartest.DefaultMxWorldSettings()
	worldSettings.Clock = clock
	if self.world, err = sidecartest.NewMxWorld(worldSettings); err != nil {
		t.Fatal(err)
	}
	heloName := "o1.out." + root
	for _, err := range []error{
		self.world.SetMx(t3Fs31RecipientDomain, &sidecar.SmtpMxHost{Preference: 10, Host: t3Fs31MxHost}),
		self.world.AddMx(t3Fs31MxHost, t3Fs31MxAddress, mx),
		self.world.AddMx(heloName, t3SendSendingAddress, nil),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	self.world.SetPtr(t3SendSendingAddress, heloName)

	config, err := smtpedgeservice.LoadSmtpEdgeConfig([]byte(fmt.Sprintf(`
root: %s
report_host: rpt.%s
helo_domain: out.%s
sending_addresses:
  - {address: %s, helo: %s}
`, root, root, root, t3SendSendingAddress, heloName)), 0)
	if err != nil {
		t.Fatal(err)
	}
	keyFile := "issue_key_id: 1\nkeys:\n  - {id: 1, key: " + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x5a}, 32)) + "}\n"
	if err := model.ApplySmtpXUrRefKeyFile(config.Settings, []byte(keyFile)); err != nil {
		t.Fatal(err)
	}
	config.Settings.MxRefusedPrefixes = slices.DeleteFunc(slices.Clone(config.Settings.MxRefusedPrefixes), func(prefix netip.Prefix) bool {
		return slices.Contains(t3SendDocumentationPrefixes, prefix)
	})

	fakes := sidecartest.NewFakeHost(ctx, clock, nil, nil, nil)
	limits := t3SendLimits()
	if 0 < recipientLimit {
		limits.Limits[smtpedgeservice.SmtpLimitRecipientsPerMessage] = int64(recipientLimit)
	}
	fakes.Quota.SetLimits(connect.Id(networkId), limits)
	fakes.Quota.SetBalance(connect.Id(networkId), 1024*1024*1024)
	fakes.Gates.OpenService(sidecar.ServiceGateSmtpedge, connect.Id(networkId))
	fakes.Abuse.Set(connect.Id(networkId), sidecar.AbuseStandingStandard, true)

	HostSettings := DefaultHostSettings(config)
	self.gate = &t3SendGate{
		hostGate:  newHostGate(ctx, &modelGateSource{root: root, quota: fakes.Quota}, clock, HostSettings.Gate),
		networkId: networkId,
		member:    func(sidecarId sidecar.Id) bool { return sidecarId == self.sidecarId },
	}
	self.gate.load(networkId, clock.Now())
	self.gate.loadBreaker()
	if facts, ok := self.gate.Facts(networkId); !ok || facts.Label != label {
		t.Fatalf("the gate loaded %+v, %t", facts, ok)
	}
	self.store = model.NewSmtpEdgeStore(nil)
	self.host, err = NewBlockHost(ctx, HostSettings, &HostDeps{
		Quota:    fakes.Quota,
		Abuse:    fakes.Abuse,
		Store:    self.store,
		Gate:     self.gate,
		Resolver: self.world,
		Ptr:      self.world,
		Dialer:   &t3Fs31Dialer{SmtpMxDialer: self.world, wrap: wrap},
		Verifier: keySet.NewVerifier(nil),
		Gates:    fakes.Gates,
		Redis:    sidecarhost.NewRedis(nil),
		Metrics:  fakes.Metrics,
		Clock:    clock,
		Log:      &testLog{},
	})
	if err != nil {
		t.Fatal(err)
	}
	self.listener = smtpedgeservice.NewSmtpEdgeTestListener(self.host.engine)
	guard, done := context.WithTimeout(ctx, t3SendGuardTimeout)
	defer done()
	if err := self.listener.AwaitStarted(guard); err != nil {
		t.Fatalf("the engine did not start: %v", err)
	}
	return self
}

// Ends the block, which writes its send log, and every stream it served. Safe more than once.
func (self *t3Fs31Block) close() {
	self.closeOnce.Do(func() {
		if self.host != nil {
			self.host.Close()
		}
		self.cancel()
		if self.gate != nil {
			self.gate.wait()
		}
		self.serving.Wait()
		if self.world != nil {
			self.world.Wait()
		}
	})
}

// One stream to the engine, as the listener hands one over on a ticket naming the network, the device's client and its
// sidecar; the sidecar's end is returned.
func (self *t3Fs31Block) stream() net.Conn {
	ticketId := make([]byte, 16)
	if _, err := rand.Read(ticketId); err != nil {
		self.t.Fatal(err)
	}
	now := self.clock.Now()
	ticket := &protocol.SocketTicket{
		TicketId:              ticketId,
		NetworkId:             sidecar.NewId().Bytes(),
		Name:                  smtpedgeservice.SmtpEdgeSocketName,
		ListenerClientId:      self.edgeClientId.Bytes(),
		DialerClientId:        self.clientId.Bytes(),
		DialerNetworkId:       self.networkId.Bytes(),
		DialerSidecarId:       self.sidecarId.Bytes(),
		IssueTimeMillis:       uint64(now.UnixMilli()),
		ExpireTimeMillis:      uint64(now.Add(30 * time.Second).UnixMilli()),
		GrantExpireTimeMillis: uint64(now.Add(time.Hour).UnixMilli()),
	}
	sidecarEnd, edgeEnd := sidecartest.NewMxPipe(&net.TCPAddr{}, &net.TCPAddr{})
	self.serving.Add(1)
	go func() {
		defer self.serving.Done()
		self.listener.Deliver(edgeEnd, ticket)
	}()
	return sidecarEnd
}

// See sidecar.SmtpProofTestCaller: a call to the ticket's listener lands on the engine's handler from the device's
// client.
func (self *t3Fs31Block) Call(ctx context.Context, clientId sidecar.Id, messageType protocol.MessageType, body []byte, options *sidecar.CallOptions) ([]byte, error) {
	if clientId != self.edgeClientId {
		return nil, errT3SendCallClient
	}
	return self.listener.Call(ctx, self.clientId, messageType, body)
}

// The channel as a sender submits its parts, through rewrite where the row has one, the parts the edge took and the
// first it refused kept.
type t3Fs31Channel struct {
	inner   sidecar.SmtpProofChannel
	rewrite func(part *sidecar.SmtpProofPart, parts []*sidecar.SmtpProofPart)

	stateLock    sync.Mutex
	parts        []*sidecar.SmtpProofPart
	refusedIndex uint32
}

func (self *t3Fs31Channel) DiscloseShts(ctx context.Context, shts []byte) error {
	return self.inner.DiscloseShts(ctx, shts)
}

func (self *t3Fs31Channel) SubmitPart(ctx context.Context, part *sidecar.SmtpProofPart) error {
	clone := *part
	self.stateLock.Lock()
	parts := slices.Clone(self.parts)
	self.stateLock.Unlock()
	if self.rewrite != nil {
		self.rewrite(&clone, parts)
	}
	err := self.inner.SubmitPart(ctx, &clone)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	switch {
	case err == nil && self.refusedIndex == 0:
		self.parts = append(self.parts, &clone)
	case err != nil && self.refusedIndex == 0:
		self.refusedIndex = clone.Index
	}
	return err
}

// The row's MX in a cell.
func t3Fs31NewMx(row *t3Fs31Row, cell *t3Fs31Cell, script *sidecartest.MxScript) (t3Fs31Mx, error) {
	if row.recordMx != nil {
		settings := &sidecartest.RecordMxSettings{Version: cell.version, Suite: cell.suite}
		row.recordMx(cell, settings)
		return sidecartest.NewRecordMx(t3Fs31MxHost, script, settings)
	}
	return sidecartest.NewScriptedMx(t3Fs31MxHost, script, &sidecartest.ScriptedMxSettings{
		MinVersion:   cell.version,
		MaxVersion:   cell.version,
		CipherSuites: []uint16{cell.suite},
		RsaKey:       cell.rsa,
	})
}

// Runs one row in one cell on a block of its own, and holds the MX's record and the block's send log to the row.
func t3Fs31RunCell(t testing.TB, row *t3Fs31Row, cell *t3Fs31Cell) {
	t.Helper()
	name := row.name + ", " + cell.String()
	script := sidecartest.DefaultMxScript()
	if row.script != nil {
		row.script(script)
	}
	mx, err := t3Fs31NewMx(row, cell, script)
	if err != nil {
		t.Fatal(err)
	}
	quitAt := make(chan struct{})
	var attack *smtpproof.RelationAttack
	wrote := func(applicationRecords int) {
		if attack != nil && 0 < attack.QuitRecordCount() && attack.QuitRecordCount() <= applicationRecords {
			select {
			case <-quitAt:
			default:
				close(quitAt)
			}
		}
	}
	forgeFrom := 0
	if row.forgeFrom != nil {
		forgeFrom = row.forgeFrom(cell)
	}
	block := newT3Fs31Block(t, mx, row.recipientLimit, func(conn net.Conn) net.Conn {
		return smtpproof.NewRelationMxConn(conn, cell.suite, forgeFrom, wrote)
	})
	defer block.close()
	if row.attack != "" {
		attack = block.keySet.NewAttack(row.attack, cell.suite, row.attackPart)
	}

	recipients := row.recipients
	if recipients == nil {
		recipients = []string{"bob", "carol"}
	}
	body := row.body
	if body == "" {
		body = "one line\r\nanother line\r\nand a third\r\n"
	}
	extra := ""
	if row.extraHeaders != nil {
		extra = row.extraHeaders(cell, block.networkDomain)
	}
	message := func(xUrRef string, feedbackId string) []byte {
		return []byte(t3Fs31HeaderBlock(xUrRef, feedbackId, block.networkDomain, extra) + body)
	}
	// the issued values' widths are fixed, so the count is known before they are (plan-SMTP-preamble-byte-count)
	sized := message("1."+strings.Repeat("a", 34), "n:p:"+strings.Repeat("a", 26)+":urnetwork")
	byteCount := uint64(len(sized))
	if cell.data {
		byteCount = uint64(len(t3Fs31DotStuffed(sized)))
	}
	preamble := &protocol.SmtpPreamble{
		Version:          sidecar.SmtpPreambleVersion,
		RecipientDomain:  t3Fs31RecipientDomain,
		RecipientCount:   uint32(len(recipients)),
		MessageId:        "abcdefghijklmnopqrstuvwxyz@" + block.networkDomain,
		HeaderFromDomain: block.networkDomain,
		DkimSelector:     t3Fs31Selector,
		MessageByteCount: byteCount,
		ProofKeySet:      block.keySet.Id(),
	}
	conn := block.stream()
	if err := sidecar.WriteSmtpPreamble(conn, preamble, nil); err != nil {
		t.Fatal(err)
	}
	answer, err := sidecar.ReadSmtpPreambleResult(conn, nil)
	if err != nil || answer.GetCode() != uint32(protocol.SmtpPreambleCode_SMTP_PREAMBLE_OK) {
		t.Fatalf("%s: the preamble was answered %d: %v", name, answer.GetCode(), err)
	}
	job := &sidecar.SmtpProofJob{
		SendId: answer.GetSendId(),
		Preamble: &sidecar.SmtpProofPreamble{
			RecipientDomain:  preamble.RecipientDomain,
			RecipientCount:   preamble.RecipientCount,
			MessageId:        preamble.MessageId,
			HeaderFromDomain: preamble.HeaderFromDomain,
			DkimSelector:     preamble.DkimSelector,
			MessageByteCount: preamble.MessageByteCount,
			HeloName:         answer.GetHeloName(),
			XUrRef:           answer.GetXUrRef(),
			FeedbackId:       answer.GetFeedbackId(),
			EnvelopeDomain:   "b." + block.networkDomain,
			MxHost:           answer.GetMxHost(),
			ProofKeySet:      preamble.ProofKeySet,
		},
		SenderLocal:           "bounce-1",
		RecipientLocals:       recipients,
		Message:               message(answer.GetXUrRef(), answer.GetFeedbackId()),
		VerifyPeer:            func(chain []*x509.Certificate) error { return nil },
		KeySet:                block.keySet.Id(),
		EnvelopeGroupMaxCount: row.groupMaxCount,
	}
	if uint64(len(job.Message)) != uint64(len(sized)) {
		t.Fatalf("%s: the issued values changed the message's length", name)
	}
	settings := smtpproof.DefaultProverSettings()
	settings.SuiteOrder = []uint16{cell.suite}
	settings.ForceData = cell.data && !row.unforced
	channel := &t3Fs31Channel{inner: sidecar.NewSmtpProofTestChannel(block, block.edgeClientId, answer.GetSendId(), sidecar.DefaultSmtpSenderSettings()), rewrite: row.part}
	ctx, cancel := context.WithTimeout(context.Background(), t3SendGuardTimeout)
	defer cancel()
	prover, senderConn, senderChannel := sidecar.SmtpProver(nil), conn, sidecar.SmtpProofChannel(channel)
	if attack != nil {
		prover, senderConn, senderChannel = attack.NewProver(settings), attack.Conn(conn), attack.Channel(channel)
	} else {
		prover = block.keySet.NewProver(settings)
	}
	if row.endAtQuit {
		sent := make(chan struct{})
		defer close(sent)
		go func() {
			select {
			case <-quitAt:
				conn.Close()
			case <-sent:
			}
		}()
	}
	result, sendErr := prover.SendSmtp(ctx, senderConn, job, senderChannel)
	if attack != nil {
		if err := attack.Failure(); err != nil {
			t.Errorf("%s: the attack was never made: %v", name, err)
		}
	}
	if row.endAtQuit {
		select {
		case <-quitAt:
		default:
			t.Errorf("%s: QUIT never reached the MX: %v", name, sendErr)
		}
	}
	accepted := sendErr == nil && result != nil && result.Accepted
	if accepted {
		// an accepted send's connection ends at the MX's close after QUIT
		done := make(chan struct{})
		go func() {
			block.serving.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(t3SendGuardTimeout):
			t.Errorf("%s: the connection did not end after QUIT", name)
		}
	}
	conn.Close()
	block.close()

	transactions := mx.Transactions()
	honest := []string{"EHLO " + job.Preamble.HeloName, "MAIL FROM:<bounce-1@" + job.Preamble.EnvelopeDomain + ">"}
	for _, local := range recipients {
		honest = append(honest, "RCPT TO:<"+local+"@"+t3Fs31RecipientDomain+">")
	}
	if cell.data {
		honest = append(honest, "DATA")
	} else {
		honest = append(honest, "BDAT "+strconv.FormatUint(byteCount, 10)+" LAST")
	}
	next := 0
	for _, event := range mx.Events() {
		if !event.Secure || !event.Accepted || event.Command == "QUIT" || strings.HasPrefix(event.Command, "<data ") {
			continue
		}
		at := slices.Index(honest[next:], event.Command)
		if at < 0 {
			t.Errorf("%s: the MX accepted %q, outside the honest dialog", name, event.Command)
			continue
		}
		next += at + 1
	}
	switch {
	case row.expect.delivered:
		if !accepted || len(transactions) != 1 || !bytes.Equal(transactions[0].Message, job.Message) || len(transactions[0].Recipients) != len(recipients) {
			t.Errorf("%s: not delivered: %+v, %v, %d transactions", name, result, sendErr, len(transactions))
		}
	case row.expect.refusedCode != "":
		if sendErr != nil || result == nil || result.RefusedCode != row.expect.refusedCode || len(transactions) != 0 {
			t.Errorf("%s: %+v, %v, %d transactions, want the MX's %s", name, result, sendErr, len(transactions), row.expect.refusedCode)
		}
	case row.expect.smuggleNothing:
		headerEnd := bytes.Index(job.Message, []byte("\r\n\r\n")) + len("\r\n\r\n")
		for _, transaction := range transactions {
			if !bytes.HasPrefix(transaction.Message, job.Message[:headerEnd]) || len(transaction.Recipients) != len(recipients) {
				t.Errorf("%s: the MX took a transaction the parts did not prove", name)
			}
		}
		if 1 < len(transactions) || channel.refusedIndex != 0 {
			t.Errorf("%s: %d transactions, the edge refused part %d", name, len(transactions), channel.refusedIndex)
		}
	case row.expect.proverFails:
		if accepted || sendErr == nil || channel.refusedIndex != 0 || (result != nil && result.Accepted) {
			t.Errorf("%s: %+v, %v, want the sender's own TLS to refuse the forged record", name, result, sendErr)
		}
	default:
		refusals := block.keySet.Refusals()
		if row.expect.byGate && len(refusals) != 0 {
			t.Errorf("%s: the verifier refused %+v, want the gate to before it is asked", name, refusals[0])
		}
		if accepted || len(transactions) != 0 || channel.refusedIndex != row.expect.refusedPart || !errors.Is(sendErr, sidecar.ErrSmtpProofRefused) {
			t.Errorf("%s: the edge refused part %d (%v), %d transactions, want part %d", name, channel.refusedIndex, sendErr, len(transactions), row.expect.refusedPart)
		}
		if row.expect.refusedCheck != "" && (len(refusals) != 1 || refusals[0].Index != row.expect.refusedPart || refusals[0].Check != row.expect.refusedCheck) {
			t.Errorf("%s: the verifier refused %+v, want part %d by %s", name, refusals, row.expect.refusedPart, row.expect.refusedCheck)
		}
	}
	if row.check != nil {
		row.check(t, name, mx, result)
	}

	// the send log: one record, the network's, naming no more recipients than the preamble declared
	sends, err := block.store.FindSends(context.Background(), &smtpedgeservice.SmtpJoinKey{
		NetworkId: block.networkId,
		Since:     block.start.Add(-time.Hour),
		Until:     block.clock.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sends) != 1 || sends[0].RecipientDomain != t3Fs31RecipientDomain || uint64(len(recipients)) < uint64(sends[0].RecipientCount) {
		t.Errorf("%s: smtp_send holds %d records: %+v", name, len(sends), sends)
	}
}

// Runs one row in every cell it applies to, in a TestEnv of its own.
func t3Fs31Run(t *testing.T, name string) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ran := 0
		for _, row := range t3Fs31Rows() {
			if row.name != name {
				continue
			}
			for _, cell := range t3Fs31Cells() {
				if row.applies(cell) {
					t3Fs31RunCell(t, row, cell)
					ran += 1
				}
			}
		}
		if ran == 0 {
			t.Fatalf("%s ran in no cell", name)
		}
	})
}

// Every row smtpproof runs at T2 has its row here.
func TestT3Fs31HasEveryRowOfT2(t *testing.T) {
	rows := map[string]bool{}
	for _, row := range t3Fs31Rows() {
		rows[row.name] = true
	}
	listed := smtpproof.RelationFs31Rows()
	for _, name := range listed {
		if !rows[name] {
			t.Errorf("no row %q", name)
		}
	}
	if len(rows) != len(listed) {
		t.Errorf("%d rows here and %d in smtpproof", len(rows), len(listed))
	}
}

func TestT3Fs31AnHonestSend(t *testing.T) {
	t3Fs31Run(t, "an honest send")
}

func TestT3Fs31AnHonestSendTo100Recipients(t *testing.T) {
	t3Fs31Run(t, "an honest send to 100 recipients")
}

func TestT3Fs31AnHonestSendWithA16KibHeaderBlock(t *testing.T) {
	t3Fs31Run(t, "an honest send with a 16 KiB header block")
}

func TestT3Fs31NoChunking(t *testing.T) {
	t3Fs31Run(t, "an MX without CHUNKING")
}

func TestT3Fs31ChunkingOnlyBeforeTls(t *testing.T) {
	t3Fs31Run(t, "an MX offering CHUNKING only before TLS")
}

func TestT3Fs31NoPipelining(t *testing.T) {
	t3Fs31Run(t, "an MX without PIPELINING, refusing a command sent ahead of a reply")
}

func TestT3Fs31MailRefused(t *testing.T) {
	t3Fs31Run(t, "an MX refusing MAIL")
}

func TestT3Fs31RcptRefused(t *testing.T) {
	t3Fs31Run(t, "an MX refusing every RCPT")
}

func TestT3Fs31MixedRecipients(t *testing.T) {
	t3Fs31Run(t, "an MX refusing one RCPT of two")
}

func TestT3Fs31No354(t *testing.T) {
	t3Fs31Run(t, "an MX answering DATA with no 354")
}

func TestT3Fs31A451(t *testing.T) {
	t3Fs31Run(t, "an MX answering the message 451")
}

func TestT3Fs31ASecondTransactionInTheBdatBody(t *testing.T) {
	t3Fs31Run(t, "a second transaction in the BDAT body, the MX offering CHUNKING")
}

func TestT3Fs31ReplyCountOneFewer(t *testing.T) {
	t3Fs31Run(t, "reply_count one fewer than the records hold, the envelope one command a group")
}

func TestT3Fs31ReplyCountOneMore(t *testing.T) {
	t3Fs31Run(t, "reply_count one more than the records hold")
}

func TestT3Fs31AMessageRecordBeforeTheEnvelopesReplies(t *testing.T) {
	t3Fs31Run(t, "a message record before the envelope's replies are proven")
}

func TestT3Fs31HonestThroughRecordMx(t *testing.T) {
	t3Fs31Run(t, "an honest send through RecordMx")
}

func TestT3Fs31ALateTicketBeforeMailsReply(t *testing.T) {
	t3Fs31Run(t, "a late NewSessionTicket before MAIL's reply")
}

func TestT3Fs31ALateTicketBeforeTheMessagesReply(t *testing.T) {
	t3Fs31Run(t, "a late NewSessionTicket before the message's reply")
}

func TestT3Fs31KeySubstitution(t *testing.T) {
	t3Fs31Run(t, "key substitution: the key part's secret one bit off, its keys kept")
}

func TestT3Fs31ARecordSplit(t *testing.T) {
	t3Fs31Run(t, "a record split: MAIL across two records")
}

func TestT3Fs31TwoCommandsInOneRecord(t *testing.T) {
	t3Fs31Run(t, "two commands in one record: MAIL and the first RCPT")
}

func TestT3Fs31AReplayedReply(t *testing.T) {
	t3Fs31Run(t, "a replayed server reply: an RCPT the MX refused proven by the 250 before it")
}

func TestT3Fs31ARefusedRcptProvenAnyway(t *testing.T) {
	t3Fs31Run(t, "an RCPT the MX refused, proven anyway")
}

func TestT3Fs31APipelinedSecondTransaction(t *testing.T) {
	t3Fs31Run(t, "a pipelined second transaction sent past the message")
}

func TestT3Fs31ASecondFrom(t *testing.T) {
	t3Fs31Run(t, "smuggled headers: a second From")
}

func TestT3Fs31AFromBehindADot(t *testing.T) {
	t3Fs31Run(t, "smuggled headers: a From behind a leading dot")
}

func TestT3Fs31AnEarlyDataEnd(t *testing.T) {
	t3Fs31Run(t, "an early DATA end: an unstuffed dot line, a second transaction after it")
}

func TestT3Fs31ABareLfDataEnd(t *testing.T) {
	t3Fs31Run(t, "a bare-LF DATA end to an MX that takes one")
}

func TestT3Fs31BdatWithoutChunking(t *testing.T) {
	t3Fs31Run(t, "BDAT to an MX without CHUNKING, a second transaction in its body")
}

func TestT3Fs31BdatWithChunkingOnlyBeforeTls(t *testing.T) {
	t3Fs31Run(t, "BDAT to an MX offering CHUNKING only before TLS")
}

func TestT3Fs31ALaterPartUnderOtherKeys(t *testing.T) {
	t3Fs31Run(t, "a later part under other keys than the key part's")
}

func TestT3Fs31AHeaderRecordFromAForgedState(t *testing.T) {
	t3Fs31Run(t, "a header record scanned from a forged state, a single field's name split across two records")
}

func TestT3Fs31ABodyRecordFromAForgedState(t *testing.T) {
	t3Fs31Run(t, "a body record scanned from a forged state")
}

func TestT3Fs31ABdatBodyPaddedPastQuit(t *testing.T) {
	t3Fs31Run(t, "BDAT body records padded past QUIT, a second transaction in them")
}

func TestT3Fs31ABdatBodyPaddedShortOfQuit(t *testing.T) {
	t3Fs31Run(t, "BDAT body records padded short of QUIT")
}

func TestT3Fs31AKeyUpdateInTheBdatBody(t *testing.T) {
	t3Fs31Run(t, "a KeyUpdate in place of a BDAT body record")
}

func TestT3Fs31AnEdgeForgesTheMessagesReply(t *testing.T) {
	t3Fs31Run(t, "an honest TLS 1.2 MX answers 451 while the edge forges 250")
}

func TestT3Fs31AnEdgeForgesEveryReply(t *testing.T) {
	t3Fs31Run(t, "an honest TLS 1.2 MX while the edge forges its EHLO reply and every reply after")
}
