package mailcheck

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sidecar"
)

// This test binary called as `ur mcp` stands for the installed `ur`.
func TestMain(m *testing.M) {
	if slices.Equal(os.Args[1:], []string{"mcp"}) {
		runTestUr()
		return
	}
	os.Exit(m.Run())
}

// The stand-in's answer, in its home.
type testUrAnswer struct {
	Code int64          `json:"code"`
	Data map[string]any `json:"data"`
	// ends in the middle of the call
	Dies bool `json:"dies"`
}

type testUrCall struct {
	FromAlias string   `json:"from_alias"`
	To        []string `json:"to"`
	Subject   string   `json:"subject"`
	Text      string   `json:"text"`
}

// Serves mail_send on this process's input and output: writes down what it was asked and with which environment, and
// answers as answer.json in its home says.
func runTestUr() {
	home := os.Getenv("HOME")
	server := gomcp.NewServer(&gomcp.Implementation{Name: "ur", Version: "1"}, nil)
	gomcp.AddTool(server, &gomcp.Tool{Name: "mail_send"}, func(ctx context.Context, request *gomcp.CallToolRequest, call testUrCall) (*gomcp.CallToolResult, map[string]any, error) {
		asked, err := json.Marshal(map[string]any{"call": call, "environment": os.Environ()})
		if err != nil {
			return nil, nil, err
		}
		if err := os.WriteFile(filepath.Join(home, "asked.json"), asked, 0o600); err != nil {
			return nil, nil, err
		}
		data, err := os.ReadFile(filepath.Join(home, "answer.json"))
		if err != nil {
			return nil, nil, err
		}
		answer := &testUrAnswer{}
		if err := json.Unmarshal(data, answer); err != nil {
			return nil, nil, err
		}
		if answer.Dies {
			os.Exit(3)
		}
		if answer.Code != 0 {
			return nil, nil, &jsonrpc.Error{Code: answer.Code, Message: "private words"}
		}
		return nil, map[string]any{"trust": "own", "source": "mail", "data": answer.Data}, nil
	})
	server.Run(context.Background(), &gomcp.StdioTransport{})
}

// A send through a child `ur`: it runs in the test network's profile with nothing of this user's environment, asks for
// one plain message, and its answer says what became of it. An end in the middle of the call leaves that unknown.
func TestSendThroughUr(t *testing.T) {
	_, settings := newTestMail(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	settings.UrPath = self
	settings.SendTimeout = time.Minute
	t.Setenv("PRIVATE_TEST_DETAIL", "private")
	sender := newUrSender(settings)
	if err := prepareUrProfile(settings.ProfileFolder); err != nil {
		t.Fatal(err)
	}
	sendId := sidecar.NewId()
	queued := map[string]any{"status": "sent", "message_id": sendId.String(), "recipients": []any{map[string]any{"address": "x", "outcome": "queued"}}}
	for _, test := range []struct {
		answer testUrAnswer
		want   sendOutcome
	}{
		{testUrAnswer{Data: queued}, sendQueued},
		{testUrAnswer{Data: map[string]any{"status": "approval_pending", "approval_id": "a", "recipients": []any{}}}, sendUnapproved},
		{testUrAnswer{Code: urCodeRateLimited}, sendLater},
		// it may have gone, with its answer lost
		{testUrAnswer{Code: -32011}, sendUncertain},
		{testUrAnswer{Code: urCodeRefused}, sendRefused},
		{testUrAnswer{Dies: true}, sendUncertain},
	} {
		data, err := json.Marshal(test.answer)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(settings.ProfileFolder, "answer.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		messageId, outcome := sender.Send(t.Context(), "box@gmail.example", "a subject", "a text")
		if outcome != test.want || (messageId == sidecar.MailOutboxMessageId(sendId, testDomain)) != (test.want == sendQueued) {
			t.Errorf("%s: %q, outcome %d", data, messageId, outcome)
		}
	}
	data, err := os.ReadFile(filepath.Join(settings.ProfileFolder, "asked.json"))
	if err != nil {
		t.Fatal(err)
	}
	var asked struct {
		Call        testUrCall `json:"call"`
		Environment []string   `json:"environment"`
	}
	if err := json.Unmarshal(data, &asked); err != nil {
		t.Fatal(err)
	}
	if call := asked.Call; call.FromAlias != settings.Address || !slices.Equal(call.To, []string{"box@gmail.example"}) || call.Subject != "a subject" || call.Text != "a text" {
		t.Errorf("`ur` was asked %+v", call)
	}
	for _, variable := range asked.Environment {
		if !slices.Contains(urEnvironment(settings.ProfileFolder), variable) && !strings.HasPrefix(variable, "PWD=") {
			t.Errorf("`ur` got %q along", variable)
		}
	}
	settings.UrPath = filepath.Join(settings.ProfileFolder, "absent")
	if _, outcome := newUrSender(settings).Send(t.Context(), "box@gmail.example", "a subject", "a text"); outcome != sendLater {
		t.Errorf("with no `ur` installed: outcome %d", outcome)
	}
}

// Each answer that doesn't say plainly that nothing went counts as unknown.
func TestSendAnswers(t *testing.T) {
	for code, want := range map[int64]sendOutcome{
		urCodeRateLimited: sendLater, urCodeRefused: sendRefused, urCodeFailedPrecondition: sendRefused,
		jsonrpc.CodeInvalidParams: sendRefused, jsonrpc.CodeMethodNotFound: sendRefused,
		jsonrpc.CodeInternalError: sendUncertain, -32003: sendUncertain, -32006: sendUncertain, -32009: sendUncertain, -32010: sendUncertain, -32011: sendUncertain,
	} {
		if got := sendErrorOutcome(&jsonrpc.Error{Code: code, Message: "x"}); got != want {
			t.Errorf("code %d: outcome %d, not %d", code, got, want)
		}
	}
	if got := sendErrorOutcome(errors.New("broken pipe")); got != sendUncertain {
		t.Errorf("a call that broke off: outcome %d", got)
	}
	recipient := func(outcome string) []any { return []any{map[string]any{"outcome": outcome}} }
	id := sidecar.NewId().String()
	for _, test := range []struct {
		data map[string]any
		want sendOutcome
	}{
		{map[string]any{"status": "sent", "message_id": id, "recipients": []any{}}, sendQueued},
		{map[string]any{"status": "sent", "message_id": "x", "recipients": recipient("queued")}, sendUncertain},
		{map[string]any{"status": "not_sent", "recipients": recipient("internet_waits")}, sendLater},
		{map[string]any{"status": "not_sent", "recipients": recipient("internet_refused")}, sendRefused},
		{map[string]any{"status": "not_sent", "recipients": recipient("failed")}, sendRefused},
		{map[string]any{"status": "not_sent", "message_id": id, "recipients": recipient("unknown")}, sendUncertain},
		{map[string]any{"status": "sent", "message_id": id, "recipients": append(recipient("queued"), recipient("queued")...)}, sendUncertain},
		{nil, sendUncertain},
	} {
		if messageId, got := sendResultOutcome(map[string]any{"data": test.data}, "ur@"+testDomain); got != test.want || (messageId != "") != (got == sendQueued) {
			t.Errorf("%v: %q, outcome %d, not %d", test.data, messageId, got, test.want)
		}
	}
}
