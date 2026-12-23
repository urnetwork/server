package dnswatch

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// The record types the watch reads. Their values are the presentation names,
// which are also the metric label values.
type RecordType string

const (
	TypeNs    RecordType = "NS"
	TypeMx    RecordType = "MX"
	TypeCaa   RecordType = "CAA"
	TypeDs    RecordType = "DS"
	TypeA     RecordType = "A"
	TypeAaaa  RecordType = "AAAA"
	TypeCname RecordType = "CNAME"
	TypeHttps RecordType = "HTTPS"
	// Not a wire type: the CNAME of an Amazon SES DKIM token, asked as a
	// CNAME and reported apart from the key names' CNAMEs, so that its
	// change pages (warp's DnsDkimChanged).
	TypeDkim RecordType = "DKIM"
)

// Every record type the watch judges, in a fixed order.
func RecordTypes() []RecordType {
	return []RecordType{TypeNs, TypeMx, TypeCaa, TypeDs, TypeA, TypeAaaa, TypeCname, TypeHttps, TypeDkim}
}

// The wire types of CAA (RFC 8659) and DS (RFC 4034), which dnsmessage does
// not name.
const (
	dnsTypeCaa dnsmessage.Type = 257
	dnsTypeDs  dnsmessage.Type = 43
)

func (self RecordType) dnsType() (dnsmessage.Type, bool) {
	switch self {
	case TypeNs:
		return dnsmessage.TypeNS, true
	case TypeMx:
		return dnsmessage.TypeMX, true
	case TypeCaa:
		return dnsTypeCaa, true
	case TypeDs:
		return dnsTypeDs, true
	case TypeA:
		return dnsmessage.TypeA, true
	case TypeAaaa:
		return dnsmessage.TypeAAAA, true
	case TypeCname:
		return dnsmessage.TypeCNAME, true
	case TypeHttps:
		return dnsmessage.TypeHTTPS, true
	default:
		return 0, false
	}
}

// One record of an answer, in a normalized presentation form that compares
// as a string: names are lower case without the trailing dot, an address is
// netip's form, MX is "preference host", CAA is "flags tag value", DS is
// "keytag algorithm digesttype DIGEST" (the digest upper case hex), and HTTPS
// is "priority target" (its parameters, which rotate with Cloudflare's ECH
// keys, are left out: the watch judges an HTTPS record's presence only).
type Record struct {
	Name string
	Type RecordType
	Data string
}

// One DNS server, asked one question at a time. Safe for concurrent use.
type Resolver interface {
	// The answer section's records of the question's type and its CNAME
	// records, for name and every name of a CNAME chain the server followed.
	// A name without records of the type, or that does not exist, answers no
	// records and no error. An error is a question the server did not
	// answer: a timeout, a server failure or refusal, a malformed reply, or,
	// from a server asked as an authority, a reply that is not authoritative.
	Lookup(ctx context.Context, name string, recordType RecordType) ([]Record, error)
}

// The EDNS(0) payload size the queries offer: the DNS flag day 2020 value,
// which fits an unfragmented datagram on any path. A larger answer comes
// back truncated and is asked again over TCP.
const ednsUdpPayloadSize = 1232

// A Resolver that asks one server over the DNS wire protocol: UDP, then TCP
// when an answer is truncated. A recursive server is asked with recursion
// desired; an authority without it, and its reply must be authoritative.
type serverResolver struct {
	// ip:port
	address   string
	recursive bool
	settings  *ResolverSettings
}

// The tunables of one server's lookups.
type ResolverSettings struct {
	// The most one attempt may take, UDP and a TCP retry together.
	Timeout time.Duration
	// Attempts per question, the first included. A server that drops one
	// datagram is asked again. Non-positive means one.
	Attempts int
}

func DefaultResolverSettings() *ResolverSettings {
	return &ResolverSettings{
		Timeout:  4 * time.Second,
		Attempts: 2,
	}
}

// NewRecursiveResolver asks the recursive resolver at address (ip:port).
func NewRecursiveResolver(address string, settings *ResolverSettings) Resolver {
	return &serverResolver{address: address, recursive: true, settings: settings}
}

// NewAuthoritativeResolver asks the authoritative server at address (ip:port)
// and refuses a reply that is not authoritative.
func NewAuthoritativeResolver(address string, settings *ResolverSettings) Resolver {
	return &serverResolver{address: address, recursive: false, settings: settings}
}

// A reply that answered nothing usable: a server failure, a refusal, a
// referral from a server asked as an authority, or a malformed message.
type ServerError struct {
	// a short, fixed reason: an rcode name, "not_authoritative", "malformed"
	Reason string
}

func (self *ServerError) Error() string {
	return "dns server answered " + self.Reason
}

func (self *serverResolver) Lookup(ctx context.Context, name string, recordType RecordType) ([]Record, error) {
	dnsType, ok := recordType.dnsType()
	if !ok {
		return nil, fmt.Errorf("unsupported record type %q", recordType)
	}
	question, err := dnsmessage.NewName(absoluteName(name))
	if err != nil {
		return nil, err
	}
	attempts := max(1, self.settings.Attempts)
	var lastErr error
	for range attempts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		records, err := self.exchange(ctx, question, dnsType)
		if err == nil {
			return records, nil
		}
		lastErr = err
		var serverErr *ServerError
		if errors.As(err, &serverErr) {
			// the server answered; asking again gets the same answer
			return nil, err
		}
	}
	return nil, lastErr
}

// One attempt: the question over UDP, and over TCP when the reply is
// truncated.
func (self *serverResolver) exchange(ctx context.Context, question dnsmessage.Name, dnsType dnsmessage.Type) ([]Record, error) {
	if 0 < self.settings.Timeout {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, self.settings.Timeout)
		defer cancel()
	}
	queryId, query, err := self.buildQuery(question, dnsType)
	if err != nil {
		return nil, err
	}
	reply, err := exchangeUdp(ctx, self.address, query)
	if err != nil {
		return nil, err
	}
	header, records, err := self.parseReply(reply, queryId, question, dnsType)
	if err != nil {
		return nil, err
	}
	if header.Truncated {
		reply, err = exchangeTcp(ctx, self.address, query)
		if err != nil {
			return nil, err
		}
		header, records, err = self.parseReply(reply, queryId, question, dnsType)
		if err != nil {
			return nil, err
		}
		if header.Truncated {
			return nil, &ServerError{Reason: "truncated"}
		}
	}
	return records, nil
}

func (self *serverResolver) buildQuery(question dnsmessage.Name, dnsType dnsmessage.Type) (uint16, []byte, error) {
	// an unguessable id, so an off-path forger has to guess it
	var idBytes [2]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return 0, nil, err
	}
	queryId := binary.BigEndian.Uint16(idBytes[:])
	builder := dnsmessage.NewBuilder(make([]byte, 0, 512), dnsmessage.Header{
		ID:               queryId,
		RecursionDesired: self.recursive,
	})
	builder.EnableCompression()
	if err := builder.StartQuestions(); err != nil {
		return 0, nil, err
	}
	if err := builder.Question(dnsmessage.Question{Name: question, Type: dnsType, Class: dnsmessage.ClassINET}); err != nil {
		return 0, nil, err
	}
	if err := builder.StartAdditionals(); err != nil {
		return 0, nil, err
	}
	var optHeader dnsmessage.ResourceHeader
	if err := optHeader.SetEDNS0(ednsUdpPayloadSize, dnsmessage.RCodeSuccess, false); err != nil {
		return 0, nil, err
	}
	if err := builder.OPTResource(optHeader, dnsmessage.OPTResource{}); err != nil {
		return 0, nil, err
	}
	query, err := builder.Finish()
	return queryId, query, err
}

// The reply's header and its records of the question's type and CNAME. A
// reply to another query (its id or question differs) is malformed, as one
// that does not parse.
func (self *serverResolver) parseReply(
	reply []byte,
	queryId uint16,
	question dnsmessage.Name,
	dnsType dnsmessage.Type,
) (dnsmessage.Header, []Record, error) {
	var parser dnsmessage.Parser
	header, err := parser.Start(reply)
	if err != nil {
		return header, nil, &ServerError{Reason: "malformed"}
	}
	if header.ID != queryId || !header.Response {
		return header, nil, &ServerError{Reason: "malformed"}
	}
	replyQuestion, err := parser.Question()
	if err != nil || replyQuestion.Type != dnsType || !strings.EqualFold(replyQuestion.Name.String(), question.String()) {
		return header, nil, &ServerError{Reason: "malformed"}
	}
	if header.Truncated {
		return header, nil, nil
	}
	switch header.RCode {
	case dnsmessage.RCodeSuccess, dnsmessage.RCodeNameError:
	default:
		return header, nil, &ServerError{Reason: strings.ToLower(strings.TrimPrefix(header.RCode.String(), "RCode"))}
	}
	if !self.recursive && !header.Authoritative {
		return header, nil, &ServerError{Reason: "not_authoritative"}
	}
	if err := parser.SkipAllQuestions(); err != nil {
		return header, nil, &ServerError{Reason: "malformed"}
	}
	answers, err := parser.AllAnswers()
	if err != nil {
		return header, nil, &ServerError{Reason: "malformed"}
	}
	records := []Record{}
	for _, answer := range answers {
		if answer.Header.Class != dnsmessage.ClassINET {
			continue
		}
		if answer.Header.Type != dnsType && answer.Header.Type != dnsmessage.TypeCNAME {
			continue
		}
		record, ok := parseRecord(answer)
		if !ok {
			return header, nil, &ServerError{Reason: "malformed"}
		}
		records = append(records, record)
	}
	return header, records, nil
}

// The normalized record of one answer resource; false for a body that does not
// parse as its type.
func parseRecord(resource dnsmessage.Resource) (Record, bool) {
	record := Record{Name: normalizeName(resource.Header.Name.String())}
	switch body := resource.Body.(type) {
	case *dnsmessage.AResource:
		record.Type = TypeA
		record.Data = netip.AddrFrom4(body.A).String()
	case *dnsmessage.AAAAResource:
		record.Type = TypeAaaa
		record.Data = netip.AddrFrom16(body.AAAA).String()
	case *dnsmessage.CNAMEResource:
		record.Type = TypeCname
		record.Data = normalizeName(body.CNAME.String())
	case *dnsmessage.NSResource:
		record.Type = TypeNs
		record.Data = normalizeName(body.NS.String())
	case *dnsmessage.MXResource:
		record.Type = TypeMx
		record.Data = strconv.Itoa(int(body.Pref)) + " " + normalizeName(body.MX.String())
	case *dnsmessage.HTTPSResource:
		record.Type = TypeHttps
		target := normalizeName(body.Target.String())
		if target == "" {
			// the root: the owner name itself (RFC 9460 §2.5)
			target = "."
		}
		record.Data = strconv.Itoa(int(body.Priority)) + " " + target
	case *dnsmessage.UnknownResource:
		switch body.Type {
		case dnsTypeCaa:
			data, ok := caaData(body.Data)
			if !ok {
				return record, false
			}
			record.Type = TypeCaa
			record.Data = data
		case dnsTypeDs:
			data, ok := dsData(body.Data)
			if !ok {
				return record, false
			}
			record.Type = TypeDs
			record.Data = data
		default:
			return record, false
		}
	default:
		return record, false
	}
	return record, true
}

// A CAA record's rdata (RFC 8659 §4.1) as "flags tag value".
func caaData(rdata []byte) (string, bool) {
	if len(rdata) < 2 {
		return "", false
	}
	flags := rdata[0]
	tagLength := int(rdata[1])
	if tagLength == 0 || len(rdata) < 2+tagLength {
		return "", false
	}
	tag := strings.ToLower(string(rdata[2 : 2+tagLength]))
	value := string(rdata[2+tagLength:])
	return strconv.Itoa(int(flags)) + " " + tag + " " + value, true
}

// A DS record's rdata (RFC 4034 §5.1) as "keytag algorithm digesttype DIGEST".
func dsData(rdata []byte) (string, bool) {
	if len(rdata) < 5 {
		return "", false
	}
	keyTag := binary.BigEndian.Uint16(rdata[0:2])
	return fmt.Sprintf("%d %d %d %X", keyTag, rdata[2], rdata[3], rdata[4:]), true
}

// The most bytes a DNS message over TCP may hold (its 2-byte length prefix).
const maxTcpMessageSize = 65535

// Sends query to address over UDP and reads one datagram back. The socket is
// connected, so the kernel drops datagrams from any other source.
func exchangeUdp(ctx context.Context, address string, query []byte) ([]byte, error) {
	dialer := &net.Dialer{}
	conn, err := dialer.DialContext(ctx, "udp", address)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	stop := context.AfterFunc(ctx, func() {
		conn.SetDeadline(time.Now())
	})
	defer stop()
	if _, err := conn.Write(query); err != nil {
		return nil, err
	}
	buffer := make([]byte, ednsUdpPayloadSize)
	n, err := conn.Read(buffer)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	return buffer[:n], nil
}

// Sends query to address over TCP with its length prefix and reads the reply.
func exchangeTcp(ctx context.Context, address string, query []byte) ([]byte, error) {
	dialer := &net.Dialer{}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	stop := context.AfterFunc(ctx, func() {
		conn.SetDeadline(time.Now())
	})
	defer stop()
	framed := make([]byte, 2+len(query))
	binary.BigEndian.PutUint16(framed[:2], uint16(len(query)))
	copy(framed[2:], query)
	if _, err := conn.Write(framed); err != nil {
		return nil, err
	}
	var lengthBytes [2]byte
	if _, err := io.ReadFull(conn, lengthBytes[:]); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	length := int(binary.BigEndian.Uint16(lengthBytes[:]))
	if length == 0 || maxTcpMessageSize < length {
		return nil, &ServerError{Reason: "malformed"}
	}
	reply := make([]byte, length)
	if _, err := io.ReadFull(conn, reply); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	return reply, nil
}

// A name as the watch compares it: lower case, without surrounding space or
// the trailing dot.
func normalizeName(name string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".")
}

// A name as the wire asks it: absolute, with the trailing dot.
func absoluteName(name string) string {
	return normalizeName(name) + "."
}

// A short, fixed classification of a lookup error, safe as a log field.
func ErrorClass(err error) string {
	var serverErr *ServerError
	var netErr net.Error
	switch {
	case err == nil:
		return ""
	case errors.As(err, &serverErr):
		return serverErr.Reason
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	default:
		return "network"
	}
}
