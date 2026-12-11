package controller

// The raw MIME of an email that carries files (AttachmentTemplate) or headers
// of its own (the one-click unsubscribe of account_email_stream.go), for SES
// SendRawEmail. The body is multipart/alternative (text, then html, both
// quoted-printable). With files, the message is multipart/mixed: the body,
// then the files, base64. Every other email goes through SendEmail, which
// writes its own MIME.

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"strings"
	"time"
)

// SES refuses a raw message larger than 10 MB, counted after encoding.
const rawEmailMaxByteCount = 10 * 1024 * 1024

// The length of a base64 line in a MIME part (RFC 2045).
const rawEmailBase64LineLength = 76

// One email, ready to be written as MIME.
type rawEmail struct {
	from        string
	to          string
	replyTo     string
	subject     string
	bodyText    string
	bodyHtml    string
	attachments []*EmailAttachment
	// headers of the email's own, in order, after the standard ones
	headers []rawEmailHeader
	date    time.Time
}

// One header an email adds. Only the headers rawEmailHeaderNames allows are
// written, and only with a one-line printable ASCII value.
type rawEmailHeader struct {
	name  string
	value string
}

// The headers an email may add.
var rawEmailHeaderNames = map[string]bool{
	"List-Unsubscribe":      true,
	"List-Unsubscribe-Post": true,
}

// Whether the value is one line of printable ASCII.
func rawEmailHeaderValueValid(value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(value); i += 1 {
		if c := value[i]; c < 0x20 || 0x7e < c {
			return false
		}
	}
	return true
}

// The value as one header address: a single mailbox with no line break,
// formatted for a header. ok is false for anything else.
func emailHeaderAddress(value string) (address string, ok bool) {
	value = strings.TrimSpace(value)
	if value == "" || strings.ContainsAny(value, "\r\n") {
		return "", false
	}
	parsed, err := mail.ParseAddress(value)
	if err != nil {
		return "", false
	}
	if parsed.Name == "" {
		return parsed.Address, true
	}
	return parsed.String(), true
}

// Writes the email as MIME. Every header value is checked or encoded, so text
// from a template (a buyer's signature in a subject) cannot add a header.
func buildRawEmail(email *rawEmail) ([]byte, error) {
	from, ok := emailHeaderAddress(email.from)
	if !ok {
		return nil, errors.New("raw email: invalid sender address")
	}
	to, ok := emailHeaderAddress(email.to)
	if !ok {
		return nil, errors.New("raw email: invalid recipient address")
	}
	replyTo := ""
	if email.replyTo != "" {
		if replyTo, ok = emailHeaderAddress(email.replyTo); !ok {
			return nil, errors.New("raw email: invalid reply-to address")
		}
	}
	if email.subject == "" || strings.ContainsAny(email.subject, "\r\n") {
		return nil, errors.New("raw email: the subject must be one line")
	}
	for _, header := range email.headers {
		if !rawEmailHeaderNames[header.name] {
			return nil, fmt.Errorf("raw email: header %q may not be added", header.name)
		}
		if !rawEmailHeaderValueValid(header.value) {
			return nil, fmt.Errorf("raw email: header %s must be one line of printable ASCII", header.name)
		}
	}

	out := &bytes.Buffer{}
	mixed := multipart.NewWriter(out)
	writeHeader := func(name string, value string) {
		fmt.Fprintf(out, "%s: %s\r\n", name, value)
	}
	writeHeader("From", from)
	writeHeader("To", to)
	if replyTo != "" {
		writeHeader("Reply-To", replyTo)
	}
	writeHeader("Subject", mime.QEncoding.Encode("utf-8", email.subject))
	writeHeader("Date", email.date.Format(time.RFC1123Z))
	for _, header := range email.headers {
		writeHeader(header.name, header.value)
	}
	writeHeader("MIME-Version", "1.0")

	// the body: text, then html, the preferred last (RFC 2046 §5.1.4)
	body := &bytes.Buffer{}
	alternative := multipart.NewWriter(body)
	for _, bodyPart := range []struct {
		contentType string
		content     string
	}{
		{"text/plain; charset=UTF-8", email.bodyText},
		{"text/html; charset=UTF-8", email.bodyHtml},
	} {
		partWriter, err := alternative.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {bodyPart.contentType},
			"Content-Transfer-Encoding": {"quoted-printable"},
		})
		if err != nil {
			return nil, err
		}
		encoder := quotedprintable.NewWriter(partWriter)
		if _, err := io.WriteString(encoder, bodyPart.content); err != nil {
			return nil, err
		}
		if err := encoder.Close(); err != nil {
			return nil, err
		}
	}
	if err := alternative.Close(); err != nil {
		return nil, err
	}
	if len(email.attachments) == 0 {
		// no files: the body is the message
		writeHeader("Content-Type", mime.FormatMediaType("multipart/alternative", map[string]string{"boundary": alternative.Boundary()}))
		out.WriteString("\r\n")
		out.Write(body.Bytes())
		if rawEmailMaxByteCount < out.Len() {
			return nil, fmt.Errorf("raw email: %d bytes, over the %d SES accepts", out.Len(), rawEmailMaxByteCount)
		}
		return out.Bytes(), nil
	}
	writeHeader("Content-Type", mime.FormatMediaType("multipart/mixed", map[string]string{"boundary": mixed.Boundary()}))
	out.WriteString("\r\n")
	bodyWriter, err := mixed.CreatePart(textproto.MIMEHeader{
		"Content-Type": {mime.FormatMediaType("multipart/alternative", map[string]string{"boundary": alternative.Boundary()})},
	})
	if err != nil {
		return nil, err
	}
	if _, err := bodyWriter.Write(body.Bytes()); err != nil {
		return nil, err
	}

	for _, attachment := range email.attachments {
		filename := attachment.Filename
		if filename == "" || strings.ContainsAny(filename, "\r\n\"/\\") {
			return nil, fmt.Errorf("raw email: invalid attachment name %q", filename)
		}
		contentType := attachment.ContentType
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		mediaType, _, err := mime.ParseMediaType(contentType)
		if err != nil {
			return nil, fmt.Errorf("raw email: attachment %s: %w", filename, err)
		}
		partWriter, err := mixed.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {mime.FormatMediaType(mediaType, map[string]string{"name": filename})},
			"Content-Disposition":       {mime.FormatMediaType("attachment", map[string]string{"filename": filename})},
			"Content-Transfer-Encoding": {"base64"},
		})
		if err != nil {
			return nil, err
		}
		if err := writeBase64Lines(partWriter, attachment.Data); err != nil {
			return nil, err
		}
	}
	if err := mixed.Close(); err != nil {
		return nil, err
	}
	if rawEmailMaxByteCount < out.Len() {
		return nil, fmt.Errorf("raw email: %d bytes, over the %d SES accepts", out.Len(), rawEmailMaxByteCount)
	}
	return out.Bytes(), nil
}

// Writes the data as base64 in lines of 76 characters.
func writeBase64Lines(w io.Writer, data []byte) error {
	encoded := base64.StdEncoding.EncodeToString(data)
	for 0 < len(encoded) {
		n := min(rawEmailBase64LineLength, len(encoded))
		if _, err := io.WriteString(w, encoded[:n]+"\r\n"); err != nil {
			return err
		}
		encoded = encoded[n:]
	}
	return nil
}
