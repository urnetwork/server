module github.com/urnetwork/server

go 1.27.5

require (
	filippo.io/edwards25519 v1.2.0
	github.com/ChainSafe/go-schnorrkel v1.1.0
	github.com/TwiN/go-away v1.8.1
	github.com/anishathalye/porcupine v1.3.1
	github.com/aws/aws-sdk-go v1.55.8
	github.com/btcsuite/btcutil v1.0.3-0.20201208143702-a53e38424cce
	github.com/centrifuge/go-substrate-rpc-client/v4 v4.2.2-0.20240919131012-e3b938563803
	github.com/cespare/xxhash/v2 v2.3.0
	github.com/coinbase/cdp-sdk/go v0.0.0-20261201184644-b770a9774720
	github.com/coreos/go-semver v0.3.1
	github.com/creack/pty v1.1.24
	github.com/decred/base58 v1.0.6
	github.com/decred/dcrd/dcrec/secp256k1/v4 v4.4.1
	github.com/docopt/docopt-go v0.0.0-20180111231733-ee0de3bc6815
	github.com/emersion/go-imap/v2 v2.0.0-beta.9
	github.com/emersion/go-smtp v0.25.1
	github.com/ethereum/go-ethereum v1.17.0
	github.com/go-jose/go-jose/v4 v4.1.9
	github.com/go-playground/assert/v2 v2.2.0
	github.com/golang-jwt/jwt/v5 v5.4.0
	github.com/google/jsonschema-go v0.4.3
	github.com/google/pprof v0.0.0-20261118010117-084b33a85f63
	github.com/google/uuid v1.6.0
	github.com/gorilla/websocket v1.5.4-0.20240701034025-d67f41855da4
	github.com/holiman/uint256 v1.3.2
	github.com/jackc/pgerrcode v0.0.0-20250907135507-afb5586c32a6
	github.com/jackc/pgx/v5 v5.10.0
	github.com/klauspost/compress v1.20.5
	github.com/letsencrypt/pebble/v2 v2.10.3
	github.com/libp2p/go-libp2p v0.52.0
	github.com/mailgun/proxyproto v1.0.0
	github.com/maxmind/mmdbwriter v1.2.0
	github.com/mholt/acmez/v3 v3.1.7
	github.com/miekg/dns v1.1.73
	github.com/minio/minio-go/v7 v7.4.1
	github.com/mjl-/mox v0.0.17
	github.com/modelcontextprotocol/go-sdk v1.9.0
	github.com/mozillazg/go-unidecode v0.2.0
	github.com/mr-tron/base58 v1.3.1
	github.com/multiformats/go-multiaddr v0.16.1
	github.com/nyaruka/phonenumbers/v2 v2.1.0
	github.com/oasisprotocol/curve25519-voi v0.0.0-20261124131029-91a58be5f96f
	github.com/oschwald/maxminddb-golang/v2 v2.9.1
	github.com/pion/ice/v4 v4.4.10
	github.com/pion/logging v0.2.4
	github.com/pion/transport/v5 v5.1.6
	github.com/pion/webrtc/v4 v4.2.29
	github.com/pquerna/cachecontrol v0.2.0
	github.com/prometheus/client_golang v1.25.0
	github.com/prometheus/client_model v0.6.3
	github.com/prometheus/common v0.74.0
	github.com/redis/go-redis/v9 v9.23.0
	github.com/skip2/go-qrcode v0.0.0-20200617195104-da1b6568686e
	github.com/solana-foundation/solana-go/v2 v2.3.0
	github.com/stripe/stripe-go/v85 v85.2.0
	github.com/tyler-smith/go-bip39 v1.1.0
	github.com/ulikunitz/xz v0.5.18
	github.com/urfoundation/sn v0.0.0
	github.com/urnetwork/connect v0.0.0
	github.com/urnetwork/glog v0.0.0
	github.com/urnetwork/operator-core v0.0.0
	github.com/urnetwork/operator-core/coretest v0.0.0
	github.com/urnetwork/proxy v0.0.0
	github.com/urnetwork/quic-go v0.0.0
	github.com/urnetwork/sdk v0.0.0
	github.com/urnetwork/sidecar v0.0.0
	github.com/urnetwork/sidecar/smtpproof v0.0.0
	github.com/urnetwork/userwireguard v0.0.0
	github.com/urnetwork/warp v0.0.0
	github.com/vedhavyas/go-subkey/v2 v2.0.0
	golang.org/x/crypto v0.60.0
	golang.org/x/mod v0.43.0
	golang.org/x/net v0.64.0
	golang.org/x/oauth2 v0.38.0
	golang.org/x/sync v0.25.0
	golang.org/x/sys v0.50.0
	golang.org/x/text v0.44.0
	golang.zx2c4.com/wireguard/wgctrl v0.0.0-20241231184526-a9ab2273dd10
	google.golang.org/protobuf v1.36.12
	gopkg.in/yaml.v3 v3.0.1
	gvisor.dev/gvisor v0.0.0-20260909230408-9b1144b679cb
)

require (
	github.com/Microsoft/go-winio v0.6.4 // indirect
	github.com/ProjectZKM/Ziren/crates/go-runtime/zkvm_runtime v0.0.0-20261129081121-7400c2472ab8 // indirect
	github.com/andybalholm/brotli v1.3.0 // indirect
	github.com/beevik/etree v1.8.1 // indirect
	github.com/benbjohnson/clock v1.3.5 // indirect
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/bits-and-blooms/bitset v1.30.0 // indirect
	github.com/blang/semver/v4 v4.0.0 // indirect
	github.com/blendle/zapdriver v1.3.1 // indirect
	github.com/cloudflare/circl v1.6.5 // indirect
	github.com/consensys/gnark v0.15.0 // indirect
	github.com/consensys/gnark-crypto v0.22.0 // indirect
	github.com/cosmos/go-bip39 v1.0.0 // indirect
	github.com/crate-crypto/go-eth-kzg v1.5.0 // indirect
	github.com/davecgh/go-spew v1.1.2-0.20180830191138-d8f796af33cc // indirect
	github.com/davidlazar/go-crypto v0.0.0-20200604182044-b73af7476f6c // indirect
	github.com/deckarep/golang-set v1.8.0 // indirect
	github.com/deckarep/golang-set/v2 v2.9.0 // indirect
	github.com/decred/dcrd/crypto/blake256 v1.1.0 // indirect
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/ebitengine/purego v0.11.3 // indirect
	github.com/emersion/go-ical v0.0.0-20261112170022-46c5b53a1723 // indirect
	github.com/emersion/go-message v0.18.2 // indirect
	github.com/emersion/go-sasl v0.0.0-20241020182733-b788ff22d5a6 // indirect
	github.com/emersion/go-webdav v0.8.0 // indirect
	github.com/emicklei/dot v1.11.0 // indirect
	github.com/ethereum/c-kzg-4844/v2 v2.1.8 // indirect
	github.com/fatih/color v1.19.0 // indirect
	github.com/ferranbt/fastssz v1.0.0 // indirect
	github.com/filecoin-project/go-clock v0.1.0 // indirect
	github.com/flynn/noise v1.1.0 // indirect
	github.com/fsnotify/fsnotify v1.10.1 // indirect
	github.com/fxamacker/cbor/v2 v2.10.0 // indirect
	github.com/gagliardetto/binary v0.8.0 // indirect
	github.com/gagliardetto/treeout v0.1.4 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/go-ole/go-ole v1.3.0 // indirect
	github.com/goccy/go-json v0.12.0 // indirect
	github.com/gofrs/flock v0.13.2 // indirect
	github.com/golang/snappy v1.0.1-0.20260716114414-9ae09f520e93 // indirect
	github.com/google/btree v1.1.3 // indirect
	github.com/google/go-sev-guest v0.15.1-0.20261120002523-d591100d9985 // indirect
	github.com/google/go-tdx-guest v0.3.2-0.20261123220626-a4ee4f4ee52a // indirect
	github.com/google/go-tpm v0.9.8 // indirect
	github.com/google/logger v1.1.2 // indirect
	github.com/gtank/merlin v0.1.1 // indirect
	github.com/gtank/ristretto255 v0.2.0 // indirect
	github.com/hashicorp/golang-lru/v2 v2.0.7 // indirect
	github.com/huin/goupnp v1.3.1 // indirect
	github.com/ipfs/go-cid v0.6.2 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.4 // indirect
	github.com/jackpal/go-nat-pmp v1.1.0 // indirect
	github.com/jbenet/go-temp-err-catcher v0.1.0 // indirect
	github.com/jmespath/go-jmespath v0.4.0 // indirect
	github.com/jonboulle/clockwork v0.5.0 // indirect
	github.com/klauspost/cpuid/v2 v2.4.2 // indirect
	github.com/klauspost/crc32 v1.3.0 // indirect
	github.com/koron/go-ssdp v0.9.2 // indirect
	github.com/kr/fs v0.1.0 // indirect
	github.com/kylelemons/godebug v1.1.0 // indirect
	github.com/letsencrypt/challtestsrv v1.5.0 // indirect
	github.com/libp2p/go-buffer-pool v0.1.0 // indirect
	github.com/libp2p/go-flow-metrics v0.3.0 // indirect
	github.com/libp2p/go-libp2p-asn-util v0.4.1 // indirect
	github.com/libp2p/go-libp2p-pubsub v0.19.0 // indirect
	github.com/libp2p/go-msgio v0.3.0 // indirect
	github.com/libp2p/go-netroute v0.4.0 // indirect
	github.com/libp2p/go-reuseport v0.4.0 // indirect
	github.com/libp2p/go-yamux/v5 v5.1.0 // indirect
	github.com/logrusorgru/aurora v2.0.3+incompatible // indirect
	github.com/mattn/go-colorable v0.1.16 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/mimoo/StrobeGo v0.0.0-20220103164710-9a04d6ca976b // indirect
	github.com/minio/crc64nvme v1.1.1 // indirect
	github.com/minio/md5-simd v1.1.2 // indirect
	github.com/minio/sha256-simd v1.0.1 // indirect
	github.com/mitchellh/go-testing-interface v1.14.1 // indirect
	github.com/mitchellh/mapstructure v1.5.0 // indirect
	github.com/mjl-/adns v0.0.0-20260809141028-22f885debe71 // indirect
	github.com/mjl-/flate v0.0.0-20250221133712-6372d09eb978 // indirect
	github.com/mostynb/zstdpool-freelist v0.0.0-20201229113212-927304c0c3b1 // indirect
	github.com/multiformats/go-base32 v0.1.0 // indirect
	github.com/multiformats/go-base36 v0.2.0 // indirect
	github.com/multiformats/go-multiaddr-dns v0.6.0 // indirect
	github.com/multiformats/go-multiaddr-fmt v0.1.0 // indirect
	github.com/multiformats/go-multibase v0.3.0 // indirect
	github.com/multiformats/go-multicodec v0.10.0 // indirect
	github.com/multiformats/go-multihash v0.3.0 // indirect
	github.com/multiformats/go-multistream v0.6.1 // indirect
	github.com/multiformats/go-varint v0.1.0 // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/pandatix/go-abnf v0.5.5 // indirect
	github.com/pbnjay/memory v0.0.0-20210728143218-7b4eea64cf58 // indirect
	github.com/philhofer/fwd v1.2.1 // indirect
	github.com/pierrec/xxHash v0.1.5 // indirect
	github.com/pion/datachannel v1.6.4 // indirect
	github.com/pion/dtls/v3 v3.1.16 // indirect
	github.com/pion/interceptor v0.1.51 // indirect
	github.com/pion/mdns/v2 v2.2.2 // indirect
	github.com/pion/randutil v0.1.0 // indirect
	github.com/pion/rtcp v1.2.20 // indirect
	github.com/pion/rtp v1.10.6 // indirect
	github.com/pion/sctp v1.12.2 // indirect
	github.com/pion/sdp/v3 v3.0.20 // indirect
	github.com/pion/srtp/v3 v3.1.3 // indirect
	github.com/pion/stun/v4 v4.0.1 // indirect
	github.com/pion/turn/v5 v5.1.4 // indirect
	github.com/pires/go-proxyproto v0.16.0 // indirect
	github.com/pkg/errors v0.9.1 // indirect
	github.com/pkg/sftp v1.13.13 // indirect
	github.com/prometheus/procfs v0.23.0 // indirect
	github.com/quic-go/qpack v0.6.0 // indirect
	github.com/refraction-networking/utls v1.8.2 // indirect
	github.com/rivo/uniseg v0.4.7 // indirect
	github.com/ronanh/intcomp v1.1.1 // indirect
	github.com/rs/cors v1.11.1 // indirect
	github.com/rs/xid v1.6.0 // indirect
	github.com/rs/zerolog v1.35.1 // indirect
	github.com/russellhaering/goxmldsig v1.6.1 // indirect
	github.com/segmentio/asm v1.2.1 // indirect
	github.com/segmentio/encoding v0.5.4 // indirect
	github.com/shirou/gopsutil v3.21.11+incompatible // indirect
	github.com/spaolacci/murmur3 v1.1.0 // indirect
	github.com/streamingfast/logging v1.2.2 // indirect
	github.com/stretchr/objx v0.8.0 // indirect
	github.com/stretchr/testify v1.12.1 // indirect
	github.com/supranational/blst v0.3.17 // indirect
	github.com/syndtr/goleveldb v1.0.1-0.20210819022825-2ae1ddf74ef7 // indirect
	github.com/teambition/rrule-go v1.8.2 // indirect
	github.com/tetratelabs/wazero v1.12.0 // indirect
	github.com/theodorsm/covert-dtls v1.5.1 // indirect
	github.com/tinylib/msgp v1.6.5 // indirect
	github.com/tklauser/go-sysconf v0.4.0 // indirect
	github.com/tklauser/numcpus v0.12.0 // indirect
	github.com/urnetwork/goidenticons v0.0.0 // indirect
	github.com/veraison/go-cose v1.3.0 // indirect
	github.com/wlynxg/anet v0.0.5 // indirect
	github.com/x448/float16 v0.8.4 // indirect
	github.com/yosida95/uritemplate/v3 v3.0.2 // indirect
	github.com/yusufpapurcu/wmi v1.2.4 // indirect
	github.com/zeebo/xxh3 v1.1.0 // indirect
	go.mongodb.org/mongo-driver v1.17.10 // indirect
	go.mongodb.org/mongo-driver/v2 v2.10.1 // indirect
	go.opentelemetry.io/auto/sdk v1.2.2 // indirect
	go.opentelemetry.io/otel v1.47.0 // indirect
	go.opentelemetry.io/otel/log v1.47.0 // indirect
	go.opentelemetry.io/otel/metric v1.47.0 // indirect
	go.opentelemetry.io/otel/trace v1.47.0 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	go.uber.org/multierr v1.11.0 // indirect
	go.uber.org/zap v1.28.0 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	go4.org/netipx v0.0.0-20260823151212-3075585bcbeb // indirect
	golang.org/x/exp v0.0.0-20261201173642-769317750722 // indirect
	golang.org/x/image v0.48.0 // indirect
	golang.org/x/telemetry v0.0.0-20261116191925-e77a43154acb // indirect
	golang.org/x/term v0.48.0 // indirect
	golang.org/x/time v0.16.0 // indirect
	gopkg.in/ini.v1 v1.68.0 // indirect
	gopkg.in/natefinch/npipe.v2 v2.0.0-20160621034901-c1b8fa8bdcce // indirect
	gopkg.in/yaml.v2 v2.4.0 // indirect
	lukechampine.com/blake3 v1.5.3 // indirect
	src.agwa.name/tlshacks v0.0.4 // indirect
)

// Use the same sibling sources in local builds and frozen PERF arms.
// Replacements in imported modules are not inherited by Go.
replace github.com/urnetwork/connect => ../connect

replace github.com/urnetwork/operator-core => ../operator-core

replace github.com/urnetwork/operator-core/coretest => ../operator-core/coretest

replace github.com/pion/sctp => ../connect/sctp

// go-yamux v5.1.0 with a refused memory reservation failing only its stream
// (connect/yamux/URNETWORK.md). A dependency's replacements are ignored, so
// select connect's copy here too, or the gossip node builds with v5.1.0.
replace github.com/libp2p/go-yamux/v5 => ../connect/yamux

replace github.com/urnetwork/proxy => ../proxy

replace github.com/urnetwork/sdk => ../sdk

replace github.com/urnetwork/sidecar => ../sidecar

replace github.com/urnetwork/sidecar/smtpproof => ../sidecar/smtpproof

// sidecar's go-smtp fork and mox subset, which a dependency's replaces cannot carry here
// (sidecar/third_party/*/URNETWORK.md).
replace github.com/emersion/go-smtp => ../sidecar/third_party/go-smtp

replace github.com/mjl-/mox => ../sidecar/third_party/mox

// The attestation verifiers' trimmed copies of Google's go-tdx-guest and go-sev-guest, which sidecar's root
// requires, repeated as the two above are (sidecar/third_party/*/URNETWORK.md).
replace github.com/google/go-tdx-guest => ../sidecar/third_party/go-tdx-guest

replace github.com/google/go-sev-guest => ../sidecar/third_party/go-sev-guest

replace github.com/google/logger => ../sidecar/third_party/logger

// sidecar's vendored copy of rrule-go v1.8.2, which its root expands calendars' recurrences with, repeated as the
// forks above are (sidecar/third_party/rrule-go/URNETWORK.md, QD-1469).
replace github.com/teambition/rrule-go => ../sidecar/third_party/rrule-go

replace github.com/urnetwork/glog => ../glog

// URnetwork's quic-go, its own module (../quic-go/URNETWORK.md).
// Go ignores a dependency's replacements, so each main module that builds
// connect selects the sibling checkout, as it does glog.
replace github.com/urnetwork/quic-go => ../quic-go

replace github.com/urnetwork/goidenticons => ../goidenticons

replace github.com/urnetwork/userwireguard => ../userwireguard

// sidecarctl reads services.yml through warp's own loader (CONTRACTS.md C-23, QD-750).
replace github.com/urnetwork/warp => ../warp

replace github.com/urfoundation/sn => ../sn

// Dependency replacements are not inherited from SN; share its corrected
// native RPC transport and tracked upstream provenance in server binaries.
replace github.com/centrifuge/go-substrate-rpc-client/v4 => ../sn/third_party/go-substrate-rpc-client

// Share the fork's source with local builds and frozen PERF arms. The source
// lock (local/source-graph/lock.yml) pins this sibling's full revision; the
// release builder converts it to an immutable pin.
replace gvisor.dev/gvisor => ../gvisor

// The slow write timer arms a new timer per write instead of resetting the last
// one while it is still in the runtime's timer heap (third_party/pgx/URNETWORK.md).
replace github.com/jackc/pgx/v5 => ./third_party/pgx

// The pool can skip its per-checkout socket check for a connection put back
// within a window, SkipConnCheckWithin, which the pools with command retries
// set (third_party/go-redis/URNETWORK.md; LBALTOPT2 R19).
replace github.com/redis/go-redis/v9 => ./third_party/go-redis

// UConn.Write releases its interlock with Close after its compare-and-swap
// loop, so a write allocates no defer record (third_party/utls/URNETWORK.md;
// CPUOPT7 P3).
replace github.com/refraction-networking/utls => ./third_party/utls

// gnark's go.mod names this tool, and nothing here builds it. Its module cannot be
// fetched, from the proxy or its origin, so go list -m all could not load the complete
// graph. A dependency's exclude does not reach this module, so each main module that
// reaches gnark repeats this one.
exclude github.com/consensys/gnark-solidity-checker v0.2.0
