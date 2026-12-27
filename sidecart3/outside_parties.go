package sidecart3

// What a T3 test gives sidecartest's outside parties of the real server (INTEGRATION.md 10.8, items 5 and 15): api's own
// audit webhook sender with its dials led to a party, and the process's metrics as a collector reads them. The monitor
// is monitort3's, apart from here so that only the tests that run it build it.

import (
	"bytes"
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/expfmt"

	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server/model"
)

// api's audit webhook sender, whose HTTPS connections reach party by name and verify its chain. Only the dial and the
// roots are the test's: the target check, the bounds and the refusal of a redirect are the product's.
func NewT3AuditWebhookSender(party *sidecartest.OutsideParty) model.NetworkAuditWebhookSender {
	settings := model.DefaultHttpNetworkAuditWebhookSenderSettings()
	settings.Transport = &http.Transport{DialTLSContext: party.DialTlsContext}
	return model.NewHttpNetworkAuditWebhookSender(settings)
}

// The process's default registry as a collector scrapes it. A block pushes these same families (server.StartStatsPusher)
// and serves no scrape of its own, so the exposition is written here.
func ScrapeT3Metrics() (*sidecartest.MetricsScrape, error) {
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		return nil, err
	}
	exposition := &bytes.Buffer{}
	encoder := expfmt.NewEncoder(exposition, expfmt.NewFormat(expfmt.TypeTextPlain))
	for _, family := range families {
		if err := encoder.Encode(family); err != nil {
			return nil, err
		}
	}
	return sidecartest.ParseMetricsScrape(exposition)
}
