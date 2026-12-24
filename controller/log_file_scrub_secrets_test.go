package controller

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/logsecretlines"
)

// The stored copy of an upload whose one log is content.
func testingScrubbedFeedbackLog(t testing.TB, content string) string {
	t.Helper()
	directory := t.TempDir()
	const name = "app/urnetwork.host.user.log.INFO.20261208-120000.101"
	if err := os.WriteFile(directory+"/upload.zip", testingLogZip(t, map[string]string{name: content}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := scrubFeedbackLog(directory+"/upload.zip", directory+"/scrubbed.zip", time.Now(), DefaultFeedbackLogScrubSettings()); err != nil {
		t.Fatalf("scrubFeedbackLog = %v", err)
	}
	stored, ok := testingReadLogZip(t, directory+"/scrubbed.zip")[name]
	if !ok {
		t.Fatal("the stored copy lost its entry")
	}
	return stored
}

// The stored copy of an upload holds none of the secrets that the sdk's masks take:
// the lines are the ones that the sdk's tests read (connect/logsecretlines).
func TestScrubFeedbackLogMasksEachSecretThatALineNames(t *testing.T) {
	content := &strings.Builder{}
	lines := logsecretlines.WithSecret()
	for _, c := range lines {
		content.WriteString(strings.TrimRight(c.Line, "\r\n") + "\n")
	}
	storedLines := strings.Split(testingScrubbedFeedbackLog(t, content.String()), "\n")
	if len(storedLines) != len(lines)+1 {
		t.Fatalf("%d lines are stored as %d", len(lines), len(storedLines)-1)
	}
	for i, c := range lines {
		if strings.Contains(storedLines[i], c.Secret) || strings.Count(storedLines[i], "<secret:") != 1 {
			t.Errorf("%q\n  is stored as %q", c.Line, storedLines[i])
		}
	}
}

// One secret is one token throughout an upload and another one in the next, a token
// that the sdk wrote stays, and so does a line that has no secret.
func TestScrubFeedbackLogSecretTokensAreOneUploads(t *testing.T) {
	content := "password: " + logsecretlines.AuthCode + "\n" +
		"open https://ur.io/c?auth_code=" + logsecretlines.AuthCode + "\n" +
		"open https://ur.io/c?auth_code=<secret:0123456789ab>\n" +
		"token: refresh in 300s\n"
	tokens := map[string]bool{}
	for range 2 {
		lines := strings.Split(testingScrubbedFeedbackLog(t, content), "\n")
		token := strings.TrimPrefix(lines[0], "password: ")
		if len(token) != len("<secret:0123456789ab>") || lines[1] != "open https://ur.io/c?auth_code="+token {
			t.Errorf("one secret is stored as %q and %q", lines[0], lines[1])
		}
		if lines[2] != "open https://ur.io/c?auth_code=<secret:0123456789ab>" || lines[3] != "token: refresh in 300s" {
			t.Errorf("stored as %q and %q", lines[2], lines[3])
		}
		tokens[token] = true
	}
	if len(tokens) != 2 {
		t.Errorf("two uploads share the token of a secret: %v", tokens)
	}
}

// A private key goes over all of its lines, and the next log of the upload is not
// taken for a part of it.
func TestScrubFeedbackLogMasksAPrivateKeyOverItsLines(t *testing.T) {
	const body = "c3ludGhldGljIGtleSBieXRlcywgbm90IHJlYWwhISE"
	stored := testingScrubbedFeedbackLog(t, "before\n-----BEGIN PRIVATE KEY-----\n"+body+"\n"+body+"\n-----END PRIVATE KEY-----\nafter\n")
	if want := "before\n-----BEGIN PRIVATE KEY-----\n" + connect.LogPrivateKeyMask + "\n" + connect.LogPrivateKeyMask + "\n-----END PRIVATE KEY-----\nafter\n"; stored != want {
		t.Errorf("stored as %q, want %q", stored, want)
	}
	directory := t.TempDir()
	if err := os.WriteFile(directory+"/upload.zip", testingLogZip(t, map[string]string{"app/a.log": "-----BEGIN PRIVATE KEY-----\n", "app/b.log": "kept\n"}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := scrubFeedbackLog(directory+"/upload.zip", directory+"/scrubbed.zip", time.Now(), DefaultFeedbackLogScrubSettings()); err != nil {
		t.Fatal(err)
	}
	if entries := testingReadLogZip(t, directory+"/scrubbed.zip"); entries["app/b.log"] != "kept\n" {
		t.Errorf("the other log is stored as %q", entries["app/b.log"])
	}
}

// The scrub of the longest upload that is stored (FeedbackLogScrubSettings), with
// lines as a device's log has them and one in a thousand with a secret.
func BenchmarkScrubFeedbackLogOfTheLongestUpload(b *testing.B) {
	content := &strings.Builder{}
	secretLines := logsecretlines.WithSecret()
	for i := 0; content.Len() < 99*1024*1024; i += 1 {
		if i%1000 == 999 {
			content.WriteString(strings.TrimRight(secretLines[i/1000%len(secretLines)].Line, "\r\n") + "\n")
			continue
		}
		fmt.Fprintf(content, "I1208 12:00:00.%06d   42 transfer.go:1234] [t]send window 128 rtt 23ms backlog %d drops 0\n", i%1000000, i%64)
	}
	directory := b.TempDir()
	if err := os.WriteFile(directory+"/upload.zip", testingLogZip(b, map[string]string{"app/a.log": content.String()}), 0600); err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(content.Len()))
	b.ReportAllocs()
	for b.Loop() {
		if err := scrubFeedbackLog(directory+"/upload.zip", directory+"/scrubbed.zip", time.Now(), DefaultFeedbackLogScrubSettings()); err != nil {
			b.Fatal(err)
		}
	}
}
