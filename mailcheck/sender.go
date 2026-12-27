package mailcheck

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sidecar"
)

// What came of asking for one send.
type sendOutcome int

const (
	// Nobody knows whether it went. The zero value, so what isn't told apart is never sent twice.
	sendUncertain sendOutcome = iota
	// In the test network's outbox, under the Message-ID that comes with it.
	sendQueued
	// Nothing went, and a person has to approve this mailbox first.
	sendUnapproved
	// Nothing went, and the same mail may go later.
	sendLater
	// Nothing went, and asking again changes nothing.
	sendRefused
)

// Sends one plain message from the test network's address.
type mailSender interface {
	// messageId, without its brackets, comes with sendQueued alone.
	Send(ctx context.Context, to string, subject string, text string) (messageId string, outcome sendOutcome)
}

// The codes of `ur`'s own refusals that say that nothing went (sidecar's mcp package, which only `ur` links). Its code
// for what is unavailable, -32011, isn't one: a write whose answer was lost has it too.
const (
	urCodeFailedPrecondition = -32004
	urCodeRateLimited        = -32005
	urCodeRefused            = -32008
)

// Sends through the installed `ur`, the test network's own profile, as mail_send of `ur mcp`. That is the way a program
// sends with nobody present: `ur mail send` asks a person on the terminal, which nothing here answers in their place,
// and mail_send lets a message go at once only to a mailbox that a person approved for this address before
// (`mailcheck approve`). A child process, so the check runs what people run: the released `ur` with its own daemon,
// outbox and prover, and no copy of the client in this program. Each send is a session of its own, which has read
// nothing and is held back for nothing it read.
type urSender struct {
	path    string
	profile string
	from    string
	timeout time.Duration
}

func newUrSender(settings *Settings) *urSender {
	return &urSender{path: settings.UrPath, profile: settings.ProfileFolder, from: settings.Address, timeout: settings.SendTimeout}
}

// What a Unix socket's path takes on Linux, its end included.
const urSocketPathMaxByteCount = 107

// Where the profile's own daemon listens. Past urSocketPathMaxByteCount `ur` takes a place that every profile of this
// user shares, and the mail would come from somebody's own network.
func urSocketPath(profile string) string {
	return filepath.Join(profile, "run", "ur", "default.sock")
}

// The environment that makes `ur` the test network's: its home, its state and its socket are in profile, and nothing of
// this user's own comes along.
func urEnvironment(profile string) []string {
	return []string{
		"HOME=" + profile, "XDG_RUNTIME_DIR=" + filepath.Join(profile, "run"),
		"PATH=/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8",
	}
}

// profile and what the environment names in it, private to this user.
func prepareUrProfile(profile string) error {
	for _, folder := range []string{profile, filepath.Join(profile, "run")} {
		if err := privateFolder(folder); err != nil {
			return err
		}
	}
	return nil
}

// `ur` with args as the test network's.
func urCommand(path string, profile string, args ...string) *exec.Cmd {
	command := exec.Command(path, args...)
	command.Env, command.Dir = urEnvironment(profile), profile
	return command
}

// Runs `ur` with args at a person's terminal, which it takes over. input is its standard input, the terminal's for nil.
func (self *Settings) RunUr(input *os.File, args ...string) error {
	if !filepath.IsAbs(self.ProfileFolder) || !filepath.IsAbs(self.UrPath) {
		return errors.New("mail_auth.yml: socket, or program's profile or ur, is not a full path")
	}
	if err := prepareUrProfile(self.ProfileFolder); err != nil {
		return err
	}
	if urSocketPathMaxByteCount < len(urSocketPath(self.ProfileFolder)) {
		return errors.New("mail_auth.yml: program's profile is too long a path for the socket of `ur` in it")
	}
	command := urCommand(self.UrPath, self.ProfileFolder, args...)
	if term := os.Getenv("TERM"); term != "" {
		command.Env = append(command.Env, "TERM="+term)
	}
	command.Stdin, command.Stdout, command.Stderr = input, os.Stdout, os.Stderr
	if input == nil {
		command.Stdin = os.Stdin
	}
	// Ctrl-C is for `ur`, which may take a message back first
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)
	return command.Run()
}

func (self *urSender) Send(ctx context.Context, to string, subject string, text string) (string, sendOutcome) {
	ctx, cancel := context.WithTimeout(ctx, self.timeout)
	defer cancel()
	if prepareUrProfile(self.profile) != nil {
		return "", sendLater
	}
	client := gomcp.NewClient(&gomcp.Implementation{Name: "mailcheck", Version: "1"}, nil)
	// `ur`'s own words go nowhere: they may name an address
	session, err := client.Connect(ctx, &gomcp.CommandTransport{Command: urCommand(self.path, self.profile, "mcp")}, nil)
	if err != nil {
		// no send was asked for
		return "", sendLater
	}
	defer session.Close()
	result, err := session.CallTool(ctx, &gomcp.CallToolParams{Name: "mail_send", Arguments: map[string]any{
		"from_alias": self.from, "to": []string{to}, "subject": subject, "text": text,
	}})
	if err != nil {
		return "", sendErrorOutcome(err)
	}
	if result.IsError {
		return "", sendUncertain
	}
	return sendResultOutcome(result.StructuredContent, self.from)
}

// The outcome of a call that failed: only an answer of `ur`'s own that says that nothing went is one.
func sendErrorOutcome(err error) sendOutcome {
	var refusal *jsonrpc.Error
	if !errors.As(err, &refusal) {
		return sendUncertain
	}
	switch refusal.Code {
	case urCodeRateLimited:
		return sendLater
	case urCodeRefused, urCodeFailedPrecondition, jsonrpc.CodeInvalidParams, jsonrpc.CodeMethodNotFound:
		return sendRefused
	}
	return sendUncertain
}

// The outcome in mail_send's answer, for one recipient.
func sendResultOutcome(content any, from string) (messageId string, outcome sendOutcome) {
	encoded, err := json.Marshal(content)
	if err != nil {
		return "", sendUncertain
	}
	var answer struct {
		Data struct {
			Status     string `json:"status"`
			MessageId  string `json:"message_id"`
			Recipients []struct {
				Outcome sidecar.MailSendOutcome `json:"outcome"`
			} `json:"recipients"`
		} `json:"data"`
	}
	if json.Unmarshal(encoded, &answer) != nil || 1 < len(answer.Data.Recipients) {
		return "", sendUncertain
	}
	data := answer.Data
	if data.Status == "approval_pending" {
		return "", sendUnapproved
	}
	if len(data.Recipients) == 1 {
		switch data.Recipients[0].Outcome {
		case sidecar.MailSendQueued:
		case sidecar.MailSendInternetWaits:
			return "", sendLater
		case sidecar.MailSendNoDepositRight, sidecar.MailSendInternetRefused, sidecar.MailSendFailed:
			return "", sendRefused
		default:
			return "", sendUncertain
		}
	}
	// with no recipient, a send that an approval had let go before this call
	sendId, err := sidecar.ParseId(data.MessageId)
	_, domain, ok := strings.Cut(from, "@")
	if data.Status != "sent" || err != nil || !ok {
		return "", sendUncertain
	}
	return sidecar.MailOutboxMessageId(sendId, domain), sendQueued
}
