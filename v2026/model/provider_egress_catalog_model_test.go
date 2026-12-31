package model

import (
	"sync"
	"testing"

	"github.com/urnetwork/server/v2026"
)

const (
	testOlderCatalogVersion = "2026.10.13-synthetic+1000000100"
	testNewerCatalogVersion = "2026.10.13-synthetic+1000000200"
)

// Which catalog takes the stored one's place: the first, one of a newer release,
// another text of the same release, and any release's over one without a version.
// Never one of an older release, nor one that has no order with the stored one.
func TestProviderEgressCatalogReplacedOnlyByANewerOne(t *testing.T) {
	stored := func(version string) *ProviderEgressCatalog {
		return &ProviderEgressCatalog{ConfigVersion: version, Content: []byte("stored")}
	}
	for _, c := range []struct {
		stored  *ProviderEgressCatalog
		version string
		content string
		want    bool
	}{
		{stored: nil, version: "", content: "stored", want: true},
		{stored: stored(testOlderCatalogVersion), version: testNewerCatalogVersion, content: "other", want: true},
		// the same text under a newer release is stored too: it puts the
		// releases between them behind it
		{stored: stored(testOlderCatalogVersion), version: testNewerCatalogVersion, content: "stored", want: true},
		{stored: stored(testNewerCatalogVersion), version: testOlderCatalogVersion, content: "other", want: false},
		{stored: stored(testNewerCatalogVersion), version: testNewerCatalogVersion, content: "stored", want: false},
		{stored: stored(testNewerCatalogVersion), version: testNewerCatalogVersion, content: "other", want: true},
		{stored: stored(testNewerCatalogVersion), version: "", content: "other", want: false},
		{stored: stored(testNewerCatalogVersion), version: "not-a-version", content: "other", want: false},
		{stored: stored(""), version: testOlderCatalogVersion, content: "stored", want: true},
		{stored: stored(""), version: "", content: "stored", want: false},
		{stored: stored(""), version: "", content: "other", want: true},
	} {
		if got := c.stored.replacedBy(c.version, []byte(c.content)); got != c.want {
			t.Errorf("stored %+v replaced by config %q with %q = %t, want %t", c.stored, c.version, c.content, got, c.want)
		}
	}
}

// Hosts on two releases that offer their catalogs at the same time leave the
// newer one, whichever writes last, in the table's one row.
func TestConcurrentStoresLeaveTheNewerProviderEgressCatalog(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		if stored := GetProviderEgressCatalog(ctx); stored != nil {
			t.Fatalf("a new database holds a catalog: %+v", stored)
		}
		start := make(chan struct{})
		var hosts sync.WaitGroup
		for i := range 8 {
			version, content := testOlderCatalogVersion, "older"
			if i%2 == 0 {
				version, content = testNewerCatalogVersion, "newer"
			}
			hosts.Add(1)
			go func() {
				defer hosts.Done()
				<-start
				if r := server.HandleError(func() { StoreProviderEgressCatalog(ctx, version, []byte(content)) }); r != nil {
					t.Errorf("store of config %s: %v", version, r)
				}
			}()
		}
		close(start)
		hosts.Wait()

		stored := GetProviderEgressCatalog(ctx)
		if stored == nil || stored.ConfigVersion != testNewerCatalogVersion || string(stored.Content) != "newer" || stored.StoreTime.IsZero() {
			t.Fatalf("stored %+v, want the newer release's catalog", stored)
		}
		if StoreProviderEgressCatalog(ctx, testOlderCatalogVersion, []byte("older")) {
			t.Error("a host on the older release stored its catalog again")
		}
		if StoreProviderEgressCatalog(ctx, testNewerCatalogVersion, []byte("newer")) {
			t.Error("the stored catalog was written again")
		}
		rows := 0
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM provider_egress_catalog`).Scan(&rows))
		})
		if rows != 1 {
			t.Errorf("%d rows are stored, want one", rows)
		}
	})
}
