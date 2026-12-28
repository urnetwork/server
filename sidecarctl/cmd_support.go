// Human support goes through the feedback service's triage routes. The operator
// keeps the pinned hostname and key in one owner-only JSON file. No key or note
// belongs in arguments, logs, a URL, an error or a redirected request.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/feedback"
)

// The deployment provisions this file separately from every customer credential.
type supportCredential struct {
	Host string `json:"host"`
	Key  string `json:"key"`
}

// Independent per invocation. Nonpositive limits close the corresponding operation.
type supportCommandSettings struct {
	// A single bounded call, including the body read.
	timeout time.Duration
	// Maximum size of the local credential file in bytes.
	credentialMaxByteCount int64
	// A response holds a bounded page of escaped JSON messages.
	responseMaxByteCount int64
	// The write limits shared with the service.
	feedback *feedback.FeedbackSettings
}

// Each operator uses a separate client without environment proxies or redirects.
func defaultSupportCommandSettings() *supportCommandSettings {
	return &supportCommandSettings{
		// a draft takes as long as its model does
		timeout:                feedback.DefaultFeedbackSettings().DraftTimeout,
		credentialMaxByteCount: 4 * 1024,
		responseMaxByteCount:   16 * 1024 * 1024,
		feedback:               feedback.DefaultFeedbackSettings(),
	}
}

// The hostname comes from the credential file, never a command argument.
var supportCredentialHost = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// Reject a missing file, group or public permissions, and invalid endpoint or key data.
func (self *supportCommandSettings) credential(path string) (*supportCredential, error) {
	invalid := errors.New("a private triage credential file with host and key is required")
	file, err := os.Open(path)
	if err != nil {
		return nil, invalid
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, invalid
	}
	data, err := io.ReadAll(io.LimitReader(file, self.credentialMaxByteCount+1))
	credential := &supportCredential{}
	if err != nil || int64(len(data)) > self.credentialMaxByteCount || json.Unmarshal(data, credential) != nil ||
		!supportCredentialHost.MatchString(credential.Host) {
		return nil, invalid
	}
	key, err := base64.RawURLEncoding.Strict().DecodeString(credential.Key)
	if err != nil || len(key) != sha256.Size || base64.RawURLEncoding.EncodeToString(key) != credential.Key {
		return nil, invalid
	}
	return credential, nil
}

// Input is one line for the author followed by a note for reply or status.
func (self *supportCommandSettings) run(action string, args []string, input io.Reader, prompts io.Writer, out io.Writer, transport http.RoundTripper) error {
	flags := flag.NewFlagSet("support "+action, flag.ContinueOnError)
	file := flags.String("credential", "", "private file with host and key")
	status, after, regressed := "", int64(0), false
	fixedIn, reason, agent := "", "", ""
	expected := 0
	switch action {
	case "list":
		flags.StringVar(&status, "status", "", "only this status")
		flags.BoolVar(&regressed, "regressed", false, "only fixed failures reported again from their fix or later")
		flags.Int64Var(&after, "after", 0, "last entry id")
	case "draft":
	case "show":
		flags.Int64Var(&after, "after", 0, "last event sequence")
	case "reply", "status":
		flags.IntVar(&expected, "expected-seq", 0, "latest reviewed sequence")
		if action == "status" {
			flags.StringVar(&fixedIn, "fixed-in", "", "release, next or server date")
			flags.StringVar(&reason, "reason", "", "closure reason")
		}
	case "pause":
		flags.StringVar(&agent, "agent", "", "registered agent in this network")
	default:
		return sidecarctlUsageErrorf("unknown support command")
	}
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	count := 1
	if action == "list" {
		count = 0
	} else if action == "status" {
		count = 2
	}
	if len(positionals) != count || after < 0 || *file == "" || ((action == "reply" || action == "status") && expected <= 0) {
		return sidecarctlUsageErrorf("check the entry, credential, cursor and expected sequence")
	}
	path := "/v1/triage/entries"
	query := url.Values{}
	if action == "list" {
		query.Set("product", feedback.FeedbackProductUrnetwork)
		query.Set("status", status)
		if regressed {
			query.Set("regressed", "true")
		}
	} else if action == "pause" {
		if _, err := server.ParseId(positionals[0]); err != nil {
			return sidecarctlUsageErrorf("a network id is required")
		}
		emptyAgent := false
		flags.Visit(func(f *flag.Flag) {
			if f.Name == "agent" && strings.TrimSpace(agent) == "" {
				emptyAgent = true
			}
		})
		if emptyAgent {
			return sidecarctlUsageErrorf("an agent flag requires its registered name")
		}
		path = "/v1/triage/pause"
	} else {
		id, err := strconv.ParseInt(positionals[0], 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != positionals[0] {
			return sidecarctlUsageErrorf("a numeric entry id is required")
		}
		path += "/" + positionals[0]
		if action == "draft" {
			path += "/draft"
		}
	}
	if after != 0 {
		query.Set("after", strconv.FormatInt(after, 10))
	}
	credential, err := self.credential(*file)
	if err != nil {
		return err
	}
	method := http.MethodGet
	var payload []byte
	var writeId string
	if action == "draft" {
		method = http.MethodPost
	} else if action == "reply" || action == "status" || action == "pause" {
		method = http.MethodPost
		fmt.Fprintln(prompts, "Author name")
		reader := bufio.NewReaderSize(input, self.feedback.TriageAuthorMaxLength+2)
		line, err := reader.ReadSlice('\n')
		author := strings.TrimSpace(string(line))
		if err != nil || author == "" || len(author) > self.feedback.TriageAuthorMaxLength {
			return errors.New("provide a name on its own line")
		}
		if action == "pause" {
			payload, err = json.Marshal(&feedback.TriagePause{Author: author, Network: positionals[0], Agent: agent})
		} else {
			fmt.Fprintln(prompts, "Note, ending at EOF")
			note, readErr := io.ReadAll(io.LimitReader(reader, int64(self.feedback.TextMaxByteCount)+1))
			if readErr != nil || len(note) > self.feedback.TextMaxByteCount || (action == "reply" && len(bytes.TrimSpace(note)) == 0) {
				return errors.New("a valid note within the support limit is required")
			}
			write := &feedback.TriageWrite{Author: author, ExpectedSeq: expected, Note: strings.TrimSuffix(string(note), "\n")}
			if action == "reply" {
				path += "/notes"
			} else {
				path += "/status"
				write.To, write.FixedIn, write.Reason = positionals[1], fixedIn, reason
			}
			var id [16]byte
			if _, err := rand.Read(id[:]); err != nil {
				return errors.New("could not create the write id")
			}
			writeId = hex.EncodeToString(id[:])
			payload, err = json.Marshal(write)
		}
		if err != nil {
			return errors.New("invalid support write")
		}
	}
	data, err := self.call(credential, method, path, query, payload, writeId, transport)
	if err != nil {
		return err
	}
	// Emit a JSON document. Control characters in an entry remain escaped.
	return json.NewEncoder(out).Encode(json.RawMessage(data))
}

// Shows the oldest messages that nobody on duty read yet, then asks who read them and marks exactly these. With no
// name, or no input to ask on, they stay unread.
func (self *supportCommandSettings) duty(args []string, input io.Reader, prompts io.Writer, out io.Writer, transport http.RoundTripper) error {
	flags := flag.NewFlagSet("support duty", flag.ContinueOnError)
	file := flags.String("credential", "", "private file with host and key")
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	if len(positionals) != 0 || *file == "" {
		return sidecarctlUsageErrorf("the duty's list takes the credential alone")
	}
	credential, err := self.credential(*file)
	if err != nil {
		return err
	}
	data, err := self.call(credential, http.MethodGet, "/v1/triage/duty", nil, nil, "", transport)
	if err != nil {
		return err
	}
	list := &feedback.DutyRead{}
	if json.Unmarshal(data, list) != nil {
		return errors.New("invalid support response")
	}
	if err := json.NewEncoder(out).Encode(json.RawMessage(data)); err != nil {
		return err
	}
	if len(list.Messages) == 0 || input == nil {
		return nil
	}
	fmt.Fprintf(prompts, "Your name, once you have read these %d. An empty line leaves them unread\n", len(list.Messages))
	line, err := bufio.NewReaderSize(input, self.feedback.TriageAuthorMaxLength+2).ReadSlice('\n')
	list.Author = strings.TrimSpace(string(line))
	if errors.Is(err, bufio.ErrBufferFull) || self.feedback.TriageAuthorMaxLength < len(list.Author) {
		return errors.New("provide a shorter name on its own line")
	}
	if err != nil || list.Author == "" {
		return nil
	}
	payload, err := json.Marshal(list)
	if err != nil {
		return errors.New("invalid support write")
	}
	data, err = self.call(credential, http.MethodPost, "/v1/triage/duty/read", nil, payload, "", transport)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(json.RawMessage(data))
}

// One request to the triage routes: the JSON it answered.
func (self *supportCommandSettings) call(credential *supportCredential, method string, path string, query url.Values, payload []byte, writeId string, transport http.RoundTripper) ([]byte, error) {
	endpoint := &url.URL{Scheme: "https", Host: credential.Host, Path: path, RawQuery: query.Encode()}
	ctx, cancel := context.WithTimeout(context.Background(), self.timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, endpoint.String(), bytes.NewReader(payload))
	if err != nil {
		return nil, errors.New("invalid support endpoint")
	}
	request.Header.Set("Authorization", feedback.TriageAuthorizationPrefix+credential.Key)
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/json")
	}
	if writeId != "" {
		request.Header.Set("Idempotency-Key", writeId)
	}
	if transport == nil {
		transport = sidecar.NewSupportServiceTransport(self.timeout)
	}
	// A single round trip never follows a redirect with credentials or customer text.
	response, err := transport.RoundTrip(request)
	if err != nil {
		return nil, errors.New("support service unavailable, check the current entry before a new write")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("support service refused the operation (HTTP %d)", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, self.responseMaxByteCount+1))
	if err != nil || int64(len(data)) > self.responseMaxByteCount || !json.Valid(data) {
		return nil, errors.New("invalid support response")
	}
	return data, nil
}

// Each command has its own help entry and may run without loading any customer credentials.
func init() {
	for _, command := range []struct{ action, usage, summary string }{
		{action: "list", usage: "[--status=<state>] [--regressed] [--after=<entry>]", summary: "List URnetwork support entries."},
		{action: "show", usage: "<entry> [--after=<seq>]", summary: "Read the entry, attachments and event history."},
		{action: "draft", usage: "<entry>", summary: "Ask support's own model setting for a draft reply. Nothing is sent to the person."},
		{action: "reply", usage: "<entry> --expected-seq=<seq>", summary: "Read the author and reply from standard input."},
		{action: "status", usage: "<entry> <state> --expected-seq=<seq> [--fixed-in=<release>] [--reason=<reason>]", summary: "Read the author and optional note from standard input."},
		{action: "pause", usage: "<network> [--agent=<name>]", summary: "Pause submissions for a network or one agent. Read the author from standard input."},
	} {
		registerSidecarctlCommand(&sidecarctlCommand{
			words: "support " + command.action, usage: command.usage + " --credential=<file>", summary: command.summary,
			run: func(args []string, out io.Writer) error {
				return defaultSupportCommandSettings().run(command.action, args, os.Stdin, os.Stderr, out, nil)
			},
		})
	}
	registerSidecarctlCommand(&sidecarctlCommand{
		words: "support duty", usage: "--credential=<file>",
		summary: "Read the support messages that nobody on duty read yet, then give your name to mark them read.",
		run: func(args []string, out io.Writer) error {
			// a person marks what they read, at a terminal: a program that runs this only sees the list
			var input io.Reader
			if info, err := os.Stdin.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
				input = os.Stdin
			}
			return defaultSupportCommandSettings().duty(args, input, os.Stderr, out, nil)
		},
	})
}
