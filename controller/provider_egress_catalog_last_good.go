// The catalog the deployment serves: its qualityprobe.yml, or, while that file
// is missing or refused, the last one that loaded
// (model/provider_egress_catalog_model.go).
//
// The file is the whole of what the probe measures by, and no site is compiled
// in, so without this one slip in a config release would leave every pass with
// no pool: nothing is measured, and within the eight-hour window every
// provider's evidence ages out. The route, the ingest and the refresh read the
// catalog here, so all three keep to the same one; the monitor reads the file
// itself (LoadProviderEgressSites), which is what it judges.
//
// Only a file that loaded is stored, never the text it fell back to, and only
// where a pool is built or refreshed: the ingest reads. A deployment that never
// loaded a catalog has none to fall back to: nothing is measured, and the
// catalog loads counter says so (SIGNALS.md §2.19h).
package controller

import (
	"context"
	"os"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"gopkg.in/yaml.v3"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The tunables of reading the catalog.
type ProviderEgressCatalogSettings struct {
	// The parse refuses a general entry the prober could not run alone, up to
	// this share of its list (destinations, or candidates); past it the file is
	// refused whole, and the last good one is served. Not positive refuses the
	// file for one entry.
	MaxGeneralRefusedShare float64
	// How long the ingest reuses anything but the file's own catalog. Every URL
	// outcome asks for it, so a file that does not parse must not be parsed
	// again, nor the last good catalog read, for each of them; and the last good
	// one can move on, or a first one appear, without the file changing. Not
	// positive loads it for every outcome.
	FallbackReloadInterval time.Duration
	// How long after a failed store the same file is offered again.
	StoreRetryInterval time.Duration
	// How often a catalog that is not the file's is logged again.
	FallbackLogInterval time.Duration
}

func DefaultProviderEgressCatalogSettings() *ProviderEgressCatalogSettings {
	return &ProviderEgressCatalogSettings{
		// one slip in a list of a hundred is that entry's; one in twenty and
		// more is the file's
		MaxGeneralRefusedShare: 0.05,
		FallbackReloadInterval: time.Minute,
		StoreRetryInterval:     time.Minute,
		FallbackLogInterval:    time.Minute,
	}
}

// Where a loaded catalog came from, the source label.
const (
	// the deployment's file
	ProviderEgressCatalogSourceFile = "file"
	// the last file that loaded, because this one is missing or refused
	ProviderEgressCatalogSourceLastGood = "last_good"
	// neither: nothing is served
	ProviderEgressCatalogSourceNone = "none"
)

var providerEgressCatalogLoadsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "egress_site",
	Name:      "catalog_loads_total",
	Help:      "Loads of the destination catalog for a served pool, an outcome's source or the refresh, by where it came from (source: file, the deployment's qualityprobe.yml; last_good, the last one that loaded, because the file is missing or refused; none, no catalog at all, so nothing is measured)",
}, []string{"source"})

// Registers the loads counter with every source.
func init() {
	for _, source := range []string{ProviderEgressCatalogSourceFile, ProviderEgressCatalogSourceLastGood, ProviderEgressCatalogSourceNone} {
		providerEgressCatalogLoadsTotal.WithLabelValues(source)
	}
	prometheus.MustRegister(providerEgressCatalogLoadsTotal)
}

// The store, replaced by tests that hold no database.
var getProviderEgressCatalog = model.GetProviderEgressCatalog
var storeProviderEgressCatalog = model.StoreProviderEgressCatalog

// The config release of this process, read as the process's own: a service
// version does not order configs (server.ConfigVersion falls back to it).
var providerEgressCatalogConfigVersion = func() string {
	return os.Getenv("WARP_CONFIG_VERSION")
}

// A parse of the catalog's text.
type providerEgressCatalogParse func(unmarshal func(any) error) (*ProviderEgressSites, error)

// One load of the deployment's file. The text and the parse are of one read.
type providerEgressCatalogFile struct {
	version server.ResourceVersion
	content []byte
	sites   *ProviderEgressSites
}

func parseProviderEgressCatalog(content []byte, parse providerEgressCatalogParse) (*ProviderEgressSites, error) {
	return parse(func(value any) error { return yaml.Unmarshal(content, value) })
}

func readProviderEgressCatalogFile(parse providerEgressCatalogParse) (*providerEgressCatalogFile, error) {
	resource, err := server.Config.SimpleResource(model.ProviderEgressSitesResourceName)
	if err != nil {
		return nil, err
	}
	content, err := resource.BytesE()
	if err != nil {
		return nil, err
	}
	sites, err := parseProviderEgressCatalog(content, parse)
	if err != nil {
		return nil, err
	}
	return &providerEgressCatalogFile{version: resource.Version(), content: content, sites: sites}, nil
}

// The last good catalog in place of a file that failed with fileErr, or fileErr
// when there is none. A database that does not answer is none.
func loadLastGoodProviderEgressCatalog(ctx context.Context, parse providerEgressCatalogParse, fileErr error) (*ProviderEgressSites, string, error) {
	var sites *ProviderEgressSites
	configVersion := ""
	server.HandleError(func() {
		stored := getProviderEgressCatalog(ctx)
		if stored == nil {
			return
		}
		lastGood, err := parseProviderEgressCatalog(stored.Content, parse)
		if err != nil {
			// a parse that became stricter since it was stored
			glog.Errorf("[egresssites]the last good catalog (config %q) is refused too: %s\n", stored.ConfigVersion, err)
			return
		}
		sites = lastGood
		configVersion = stored.ConfigVersion
	})
	if sites == nil {
		providerEgressCatalogFallback.log(ProviderEgressCatalogSourceNone, "", fileErr)
		return nil, ProviderEgressCatalogSourceNone, fileErr
	}
	providerEgressCatalogFallback.log(ProviderEgressCatalogSourceLastGood, configVersion, fileErr)
	return sites, ProviderEgressCatalogSourceLastGood, nil
}

// Loads the catalog the deployment serves, with where it came from. It stores
// nothing and counts no refusal: LoadServedProviderEgressSites does both.
func readServedProviderEgressSites(ctx context.Context, parse providerEgressCatalogParse) (sites *ProviderEgressSites, file *providerEgressCatalogFile, source string, err error) {
	file, fileErr := readProviderEgressCatalogFile(parse)
	if fileErr != nil {
		sites, source, err = loadLastGoodProviderEgressCatalog(ctx, parse, fileErr)
	} else {
		sites, source = file.sites, ProviderEgressCatalogSourceFile
	}
	providerEgressCatalogLoadsTotal.WithLabelValues(source).Inc()
	return sites, file, source, err
}

// Loads the catalog the deployment serves: its file's, which is then kept as the
// last good one, or while the file is missing or refused the one kept before.
// The entries the parse refused are counted and logged under the parse stage.
// An error is the file's, and means that there is no catalog at all.
func LoadServedProviderEgressSites(ctx context.Context) (*ProviderEgressSites, error) {
	sites, file, _, err := readServedProviderEgressSites(ctx, ParseProviderEgressSites)
	if err != nil {
		return nil, err
	}
	RecordProviderEgressCatalogRefusals(ProviderEgressRefusalStageParse, sites.Refused)
	if file != nil {
		providerEgressCatalogStore.offer(ctx, file)
	}
	return sites, nil
}

// Offers each version of the file to the store once per process.
type providerEgressCatalogOffer struct {
	settings *ProviderEgressCatalogSettings

	stateLock sync.Mutex
	offered   bool
	version   server.ResourceVersion
	retryTime time.Time
}

var providerEgressCatalogStore = &providerEgressCatalogOffer{settings: DefaultProviderEgressCatalogSettings()}

// Stores file as the last good catalog unless this process already offered it.
// The caller serves the file whatever comes of it: a store that fails is logged,
// and tried again after a while.
func (self *providerEgressCatalogOffer) offer(ctx context.Context, file *providerEgressCatalogFile) {
	now := time.Now()
	// claimed before the store, so concurrent requests offer it once
	claimed := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.offered && self.version == file.version {
			return false
		}
		if self.version == file.version && now.Before(self.retryTime) {
			return false
		}
		self.offered = true
		self.version = file.version
		return true
	}()
	if !claimed {
		return
	}
	configVersion := providerEgressCatalogConfigVersion()
	stored := false
	if r := server.HandleError(func() {
		stored = storeProviderEgressCatalog(ctx, configVersion, file.content)
	}); r != nil {
		glog.Errorf("[egresssites]the catalog of config %q was not kept as the last good one: %v\n", configVersion, r)
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if self.version == file.version {
				self.offered = false
				self.retryTime = now.Add(self.settings.StoreRetryInterval)
			}
		}()
		return
	}
	if stored {
		glog.Infof("[egresssites]the catalog of config %q is kept as the last good one\n", configVersion)
	}
}

// Logs a catalog that is not the file's: when that begins or changes, and again
// once per interval. Every pool request loads the catalog, and the counter
// carries each one.
type providerEgressCatalogFallbackLog struct {
	settings *ProviderEgressCatalogSettings

	stateLock sync.Mutex
	logged    string
	logTime   time.Time
}

var providerEgressCatalogFallback = &providerEgressCatalogFallbackLog{settings: DefaultProviderEgressCatalogSettings()}

func (self *providerEgressCatalogFallbackLog) log(source string, configVersion string, fileErr error) {
	now := time.Now()
	text := source + " " + configVersion + " " + fileErr.Error()
	due := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if text == self.logged && now.Sub(self.logTime) < self.settings.FallbackLogInterval {
			return false
		}
		self.logged = text
		self.logTime = now
		return true
	}()
	if !due {
		return
	}
	if source == ProviderEgressCatalogSourceLastGood {
		glog.Errorf("[egresssites]qualityprobe.yml cannot be served (%s); the last good catalog, of config %q, is served in its place\n", fileErr, configVersion)
	} else {
		glog.Errorf("[egresssites]qualityprobe.yml cannot be served (%s), and there is no last good catalog: nothing is measured\n", fileErr)
	}
}
