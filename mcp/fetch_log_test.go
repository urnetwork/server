package mcp

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// What run writes to this process's stderr, where glog writes. In go test
// -json's mode (-test.v=test2json) the testing package points os.Stderr at
// os.Stdout, so glog then writes through descriptor 1.
func captureFetchStderr(t testing.TB, run func()) string {
	t.Helper()
	capture, err := os.CreateTemp(t.TempDir(), "stderr-*")
	if err != nil {
		t.Fatal(err)
	}
	defer capture.Close()
	descriptor := 2
	if os.Stderr == os.Stdout {
		descriptor = 1
	}
	original, err := unix.Dup(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Dup2(int(capture.Fd()), descriptor); err != nil {
		unix.Close(original)
		t.Fatal(err)
	}
	func() {
		defer func() {
			// restore first, so a failing run still reports to the real stderr
			if err := unix.Dup2(original, descriptor); err != nil {
				t.Errorf("restore stderr: %v", err)
			}
			unix.Close(original)
		}()
		run()
	}()
	captured, err := os.ReadFile(capture.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(captured)
}

// A failed fetch is logged by its kind alone: the page's url, its host, and
// the error's text, which quotes the url and names the host, are the caller's
// destination, which no log keeps (owner, 2026-12-08: "Make no logs true -
// logs should not include unhashed ids"). The line used to name the host and
// print the error, url and all.
func TestFetchErrorLogNamesNoDestination(t *testing.T) {
	pageUrl, err := url.Parse("https://synthetic-destination.example.org/account/synthetic-path?ref=synthetic-query")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		err  error
		kind string
	}{
		{
			err:  &url.Error{Op: "Get", URL: pageUrl.String(), Err: &net.DNSError{Err: "no such host", Name: "synthetic-destination.example.org", IsNotFound: true}},
			kind: "dns",
		},
		{
			err:  &url.Error{Op: "Get", URL: pageUrl.String(), Err: context.DeadlineExceeded},
			kind: "timeout",
		},
		{
			err:  &url.Error{Op: "Get", URL: pageUrl.String(), Err: errors.New("synthetic-destination.example.org answered nothing useful")},
			kind: "other",
		},
	} {
		output := captureFetchStderr(t, func() {
			logFetchError(test.err)
		})
		for _, part := range []string{"synthetic-destination", "example.org", "synthetic-path", "synthetic-query"} {
			if strings.Contains(output, part) {
				t.Fatalf("the fetch error's log names its destination (%q): %q", part, output)
			}
		}
		if !strings.Contains(output, "[mcp]fetch error = "+test.kind+"\n") {
			t.Fatalf("the fetch error was not logged as %s: %q", test.kind, output)
		}
	}
}
