package work

// The DNS watch (CLOUDFLARE.md G14 in the xops repo): every few minutes, each
// of our domains' expected records (dnswatch.DefaultDomains) are judged as
// three sources serve them: the domain's authoritative servers, Quad9 and
// Google. None of them is Cloudflare's resolver, which shares Cloudflare's
// fate. A record changed at the DNS provider shows at the authority at once
// and at the resolvers within its TTL; a changed delegation shows at the
// resolvers only, since the authority asked is the one we expect.
//
// A check counts once it has mismatched for DnsWatchSettings.Sustain
// consecutive runs, so a record caught mid-change is not yet a change. The
// streaks ride from run to run in the task's arguments: the run is claimed by
// whichever taskworker is free, and its post schedules the next run with them.
// A chain that loses its arguments starts its streaks again, which delays a
// count by a run and loses nothing else.
//
// What a run found is exported as gauges by the process that ran it, for
// ObservationTtl only (dns_watch_metrics.go), and read by the warp alert rules
// (grafana/alerting/dns-watch.yml in the warp repo): an NS, MX or SES DKIM
// mismatch pages, any other warns, a check that stays unobserved warns, and so
// does a watch that stops running.
//
// The lb's addresses, which api and connect on bringyour.com, ur.network and
// lag.dev's flattened apex answer, are read each run from the active
// services.yml version, the source warpctl dns sync writes those records from.
// Without it those checks are unobserved, never matches.

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/dnswatch"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// One schedule fleet-wide.
const dnsWatchTaskKey = "dns_watch"

// The source label of a domain's authoritative servers. A public resolver's
// label is its address without the port.
const dnsWatchAuthoritativeSource = "authoritative"

// The tunables of the DNS watch.
type DnsWatchSettings struct {
	// Time between runs.
	Cadence time.Duration
	// The public resolvers asked besides each domain's authority, each
	// ip:port. Neither may be Cloudflare's.
	Resolvers []string
	// The bounds of each lookup.
	Lookup *dnswatch.ResolverSettings
	// The most questions in flight to one source for one domain.
	Concurrency int
	// Consecutive runs a check must mismatch before it counts.
	Sustain int
	// How long a run's observation is exported: three runs, so one late run
	// leaves no gap.
	ObservationTtl time.Duration
	// The longest one run may take.
	MaxTime time.Duration
	// The envs the watch runs in. It judges production DNS, so in any other
	// env a run only keeps the schedule.
	Envs []string
}

func DefaultDnsWatchSettings() *DnsWatchSettings {
	return &DnsWatchSettings{
		Cadence:        5 * time.Minute,
		Resolvers:      []string{"9.9.9.9:53", "8.8.8.8:53"},
		Lookup:         dnswatch.DefaultResolverSettings(),
		Concurrency:    8,
		Sustain:        2,
		ObservationTtl: 15 * time.Minute,
		MaxTime:        3 * time.Minute,
		Envs:           []string{"main"},
	}
}

// Replaced by tests.
var dnsWatchSettingsFunc = DefaultDnsWatchSettings

// The watch's state carried to the next run.
type DnsWatchArgs struct {
	// How many consecutive runs each check has mismatched, keyed by
	// dnsWatchStreakKey.
	MismatchStreaks map[string]int `json:"mismatch_streaks,omitempty"`
}

// What one run found.
type DnsWatchResult struct {
	Checks int `json:"checks"`
	// checks that mismatched this run
	Mismatches int `json:"mismatches"`
	// checks that have mismatched for Sustain runs or more
	Sustained  int `json:"sustained"`
	Unobserved int `json:"unobserved"`
	// why the run read nothing
	Skip string `json:"skip,omitempty"`
	// the next run's streaks
	MismatchStreaks map[string]int `json:"mismatch_streaks,omitempty"`
}

// Schedules the first run one cadence from now, at startup. A pending run
// keeps its earlier time and its arguments, so a fleet restart neither moves
// nor resets the chain.
func ScheduleDnsWatch(clientSession *session.ClientSession, tx server.PgTx) {
	scheduleDnsWatchAt(clientSession, tx, &DnsWatchArgs{}, server.NowUtc().Add(dnsWatchSettingsFunc().Cadence))
}

func scheduleDnsWatchAt(clientSession *session.ClientSession, tx server.PgTx, args *DnsWatchArgs, runAt time.Time) {
	task.ScheduleTaskInTx(
		tx,
		DnsWatch,
		args,
		clientSession,
		task.RunOnce(dnsWatchTaskKey),
		task.RunAt(runAt),
		task.MaxTime(dnsWatchSettingsFunc().MaxTime),
	)
}

// Judges every domain's records from every source.
func DnsWatch(args *DnsWatchArgs, clientSession *session.ClientSession) (*DnsWatchResult, error) {
	return runDnsWatch(clientSession.Ctx, args, dnsWatchSettingsFunc(), defaultDnsWatchDependencies())
}

// Schedules the next run one cadence after this one, with this run's streaks.
func DnsWatchPost(
	_ *DnsWatchArgs,
	result *DnsWatchResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	scheduleDnsWatchAt(clientSession, tx, &DnsWatchArgs{MismatchStreaks: result.MismatchStreaks}, server.NowUtc().Add(dnsWatchSettingsFunc().Cadence))
	return nil
}

// What a run reads from where it runs. Tests replace each.
type dnsWatchDependencies struct {
	env         func() string
	domains     func() []*dnswatch.Domain
	lbAddresses func() ([]netip.Addr, error)
	recursive   func(address string, settings *dnswatch.ResolverSettings) dnswatch.Resolver
	authority   func(ctx context.Context, recursive dnswatch.Resolver, domain *dnswatch.Domain, settings *dnswatch.ResolverSettings) (dnswatch.Resolver, error)
}

func defaultDnsWatchDependencies() *dnsWatchDependencies {
	return &dnsWatchDependencies{
		env: func() string {
			env, _ := server.Env()
			return env
		},
		domains:     dnswatch.DefaultDomains,
		lbAddresses: servicesLbAddresses,
		recursive:   dnswatch.NewRecursiveResolver,
		authority:   dnswatch.AuthorityResolver,
	}
}

// The addresses of the active lb interfaces of the vault's services.yml, as
// connect and the monitor read them (server.ParseServicesLbInventory).
func servicesLbAddresses() (addresses []netip.Addr, returnErr error) {
	server.HandleError(func() {
		resource, err := server.Vault.SimpleResource("services.yml")
		if err != nil {
			returnErr = err
			return
		}
		servicesYamlBytes, err := resource.BytesE()
		if err != nil {
			returnErr = err
			return
		}
		inventory, err := server.ParseServicesLbInventory(servicesYamlBytes)
		if err != nil {
			returnErr = err
			return
		}
		for _, interfaces := range inventory.Interfaces {
			for _, lbInterface := range interfaces {
				for _, value := range []string{lbInterface.Ipv4, lbInterface.Ipv6} {
					if address, err := netip.ParseAddr(value); err == nil {
						addresses = append(addresses, address)
					}
				}
			}
		}
	}, func(err error) {
		returnErr = err
	})
	return
}

// The key of one check's streak: its source, name and record type.
func dnsWatchStreakKey(source string, result dnswatch.Result) string {
	return source + " " + result.Name + " " + string(result.Type)
}

// The label of a resolver address: the host without the port.
func dnsWatchSourceLabel(address string) string {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return address
	}
	return host
}

// A resolver that fails every question with one error: a source that could
// not be built, whose checks are therefore unobserved.
type dnsWatchFailingResolver struct {
	err error
}

func (self *dnsWatchFailingResolver) Lookup(ctx context.Context, name string, recordType dnswatch.RecordType) ([]dnswatch.Record, error) {
	return nil, self.err
}

// One result and the source that answered it.
type dnsWatchSourcedResult struct {
	source string
	result dnswatch.Result
}

func runDnsWatch(ctx context.Context, args *DnsWatchArgs, settings *DnsWatchSettings, dependencies *dnsWatchDependencies) (*DnsWatchResult, error) {
	if args == nil {
		args = &DnsWatchArgs{}
	}
	if env := dependencies.env(); !slices.Contains(settings.Envs, env) {
		return &DnsWatchResult{
			Skip:            "the watch runs in " + strings.Join(settings.Envs, ", ") + ", not " + env,
			MismatchStreaks: args.MismatchStreaks,
		}, nil
	}
	inputs := &dnswatch.Inputs{}
	if lbAddresses, err := dependencies.lbAddresses(); err != nil {
		glog.Warningf("[dnswatch]the lb's addresses are unreadable, so its names are unobserved: %s\n", err)
	} else {
		inputs.LbAddresses = lbAddresses
	}
	recursives := []dnswatch.Resolver{}
	sourceLabels := []string{dnsWatchAuthoritativeSource}
	for _, address := range settings.Resolvers {
		recursives = append(recursives, dependencies.recursive(address, settings.Lookup))
		sourceLabels = append(sourceLabels, dnsWatchSourceLabel(address))
	}
	// the authority's nameservers are resolved by the first resolver that
	// answers
	nameserverResolver := dnswatch.NewFailoverResolver(recursives...)

	sourcedResults := []dnsWatchSourcedResult{}
	for _, domain := range dependencies.domains() {
		domainResults := make([][]dnswatch.Result, len(sourceLabels))
		var wait sync.WaitGroup
		for index, source := range sourceLabels {
			wait.Add(1)
			go func() {
				defer wait.Done()
				checkSettings := &dnswatch.CheckSettings{Concurrency: settings.Concurrency}
				var resolver dnswatch.Resolver
				if source == dnsWatchAuthoritativeSource {
					checkSettings.Authoritative = true
					authority, err := dependencies.authority(ctx, nameserverResolver, domain, settings.Lookup)
					if err != nil {
						glog.Infof("[dnswatch]%s: no authoritative server resolved: %s\n", domain.Name, dnswatch.ErrorClass(err))
						resolver = &dnsWatchFailingResolver{err: &dnswatch.ServerError{Reason: "no_authority"}}
					} else {
						resolver = authority
					}
				} else {
					resolver = recursives[index-1]
				}
				domainResults[index] = dnswatch.CheckDomain(ctx, resolver, domain, inputs, checkSettings)
			}()
		}
		wait.Wait()
		if err := ctx.Err(); err != nil {
			// the task retries a canceled run with its arguments
			return nil, err
		}
		for index, source := range sourceLabels {
			for _, result := range domainResults[index] {
				sourcedResults = append(sourcedResults, dnsWatchSourcedResult{source: source, result: result})
			}
		}
	}

	result := &DnsWatchResult{MismatchStreaks: map[string]int{}}
	observation := newDnsWatchObservation(settings.ObservationTtl)
	for _, sourced := range sourcedResults {
		key := dnsWatchStreakKey(sourced.source, sourced.result)
		seriesKey := dnsWatchSeriesKey{domain: sourced.result.Domain, recordType: string(sourced.result.Type), source: sourced.source}
		observation.add(seriesKey)
		result.Checks += 1
		switch sourced.result.Outcome {
		case dnswatch.OutcomeMismatch:
			streak := args.MismatchStreaks[key] + 1
			result.MismatchStreaks[key] = streak
			result.Mismatches += 1
			if settings.Sustain <= streak {
				result.Sustained += 1
				observation.mismatches[seriesKey] += 1
				glog.Warningf(
					"[dnswatch]%s %s from %s differs from the expected records for %d runs: %s\n",
					sourced.result.Name, sourced.result.Type, sourced.source, streak, sourced.result.Detail,
				)
			} else {
				glog.Infof(
					"[dnswatch]%s %s from %s differs from the expected records (run %d of %d): %s\n",
					sourced.result.Name, sourced.result.Type, sourced.source, streak, settings.Sustain, sourced.result.Detail,
				)
			}
		case dnswatch.OutcomeUnobserved:
			result.Unobserved += 1
			observation.unobserved[seriesKey] += 1
			// an unobserved check neither extends nor ends its streak
			if streak := args.MismatchStreaks[key]; 0 < streak {
				result.MismatchStreaks[key] = streak
			}
		}
	}
	observeDnsWatch(observation)
	glog.Infof(
		"[dnswatch]%d checks: %d mismatched, %d for %d runs or more, %d unobserved\n",
		result.Checks, result.Mismatches, result.Sustained, settings.Sustain, result.Unobserved,
	)
	return result, nil
}
