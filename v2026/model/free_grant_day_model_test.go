package model

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The balance id is a protocol constant: two releases that run on one day must
// give a network the same id, or the network gets the day twice. It differs by
// network and by day, does not depend on the time zone the day is given in, and
// carries the day's start as a ULID's time.
func TestFreeGrantBalanceIdIsFixed(t *testing.T) {
	networkId := server.RequireParseId("0198c5d2-7a10-4f3e-8b21-6c5d4e3f2a1b")
	startTime := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	balanceId := FreeGrantBalanceId(networkId, startTime)
	connect.AssertEqual(t, balanceId.String(), "01a2a032-9800-86b6-eeb4-115350f61209")
	connect.AssertEqual(t, FreeGrantBalanceId(networkId, startTime.In(time.FixedZone("east", 9*3600))), balanceId)

	otherNetworkId := server.RequireParseId("0198c5d2-7a10-4f3e-8b21-6c5d4e3f2a1c")
	connect.AssertNotEqual(t, FreeGrantBalanceId(otherNetworkId, startTime), balanceId)
	nextId := FreeGrantBalanceId(networkId, startTime.AddDate(0, 0, 1))
	connect.AssertNotEqual(t, nextId, balanceId)
	connect.AssertEqual(t, balanceId.Less(nextId), true)
}

// Only the listed files may name the free grant kind outside tests, so no new
// path writes a free grant that insertFreeGrantsInTx does not see. A new reader
// is added here; a new writer goes through AddDailyFreeGrantInTx.
func TestFreeGrantKindIsNamedOnlyWhereListed(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	named := regexp.MustCompile(`GrantKindFree\b|'free'|GrantKind\("free"\)|GrantKind += +"free"`)
	files := []string{}
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if name := entry.Name(); path != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !named.Match(source) {
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(relative))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(files)
	want := []string{
		// `balance grant`: an extra grant, from the moment it is given
		"bringyourctl/balance_grant.go",
		"model/free_grant_day_model.go",
		// the kind, its grace, and the reading of rows older than grant_kind
		"model/subscription_grant_model.go",
	}
	if !slices.Equal(files, want) {
		t.Errorf("the free grant kind is named in\n%s\nwant\n%s", strings.Join(files, "\n"), strings.Join(want, "\n"))
	}
}
