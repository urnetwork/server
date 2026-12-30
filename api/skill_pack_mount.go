package api

// The skill library's one route of its own (DESIGN-COMPUTE §60.4; skillorigin): the signed statement of the newest pack. Its
// files go by the model routes, so that a device takes them as it takes a model.
//
//	GET /skills/pack
//
// Public and read with no credential (route_authz.go's credentialUnreadRoutes). The answer is the same for everyone.

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/releasesig"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/skillorigin"
)

// This process's copy. Run looks for it at the start. Tests replace it.
var skillPackOrigin = skillorigin.NewOrigin(releasesig.ReleaseKeys, server.NowUtc, &http.Client{}, skillorigin.DefaultSettings())

var skillPackResponsesCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "skill_pack",
	Name:      "origin_responses_total",
	Help:      "Answers at the skill library's statement by outcome",
}, []string{"outcome"})

func init() {
	prometheus.MustRegister(skillPackResponsesCounter)
}

func skillPackRoutes() []*router.Route {
	return []*router.Route{
		router.NewRoute("GET", "/skills/pack", func(w http.ResponseWriter, r *http.Request) {
			skillPackResponsesCounter.WithLabelValues(skillPackOrigin.ServeStatement(w, r)).Inc()
		}),
	}
}
