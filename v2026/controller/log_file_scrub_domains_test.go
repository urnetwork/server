package controller

import (
	"archive/zip"
	"io"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The entries of the zip at path, by name.
func testingReadLogZip(t *testing.T, path string) map[string]string {
	t.Helper()
	zipReader, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer zipReader.Close()
	entryNameContents := map[string]string{}
	for _, file := range zipReader.File {
		entry, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(entry)
		entry.Close()
		if err != nil {
			t.Fatal(err)
		}
		entryNameContents[file.Name] = string(content)
	}
	return entryNameContents
}

// "Send feedback with logs" from an app released before the sdk masked
// domains: its lines name the sites the person looked up, as written. The
// stored copy names none (owner, 2026-12-08: destination domains, "Mask them
// everywhere"): each is a token of that upload, the same on every line of it
// and unlike the token of another upload, while URnetwork's own service
// domains, file names, Go module paths and versions, and the tokens a newer
// sdk already wrote, stay as written.
func TestScrubFeedbackLogMasksEveryLookedUpDomain(t *testing.T) {
	directory := t.TempDir()
	sourcePath := directory + "/upload.zip"
	content := "I1208 12:00:00.000000 1 tun.go:1773] [tun]tcp connect (synthetic-site.com)->203.0.113.5:443 success\n" +
		"I1208 12:00:00.000000 1 api.go:10] Get \"https://www.synthetic-site.org/a/b?c=d\": dial tcp: lookup WWW.Synthetic-Site.org.: no such host\n" +
		"I1208 12:00:00.000000 1 transport.go:10] [c]h3 connect to connect.bringyour.com and api.ur.network\n" +
		"I1208 12:00:00.000000 1 app_log.go:39] [app]see README.md, main.py and build.sh; version v1.2.3 built with go1.27.4\n" +
		"github.com/urnetwork/connect/v2026.(*PlatformTransport).run(0x14000123456)\n" +
		"I1208 12:00:00.000000 1 tun.go:1671] [tun]query doh (<domain:0123456789ab>) found [] err=<nil>\n"
	body := testingLogZip(t, map[string]string{"app/urnetwork.host.user.log.INFO.20261208-120000.101": content})
	if err := os.WriteFile(sourcePath, body, 0600); err != nil {
		t.Fatal(err)
	}

	scrub := func(name string) string {
		destinationPath := directory + "/" + name
		if err := scrubFeedbackLog(sourcePath, destinationPath, time.Now(), DefaultFeedbackLogScrubSettings()); err != nil {
			t.Fatalf("scrubFeedbackLog = %v", err)
		}
		stored, ok := testingReadLogZip(t, destinationPath)["app/urnetwork.host.user.log.INFO.20261208-120000.101"]
		if !ok {
			t.Fatal("the stored copy lost its entry")
		}
		return stored
	}
	stored := scrub("first.zip")

	if strings.Contains(strings.ToLower(stored), "synthetic-site") {
		t.Errorf("the stored copy names a looked-up domain: %q", stored)
	}
	for _, want := range []string{
		"] [tun]tcp connect (<domain:",
		"] [c]h3 connect to connect.bringyour.com and api.ur.network\n",
		"; version v1.2.3 built with go1.27.4\n",
		"github.com/urnetwork/connect/v2026.(*PlatformTransport).run(0x14000123456)\n",
		"] [tun]query doh (<domain:0123456789ab>) found [] err=<nil>\n",
	} {
		if !strings.Contains(stored, want) {
			t.Errorf("the stored copy lacks %q: %q", want, stored)
		}
	}

	// a file whose extension is also a top-level domain is masked rather
	// than risk a site's name
	if !regexp.MustCompile(`\] \[app\]see <domain:[0-9a-f]{12}>, <domain:[0-9a-f]{12}> and <domain:[0-9a-f]{12}>; version`).MatchString(stored) {
		t.Errorf("the file names that read as domains were not masked: %q", stored)
	}

	urlLine := regexp.MustCompile(`Get "https://(<domain:[0-9a-f]{12}>)/a/b\?c=d": dial tcp: lookup (<domain:[0-9a-f]{12}>)\.: no such host`)
	match := urlLine.FindStringSubmatch(stored)
	if match == nil {
		t.Fatalf("no domain tokens on the url line: %q", stored)
	}
	if match[1] != match[2] {
		t.Errorf("one domain has two tokens in one upload: %q", match[0])
	}
	// another upload of the same text: the domain's token is another
	if again := urlLine.FindStringSubmatch(scrub("second.zip")); again == nil || again[1] == match[1] {
		t.Errorf("a domain's token is the same in two uploads (%q, then %q)", match[1], again)
	}
}
