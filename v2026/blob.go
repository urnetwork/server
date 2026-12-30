package server

// blob.go — abstract blob (object) storage. Backed by MinIO in real
// environments, or the local filesystem for dev/local. The rest of the
// codebase depends only on the BlobStore interface and LoadBlobStore, not on
// the MinIO client, so the backend is a config choice.
//
// Backend selection (LoadBlobStore):
//   - no vault `minio.yml`, local env -> local filesystem (default root)
//   - no vault `minio.yml`, other env -> disabled
//   - `minio.yml` authority "local"   -> local filesystem (root from `path`)
//     (or empty authority)
//   - `minio.yml` with an authority   -> MinIO
//
// The vault resource stays `minio.yml` (its credentials/endpoint), so ops and
// ansible are unaffected; only the Go surface is abstracted.

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/lifecycle"
	"github.com/minio/minio-go/v7/pkg/replication"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/durablevolume"
	"github.com/urnetwork/glog/v2026"
)

// DefaultBlobPrefix is the general blob-storage namespace used when
// `minio.yml` sets no prefix. Subsystems scope themselves under it by
// stream (e.g. stats samples at `<prefix>/<env>/<stream>/...`), so one
// bucket serves as the org-wide blob store.
// It is the object-key namespace used when `minio.yml` sets no
// explicit prefix.
const DefaultBlobPrefix = "blob"

// DefaultBlobRegion is the region MinIO serves when its site sets none, as
// every urnetwork MinIO does: GetBucketLocation answers an empty location,
// which the SDK reads as us-east-1. A server with a site region names it in
// `minio.yml` (`region`).
const DefaultBlobRegion = "us-east-1"

// The default and largest client-key evidence writer concurrency per process
// (`minio.yml` `client_key_evidence_concurrency`). Each concurrent publication
// holds at most one MinIO request at a time, so the fleet holds at most
// processes x concurrency of MinIO's request pool: on 2026-11-01, 62 writers
// (20 connect, 20 proxy, 20 api, 2 alt) x 4 = 248 of edge-5's 1,024.
const (
	DefaultClientKeyEvidenceConcurrency = 4
	MaxClientKeyEvidenceConcurrency     = 64
)

// blobPartialSuffix reserves local staging and coordination files. Public
// writes cannot select it, and listings never expose these private owners.
const blobPartialSuffix = ".partial"

// BlobObject is a stored object's key and size, as returned by List.
type BlobObject struct {
	Key  string
	Size int64
}

// A version is a separate retained storage charge, including a noncurrent
// version of the same key. Delete markers carry no object-body bytes.
type BlobObjectVersion struct {
	Key          string
	Size         int64
	VersionId    string
	DeleteMarker bool
}

// Immutable retention proof returned for a write that the backend protects
// through the requested absolute date. Production MinIO writes use compliance
// object lock and name the exact retained object version. The local backend is
// only a development substitute and reports mode LOCAL.
type BlobRetention struct {
	Key         string
	Size        int64
	VersionId   string
	Mode        string
	RetainUntil time.Time
}

// BlobUsage is a bounded namespace capacity proof. CapacityBytes is an
// operator allocation for the configured prefix, not an estimate of the whole
// MinIO cluster; cluster free-space alerts remain sourced from MinIO metrics.
type BlobUsage struct {
	Authority              string  `json:"authority"`
	Bucket                 string  `json:"bucket"`
	Prefix                 string  `json:"prefix"`
	ObjectCount            int     `json:"object_count"`
	UsedBytes              int64   `json:"used_bytes"`
	CapacityBytes          int64   `json:"capacity_bytes"`
	FreeBytes              int64   `json:"free_bytes"`
	UsedPercent            float64 `json:"used_percent"`
	IncludesObjectVersions bool    `json:"includes_object_versions,omitempty"`
}

// BlobProtection is the non-secret production proof for one immutable
// evidence bucket. ReplicationTargets contains only configured destination
// bucket identities; credentials and endpoint secrets are never included.
type BlobProtection struct {
	Authority          string   `json:"authority"`
	Bucket             string   `json:"bucket"`
	ObjectLock         string   `json:"object_lock"`
	Versioning         bool     `json:"versioning"`
	ReplicationTargets []string `json:"replication_targets"`
}

// BlobLifecycleRule expires (deletes) objects whose key starts with KeyPrefix
// once they are older than TTL. This is how per-"stream" retention is set: each
// stats stream maps to a key-prefix rule (see stats.RegisterStreamTTL).
type BlobLifecycleRule struct {
	KeyPrefix string
	TTL       time.Duration
	// NoncurrentTTL, when positive, also expires the noncurrent versions that
	// an expiry leaves behind on a versioned bucket, this long after they stop
	// being current, so the bytes are reclaimed. Zero keeps them, as every
	// rule before it did. The local backend keeps no versions and ignores it.
	NoncurrentTTL time.Duration
}

// localReapInterval is how often the local backend scans for expired objects.
const localReapInterval = 1 * time.Hour

// DefaultLocalBlobMaxBytes prevents an explicitly selected local backend from
// consuming an unbounded service disk. The source stats spool has a separate
// cap; this bounds the successful-copy destination as well.
const DefaultLocalBlobMaxBytes int64 = 8 * 1024 * 1024 * 1024

// MaximumBlobListPageObjects bounds every paged backend allocation and remote
// listing request. Callers needing an unbounded administrative scan use List.
const MaximumBlobListPageObjects = 4096

// A local public listing fails closed before an attacker-controlled tree can
// turn one request into unbounded filesystem work. Production uses MinIO's
// cursor; the local backend is intentionally capped for test/dev safety.
const maximumLocalBlobListScanEntries = 64 * 1024

// Shared identity lets tests and callers distinguish a fail-closed work bound
// from cancellation or an underlying filesystem error.
var errLocalBlobListScanLimitExceeded = errors.New("local blob list scan limit exceeded")

// BlobStore is object storage keyed by string, safe for concurrent use. Keys
// are full object keys; callers compose any namespace under Prefix. Retention
// is the backing store's job (a MinIO ILM lifecycle rule; the local backend
// does not expire), so there is deliberately no Delete — the store only writes,
// reads, and lists. The one code-owned removal, a retention reaper for stores
// whose ILM may not run, goes through the optional ReapableBlobStore, which
// removes only inside the store's namespace.
type BlobStore interface {
	// Put uploads the file at localPath to key with the given content type.
	Put(ctx context.Context, key string, localPath string, contentType string) error
	// PutIfAbsent atomically uploads only when key does not exist. created is
	// false only when another writer already owns the key; implementations must
	// not emulate this with a separate existence check and Put.
	PutIfAbsent(ctx context.Context, key string, localPath string, contentType string) (created bool, err error)
	// Get opens key for reading; the caller closes the returned reader.
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	// List returns every object whose key starts with keyPrefix.
	List(ctx context.Context, keyPrefix string) ([]BlobObject, error)
	// SetLifecycle declares per-key-prefix TTL expiry, replacing the store's
	// previously-declared rules. Idempotent. MinIO enforces it server-side via
	// an ILM lifecycle configuration; the local backend runs an in-process
	// reaper (ctx bounds its lifetime). An empty rule set is a no-op (it does
	// not wipe rules set out-of-band, e.g. by ops).
	SetLifecycle(ctx context.Context, rules []BlobLifecycleRule) error
	// Bucket is the backing bucket name (for manifests/logging).
	Bucket() string
	// Prefix is the configured object-key namespace (for key composition).
	Prefix() string
	// Authority is the backing endpoint (for logging).
	Authority() string
}

// PagedBlobStore is the optional bounded-list capability used by public APIs.
// Keeping it separate preserves BlobStore compatibility for private/test
// implementations; a public handler fails closed when the capability is absent.
type PagedBlobStore interface {
	// ListPage returns keys in global lexical order, strictly after startAfter,
	// and retains at most limit+1 candidates while discovering whether more exist.
	ListPage(ctx context.Context, keyPrefix string, startAfter string, limit int) (objects []BlobObject, more bool, err error)
}

// RetainedBlobStore is the optional immutable-evidence capability. Keeping it
// separate from BlobStore lets ordinary streams use simple object storage,
// while callers handling dispute evidence can fail closed unless the backend
// proves versioning and compliance retention.
type RetainedBlobStore interface {
	BlobStore
	// PutRetained uploads one immutable object version and proves that the
	// backend will reject deletion through retainUntil. Production MinIO uses
	// compliance mode; the local implementation exists for deterministic tests.
	PutRetained(ctx context.Context, key string, localPath string, contentType string, retainUntil time.Time) (*BlobRetention, error)
	// GetVersion opens the exact immutable version returned by PutRetained.
	// An empty version id selects the current object for local/test stores.
	GetVersion(ctx context.Context, key string, versionId string) (io.ReadCloser, error)
	// CheckRetention verifies that immutable retained writes are available. It
	// performs no mutation and is suitable for readiness checks.
	CheckRetention(ctx context.Context) error
}

// ProtectedBlobStore is the production evidence capability required at
// launch: immutable WORM storage plus at least one enabled, server-validated
// replication destination.
type ProtectedBlobStore interface {
	RetainedBlobStore
	CheckProtection(ctx context.Context) (*BlobProtection, error)
}

// Optional streaming capability leaves current-object List semantics intact.
// A callback error stops discovery; implementations cancel owned iterators so
// partial capacity evidence cannot leak a goroutine or qualify a launch.
type VersionedBlobStore interface {
	BlobStore
	ListVersions(ctx context.Context, keyPrefix string, visit func(BlobObjectVersion) error) error
}

// A listed object with the time it was last written, as ListModifiedPage
// returns it.
type BlobObjectModified struct {
	Key          string
	Size         int64
	LastModified time.Time
}

// The most keys one RemoveObjects call takes: one S3 multi-object delete.
const MaximumBlobRemoveObjects = 1000

// ReapableBlobStore is the optional capability of a code-owned retention
// reaper (controller/blob_reaper.go): a bounded listing page with each
// object's write time, and the removal of named objects inside the store's own
// namespace. It exists because MinIO applies the lifecycle rules that
// SetLifecycle declares only from its data scanner, which can be off. BlobStore
// itself keeps no Delete: a caller that removes objects asks for this
// capability, and a store without it removes nothing.
type ReapableBlobStore interface {
	BlobStore
	// ListModifiedPage is PagedBlobStore.ListPage with each object's last
	// write time.
	ListModifiedPage(ctx context.Context, keyPrefix string, startAfter string, limit int) (objects []BlobObjectModified, more bool, err error)
	// RemoveObjects removes at most MaximumBlobRemoveObjects objects by key.
	// Every key must lie under Prefix()+"/" (checkBlobRemoveKeys): one that
	// does not refuses the whole call before any request. removed holds the
	// requested keys the backend confirmed, a key that held no object
	// included. err, when some were not removed, counts them and wraps the
	// first failure; it names no key, since keys can carry account ids, and
	// removed says which keys went.
	RemoveObjects(ctx context.Context, keys []string) (removed []string, err error)
}

// Refuses a removal that names more keys than one call takes, or a key outside
// the store's namespace prefix+"/": a key must name an object below it, by
// non-empty path segments that are neither "." nor "..", which MinIO would
// resolve elsewhere.
func checkBlobRemoveKeys(prefix string, keys []string) error {
	if MaximumBlobRemoveObjects < len(keys) {
		return fmt.Errorf("blob removal names %d keys, more than %d", len(keys), MaximumBlobRemoveObjects)
	}
	if prefix == "" {
		return errors.New("blob removal needs a store namespace")
	}
	for _, key := range keys {
		rest, ok := strings.CutPrefix(key, prefix+"/")
		if !ok || rest == "" {
			return fmt.Errorf("blob removal key %q is outside the namespace %s/", key, prefix)
		}
		for _, segment := range strings.Split(rest, "/") {
			if segment == "" || segment == "." || segment == ".." {
				return fmt.Errorf("blob removal key %q has an empty, . or .. segment", key)
			}
		}
	}
	return nil
}

// Charges every physical version with constant accumulator memory, never just
// the mutable latest object. Unsupported backends fail closed rather than
// silently substituting a current-only listing for WORM allocation proof.
func MeasureBlobVersionUsageAtPrefix(ctx context.Context, store BlobStore, keyPrefix string, capacityBytes int64) (*BlobUsage, error) {
	versioned, ok := store.(VersionedBlobStore)
	if !ok || store == nil || capacityBytes <= 0 {
		return nil, errors.New("version-aware blob capacity proof is unavailable")
	}
	keyPrefix = strings.TrimSpace(keyPrefix)
	if keyPrefix == "" || !strings.HasPrefix(keyPrefix, store.Prefix()) {
		return nil, errors.New("versioned blob usage prefix is outside its namespace")
	}
	usedBytes, objectCount := int64(0), 0
	err := versioned.ListVersions(ctx, keyPrefix, func(object BlobObjectVersion) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !strings.HasPrefix(object.Key, keyPrefix) || object.Size < 0 || (object.DeleteMarker && object.Size != 0) || math.MaxInt64-usedBytes < object.Size || objectCount == int(^uint(0)>>1) {
			return errors.New("versioned blob usage metadata is invalid or overflows")
		}
		usedBytes += object.Size
		objectCount++
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	freeBytes := capacityBytes - usedBytes
	if freeBytes < 0 {
		freeBytes = 0
	}
	return &BlobUsage{Authority: store.Authority(), Bucket: store.Bucket(), Prefix: keyPrefix, ObjectCount: objectCount, UsedBytes: usedBytes, CapacityBytes: capacityBytes, FreeBytes: freeBytes, UsedPercent: 100 * float64(usedBytes) / float64(capacityBytes), IncludesObjectVersions: true}, nil
}

// MeasureBlobUsage authenticates the current object sizes under one store
// prefix against an operator-approved allocation. It is intentionally a
// launch/preflight operation rather than a hot readiness probe because a full
// recursive MinIO listing can be expensive.
func MeasureBlobUsage(ctx context.Context, store BlobStore, capacityBytes int64) (*BlobUsage, error) {
	if store == nil {
		return nil, errors.New("blob store is required")
	}
	return MeasureBlobUsageAtPrefix(ctx, store, store.Prefix(), capacityBytes)
}

// MeasureBlobUsageAtPrefix scopes the allocation proof to one subsystem
// namespace while retaining the store's bucket and authority identity.
func MeasureBlobUsageAtPrefix(ctx context.Context, store BlobStore, keyPrefix string, capacityBytes int64) (*BlobUsage, error) {
	if store == nil || capacityBytes <= 0 {
		return nil, errors.New("blob capacity allocation must be positive")
	}
	keyPrefix = strings.TrimSpace(keyPrefix)
	if keyPrefix == "" || !strings.HasPrefix(keyPrefix, store.Prefix()) {
		return nil, errors.New("blob usage prefix is outside the configured namespace")
	}
	objects, err := store.List(ctx, keyPrefix)
	if err != nil {
		return nil, err
	}
	var usedBytes int64
	for _, object := range objects {
		if object.Size < 0 || math.MaxInt64-usedBytes < object.Size {
			return nil, errors.New("blob usage size is invalid")
		}
		usedBytes += object.Size
	}
	freeBytes := capacityBytes - usedBytes
	if freeBytes < 0 {
		freeBytes = 0
	}
	return &BlobUsage{
		Authority:     store.Authority(),
		Bucket:        store.Bucket(),
		Prefix:        keyPrefix,
		ObjectCount:   len(objects),
		UsedBytes:     usedBytes,
		CapacityBytes: capacityBytes,
		FreeBytes:     freeBytes,
		UsedPercent:   100 * float64(usedBytes) / float64(capacityBytes),
	}, nil
}

// BlobStoreConfig is the backing MinIO configuration (or local-backend
// selection) read from the vault `minio.yml` resource.
type BlobStoreConfig struct {
	Authority string
	AccessKey string
	SecretKey string
	Bucket    string
	Tls       bool
	// Prefix is the object-key namespace (default DefaultBlobPrefix).
	Prefix string
	// Local selects the local-filesystem backend (authority "local" or empty).
	Local bool
	// LocalPath is the filesystem root for the local backend.
	LocalPath string
	// LocalMaxBytes bounds all objects under LocalPath.
	LocalMaxBytes int64
	// Explicit local service storage requires an independently pinned declaration.
	DurableVolumes durablevolume.Reference
	// The MinIO bucket that keeps feedback log uploads (`feedback_log_bucket`).
	// Empty means log uploads are not stored (see
	// controller.LoadFeedbackLogStore).
	FeedbackLogBucket string
	// Nil selects the bounded cold-location throttle recovery defaults. A non-nil
	// value belongs to this client and can explicitly disable additional retries.
	// This programmatic override is not read from minio.yml.
	BucketLocationRetrySettings *BlobBucketLocationRetrySettings
	// The region requests are signed for (`region`, default DefaultBlobRegion
	// in LoadBlobStoreConfig). With a region the SDK never sends
	// GetBucketLocation. Without one it looks each bucket up before its first
	// request, and a failed lookup is not cached: under MinIO's 429s on
	// 2026-11-01 every request first repeated a refused lookup. Empty keeps
	// the SDK's discovery, for programmatic configurations.
	Region string
	// Concurrent client-key evidence publications per process
	// (`client_key_evidence_concurrency`, default
	// DefaultClientKeyEvidenceConcurrency, at most
	// MaxClientKeyEvidenceConcurrency). Read when the writer starts.
	ClientKeyEvidenceConcurrency int
}

// defaultLocalBlobRoot is the local backend's root when unset: a `blob`
// directory under the site home (alongside the stats tree).
func defaultLocalBlobRoot() string {
	return filepath.Join(SiteHomeRoot(), "blob")
}

// LoadBlobStore returns a ready blob store, choosing the backend from the vault
// `minio.yml` resource (see the backend-selection note above). An implicit
// local store is permitted only in WARP_ENV=local; elsewhere missing MinIO
// configuration disables upload instead of filling the service host's disk.
func LoadBlobStore() (store BlobStore, ok bool) {
	// a test's stand-in (UseBlobStoreForTest), never set in production
	if standIn := blobStoreForTest.Load(); standIn != nil {
		return *standIn, true
	}
	config, present := LoadBlobStoreConfig()
	if !present {
		env, _ := Env()
		if env != "local" {
			return nil, false
		}
		return NewLocalBlobStore(defaultLocalBlobRoot(), DefaultBlobPrefix), true
	}
	if config.Local {
		store, err := NewDurableLocalBlobStore(context.Background(), config.LocalPath, config.Prefix, config.LocalMaxBytes, config.DurableVolumes)
		return store, err == nil
	}
	minioStore := minioBlobStoreCache.Get(*config, nil, func() (BlobStore, bool) {
		minioStore, err := NewBlobStore(config)
		if err != nil {
			return nil, false
		}
		return minioStore, true
	})
	return minioStore, minioStore != nil
}

// A MinIO client owns an HTTP connection pool and a bucket location cache, so
// one client serves each complete configuration instead of a new pool, and a
// new location lookup, for every load. Clients are safe for concurrent use.
var minioBlobStoreCache ResourceValueCache[BlobStoreConfig, BlobStore]

// Everything a blob configuration is derived from besides its authority's
// environment: `minio.yml`, the settings that route its authority (see
// GetSettings and Routes), the host that selects the host settings, and the
// site root that holds the default local path.
type blobStoreConfigKey struct {
	minio          ResourceVersion
	configSettings ResourceVersion
	siteSettings   ResourceVersion
	host           string
	siteRoot       string
}

// A derived configuration, or its absence, and the environment its authority
// template read when it was derived.
type blobStoreConfigLoad struct {
	config      *BlobStoreConfig
	environment templateEnvironment
}

// Client key registration loads the configuration on every connection, so
// it is derived once per version of its inputs rather than reparsing the
// resources and logging the authority interpolation each time.
var blobStoreConfigCache ResourceValueCache[blobStoreConfigKey, blobStoreConfigLoad]

// LoadBlobStoreConfig reads the backing config from the vault `minio.yml`
// resource. present is false only when the resource is absent; a present
// resource with authority "local" or empty selects the local backend. Callers
// own the returned configuration.
func LoadBlobStoreConfig() (config *BlobStoreConfig, present bool) {
	resource, err := Vault.SimpleResource("minio.yml")
	if err != nil {
		return nil, false
	}
	host, _ := Host()
	key := blobStoreConfigKey{
		minio:          resource.Version(),
		configSettings: Config.resourceVersion("settings.yml"),
		siteSettings:   Site.resourceVersion("settings.yml"),
		host:           host,
		siteRoot:       SiteHomeRoot(),
	}
	load := blobStoreConfigCache.Get(key, func(load blobStoreConfigLoad) bool {
		return load.environment.current()
	}, func() (load blobStoreConfigLoad, reusable bool) {
		values := resource.Parse()
		str := func(key string) string {
			if v, ok := values[key]; ok {
				if s, ok := v.(string); ok {
					return s
				}
			}
			return ""
		}
		prefix := str("prefix")
		if prefix == "" {
			prefix = DefaultBlobPrefix
		}
		authorityTemplate := str("authority")
		// read before interpolating: a change after this is derived again
		load.environment = readTemplateEnvironment(authorityTemplate)
		authority, ok := resolveBlobAuthority(authorityTemplate, Routes())
		if !ok {
			// a host without the interpolated env var has no blob store; the
			// stats subsystem is fail-safe and must not crash or silently fall
			// back to the local backend on a misconfigured prod host
			glog.Infof("[blob]store disabled: authority env interpolation unresolved\n")
			return load, true
		}
		// local backend when explicitly "local" or when no endpoint is configured
		local := authority == "" || strings.EqualFold(authority, "local")
		localPath := str("path")
		if localPath == "" {
			localPath = defaultLocalBlobRoot()
		}
		tls := false
		if v, ok := values["tls"]; ok {
			if b, ok := v.(bool); ok {
				tls = b
			}
		}
		localMaxBytes := DefaultLocalBlobMaxBytes
		if value, ok := values["max_bytes"]; ok {
			switch value := value.(type) {
			case int:
				localMaxBytes = int64(value)
			case int64:
				localMaxBytes = value
			case float64:
				localMaxBytes = int64(value)
			}
		}
		if localMaxBytes <= 0 {
			localMaxBytes = DefaultLocalBlobMaxBytes
		}
		var durable durablevolume.Reference
		if declaration, ok := values["durable_volumes"].(map[string]any); ok {
			durable.Path, _ = declaration["path"].(string)
			durable.Sha256, _ = declaration["sha256"].(string)
		}
		region := strings.TrimSpace(str("region"))
		if region == "" {
			region = DefaultBlobRegion
		}
		evidenceConcurrency := DefaultClientKeyEvidenceConcurrency
		switch value := values["client_key_evidence_concurrency"].(type) {
		case int:
			if 0 < value {
				evidenceConcurrency = min(value, MaxClientKeyEvidenceConcurrency)
			}
		case int64:
			if 0 < value {
				evidenceConcurrency = int(min(value, MaxClientKeyEvidenceConcurrency))
			}
		}
		load.config = &BlobStoreConfig{
			Authority:                    authority,
			AccessKey:                    str("access_key"),
			SecretKey:                    str("secret_key"),
			Bucket:                       str("bucket"),
			Tls:                          tls,
			Prefix:                       prefix,
			Local:                        local,
			LocalPath:                    localPath,
			LocalMaxBytes:                localMaxBytes,
			DurableVolumes:               durable,
			FeedbackLogBucket:            strings.TrimSpace(str("feedback_log_bucket")),
			Region:                       region,
			ClientKeyEvidenceConcurrency: evidenceConcurrency,
		}
		return load, true
	})
	if load.config == nil {
		return nil, false
	}
	copied := *load.config
	return &copied, true
}

// NewBlobStore builds a MinIO-backed store from config.
func NewBlobStore(config *BlobStoreConfig) (BlobStore, error) {
	transport, err := minio.DefaultTransport(config.Tls)
	if err != nil {
		return nil, err
	}
	retrySettings := DefaultBlobBucketLocationRetrySettings()
	if config.BucketLocationRetrySettings != nil {
		retrySettings = *config.BucketLocationRetrySettings
	}
	options := minio.Options{
		Creds:     credentials.NewStaticV4(config.AccessKey, config.SecretKey, ""),
		Secure:    config.Tls,
		Transport: &blobBucketLocationProbeTransport{base: transport},
		Region:    config.Region,
	}
	client, err := minio.New(config.Authority, &options)
	if err != nil {
		return nil, err
	}
	// The SDK reads MaxRetries 1 as one attempt and no retries.
	singleAttemptOptions := options
	singleAttemptOptions.MaxRetries = 1
	singleAttemptClient, err := minio.New(config.Authority, &singleAttemptOptions)
	if err != nil {
		return nil, err
	}
	prefix := config.Prefix
	if prefix == "" {
		prefix = DefaultBlobPrefix
	}
	store := &minioBlobStore{
		client:              client,
		bucket:              config.Bucket,
		prefix:              prefix,
		authority:           config.Authority,
		bucketLocationRetry: &blobBucketLocationRetry{settings: retrySettings},
		protection:          &blobProtectionCache{},
	}
	store.singleAttempt = &minioBlobStore{
		client:     singleAttemptClient,
		bucket:     config.Bucket,
		prefix:     prefix,
		authority:  config.Authority,
		protection: store.protection,
	}
	store.singleAttempt.singleAttempt = store.singleAttempt
	return store, nil
}

// minioBlobStore is the MinIO implementation of BlobStore.
type minioBlobStore struct {
	client              *minio.Client
	bucket              string
	prefix              string
	authority           string
	bucketLocationRetry *blobBucketLocationRetry
	// The verified bucket protection, shared with the single-attempt sibling.
	// Nil re-reads the bucket configuration on every check.
	protection *blobProtectionCache
	// The same bucket through a client that sends every request once, sharing
	// this client's connection pool (see SingleAttemptBlobStore). Nil for a
	// store built without NewBlobStore.
	singleAttempt *minioBlobStore
}

// SingleAttemptBlobStore returns the store a writer with its own retry and
// backoff policy uses. For MinIO it is the same bucket through a client that
// sends each request exactly once: the SDK otherwise retries a 429 or 503 up
// to ten times, 0.2 to 1 s apart, which on 2026-11-01 turned every refused
// client-key evidence write into a burst of further requests at edge-5's
// already full request pool. Other stores make no hidden retries and are
// returned unchanged.
func SingleAttemptBlobStore(store BlobStore) BlobStore {
	if minioStore, ok := store.(*minioBlobStore); ok && minioStore != nil && minioStore.singleAttempt != nil {
		return minioStore.singleAttempt
	}
	return store
}

// IsBlobThrottled reports a storage refusal that asks the caller to slow
// down: HTTP 429 (MinIO answers TooManyRequests at once when its request pool
// is full), 503 (SlowDown, SlowDownRead, SlowDownWrite, ServiceUnavailable),
// or an S3 throttling code under any status.
func IsBlobThrottled(err error) bool {
	response, ok := blobErrorResponse(err)
	if !ok {
		return false
	}
	switch response.StatusCode {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return true
	}
	switch response.Code {
	case "TooManyRequests", "SlowDown", "SlowDownRead", "SlowDownWrite", "ServiceUnavailable",
		"Throttling", "ThrottlingException", "RequestThrottled", "RequestLimitExceeded":
		return true
	}
	return false
}

// IsBlobNotFound reports a read of a key that holds no object: MinIO's
// NoSuchKey or a local store's missing file. A missing bucket is not.
func IsBlobNotFound(err error) bool {
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	response, ok := blobErrorResponse(err)
	return ok && response.Code == minio.NoSuchKey
}

// IsBlobRequestRefused reports a storage answer that the same request will
// get again: a 4xx such as AccessDenied or NoSuchBucket. A request timeout, a
// conflict with a concurrent write (409), throttling, 5xx and transport
// failures may succeed on a later attempt.
func IsBlobRequestRefused(err error) bool {
	response, ok := blobErrorResponse(err)
	if !ok || IsBlobThrottled(err) {
		return false
	}
	switch response.StatusCode {
	case http.StatusRequestTimeout, http.StatusConflict:
		return false
	}
	return 400 <= response.StatusCode && response.StatusCode < 500
}

// The SDK's error response anywhere in a wrapped or joined chain, as a value
// or a pointer.
func blobErrorResponse(err error) (minio.ErrorResponse, bool) {
	var response minio.ErrorResponse
	if errors.As(err, &response) {
		return response, true
	}
	var pointer *minio.ErrorResponse
	if errors.As(err, &pointer) && pointer != nil {
		return *pointer, true
	}
	return minio.ErrorResponse{}, false
}

func (self *minioBlobStore) Put(ctx context.Context, key string, localPath string, contentType string) error {
	_, err := self.client.FPutObject(ctx, self.bucket, key, localPath, minio.PutObjectOptions{
		ContentType: contentType,
	})
	return err
}

// PutIfAbsent uses one non-multipart conditional request so the condition is
// evaluated when the object is committed, not during a separate lookup.
func (self *minioBlobStore) PutIfAbsent(ctx context.Context, key string, localPath string, contentType string) (bool, error) {
	options := minio.PutObjectOptions{
		ContentType:      contentType,
		DisableMultipart: true,
	}
	options.SetMatchETagExcept("*")
	_, err := self.client.FPutObject(ctx, self.bucket, key, localPath, options)
	if err == nil {
		return true, nil
	}
	if isMinioPreconditionConflict(err) {
		return false, nil
	}
	return false, err
}

// Only the exact conditional-create rejection proves another object won.
func isMinioPreconditionConflict(err error) bool {
	response := minio.ToErrorResponse(err)
	return response.StatusCode == http.StatusPreconditionFailed && response.Code == minio.PreconditionFailed
}

func (self *minioBlobStore) PutRetained(
	ctx context.Context,
	key string,
	localPath string,
	contentType string,
	retainUntil time.Time,
) (*BlobRetention, error) {
	retainUntil = retainUntil.UTC()
	if !NowUtc().Before(retainUntil) {
		return nil, errors.New("blob retention must end in the future")
	}
	if self.bucketLocationRetry != nil {
		if err := self.bucketLocationRetry.prepare(ctx, self.client, self.bucket); err != nil {
			return nil, err
		}
	}
	upload, err := self.client.FPutObject(ctx, self.bucket, key, localPath, minio.PutObjectOptions{
		ContentType:     contentType,
		Mode:            minio.Compliance,
		RetainUntilDate: retainUntil,
	})
	if err != nil {
		return nil, err
	}
	mode, retainedUntil, err := self.client.GetObjectRetention(ctx, self.bucket, key, upload.VersionID)
	if err != nil {
		return nil, err
	}
	if mode == nil || *mode != minio.Compliance || retainedUntil == nil ||
		retainedUntil.Before(retainUntil.Add(-time.Second)) {
		return nil, errors.New("minio did not prove compliance retention")
	}
	return &BlobRetention{
		Key: key, Size: upload.Size, VersionId: upload.VersionID,
		Mode: minio.Compliance.String(), RetainUntil: retainedUntil.UTC(),
	}, nil
}

func (self *minioBlobStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	object, err := self.client.GetObject(ctx, self.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	return object, nil
}

func (self *minioBlobStore) GetVersion(ctx context.Context, key string, versionId string) (io.ReadCloser, error) {
	return self.client.GetObject(ctx, self.bucket, key, minio.GetObjectOptions{VersionID: versionId})
}

func (self *minioBlobStore) List(ctx context.Context, keyPrefix string) ([]BlobObject, error) {
	objects := []BlobObject{}
	for object := range self.client.ListObjects(ctx, self.bucket, minio.ListObjectsOptions{
		Prefix:    keyPrefix,
		Recursive: true,
	}) {
		if object.Err != nil {
			return nil, object.Err
		}
		objects = append(objects, BlobObject{Key: object.Key, Size: object.Size})
	}
	return objects, nil
}

// MinIO's version iterator includes noncurrent bodies and delete markers.
// The separately owned context drains no more pages after a callback refusal.
func (self *minioBlobStore) ListVersions(ctx context.Context, keyPrefix string, visit func(BlobObjectVersion) error) error {
	if visit == nil {
		return errors.New("blob version visitor is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	listCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	for object := range self.client.ListObjects(listCtx, self.bucket, minio.ListObjectsOptions{Prefix: keyPrefix, Recursive: true, WithVersions: true}) {
		if object.Err != nil {
			return object.Err
		}
		if object.VersionID == "" {
			return errors.New("MinIO version listing omitted a version identity")
		}
		if err := visit(BlobObjectVersion{Key: object.Key, Size: object.Size, VersionId: object.VersionID, DeleteMarker: object.IsDeleteMarker}); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// The development backend has one physical body per key and no noncurrent
// object history. Its already bounded local List remains the source of truth.
func (self *localBlobStore) ListVersions(ctx context.Context, keyPrefix string, visit func(BlobObjectVersion) error) error {
	if visit == nil {
		return errors.New("blob version visitor is required")
	}
	objects, err := self.List(ctx, keyPrefix)
	if err != nil {
		return err
	}
	for _, object := range objects {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := visit(BlobObjectVersion{Key: object.Key, Size: object.Size}); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// ListPage uses a separately cancelable MinIO iterator so discovery stops as
// soon as one object beyond the requested page proves that another page exists.
func (self *minioBlobStore) ListPage(ctx context.Context, keyPrefix string, startAfter string, limit int) ([]BlobObject, bool, error) {
	infos, more, err := self.listObjectInfoPage(ctx, keyPrefix, startAfter, limit)
	if err != nil {
		return nil, false, err
	}
	objects := make([]BlobObject, 0, len(infos))
	for _, info := range infos {
		objects = append(objects, BlobObject{Key: info.Key, Size: info.Size})
	}
	return objects, more, nil
}

// ListModifiedPage is ListPage with the write time MinIO lists for each object.
func (self *minioBlobStore) ListModifiedPage(ctx context.Context, keyPrefix string, startAfter string, limit int) ([]BlobObjectModified, bool, error) {
	infos, more, err := self.listObjectInfoPage(ctx, keyPrefix, startAfter, limit)
	if err != nil {
		return nil, false, err
	}
	objects := make([]BlobObjectModified, 0, len(infos))
	for _, info := range infos {
		objects = append(objects, BlobObjectModified{Key: info.Key, Size: info.Size, LastModified: info.LastModified.UTC()})
	}
	return objects, more, nil
}

// One bounded page of MinIO's listing, for ListPage and ListModifiedPage.
func (self *minioBlobStore) listObjectInfoPage(ctx context.Context, keyPrefix string, startAfter string, limit int) ([]minio.ObjectInfo, bool, error) {
	if limit <= 0 || MaximumBlobListPageObjects < limit {
		return nil, false, fmt.Errorf("blob list page limit must be between 1 and %d", MaximumBlobListPageObjects)
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	listCtx, listCancel := context.WithCancel(ctx)
	defer listCancel()
	objects := make([]minio.ObjectInfo, 0, limit)
	more := false
	objectCh := self.client.ListObjects(listCtx, self.bucket, minio.ListObjectsOptions{
		Prefix:     keyPrefix,
		Recursive:  true,
		MaxKeys:    min(limit+1, 1000),
		StartAfter: startAfter,
	})
	for object := range objectCh {
		if object.Err != nil {
			if more && errors.Is(object.Err, context.Canceled) {
				continue
			}
			return nil, false, object.Err
		}
		if len(objects) == limit {
			more = true
			listCancel()
			continue
		}
		objects = append(objects, object)
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return objects, more, nil
}

// RemoveObjects sends the keys as one multi-object delete (the SDK splits only
// past MaximumBlobRemoveObjects, which checkBlobRemoveKeys refuses), after the
// namespace check. A key the response confirms but the call did not name is
// ignored.
func (self *minioBlobStore) RemoveObjects(ctx context.Context, keys []string) ([]string, error) {
	if err := checkBlobRemoveKeys(self.prefix, keys); err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	requested := make(map[string]bool, len(keys))
	objects := make(chan minio.ObjectInfo, len(keys))
	for _, key := range keys {
		requested[key] = true
		objects <- minio.ObjectInfo{Key: key}
	}
	close(objects)
	removed := make([]string, 0, len(keys))
	var firstFailure error
	for result := range self.client.RemoveObjectsWithResult(ctx, self.bucket, objects, minio.RemoveObjectsOptions{}) {
		if result.Err != nil {
			if firstFailure == nil {
				firstFailure = result.Err
			}
			continue
		}
		if requested[result.ObjectName] {
			// each requested key counts once
			delete(requested, result.ObjectName)
			removed = append(removed, result.ObjectName)
		}
	}
	if len(removed) < len(keys) {
		if firstFailure == nil {
			firstFailure = errors.New("the backend confirmed no removal")
		}
		return removed, fmt.Errorf("%d of %d objects were not removed: %w", len(keys)-len(removed), len(keys), firstFailure)
	}
	return removed, nil
}

// blobObjectMaxHeap retains the lexically largest selected candidate at its
// root so a streaming local scan can keep only the smallest requested keys.
type blobObjectMaxHeap []BlobObject

func (self blobObjectMaxHeap) Len() int           { return len(self) }
func (self blobObjectMaxHeap) Less(i, j int) bool { return self[j].Key < self[i].Key }
func (self blobObjectMaxHeap) Swap(i, j int)      { self[i], self[j] = self[j], self[i] }
func (self *blobObjectMaxHeap) Push(value any)    { *self = append(*self, value.(BlobObject)) }
func (self *blobObjectMaxHeap) Pop() any {
	old := *self
	last := old[len(old)-1]
	*self = old[:len(old)-1]
	return last
}

// resolveBlobAuthority resolves the configured authority to a dialable
// host:port: `{{ env:... }}` values interpolate per the vault convention
// (e.g. BRINGYOUR_MINIO_HOSTNAME, threaded from config settings.yml
// env_vars), and the host part then maps through the config settings
// `routes` (hostname -> the best route ip for this host) the same way
// services reach sibling hosts. A host that is not in routes passes through
// unchanged (a raw ip or an externally resolvable name). Returns ok=false
// when interpolation references an unset env var — the caller treats that
// as store-disabled rather than panicking (translateString raises).
func resolveBlobAuthority(authority string, routes map[string]string) (string, bool) {
	if authority == "" {
		return "", true
	}
	resolved := authority
	if strings.Contains(authority, "{{") {
		if err := HandleError(func() {
			resolved = translateString(authority)
		}); err != nil {
			return "", false
		}
	}
	host := resolved
	port := ""
	if i := strings.LastIndex(resolved, ":"); 0 <= i {
		host = resolved[:i]
		port = resolved[i+1:]
	}
	if route, ok := routes[host]; ok && route != "" {
		if port == "" {
			return route, true
		}
		return route + ":" + port, true
	}
	return resolved, true
}

// blobLifecycleRuleIdPrefix marks the ILM rules this code owns. SetLifecycle
// replaces exactly the rules carrying this prefix and preserves every other
// rule on the bucket (ops-set or another env's), so code-owned retention can
// coexist with out-of-band rules.
const blobLifecycleRuleIdPrefix = "urnetwork-ttl-"

// SetLifecycle installs the rules as MinIO ILM (server-side expiry) using a
// read-merge-write: current bucket rules are fetched, rules owned by this code
// (blobLifecycleRuleIdPrefix) are replaced, and all other rules are preserved
// byte-for-byte. MinIO expires by whole days, so a TTL is rounded up to at
// least one day. An empty input is a no-op (it does not remove previously
// installed rules). A failed read aborts rather than risking a blind
// replacement of rules this code does not own.
func (self *minioBlobStore) SetLifecycle(ctx context.Context, rules []BlobLifecycleRule) error {
	if len(rules) == 0 {
		return nil
	}
	owned := []lifecycle.Rule{}
	for _, rule := range rules {
		if rule.TTL <= 0 {
			continue
		}
		days := int(math.Ceil(rule.TTL.Hours() / 24))
		if days < 1 {
			days = 1
		}
		id := blobLifecycleRuleIdPrefix + strings.ReplaceAll(strings.Trim(rule.KeyPrefix, "/"), "/", "-")
		ownedRule := lifecycle.Rule{
			ID:         id,
			Status:     "Enabled",
			RuleFilter: lifecycle.Filter{Prefix: rule.KeyPrefix},
			Expiration: lifecycle.Expiration{Days: lifecycle.ExpirationDays(days)},
		}
		if 0 < rule.NoncurrentTTL {
			noncurrentDays := max(1, int(math.Ceil(rule.NoncurrentTTL.Hours()/24)))
			ownedRule.NoncurrentVersionExpiration = lifecycle.NoncurrentVersionExpiration{NoncurrentDays: lifecycle.ExpirationDays(noncurrentDays)}
		}
		owned = append(owned, ownedRule)
	}
	if len(owned) == 0 {
		return nil
	}

	existing, err := self.client.GetBucketLifecycle(ctx, self.bucket)
	if err != nil {
		if minio.ToErrorResponse(err).Code != "NoSuchLifecycleConfiguration" {
			// cannot see the current rules; do not risk clobbering them
			return err
		}
		existing = nil
	}

	config := lifecycle.NewConfiguration()
	config.Rules = mergeOwnedLifecycleRules(existing, owned)
	return self.client.SetBucketLifecycle(ctx, self.bucket, config)
}

// A verified protection proof is reused this long. From 2026-10-24 to 11-01
// every check read the bucket's object lock, versioning and replication (and
// validated replication) about 1.2 million times each, mostly for the api's
// 15 s metric refresh and readiness checks of that time, competing with writes for
// MinIO's request pool. That configuration changes only by an operator's
// hand, so a change reaches checks within this TTL.
const blobProtectionProofTtl = 5 * time.Minute

// The last verified proof of one bucket's protection. A re-verification is
// serialized, so one runs per TTL however many checks arrive together; a
// waiting check keeps its own context. Safe for concurrent use.
type blobProtectionCache struct {
	stateLock  sync.Mutex
	proof      *BlobProtection
	verifiedAt time.Time
	// held by the one check re-reading the configuration
	refresh chan struct{}
	// tests advance time without waiting
	now func() time.Time
}

func (self *blobProtectionCache) nowUtc() time.Time {
	if self.now != nil {
		return self.now()
	}
	return time.Now()
}

// A copy of the proof while it is younger than the TTL, else nil.
func (self *blobProtectionCache) fresh() *BlobProtection {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.proof == nil || blobProtectionProofTtl <= self.nowUtc().Sub(self.verifiedAt) {
		return nil
	}
	proof := *self.proof
	proof.ReplicationTargets = slices.Clone(self.proof.ReplicationTargets)
	return &proof
}

func (self *blobProtectionCache) remember(proof *BlobProtection) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	copied := *proof
	copied.ReplicationTargets = slices.Clone(proof.ReplicationTargets)
	self.proof = &copied
	self.verifiedAt = self.nowUtc()
}

func (self *blobProtectionCache) forget() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.proof = nil
}

// Takes the re-verification turn, or returns the caller's cancellation.
func (self *blobProtectionCache) acquireRefresh(ctx context.Context) (release func(), err error) {
	refresh := func() chan struct{} {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.refresh == nil {
			self.refresh = make(chan struct{}, 1)
		}
		return self.refresh
	}()
	select {
	case refresh <- struct{}{}:
		return func() { <-refresh }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// One live request per check: an unreachable MinIO, refused credentials or a
// missing bucket fail the check at once, whatever proof is remembered.
// Cold discovery uses the same client's bounded retry owner before that HEAD;
// a pinned region or cached location adds no discovery requests.
func (self *minioBlobStore) checkBucketLive(ctx context.Context) error {
	if self.bucketLocationRetry != nil {
		if err := self.bucketLocationRetry.prepare(ctx, self.client, self.bucket); err != nil {
			return fmt.Errorf("check minio blob bucket existence: %w", err)
		}
	}
	exists, err := self.client.BucketExists(ctx, self.bucket)
	if err != nil {
		return fmt.Errorf("check minio blob bucket existence: %w", err)
	}
	if !exists {
		if self.protection != nil {
			self.protection.forget()
		}
		return errors.New("minio blob bucket does not exist")
	}
	return nil
}

func (self *minioBlobStore) checkRetentionConfiguration(ctx context.Context) error {
	objectLock, _, _, _, err := self.client.GetObjectLockConfig(ctx, self.bucket)
	if err != nil {
		return fmt.Errorf("read minio blob bucket object-lock configuration: %w", err)
	}
	if objectLock != "Enabled" {
		return errors.New("minio blob bucket does not have object lock enabled")
	}
	versioning, err := self.client.GetBucketVersioning(ctx, self.bucket)
	if err != nil {
		return fmt.Errorf("read minio blob bucket versioning configuration: %w", err)
	}
	if !versioning.Enabled() {
		return errors.New("minio blob bucket does not have versioning enabled")
	}
	return nil
}

// enabledReplicationTargets validates and normalizes the enabled backup
// destinations without depending on a live MinIO server.
func enabledReplicationTargets(config replication.Config) ([]string, error) {
	targetSet := map[string]bool{}
	for _, rule := range config.Rules {
		if rule.Status != replication.Enabled {
			continue
		}
		target := strings.TrimSpace(rule.Destination.Bucket)
		if target == "" {
			return nil, errors.New("minio replication has an enabled rule without a destination bucket")
		}
		targetSet[target] = true
	}
	if len(targetSet) == 0 {
		return nil, errors.New("minio blob bucket does not have an enabled replication destination")
	}
	targets := make([]string, 0, len(targetSet))
	for target := range targetSet {
		targets = append(targets, target)
	}
	sort.Strings(targets)
	return targets, nil
}

// Every check sends HeadBucket (checkBucketLive). The configuration reads
// behind it are reused for blobProtectionProofTtl after they verify; a failed
// read forgets the proof, so the next check reads them again.
func (self *minioBlobStore) CheckProtection(ctx context.Context) (*BlobProtection, error) {
	if err := self.checkBucketLive(ctx); err != nil {
		return nil, err
	}
	if self.protection == nil {
		return self.readProtection(ctx)
	}
	if proof := self.protection.fresh(); proof != nil {
		return proof, nil
	}
	release, err := self.protection.acquireRefresh(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	// a check that held the turn before this one may have verified it
	if proof := self.protection.fresh(); proof != nil {
		return proof, nil
	}
	proof, err := self.readProtection(ctx)
	if err != nil {
		self.protection.forget()
		return nil, err
	}
	self.protection.remember(proof)
	return proof, nil
}

// Reads and validates the bucket's complete protection configuration.
func (self *minioBlobStore) readProtection(ctx context.Context) (*BlobProtection, error) {
	if err := self.checkRetentionConfiguration(ctx); err != nil {
		return nil, err
	}
	config, err := self.client.GetBucketReplication(ctx, self.bucket)
	if err != nil {
		return nil, fmt.Errorf("read minio blob bucket replication configuration: %w", err)
	}
	targets, err := enabledReplicationTargets(config)
	if err != nil {
		return nil, err
	}
	if err := self.client.CheckBucketReplication(ctx, self.bucket); err != nil {
		return nil, fmt.Errorf("minio replication validation: %w", err)
	}
	return &BlobProtection{
		Authority:          self.authority,
		Bucket:             self.bucket,
		ObjectLock:         "COMPLIANCE",
		Versioning:         true,
		ReplicationTargets: targets,
	}, nil
}

func (self *minioBlobStore) CheckRetention(ctx context.Context) error {
	_, err := self.CheckProtection(ctx)
	return err
}

// mergeOwnedLifecycleRules replaces existing rules by exact ID match with the
// owned set and preserves every other rule — ops-set rules and, in a shared
// bucket, another env's code-owned rules (their deterministic IDs differ).
// A code-owned rule for a stream that no longer registers a TTL lingers until
// removed out-of-band; it only expires objects under a prefix nothing writes.
func mergeOwnedLifecycleRules(existing *lifecycle.Configuration, owned []lifecycle.Rule) []lifecycle.Rule {
	ownedIds := map[string]bool{}
	for _, rule := range owned {
		ownedIds[rule.ID] = true
	}
	merged := []lifecycle.Rule{}
	if existing != nil {
		for _, rule := range existing.Rules {
			if !ownedIds[rule.ID] {
				merged = append(merged, rule)
			}
		}
	}
	return append(merged, owned...)
}

func (self *minioBlobStore) Bucket() string    { return self.bucket }
func (self *minioBlobStore) Prefix() string    { return self.prefix }
func (self *minioBlobStore) Authority() string { return self.authority }

// BlobStoresShareLifecycle identifies one remote bucket-wide configuration.
// Prefixes and client instances do not separate MinIO lifecycle ownership;
// schemes do. Local stores retain independent in-process reaper state.
func BlobStoresShareLifecycle(first, second BlobStore) bool {
	left, leftOk := first.(*minioBlobStore)
	right, rightOk := second.(*minioBlobStore)
	return leftOk && rightOk && left != nil && right != nil &&
		left.client != nil && right.client != nil && left.bucket == right.bucket &&
		left.client.EndpointURL().String() == right.client.EndpointURL().String()
}

// NewLocalBlobStore builds a filesystem-backed store rooted at root with the
// default aggregate byte cap.
func NewLocalBlobStore(root string, prefix string) BlobStore {
	return NewLocalBlobStoreWithMaxBytes(root, prefix, DefaultLocalBlobMaxBytes)
}

// NewLocalBlobStoreWithMaxBytes is NewLocalBlobStore with an explicit
// aggregate byte cap.
func NewLocalBlobStoreWithMaxBytes(root string, prefix string, maxBytes int64) BlobStore {
	if prefix == "" {
		prefix = DefaultBlobPrefix
	}
	if maxBytes <= 0 {
		maxBytes = DefaultLocalBlobMaxBytes
	}
	return &localBlobStore{
		root:     root,
		prefix:   prefix,
		maxBytes: maxBytes,
	}
}

// localBlobStore is the local-filesystem implementation of BlobStore.
type localBlobStore struct {
	root                 string
	prefix               string
	maxBytes             int64
	durableReference     *durablevolume.Reference
	durableHostForTest   durablevolume.Host
	syncDirectoryForTest func(*os.File) error
	syncFileForTest      func(*os.File) error
	// Captured only during construction; each operation must retain this exact
	// physical root. Proven loss is sticky even after a pathname is restored.
	durableRootInfo os.FileInfo
	stateLock       sync.Mutex
	durableFailure  error

	reapMu                         sync.Mutex
	rules                          []BlobLifecycleRule
	reapOnce                       sync.Once
	beforeCreateCommitForTest      func()
	beforeReapCommitForTest        func(string)
	afterListScanEntryForTest      func()
	afterUsageScanEntryForTest     func(string)
	beforeCapacityLockForTest      func()
	afterCapacityContentionForTest func()
}

func (self *localBlobStore) pathFor(key string) string {
	return filepath.Join(self.root, filepath.FromSlash(key))
}

func (self *localBlobStore) Put(ctx context.Context, key string, localPath string, contentType string) error {
	_, err := self.putFile(ctx, key, localPath, false)
	return err
}

// PutIfAbsent stages each attempt separately and hard-links it into place.
// Link is an atomic no-replace operation even between independent processes.
func (self *localBlobStore) PutIfAbsent(ctx context.Context, key string, localPath string, contentType string) (bool, error) {
	return self.putFile(ctx, key, localPath, true)
}

// putFile preserves ordinary Put replacement while sharing capacity and
// partial-file handling with the atomic create path.
func (self *localBlobStore) putFile(ctx context.Context, key string, localPath string, ifAbsent bool) (created bool, resultErr error) {
	defer func() {
		if resultErr != nil {
			created = false
		}
	}()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if _, err := localBlobWritePath(self.root, key); err != nil {
		return false, err
	}
	srcInfo, err := os.Stat(localPath)
	if err != nil {
		return false, err
	}
	if !srcInfo.Mode().IsRegular() {
		return false, errors.New("local blob source must be a regular file")
	}
	if batch, ok := ctx.Value(localBlobWriteBatchKey{}).(*LocalBlobWriteBatch); ok {
		return batch.putFile(ctx, self, key, localPath, srcInfo, ifAbsent)
	}
	owner, err := self.lockCapacity(ctx)
	if err != nil {
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, owner.Close()) }()
	return self.putFileAtCapacity(ctx, key, localPath, srcInfo, ifAbsent, owner, nil)
}

// The caller owns the physical root lock through the complete copy and commit.
// A finite batch supplies its accounted usage; ordinary writes scan afresh.
func (self *localBlobStore) putFileAtCapacity(ctx context.Context, key, localPath string, srcInfo os.FileInfo, ifAbsent bool, owner *localBlobCapacityOwner, batchUsage *int64) (created bool, resultErr error) {
	if owner.volume != nil {
		return self.putDurableAtCapacity(ctx, key, localPath, srcInfo, ifAbsent, owner, batchUsage)
	}
	defer func() {
		if resultErr != nil {
			created = false
		}
	}()
	if err := errors.Join(ctx.Err(), owner.check()); err != nil {
		return false, err
	}
	dst, err := localBlobWritePath(owner.root, key)
	if err != nil {
		return false, err
	}
	if ifAbsent {
		if _, err := os.Lstat(dst); err == nil {
			return false, nil
		} else if !os.IsNotExist(err) {
			return false, err
		}
	}
	var usage int64
	if batchUsage == nil {
		usage, err = self.usageBytesAtRootWithContext(ctx, owner.root)
		if err != nil {
			return false, err
		}
	} else {
		usage = *batchUsage
	}
	var replacedBytes int64
	if !ifAbsent {
		if info, err := os.Lstat(dst); err == nil {
			replacedBytes = info.Size()
		} else if !os.IsNotExist(err) {
			return false, err
		}
	}
	available, err := localBlobAvailableBytes(usage, replacedBytes, srcInfo.Size(), self.maxBytes)
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return false, err
	}
	src, err := os.Open(localPath)
	if err != nil {
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, src.Close()) }()
	openedSource, err := src.Stat()
	if err != nil || !openedSource.Mode().IsRegular() || !os.SameFile(srcInfo, openedSource) {
		return false, errors.Join(errors.New("local blob source identity changed before copy"), err)
	}
	if _, err := localBlobAvailableBytes(usage, replacedBytes, openedSource.Size(), self.maxBytes); err != nil {
		return false, err
	}
	out, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+"-*"+blobPartialSuffix)
	if err != nil {
		return false, err
	}
	tmp := out.Name()
	defer func() {
		if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
			resultErr = errors.Join(resultErr, err)
		}
	}()
	// Count the actual copied bytes, not an earlier source Stat. One extra
	// private byte detects growth without overflowing the finite read bound.
	copyLimit := available
	if copyLimit < math.MaxInt64 {
		copyLimit++
	}
	written, copyErr := io.Copy(out, io.LimitReader(&localBlobCapacityReader{ctx: ctx, reader: src}, copyLimit))
	closeErr := out.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return false, err
	}
	if _, err := localBlobAvailableBytes(usage, replacedBytes, written, self.maxBytes); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if ifAbsent && self.beforeCreateCommitForTest != nil {
		self.beforeCreateCommitForTest()
	}
	if err := errors.Join(ctx.Err(), owner.check()); err != nil {
		return false, err
	}
	if ifAbsent {
		if err := os.Link(tmp, dst); err != nil {
			if errors.Is(err, os.ErrExist) {
				return false, nil
			}
			return false, err
		}
		if batchUsage != nil {
			*batchUsage = usage + written
		}
		return true, nil
	}
	if err := os.Rename(tmp, dst); err != nil {
		return false, err
	}
	if batchUsage != nil {
		*batchUsage = usage - replacedBytes + written
	}
	return true, nil
}

func (self *localBlobStore) PutRetained(
	ctx context.Context,
	key string,
	localPath string,
	contentType string,
	retainUntil time.Time,
) (*BlobRetention, error) {
	retainUntil = retainUntil.UTC()
	if !NowUtc().Before(retainUntil) {
		return nil, errors.New("blob retention must end in the future")
	}
	if err := self.Put(ctx, key, localPath, contentType); err != nil {
		return nil, err
	}
	destination := self.pathFor(key)
	if err := os.Chmod(destination, 0400); err != nil {
		return nil, err
	}
	info, err := os.Stat(destination)
	if err != nil {
		return nil, err
	}
	return &BlobRetention{
		Key: key, Size: info.Size(), Mode: "LOCAL", RetainUntil: retainUntil,
	}, nil
}

// Only committed files consume capacity. Another store instance can remove
// its own partial after enumeration, so classify private names before stat;
// failures inspecting ordinary files or directories still refuse admission.
func (self *localBlobStore) usageBytes() (int64, error) {
	root, err := filepath.EvalSymlinks(self.root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	return self.usageBytesAtRoot(root)
}

// Mutating callers scan the same physical root whose capacity inode they own.
func (self *localBlobStore) usageBytesAtRoot(root string) (int64, error) {
	return self.usageBytesAtRootWithContext(context.Background(), root)
}

// A publication lease never retains its root while an explicitly canceled
// census continues walking. The historical scan-only entry remains available.
func (self *localBlobStore) usageBytesAtRootWithContext(ctx context.Context, root string) (int64, error) {
	if self.durableReference != nil {
		return self.durableUsage(ctx, root)
	}
	var total int64
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if self.afterUsageScanEntryForTest != nil {
			self.afterUsageScanEntryForTest(path)
		}
		if entry.IsDir() || strings.HasSuffix(path, blobPartialSuffix) {
			return nil
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Size() < 0 || total > math.MaxInt64-info.Size() {
			return errors.New("invalid local blob usage size")
		}
		total += info.Size()
		return nil
	})
	return total, err
}

func (self *localBlobStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if self.durableReference != nil {
		return self.getDurable(ctx, key)
	}
	return os.Open(self.pathFor(key))
}

func (self *localBlobStore) GetVersion(ctx context.Context, key string, versionId string) (io.ReadCloser, error) {
	if versionId != "" {
		return nil, errors.New("local blob store does not have object versions")
	}
	return self.Get(ctx, key)
}

func (self *localBlobStore) List(ctx context.Context, keyPrefix string) ([]BlobObject, error) {
	if self.durableReference != nil {
		objects, _, err := self.listDurable(ctx, keyPrefix, "", maximumLocalBlobListScanEntries, maximumLocalBlobListScanEntries)
		return objects, err
	}
	objects := []BlobObject{}
	if _, err := os.Stat(self.root); err != nil {
		if os.IsNotExist(err) {
			return objects, nil
		}
		return nil, err
	}
	err := filepath.Walk(self.root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if strings.HasSuffix(path, blobPartialSuffix) {
			return nil
		}
		rel, err := filepath.Rel(self.root, path)
		if err != nil {
			return nil
		}
		key := filepath.ToSlash(rel)
		if strings.HasPrefix(key, keyPrefix) {
			objects = append(objects, BlobObject{Key: key, Size: info.Size()})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return objects, nil
}

// ListPage streams local directory entries in fixed batches and retains only
// the globally smallest limit+1 matching keys, independent of filesystem walk
// order. A separate entry cap bounds work even for zero-byte object trees.
func (self *localBlobStore) ListPage(ctx context.Context, keyPrefix string, startAfter string, limit int) ([]BlobObject, bool, error) {
	return self.listPage(ctx, keyPrefix, startAfter, limit, maximumLocalBlobListScanEntries)
}

// listPage carries an explicit scan limit so tests can pin fail-closed work
// bounds without manufacturing tens of thousands of filesystem entries.
func (self *localBlobStore) listPage(ctx context.Context, keyPrefix string, startAfter string, limit int, maximumScanEntries int) ([]BlobObject, bool, error) {
	if limit <= 0 || MaximumBlobListPageObjects < limit {
		return nil, false, fmt.Errorf("blob list page limit must be between 1 and %d", MaximumBlobListPageObjects)
	}
	if maximumScanEntries <= 0 {
		return nil, false, errors.New("local blob list scan limit must be positive")
	}
	if self.durableReference != nil {
		return self.listDurable(ctx, keyPrefix, startAfter, limit, maximumScanEntries)
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	scanRoot := self.root
	if strings.HasSuffix(keyPrefix, "/") {
		candidate := self.pathFor(strings.TrimSuffix(keyPrefix, "/"))
		if rel, err := filepath.Rel(self.root, candidate); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			scanRoot = candidate
		}
	}
	if _, err := os.Stat(scanRoot); err != nil {
		if os.IsNotExist(err) {
			return []BlobObject{}, false, nil
		}
		return nil, false, err
	}
	targetCount := limit + 1
	candidates := &blobObjectMaxHeap{}
	heap.Init(candidates)
	directories := []string{scanRoot}
	scannedEntries := 0
	for 0 < len(directories) {
		directory := directories[len(directories)-1]
		directories = directories[:len(directories)-1]
		err := func() error {
			reader, err := os.Open(directory)
			if err != nil {
				return err
			}
			defer reader.Close()
			for {
				if err := ctx.Err(); err != nil {
					return err
				}
				entries, readErr := reader.ReadDir(128)
				for _, entry := range entries {
					scannedEntries++
					if maximumScanEntries < scannedEntries {
						return errLocalBlobListScanLimitExceeded
					}
					if self.afterListScanEntryForTest != nil {
						self.afterListScanEntryForTest()
					}
					if err := ctx.Err(); err != nil {
						return err
					}
					path := filepath.Join(directory, entry.Name())
					if entry.IsDir() {
						directories = append(directories, path)
						continue
					}
					if strings.HasSuffix(path, blobPartialSuffix) {
						continue
					}
					info, err := entry.Info()
					if err != nil {
						return err
					}
					rel, err := filepath.Rel(self.root, path)
					if err != nil {
						return err
					}
					key := filepath.ToSlash(rel)
					if !strings.HasPrefix(key, keyPrefix) || key <= startAfter {
						continue
					}
					object := BlobObject{Key: key, Size: info.Size()}
					if candidates.Len() < targetCount {
						heap.Push(candidates, object)
					} else if key < (*candidates)[0].Key {
						heap.Pop(candidates)
						heap.Push(candidates, object)
					}
				}
				if readErr == io.EOF {
					return nil
				}
				if readErr != nil {
					return readErr
				}
			}
		}()
		if err != nil {
			return nil, false, err
		}
	}
	objects := make([]BlobObject, candidates.Len())
	copy(objects, *candidates)
	sort.Slice(objects, func(i, j int) bool { return objects[i].Key < objects[j].Key })
	more := limit < len(objects)
	if more {
		objects = objects[:limit]
	}
	return objects, more, nil
}

// SetLifecycle records the rules and starts (once) a background reaper bound to
// ctx that deletes expired objects. Objects are aged by file mtime (their local
// write/upload time), matching MinIO's object-age semantics.
func (self *localBlobStore) SetLifecycle(ctx context.Context, rules []BlobLifecycleRule) error {
	self.reapMu.Lock()
	self.rules = append([]BlobLifecycleRule(nil), rules...)
	self.reapMu.Unlock()
	self.reapOnce.Do(func() {
		go self.reapLoop(ctx)
	})
	return nil
}

func (self *localBlobStore) CheckRetention(ctx context.Context) error {
	if self.durableReference != nil {
		owner, err := self.openDurable(ctx, durablevolume.ReadOnly)
		if err != nil {
			return err
		}
		return owner.Close()
	}
	return nil
}

func (self *localBlobStore) reapLoop(ctx context.Context) {
	for {
		if err := self.reapPass(ctx); err != nil && ctx.Err() == nil {
			connect.DefaultLogger().Warningf("[blob]local lifecycle scan failed: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(localReapInterval):
		}
	}
}

// Expiry shares writers' physical root owner. Private coordination and staged
// files are never lifecycle objects; cancellation stops a waiting or active scan.
func (self *localBlobStore) reapPass(ctx context.Context) (resultErr error) {
	self.reapMu.Lock()
	rules := append([]BlobLifecycleRule(nil), self.rules...)
	self.reapMu.Unlock()
	if len(rules) == 0 {
		return nil
	}
	if self.durableReference != nil {
		return self.reapDurable(ctx, rules)
	}
	if _, err := os.Stat(self.root); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	owner, err := self.lockCapacity(ctx)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, owner.Close()) }()
	now := NowUtc()
	return filepath.WalkDir(owner.root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() || strings.HasSuffix(path, blobPartialSuffix) {
			return nil
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(owner.root, path)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		for _, rule := range rules {
			if rule.TTL > 0 && strings.HasPrefix(key, rule.KeyPrefix) && rule.TTL <= now.Sub(info.ModTime()) {
				return os.Remove(path)
			}
		}
		return nil
	})
}

func (self *localBlobStore) Bucket() string    { return "local" }
func (self *localBlobStore) Prefix() string    { return self.prefix }
func (self *localBlobStore) Authority() string { return "local:" + self.root }
