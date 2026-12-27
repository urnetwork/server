//go:build sidecar_pending

// Check what the mail records worker logs about a pass that failed.
package work

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/miekg/dns"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The warnings glog writes about the pass while run runs, without their prefixes.
func captureMailRecordsWarnings(t testing.TB, run func()) (warnings []string) {
	t.Helper()
	logDir := t.TempDir()
	logToStderr := flag.Lookup("logtostderr")
	previous := logToStderr.Value.String()
	if err := glog.SetLogDir(logDir); err != nil {
		t.Fatal(err)
	}
	server.Raise(logToStderr.Value.Set("false"))
	func() {
		defer func() {
			server.Raise(logToStderr.Value.Set(previous))
			// closes the files under the directory before it goes
			server.Raise(glog.SetLogDir(os.TempDir()))
		}()
		run()
	}()
	paths, err := filepath.Glob(filepath.Join(logDir, "*.log.WARNING.*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		// a symlink names the newest file beside it
		if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
			continue
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(body), "\n") {
			if _, warning, found := strings.Cut(line, "[maildns] mail records pass"); found {
				warnings = append(warnings, strings.TrimSpace(warning))
			}
		}
	}
	return warnings
}

// The alert on a network's failed repair sends its reader to the worker's line, which says what refused the write: here
// a restore in progress. The line names no zone.
func TestMailDnsWorkerLogsWhatFailedThePass(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId := server.NewId()
		root := "t" + networkId.String()[24:] + ".example."
		server.Raise(model.EnsureDnsRoot(ctx, root))
		t.Cleanup(model.Testing_SetDnsUserRoot(root))
		model.Testing_CreateNetwork(ctx, networkId, "dns-"+networkId.String()[24:], server.NewId())
		label, err := model.EnsureNetworkLabel(ctx, networkId, root)
		if err != nil {
			t.Fatal(err)
		}
		// a record the first pass owes the zone, which takes no write while its root is restored
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				DELETE FROM network_dns_record WHERE network_id = $1 AND owner = $2 AND rrtype = $3
			`, networkId, "*."+label+"."+root, int32(dns.TypeTXT)))
		})
		server.Raise(model.SetDnsRestoring(ctx, root, true))
		client := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer client.Cancel()
		var result *MailRecordsResult
		warnings := captureMailRecordsWarnings(t, func() {
			result, err = MailRecords(&MailRecordsArgs{}, client)
		})
		if err != nil || !result.Failed {
			t.Fatalf("a pass over a root that is restored answered %+v %v", result, err)
		}
		if len(warnings) != 1 || warnings[0] != "will retry: "+dnsservice.ErrDnsRestoring.Error() {
			t.Fatalf("the worker logged %q", warnings)
		}
	})
}

// Each kind holds what an operator acts on, and nothing an error's text says about a customer.
func TestMailRecordsFailureKindHoldsNoName(t *testing.T) {
	const name = "shop.synthetic-private.example"
	for _, check := range []struct {
		err  error
		kind string
	}{
		{err: fmt.Errorf("%w: %s", dnsservice.ErrDnsRestoring, name), kind: "dns root restoring"},
		{err: fmt.Errorf("%w: %s", model.ErrDnsZoneSuspended, name), kind: "dns zone suspended"},
		{err: fmt.Errorf("%s: %w", name, context.DeadlineExceeded), kind: "context deadline exceeded"},
		{err: fmt.Errorf("%s: %w", name, &pgconn.PgError{Code: "40P01", Message: name}), kind: "database error 40P01"},
		{err: fmt.Errorf("read: %w", &os.PathError{Op: "open", Path: name, Err: errors.New(name)}), kind: "*errors.errorString"},
	} {
		if kind := mailRecordsFailureKind(check.err); kind != check.kind {
			t.Errorf("%v is of the kind %q, want %q", check.err, kind, check.kind)
		}
	}
}
