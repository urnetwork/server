// Package searchsignerhost is server/cli/searchsigner's host (CSRV-M13-01; D-CSRV-1, DESIGN-COMPUTE §14.2's Search
// signer row, §14.4's MG-S1, §21.5, CA-93): sidecar's searchsigner engine, the search payer key's, on stores of its own,
// run as one warp block on hosts of its own by sidecarhost.Run, and what a test starts it through.
//
// The block shares no vault file, Redis or database with a broker host:
//
//   - its Postgres is its own database, reached by the process's main pool under its own role, pg-searchsigner.yml,
//     which server's pool reads in place of pg.yml (QD-992); the process is granted it (core.ProcessGrants'
//     searchsigner), and its engine reaches it through the Env (owner decision 594);
//   - its Redis is its own instance, persistence off and outside every backup, redis-searchsigner.yml, which server's
//     Redis reads in place of redis.yml; the signer refuses to start unless CONFIG GET says the instance keeps no
//     snapshot and no append-only file, on every node (hostRedisPersistence);
//   - its vault files are its own, each read by name alone through HostDeps.SecretFile: the payer and HPKE keys
//     (searchsigner-keys.yml), the listener's certificate, key and the broker's CA (searchsigner-server.yml), the two
//     Base sources' URLs (searchsigner-base.yml) and the float's Coinbase credentials (searchsigner-refill.yml, which
//     the signer's Coinbase funder reads, SRCH-M13-06).
//
// The signer's egress, the HTTPS client its sanctions lists (SRCH-M13-05) and its funder are reached through, is
// HostDeps.Egress, which the block's main sets to NewHostEgress's client; a host a test builds has none, so it fetches
// no list and asks no withdrawal, and its screen answers lists_stale.
//
// sidecarhost.Run serves /status on the status port from the first moment and the engine's mTLS listener on a port
// of its own once it is ready. The block runs without Run's Postgres flag, whose shared readiness check reads server's
// migration_audit, which the signer's own database never holds: the engine's readiness waits instead for MG-S1 at
// its own list's head (server.SearchSignerSchemaReady), so a production block stays unready until MG-S1 is registered
// at M13's Gn-out and `sidecarctl searchsigner migrate` has run. Signing stays off unless the block's config,
// searchsigner.yml, sets signing_enabled (D-CPHASE-9: until G-SRCH-parallel passes); no env's config sets it.
//
// The signer reads the newest verified compute policy through HostDeps.Policy, which RunHost fills with a holder of its
// own (computeservice's policy_holder.go): the same signed files the broker reads, verified here under the key this
// build pins, their state kept in the signer's own Redis, so a broker host can hand the signer no policy. Until one is
// held, or where it names another payer or signer key, every sign answers stopped.
//
// Each credential the block reads is a HostDeps field a test fills with its own, so a host run in a test reads no
// vault file. RunHost sets no process-wide state: the main sets operator's global Env.
package searchsignerhost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"gopkg.in/yaml.v3"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/searchsigner"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/sidecarhost"
)

// The service as urnetwork_<svc>_* and the block's log name it.
const hostService = "searchsigner"

// The block's own vault files (warp's sidecar-blocks/searchsigner.yml). The design names none; each is the plan's
// (proposed), the keys' file SRCH-M13-03's.
const (
	// The payer key and the HPKE key devices seal payees to (SRCH-M13-03).
	HostKeysFileName = searchsigner.SearchSignerKeysFileName
	// The listener's certificate chain, its key and the broker's CA, which every client certificate must chain to.
	HostServerFileName = searchsigner.SearchSignerServerFileName
	// The two Base sources' URLs, each holding its provider's key (SRCH-M13-04).
	HostBaseFileName = "searchsigner-base.yml"
	// The float's credentials at Coinbase, which the signer's funder reads (SRCH-M13-06).
	HostRefillFileName = searchsigner.SearchSignerRefillFileName
)

// The files the engine may read through HostDeps.SecretFile: the signer's own, never the block's role or instance
// files, which server's pools read.
var hostSecretFileNames = []string{HostKeysFileName, HostServerFileName, HostBaseFileName, HostRefillFileName}

// The block's config file, which turns signing on (D-CPHASE-9), and its key: identifiers.
const (
	HostConfigFileName          = "searchsigner.yml"
	hostConfigSigningEnabledKey = "signing_enabled"
)

// The block's tunables beyond the engine's.
type HostSettings struct {
	// The engine's, the signer's own among them. nil: searchsigner.DefaultSearchSignerEngineSettings, signing off.
	Engine *searchsigner.SearchSignerEngineSettings
	// sidecarhost.Run's: readiness's bounds and the status server's drain. nil: sidecarhost.DefaultRunSettings.
	Run *sidecarhost.RunSettings
	// The Base sources' file (searchsigner-base.yml): at most BaseFileMaxByteCount, 16 KiB.
	BaseFileMaxByteCount int
	// The Base sources' HTTPS client, and the signer's egress, which NewHostEgress builds alike: a dial within
	// BaseDialTimeout, 10 s, a TLS handshake within BaseTlsHandshakeTimeout, 10 s, at most BaseMaxIdleConnsPerHost, 4,
	// connections kept idle to a host, each for BaseIdleConnTimeout, 90 s. A call's whole bound is the signer's
	// (BaseCallTimeout, ListFetchTimeout, FloatFunderCallTimeout). Each must be positive.
	BaseDialTimeout         time.Duration
	BaseTlsHandshakeTimeout time.Duration
	BaseMaxIdleConnsPerHost int
	BaseIdleConnTimeout     time.Duration
}

// The defaults.
func DefaultHostSettings() *HostSettings {
	return &HostSettings{
		Engine:                  searchsigner.DefaultSearchSignerEngineSettings(),
		Run:                     sidecarhost.DefaultRunSettings(),
		BaseFileMaxByteCount:    16 * 1024,
		BaseDialTimeout:         10 * time.Second,
		BaseTlsHandshakeTimeout: 10 * time.Second,
		BaseMaxIdleConnsPerHost: 4,
		BaseIdleConnTimeout:     90 * time.Second,
	}
}

// The seams a test, or the change that lands a missing one, fills. Each nil takes the block's own.
type HostDeps struct {
	// The signer's own database. nil: the process Env's, which the main sets and whose grants give searchsigner one.
	Db operator.Db
	// The signer's own Redis. nil: sidecarhost's adapter on server's pools, which read redis-searchsigner.yml.
	Redis sidecar.Redis
	// That Redis's persistence. nil: CONFIG GET on every node of server's pool (hostRedisPersistence).
	RedisPersistence func(ctx context.Context) (*searchsigner.SearchSignerRedisPersistence, error)
	// The block's own vault files by name. nil: the block's vault, refusing any name but the signer's own.
	SecretFile func(name string) ([]byte, error)
	// The newest verified compute policy. nil: RunHost's own holder over the signer's Redis; NewHost alone has none, so
	// every sign answers stopped (the package header).
	Policy func() *sidecar.ComputePolicy
	// The Base sources. nil: built from searchsigner-base.yml, none where it does not read.
	BaseSources []searchsigner.SearchBaseSource
	// The signer's egress for its sanctions lists and its funder (SRCH-M13-05, -06). nil: none, so no list is fetched
	// and no refill asked; the block's main gives NewHostEgress's.
	Egress *http.Client
	// Whether the signer's database is at MG-S1's head. nil: server.SearchSignerSchemaReady on the process's pool.
	SchemaReady func(ctx context.Context) (bool, string, error)
	// The jobs' lock across the signer's hosts. nil: the engine's, a Postgres advisory lock on Db.
	JobLock searchsigner.SearchSignerJobLock
	// Whether signing is on (D-CPHASE-9). nil: the block's config, searchsigner.yml's signing_enabled, off where it
	// says nothing.
	SigningEnabled func() bool
	// The engine's clock: real time.
	Clock sidecar.Clock
	// The engine's and Run's metrics: the process's.
	Metrics sidecar.Metrics

	// RunHost's alone, each nil taking the block's own:
	//
	// The block's /status latch, so a test reads it: sidecarhost.Run's own.
	WarpStatus *router.WarpStatusState
	// A listener already bound for /status, which RunHost serves in place of binding its port: a test's on
	// 127.0.0.1:0. nil: the port, as warp maps it.
	StatusListener net.Listener
	// A listener already bound for the signer's mTLS port: a test's on 127.0.0.1:0. nil: the port, as warp maps it.
	SignerListener net.Listener
}

// One of the signer's own vault files, read from the block's vault: an error for a name that is not the signer's, so
// nothing reads the block's role or instance files through it, and for a file the vault does not hold. The error
// names the file and nothing it holds.
func vaultSecretFile(name string) ([]byte, error) {
	if !slices.Contains(hostSecretFileNames, name) {
		return nil, fmt.Errorf("%s is no file of the search signer's", name)
	}
	resource, err := server.Vault.SimpleResource(name)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	data, err := resource.BytesE()
	if err != nil {
		return nil, fmt.Errorf("%s did not read", name)
	}
	return data, nil
}

// Whether the block's config turns signing on: searchsigner.yml's signing_enabled, false where the file or the key is
// absent or does not read as a boolean (D-CPHASE-9).
func configSigningEnabled() bool {
	resource, err := server.Config.SimpleResource(HostConfigFileName)
	if err != nil {
		return false
	}
	parsed, err := resource.ParseE()
	if err != nil {
		return false
	}
	// a YAML boolean true and nothing else: not a list holding one, not a string
	enabled, ok := parsed[hostConfigSigningEnabledKey].(bool)
	return ok && enabled
}

// The Base sources' file.
type hostBaseFile struct {
	Sources []*hostBaseSource `yaml:"sources"`
}

// One source: its name (cdp, alchemy), which metrics and errors show, and its URL, which holds its key.
type hostBaseSource struct {
	Name string `yaml:"name"`
	Url  string `yaml:"url"`
}

// The Base sources searchsigner-base.yml names, through the block's own client: none, with why, where the file does
// not read. An error never quotes the file, whose URLs hold keys.
func baseSourcesFromFile(secretFile func(name string) ([]byte, error), settings *HostSettings, signerSettings *searchsigner.SearchSignerSettings) ([]searchsigner.SearchBaseSource, error) {
	data, err := secretFile(HostBaseFileName)
	if err != nil {
		return nil, fmt.Errorf("%s does not read", HostBaseFileName)
	}
	defer clear(data)
	if settings.BaseFileMaxByteCount < len(data) {
		return nil, fmt.Errorf("%s is longer than %d bytes", HostBaseFileName, settings.BaseFileMaxByteCount)
	}
	file := &hostBaseFile{}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(file); err != nil {
		return nil, fmt.Errorf("%s is not the sources' mapping", HostBaseFileName)
	}
	client := NewHostEgress(settings)
	sources := []searchsigner.SearchBaseSource{}
	names := map[string]bool{}
	for index, entry := range file.Sources {
		if entry == nil || entry.Name == "" || names[entry.Name] {
			return nil, fmt.Errorf("%s's source %d has no name of its own", HostBaseFileName, index+1)
		}
		names[entry.Name] = true
		source, err := searchsigner.NewSearchBaseRpcSource(entry.Name, entry.Url, client, signerSettings)
		if err != nil {
			// the source's error names it and never its URL
			return nil, fmt.Errorf("%s: %w", HostBaseFileName, err)
		}
		sources = append(sources, source)
	}
	return sources, nil
}

// An HTTPS client of the block's own, under settings' Base client bounds (nil: the defaults): what the Base sources
// are reached through, and the signer's egress for its sanctions lists and its funder, which the main hands RunHost.
func NewHostEgress(settings *HostSettings) *http.Client {
	if settings == nil {
		settings = DefaultHostSettings()
	}
	dialer := &net.Dialer{Timeout: settings.BaseDialTimeout}
	return &http.Client{Transport: &http.Transport{
		DialContext:         dialer.DialContext,
		TLSHandshakeTimeout: settings.BaseTlsHandshakeTimeout,
		MaxIdleConnsPerHost: settings.BaseMaxIdleConnsPerHost,
		IdleConnTimeout:     settings.BaseIdleConnTimeout,
		ForceAttemptHTTP2:   true,
	}}
}

// The signer's Redis's persistence, read with CONFIG GET save and appendonly on every node of server's pool, masters
// and replicas, each of which must keep nothing: snapshots where any node has an RDB save rule, the append-only file
// where any has it on. An answer that does not hold both settings is no answer.
func hostRedisPersistence(ctx context.Context) (persistence *searchsigner.SearchSignerRedisPersistence, returnErr error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			persistence, returnErr = nil, errors.New("the signer's Redis did not say what it keeps")
		}
	}()
	persistence = &searchsigner.SearchSignerRedisPersistence{}
	read := func(ctx context.Context, client redis.Cmdable) error {
		save, err := client.ConfigGet(ctx, "save").Result()
		if err != nil {
			return err
		}
		appendOnly, err := client.ConfigGet(ctx, "appendonly").Result()
		if err != nil {
			return err
		}
		saveRules, saveOk := save["save"]
		appendOnlyValue, appendOnlyOk := appendOnly["appendonly"]
		if !saveOk || !appendOnlyOk {
			return errors.New("the signer's Redis answered without its persistence settings")
		}
		if strings.TrimSpace(saveRules) != "" {
			persistence.Snapshots = true
		}
		if strings.TrimSpace(strings.ToLower(appendOnlyValue)) != "no" {
			persistence.AppendOnly = true
		}
		return nil
	}
	server.Redis(ctx, func(client server.RedisClient) {
		var err error
		if cluster, ok := client.(*redis.ClusterClient); ok {
			err = cluster.ForEachShard(ctx, func(ctx context.Context, shard *redis.Client) error {
				return read(ctx, shard)
			})
		} else {
			err = read(ctx, client)
		}
		server.Raise(err)
	})
	return persistence, nil
}

// glog as the engine's sidecar.Logger.
type hostLogger struct{}

func (self hostLogger) Info(args ...any) {
	glog.Info(args...)
}

func (self hostLogger) Infof(format string, args ...any) {
	glog.Infof(format, args...)
}

func (self hostLogger) Warningf(format string, args ...any) {
	glog.Warningf(format, args...)
}

func (self hostLogger) Errorf(format string, args ...any) {
	glog.Errorf(format, args...)
}

func (self hostLogger) V(level int32) sidecar.Verbose {
	return hostVerbose(glog.V(glog.Level(level)))
}

// glog's verbose level as the engine's sidecar.Verbose.
type hostVerbose glog.Verbose

func (self hostVerbose) Enabled() bool {
	return bool(self)
}

func (self hostVerbose) Info(args ...any) {
	glog.Verbose(self).Info(args...)
}

func (self hostVerbose) Infof(format string, args ...any) {
	glog.Verbose(self).Infof(format, args...)
}

// The engine on the block's own stores and deps', under settings, its signer's Enabled the block's config's. An error
// for a block that cannot start: no database granted, or the listener's file not reading.
func NewHost(ctx context.Context, settings *HostSettings, deps *HostDeps) (*searchsigner.SearchSignerEngine, error) {
	if settings == nil {
		settings = DefaultHostSettings()
	}
	if deps == nil {
		deps = &HostDeps{}
	}
	engineSettings := settings.Engine
	if engineSettings == nil {
		engineSettings = searchsigner.DefaultSearchSignerEngineSettings()
	}
	// a copy, the caller's left as they were, with the signer's switch the block's
	engineSettingsCopy := *engineSettings
	signerSettings := searchsigner.DefaultSearchSignerSettings()
	if engineSettings.Signer != nil {
		signerSettingsCopy := *engineSettings.Signer
		signerSettings = &signerSettingsCopy
	}
	signingEnabled := deps.SigningEnabled
	if signingEnabled == nil {
		signingEnabled = configSigningEnabled
	}
	signerSettings.Enabled = signingEnabled()
	engineSettingsCopy.Signer = signerSettings

	db := deps.Db
	if db == nil {
		processDb, err := operator.GlobalEnv().Db()
		if err != nil {
			return nil, fmt.Errorf("searchsigner host: this process is granted no database: %w", err)
		}
		db = processDb
	}
	redisClient := deps.Redis
	if redisClient == nil {
		redisClient = sidecarhost.NewRedis(nil)
	}
	persistence := deps.RedisPersistence
	if persistence == nil {
		persistence = hostRedisPersistence
	}
	secretFile := deps.SecretFile
	if secretFile == nil {
		secretFile = vaultSecretFile
	}
	sources := deps.BaseSources
	if sources == nil {
		fileSources, err := baseSourcesFromFile(secretFile, settings, signerSettings)
		if err != nil {
			// the signer starts, and with fewer sources than the agreement rule asks no block is ever final, so it
			// signs nothing (SRCH-M13-04)
			glog.Errorf("[searchsigner]no Base source: %s\n", err)
		}
		sources = fileSources
	}
	schemaReady := deps.SchemaReady
	if schemaReady == nil {
		schemaReady = server.SearchSignerSchemaReady
	}
	metrics := deps.Metrics
	if metrics == nil {
		metrics = sidecarhost.NewMetrics()
	}
	engine, err := searchsigner.NewSearchSignerEngine(ctx, &searchsigner.SearchSignerEngineDeps{
		Signer: &searchsigner.SearchSignerHost{
			SecretFile:       secretFile,
			Policy:           deps.Policy,
			Db:               db,
			Redis:            redisClient,
			RedisPersistence: persistence,
			BaseSources:      sources,
			Egress:           deps.Egress,
			Clock:            deps.Clock,
			Metrics:          metrics,
			Log:              hostLogger{},
		},
		SchemaReady: schemaReady,
		JobLock:     deps.JobLock,
	}, &engineSettingsCopy)
	if err != nil {
		return nil, fmt.Errorf("searchsigner host: %w", err)
	}
	return engine, nil
}

// A block that could not start: never ready, serving nothing but /status.
type notReadyEngine struct{}

func (notReadyEngine) Ready() bool { return false }
func (notReadyEngine) Drain()      {}
func (notReadyEngine) Close()      {}

// What sidecarhost.Run takes for engine: no Postgres flag (the package header) and no groups, /status on statusPort,
// and, for an engine that started, its mTLS listener on signerPort.
func blockRunOptions(engine sidecar.Engine, statusPort int, signerPort int, deps *HostDeps) *sidecarhost.RunOptions {
	options := &sidecarhost.RunOptions{
		Service:        hostService,
		StatusPort:     statusPort,
		StatusListener: deps.StatusListener,
		Engine:         engine,
		WarpStatus:     deps.WarpStatus,
		Metrics:        deps.Metrics,
	}
	if streamEngine, ok := engine.(sidecar.StreamEngine); ok {
		options.Stream = streamEngine
		options.Listeners = []*sidecarhost.RunListener{{Port: signerPort, Listener: deps.SignerListener}}
	}
	return options
}

// Runs the block until ctx ends, through sidecarhost.Run (§19.4): GET /status on statusPort from the first moment,
// the engine's mTLS listener on signerPort once it is ready, then at ctx's end the drain and Close. A block that
// cannot start logs why and serves /status not ready until ctx ends. settings and deps may be nil.
func RunHost(ctx context.Context, settings *HostSettings, deps *HostDeps, statusPort int, signerPort int) error {
	if settings == nil {
		settings = DefaultHostSettings()
	}
	if deps == nil {
		deps = &HostDeps{}
	}
	// built on a context of its own, which the engine's Close ends, so ctx's end starts the drain without ending
	// what the drain needs
	hostCtx, hostCancel := context.WithCancel(context.WithoutCancel(ctx))
	defer hostCancel()
	var engine sidecar.Engine = notReadyEngine{}
	hostDeps := *deps
	if err := holdPolicy(hostCtx, &hostDeps); err != nil {
		glog.Errorf("[searchsigner]no compute policy is held, so nothing is signed: %v\n", err)
	}
	if signerEngine, err := NewHost(hostCtx, settings, &hostDeps); err != nil {
		glog.Errorf("[searchsigner]not ready: %v\n", err)
	} else {
		// why readiness waits is the engine's to say, as it changes
		engine = signerEngine
	}
	options := blockRunOptions(engine, statusPort, signerPort, deps)
	options.Settings = settings.Run
	return sidecarhost.Run(ctx, options)
}

// Fills deps' policy, where it has none, with a holder over the signer's own Redis that refreshes until ctx ends.
func holdPolicy(ctx context.Context, deps *HostDeps) error {
	if deps.Policy != nil {
		return nil
	}
	redisClient := deps.Redis
	if redisClient == nil {
		redisClient = sidecarhost.NewRedis(nil)
	}
	environment, _ := server.Env()
	policies, err := computeservice.NewComputePolicyHolder(&computeservice.ComputePolicyHolderArgs{
		Redis: redisClient, Clock: deps.Clock, Log: hostLogger{}, Environment: environment,
	})
	if err != nil {
		return err
	}
	go policies.Run(ctx)
	deps.Policy = policies.Policy
	return nil
}
