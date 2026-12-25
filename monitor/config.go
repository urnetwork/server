// Configuration assembly from the standard WARP_HOME resolvers: the monitor
// inventory from vault/<env>/monitor.yml, pg credentials from
// vault/<env>/pg.yml, and (lan mode) host routes from
// config/<env>/settings.yml. Shared facts are read from their source of
// truth, never duplicated in monitor.yml.
package monitor

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/dnshost"
	"github.com/urnetwork/server/model"
	"gopkg.in/yaml.v3"
)

// monitorYaml mirrors vault/<env>/monitor.yml.
type monitorYaml struct {
	Ssh struct {
		User          string   `yaml:"user"`
		DevUser       string   `yaml:"dev_user"`
		IdentityFiles []string `yaml:"identity_files"`
		KeyPaths      []string `yaml:"key_paths"`
	} `yaml:"ssh"`
	AddressMode string            `yaml:"address_mode"`
	Routers     []RouterSettings  `yaml:"routers"`
	PublicUdp   PublicUdpSettings `yaml:"public_udp"`
	// lbalt_status: the lb status enrollment (SIGNALS.md §16.10). The raw node
	// keeps an absent block (off) apart from a present one that fails its
	// strict decode (invalid).
	LbAltStatus yaml.Node `yaml:"lbalt_status"`
	// observer_overlay: the operator's observer route contract (SIGNALS.md §1.7)
	ObserverOverlay ObserverOverlaySettings `yaml:"observer_overlay"`
	// dns_canary: §12.6's dns canary at this monitor (SIGNALS.md §34.1)
	DnsCanary *dnsCanaryYaml `yaml:"dns_canary"`
	// file_clusters: §19.6's file clusters and §11.13's write budget at this monitor (SIGNALS.md §30.1-§30.5)
	FileClusters *fileClustersMonitorYaml `yaml:"file_clusters"`
	// sidecar_dump: D-OPS-18's nightly dump of the sidecar tables (SIGNALS.md §30.6)
	SidecarDump *sidecarDumpMonitorYaml `yaml:"sidecar_dump"`
	// sidecar_services: the sidecar services whose §19.8 SLOs and failures this monitor reads (SIGNALS.md §31)
	SidecarServices *sidecarServicesMonitorYaml `yaml:"sidecar_services"`
	// lb_split_probe: the lb interfaces running §13.4's SNI split, which this monitor probes (SIGNALS.md §32.1)
	LbSplitProbe *lbSplitProbeYaml `yaml:"lb_split_probe"`
	// compute: DESIGN-COMPUTE §14.7's signal families this monitor reads (SIGNALS.md §33)
	Compute *computeMonitorYaml `yaml:"compute"`
	Hosts   []struct {
		Name               string    `yaml:"name"`
		LANIp              string    `yaml:"lan_ip"`
		OverlayIp          string    `yaml:"overlay_ip"`
		Roles              []string  `yaml:"roles"`
		Disabled           bool      `yaml:"disabled"`
		PgBouncerInstances yaml.Node `yaml:"pgbouncer_instances"`
		SSHUser            string    `yaml:"ssh_user"`
		SSHIdentityFiles   []string  `yaml:"ssh_identity_files"`
		Redis              *struct {
			EntryPort        int   `yaml:"entry_port"`
			NodePorts        []int `yaml:"node_ports"`
			ExpectedReplicas int   `yaml:"expected_replicas"`
		} `yaml:"redis"`
		Proxy *struct {
			PublicHostname   string   `yaml:"public_hostname"`
			PublicInterface  string   `yaml:"public_interface"`
			RoutingTable     int      `yaml:"routing_table"`
			LoadBalancerUnit string   `yaml:"load_balancer_unit"`
			AddressFamilies  []string `yaml:"address_families"`
		} `yaml:"proxy"`
		Subtensor *struct {
			LauncherUnit               string `yaml:"launcher_unit"`
			PublicRPCURL               string `yaml:"public_rpc_url"`
			ExpectedChain              string `yaml:"expected_chain"`
			ExpectedGenesisHash        string `yaml:"expected_genesis_hash"`
			ExpectedSpecName           string `yaml:"expected_spec_name"`
			ExpectedSpecVersion        int64  `yaml:"expected_spec_version"`
			ExpectedTransactionVersion int64  `yaml:"expected_transaction_version"`
			ExpectedEVMChainID         string `yaml:"expected_evm_chain_id"`
			WarpMaxLag                 int64  `yaml:"warp_max_lag"`
			Nodes                      []struct {
				Name             string `yaml:"name"`
				SyncMode         string `yaml:"sync_mode"`
				RPCPort          int    `yaml:"rpc_port"`
				GatewayPort      int    `yaml:"gateway_port"`
				ContainerName    string `yaml:"container_name"`
				ExpectedImage    string `yaml:"expected_image"`
				ExpectedDataPath string `yaml:"expected_data_path"`
			} `yaml:"nodes"`
		} `yaml:"subtensor"`
		Backup *struct {
			PGSource    string `yaml:"pg_source"`
			PGPort      int    `yaml:"pg_port"`
			RedisSource string `yaml:"redis_source"`
			RedisPort   int    `yaml:"redis_port"`
		} `yaml:"backup"`
	} `yaml:"hosts"`
	Pg struct {
		Port          int `yaml:"port"`
		PgbouncerPort int `yaml:"pgbouncer_port"`
	} `yaml:"pg"`
	SourceAttribution struct {
		IPv4URL      string `yaml:"ipv4_url"`
		IPv6URL      string `yaml:"ipv6_url"`
		ExpectedIPv4 string `yaml:"expected_ipv4"`
		ExpectedIPv6 string `yaml:"expected_ipv6"`
	} `yaml:"source_attribution"`
	// Keep the raw node so an omitted block remains distinguishable from an
	// explicitly present null or malformed block. SIGNALS.md §18.3 requires
	// the former to noop and the latter to fail closed as invalid desired state.
	DNSAliases yaml.Node `yaml:"dns_aliases"`
	// Present malformed §22.1--§22.5 enrollment remains an explicit gap too.
	SubnetCorrectness yaml.Node `yaml:"subnet_correctness"`
	// Present malformed artifact expectations remain an explicit coverage gap.
	SubnetArtifacts yaml.Node `yaml:"subnet_artifacts"`
	// Optional subnet family enrollment; a malformed block stays unknown.
	SubnetReplay yaml.Node `yaml:"subnet_replay"`
	// Outbound notification. An empty webhook disables the Slack notifier.
	// bringyourctl reads the same key for Grafana's default contact point
	// (grafana.AlertRoutingSettingsFromMonitorVault). The pager's webhook is
	// the pager service's event endpoint (alert_pager.go).
	Alerts struct {
		SlackWebhookUrl string `yaml:"slack_webhook_url"`
		PagerWebhookUrl string `yaml:"pager_webhook_url"`
	} `yaml:"alerts"`
}

type dnsAliasesYaml struct {
	ManagedDomains []string `yaml:"managed_domains"`
	ExpectedA      []string `yaml:"expected_a"`
	ExpectedAAAA   []string `yaml:"expected_aaaa"`
}

// servicesYaml is the narrow active-LB view needed by edge-ipv6. The first
// versions entry is the active warpctl configuration; older entries are
// intentionally ignored because they retain historical interface identities.
type servicesYaml struct {
	Domain        string            `yaml:"domain"`
	Domains       map[string]string `yaml:"domains"`
	ExposeAliases []string          `yaml:"expose_aliases"`
	// the lb's hidden route prefixes, whose first is the path of Route53's lb
	// status check (warpctl dnsStatusPath). Private: never rendered.
	LbHiddenPrefixes []string `yaml:"lb_hidden_prefixes"`
	// the operator status tokens of the lb's hidden `/by/` routes, whose first
	// senders use (warpctl GetLbStatusToken). Private: never rendered.
	LbStatusTokens []string              `yaml:"lb_status_tokens"`
	Versions       []servicesVersionYaml `yaml:"versions"`
}

type servicesVersionYaml struct {
	RoutingTables any                            `yaml:"routing_tables"`
	LB            servicesLBYaml                 `yaml:"lb"`
	HostServices  map[string][]string            `yaml:"host_services"`
	Services      map[string]servicesServiceYaml `yaml:"services"`
}

type servicesServiceYaml struct {
	Blocks        []map[string]int `yaml:"blocks"`
	ExposeAliases []string         `yaml:"expose_aliases"`
	Hosts         []string         `yaml:"hosts"`
	// per-host settings (warp services.HostOverride); the monitor reads only
	// the lb interface a host-pinned service sits beside on an edge
	// (proxy/UNIFYPROXY.md)
	HostOverrides map[string]servicesHostOverrideYaml `yaml:"host_overrides"`
}

type servicesHostOverrideYaml struct {
	Interface string `yaml:"interface"`
}

// The lb interface the service's host override places it beside on the host,
// or "" when the host has none for the service.
func (self servicesServiceYaml) hostInterface(host string) string {
	host = strings.TrimSpace(host)
	for configuredHost, hostOverride := range self.HostOverrides {
		if strings.TrimSpace(configuredHost) == host {
			return strings.TrimSpace(hostOverride.Interface)
		}
	}
	return ""
}

type servicesLBYaml struct {
	Interfaces map[string]map[string]servicesLBInterfaceYaml `yaml:"interfaces"`
	// §13.4's split of the version (W1): only its roots are read
	TlsSplit *struct {
		Roots []string `yaml:"roots"`
	} `yaml:"tls_split"`
}

type servicesLBInterfaceYaml struct {
	IPv4          string      `yaml:"ipv4"`
	IPv6          string      `yaml:"ipv6"`
	Transparent   bool        `yaml:"transparent"`
	ExternalPorts map[int]int `yaml:"external_ports"`
}

type grafanaVaultYaml struct {
	Grafana struct {
		AdminPassword string `yaml:"admin_password"`
	} `yaml:"grafana"`
}

type googleAppVaultYaml struct {
	Webhook struct {
		PackageName string `yaml:"package_name"`
	} `yaml:"webhook"`
}

type googlePlayReportingVault struct {
	ClientEmail  string `yaml:"client_email"`
	PrivateKey   string `yaml:"private_key"`
	PrivateKeyID string `yaml:"private_key_id"`
	TokenURL     string `yaml:"token_uri"`
}

type appleAppVaultYaml struct {
	AppStoreNotifications struct {
		AppAppleID int64 `yaml:"app_apple_id"`
	} `yaml:"app_store_notifications"`
}

type appleReportingVault struct {
	IssuerID   string `yaml:"issuer_id"`
	KeyID      string `yaml:"key_id"`
	PrivateKey string `yaml:"private_key"`
}

type credentialFieldSpec struct {
	name    string
	path    []string
	present func(any) bool
}

type credentialRequirementSpec struct {
	key      string
	resource string
	purpose  string
	required bool
	fields   []credentialFieldSpec
	// parse reads a resource that is not YAML or JSON; nil uses ParseE.
	parse func([]byte) (map[string]any, error)
}

// LoadSignalSettings loads production settings from the standard WARP_HOME
// config/vault resolvers. Keeping this here makes cli/monitor a thin wrapper.
func LoadSignalSettings() (SignalSettings, error) {
	settings, err := loadSignalSettingsSnapshot()
	if err != nil {
		return SignalSettings{}, err
	}
	settings.SettingsGenerationCheck = NewSettingsGenerationCheck(loadSignalSettingsSnapshot)
	return settings, nil
}

// loadSignalSettingsSnapshot deliberately omits the generation checker so a
// checker can reload current effective settings without recursively wrapping
// another checker. The returned values are otherwise identical to
// LoadSignalSettings.
func loadSignalSettingsSnapshot() (SignalSettings, error) {
	env, err := server.Env()
	if err != nil {
		return SignalSettings{}, err
	}
	monitorResource, err := server.Vault.SimpleResource("monitor.yml")
	if err != nil {
		return SignalSettings{}, fmt.Errorf("monitor.yml: %w", err)
	}
	monitorData, err := monitorResource.BytesE()
	if err != nil {
		return SignalSettings{}, fmt.Errorf("monitor.yml: %w", err)
	}
	y, err := decodeMonitorYaml(monitorData)
	if err != nil {
		return SignalSettings{}, err
	}

	// Core credentials are deliberately fail-soft at assembly time. The
	// credentials signal must be able to report a missing or malformed pg.yml
	// or grafana.yml instead of the settings loader exiting before any
	// structured alert can be written. Dependent probes still fail visibly
	// with empty settings, so this never turns an unknown backend into green.
	pgKeys := map[string]any{}
	if pgResource, resourceErr := server.Vault.SimpleResource("pg.yml"); resourceErr == nil {
		if parsed, parseErr := pgResource.ParseE(); parseErr == nil {
			pgKeys = parsed
		}
	}

	var grafanaVault grafanaVaultYaml
	if grafanaResource, resourceErr := server.Vault.SimpleResource("grafana.yml"); resourceErr == nil {
		_ = grafanaResource.UnmarshalYamlE(&grafanaVault)
	}

	servicesResource, err := server.Vault.SimpleResource("services.yml")
	if err != nil {
		return SignalSettings{}, fmt.Errorf("services.yml: %w", err)
	}
	var services servicesYaml
	if err := servicesResource.UnmarshalYamlE(&services); err != nil {
		return SignalSettings{}, err
	}
	edgeIPv6ByHost, err := activeEdgeIPv6FromServices(services)
	if err != nil {
		return SignalSettings{}, err
	}
	publicLBByHost, err := activePublicLBFromServices(services)
	if err != nil {
		return SignalSettings{}, err
	}
	proxyByHost, proxyServiceConfigured, err := activeProxyPathsFromServices(env, services)
	if err != nil {
		return SignalSettings{}, err
	}
	logServices, err := activeLogServicesFromServices(services)
	if err != nil {
		return SignalSettings{}, err
	}
	logServiceBlocks, err := activeLogServiceBlocksFromServices(services)
	if err != nil {
		return SignalSettings{}, err
	}
	logServiceHosts, err := activeLogServiceHostsFromServices(services)
	if err != nil {
		return SignalSettings{}, err
	}
	grafanaHosts, err := activeServiceHostsFromServices(services, "grafana")
	if err != nil {
		return SignalSettings{}, err
	}

	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	stConfiguration := loadSTConfigurationObservation(env)
	queryDomain, queryUsername, queryPassword := loadMimirQuerySettings(env, services)
	settings := SignalSettings{
		Routers:                   cloneRouterSettings(y.Routers),
		PublicUdp:                 clonePublicUdpSettings(y.PublicUdp),
		LbAltStatus:               lbAltStatusSettingsFromNode(y.LbAltStatus, services.LbHiddenPrefixes, services.LbStatusTokens),
		ObserverOverlay:           cloneObserverOverlaySettings(y.ObserverOverlay),
		Environment:               env,
		PublicDomain:              strings.TrimSpace(services.Domain),
		WebsiteDomain:             activeWebsiteDomainFromServices(services),
		ManagerHostname:           activeManagerHostnameFromServices(services),
		LogServices:               logServices,
		LogServiceBlocks:          logServiceBlocks,
		LogServiceHosts:           logServiceHosts,
		ProxyPathExpectedHosts:    len(proxyByHost),
		VerificationEnabled:       stConfiguration.configuredEnabled,
		STConfigStatus:            stConfiguration.status,
		STDeploymentKey:           stConfiguration.deploymentKey,
		SubnetCorrectness:         subnetCorrectnessSettingsWithEvidenceSecret(subnetCorrectnessSettingsFromNode(y.SubnetCorrectness, loadSubnetDeploymentIdentity), loadSubnetEvidenceSecret),
		SubnetArtifacts:           subnetArtifactSettingsFromNode(y.SubnetArtifacts),
		SubnetReplay:              subnetReplaySettingsWithEvidenceSecret(subnetReplaySettingsFromNode(y.SubnetReplay), loadSubnetEvidenceSecret),
		SubnetDeployment:          loadSubnetReplayPin(),
		ContractDegradationConfig: loadContractDegradationConfig(),
		SSHUser:                   y.Ssh.User,
		SSHDevUser:                y.Ssh.DevUser,
		SSHKeyPaths:               append(append([]string(nil), y.Ssh.IdentityFiles...), y.Ssh.KeyPaths...),
		AddressMode:               AddressMode(y.AddressMode),
		StateDir:                  filepath.Join(home, ".urnetwork-monitor", env),
		SSHConnectTimeout:         10 * time.Second,
		CommandTimeout:            60 * time.Second,
		PostgreSQL: PostgreSQLSettings{
			Port:          y.Pg.Port,
			PgBouncerPort: y.Pg.PgbouncerPort,
			User:          yamlString(pgKeys["user"]),
			Password:      yamlString(pgKeys["password"]),
			Database:      yamlString(pgKeys["db"]),
		},
		Grafana: GrafanaSettings{
			AdminPassword: grafanaVault.Grafana.AdminPassword,
			QueryDomain:   queryDomain,
			QueryUsername: queryUsername,
			QueryPassword: queryPassword,
		},
		SourceAttribution: SourceAttributionSettings{
			IPv4URL:      y.SourceAttribution.IPv4URL,
			IPv6URL:      y.SourceAttribution.IPv6URL,
			ExpectedIPv4: y.SourceAttribution.ExpectedIPv4,
			ExpectedIPv6: y.SourceAttribution.ExpectedIPv6,
		},
		DNSAliases:      dnsAliasSettingsFromMonitorYaml(y),
		MimirPublishers: loadMimirPublisherSettings(server.WarpHome(), env),
		GooglePlay:      loadGooglePlayReportingSettings(),
		AppleReporting:  loadAppleReportingSettings(),
		Credentials:     loadCredentialRequirements(env, stConfiguration.status.requiresSTCredentials(), logServices),
		AlertNotifications: AlertNotificationSettings{
			SlackWebhookUrl: strings.TrimSpace(y.Alerts.SlackWebhookUrl),
			PagerWebhookUrl: strings.TrimSpace(y.Alerts.PagerWebhookUrl),
		},
		DnsCanary:      loadDnsCanarySettings(y.DnsCanary),
		SidecarStorage: loadSidecarStorageSettings(y.FileClusters, y.SidecarDump, loadMonitorFileClusters),
		SidecarSlo:     loadSidecarSloSettings(y.SidecarServices),
		LbSplitProbe:   loadLbSplitProbeSettings(y.LbSplitProbe, servicesResource, services),
		Compute:        loadComputeMonitorSettings(y.Compute),
	}
	settings = settings.withDefaults()
	routes := lanRoutes()
	for _, configured := range y.Hosts {
		lanAddress := strings.TrimSpace(configured.LANIp)
		if lanAddress == "" && !configured.Disabled {
			lanAddress = routes[configured.Name]
		}
		// Invalid or absent census authority stays local to the pool probe.
		pgbouncerInstances := 0
		if node := configured.PgBouncerInstances; node.Kind == yaml.ScalarNode && node.Tag == "!!int" {
			if count, err := strconv.Atoi(node.Value); err == nil && 0 < count {
				pgbouncerInstances = count
			}
		}
		h := HostSettings{
			PgBouncerInstances: pgbouncerInstances,
			Name:               configured.Name,
			LANAddress:         lanAddress,
			OverlayAddress:     configured.OverlayIp,
			Roles:              append([]string(nil), configured.Roles...),
			SSHUser:            strings.TrimSpace(configured.SSHUser),
			SSHKeyPaths:        monitorSSHKeyPaths(configured.SSHIdentityFiles),
			EdgeIPv6:           cloneEdgeIPv6Settings(edgeIPv6ByHost[configured.Name]),
			PublicLB:           clonePublicLBSettings(publicLBByHost[configured.Name]),
			Proxy:              cloneProxyHostSettings(proxyByHost[configured.Name]),
		}
		if configured.Disabled {
			if configured.Proxy != nil && configured.Proxy.PublicHostname != "" {
				h.scopeEndpoints = append(h.scopeEndpoints, configured.Proxy.PublicHostname)
			}
			settings.disabledHosts = append(settings.disabledHosts, h)
			continue
		}
		if grafanaHosts[configured.Name] {
			h.Roles = appendRole(h.Roles, "grafana")
		}
		if configured.Redis != nil {
			h.RedisEntryPort = configured.Redis.EntryPort
			h.RedisExpectedReplicas = configured.Redis.ExpectedReplicas
			if len(configured.Redis.NodePorts) == 2 {
				for port := configured.Redis.NodePorts[0]; port <= configured.Redis.NodePorts[1]; port++ {
					h.RedisNodePorts = append(h.RedisNodePorts, port)
				}
			} else {
				h.RedisNodePorts = append([]int(nil), configured.Redis.NodePorts...)
			}
		}
		var legacyProxy *ProxyHostSettings
		if configured.Proxy != nil {
			legacyProxy = &ProxyHostSettings{
				PublicHostname:   configured.Proxy.PublicHostname,
				PublicInterface:  configured.Proxy.PublicInterface,
				RoutingTable:     configured.Proxy.RoutingTable,
				LoadBalancerUnit: configured.Proxy.LoadBalancerUnit,
				AddressFamilies:  append([]string(nil), configured.Proxy.AddressFamilies...),
			}
		}
		// Legacy monitor.yml identity is valid only when services.yml has no
		// proxy service at all. A present service owns desired state even when it
		// currently places zero hosts, so stale duplicate config cannot resurrect
		// a disabled placement.
		h.Proxy = selectedProxyHostSettings(h.Proxy, proxyServiceConfigured, legacyProxy)
		if configured.Subtensor != nil {
			h.Subtensor = &SubtensorHostSettings{
				LauncherUnit:               strings.TrimSpace(configured.Subtensor.LauncherUnit),
				PublicRPCURL:               configured.Subtensor.PublicRPCURL,
				ExpectedChain:              configured.Subtensor.ExpectedChain,
				ExpectedGenesisHash:        configured.Subtensor.ExpectedGenesisHash,
				ExpectedSpecName:           configured.Subtensor.ExpectedSpecName,
				ExpectedSpecVersion:        configured.Subtensor.ExpectedSpecVersion,
				ExpectedTransactionVersion: configured.Subtensor.ExpectedTransactionVersion,
				ExpectedEVMChainID:         configured.Subtensor.ExpectedEVMChainID,
				WarpMaxLag:                 configured.Subtensor.WarpMaxLag,
			}
			for _, node := range configured.Subtensor.Nodes {
				h.Subtensor.Nodes = append(h.Subtensor.Nodes, SubtensorNodeSettings{
					Name: node.Name, SyncMode: node.SyncMode,
					RPCPort: node.RPCPort, GatewayPort: node.GatewayPort,
					ContainerName: node.ContainerName, ExpectedImage: node.ExpectedImage,
					ExpectedDataPath: node.ExpectedDataPath,
				})
			}
		}
		if configured.Backup != nil {
			h.Backup = &BackupHostSettings{
				PGSource:    strings.TrimSpace(configured.Backup.PGSource),
				PGPort:      configured.Backup.PGPort,
				RedisSource: strings.TrimSpace(configured.Backup.RedisSource),
				RedisPort:   configured.Backup.RedisPort,
			}
		}
		settings.Hosts = append(settings.Hosts, h)
	}
	if len(settings.Routers) != 0 {
		generation, err := routerDesiredInputGeneration(servicesResource)
		if err != nil {
			return SignalSettings{}, err
		}
		settings.routerDesiredGeneration = generation
	}
	if err := settings.validate(); err != nil {
		return SignalSettings{}, err
	}
	return settings, nil
}

// decodeMonitorYaml is the non-strict decode of vault monitor.yml. Its errors
// name only line numbers: YAML errors can quote document values, and the
// document holds the Slack webhook credential.
func decodeMonitorYaml(data []byte) (monitorYaml, error) {
	var y monitorYaml
	if err := yaml.Unmarshal(data, &y); err != nil {
		lines := regexp.MustCompile(`line \d+`).FindAllString(err.Error(), 8)
		if len(lines) == 0 {
			return monitorYaml{}, errors.New("monitor.yml: invalid YAML")
		}
		return monitorYaml{}, fmt.Errorf("monitor.yml: invalid YAML (%s)", strings.Join(lines, ", "))
	}
	return y, nil
}

// The existing narrow LB projection omits router intent. Compare complete
// desired resource values only in memory; never render these fingerprints.
func routerDesiredInputGeneration(servicesResource *server.SimpleResource) ([32]byte, error) {
	inputs := map[string]any{}
	if err := servicesResource.UnmarshalYamlE(&inputs); err != nil {
		return [32]byte{}, errors.New("router desired services resource unavailable")
	}
	var settingsInput any
	if resource, err := server.Config.SimpleResource("settings.yml"); err == nil {
		if err := resource.UnmarshalYamlE(&settingsInput); err != nil {
			return [32]byte{}, errors.New("router desired settings resource unavailable")
		}
	} else if !errors.Is(err, server.ErrResourceNotFound) {
		return [32]byte{}, errors.New("router desired settings resource unavailable")
	}
	encoded, err := yaml.Marshal(map[string]any{"services": inputs, "settings": settingsInput})
	if err != nil {
		return [32]byte{}, errors.New("router desired resources invalid")
	}
	return sha256.Sum256(encoded), nil
}

func dnsAliasSettingsFromMonitorYaml(y monitorYaml) DNSAliasSettings {
	if y.DNSAliases.Kind == 0 {
		return DNSAliasSettings{}
	}
	configured := dnsAliasesYaml{}
	if y.DNSAliases.Kind != yaml.MappingNode || y.DNSAliases.Decode(&configured) != nil {
		return DNSAliasSettings{Enabled: true}
	}
	return DNSAliasSettings{
		Enabled:        true,
		ManagedDomains: append([]string(nil), configured.ManagedDomains...),
		ExpectedA:      append([]string(nil), configured.ExpectedA...),
		ExpectedAAAA:   append([]string(nil), configured.ExpectedAAAA...),
	}
}

// activeProxyPathsFromServices derives SIGNALS.md §14.5's stable probe
// identity from warpctl's active topology. Dynamic container ports are still
// discovered on every run. Routing-table ownership must be reconstructed over
// all retained versions because warpctl deliberately keeps a block's original
// assignment when a new version becomes active.
func activeProxyPathsFromServices(environment string, services servicesYaml) (map[string]*ProxyHostSettings, bool, error) {
	if len(services.Versions) == 0 {
		return nil, false, fmt.Errorf("services.yml: no active version")
	}
	domain := strings.TrimSpace(services.Domain)
	if domain == "" {
		return nil, false, fmt.Errorf("services.yml: domain is required for proxy public paths")
	}
	active := services.Versions[0]
	proxy, ok := active.Services["proxy"]
	if !ok {
		return map[string]*ProxyHostSettings{}, false, nil
	}

	placed := map[string]bool{}
	for host := range active.LB.Interfaces {
		placed[host] = true
	}
	for host, enabled := range active.HostServices {
		if !containsTrimmed(enabled, "proxy") {
			delete(placed, host)
		}
	}
	if len(proxy.Hosts) > 0 {
		allowed := map[string]bool{}
		for _, host := range proxy.Hosts {
			allowed[strings.TrimSpace(host)] = true
		}
		for host := range placed {
			if !allowed[host] {
				delete(placed, host)
			}
		}
	}

	routingTables, err := assignedLBRoutingTables(services.Versions)
	if err != nil {
		return nil, true, err
	}
	byHost := map[string]*ProxyHostSettings{}
	domainSuffix := "." + domain
	for configuredHost := range placed {
		interfaces := active.LB.Interfaces[configuredHost]
		// the proxy's public interface: the one its host override places it
		// beside on an edge (proxy/UNIFYPROXY.md), whose lb unit, lb_alt or
		// nginx, keeps the interface's routing as a transparent one does;
		// else the host's single transparent interface
		interfaceName := proxy.hostInterface(configuredHost)
		if interfaceName != "" {
			if _, ok := interfaces[interfaceName]; !ok {
				return nil, true, fmt.Errorf("services.yml: proxy host %q host override interface %q is not an lb interface of the host", configuredHost, interfaceName)
			}
		} else {
			transparent := make([]string, 0, len(interfaces))
			for interfaceName, configured := range interfaces {
				if configured.Transparent {
					transparent = append(transparent, interfaceName)
				}
			}
			sort.Strings(transparent)
			if len(transparent) != 1 {
				return nil, true, fmt.Errorf("services.yml: proxy host %q has %d transparent interfaces and no host override interface, want exactly 1", configuredHost, len(transparent))
			}
			interfaceName = transparent[0]
		}
		configured := interfaces[interfaceName]
		block := configuredHost + "-" + interfaceName
		table, ok := routingTables[block]
		if !ok {
			return nil, true, fmt.Errorf("services.yml: proxy block %q has no routing-table assignment", block)
		}
		families := []string{}
		if strings.TrimSpace(configured.IPv4) != "" {
			families = append(families, "ipv4")
		}
		if strings.TrimSpace(configured.IPv6) != "" {
			families = append(families, "ipv6")
		}
		if len(families) == 0 {
			return nil, true, fmt.Errorf("services.yml: proxy block %q has no public address family", block)
		}
		host := strings.TrimSuffix(strings.TrimSpace(configuredHost), domainSuffix)
		if host == "" {
			return nil, true, fmt.Errorf("services.yml: proxy host name is empty")
		}
		byHost[host] = &ProxyHostSettings{
			PublicHostname:   strings.TrimSpace(configuredHost),
			PublicInterface:  strings.TrimSpace(interfaceName),
			RoutingTable:     table,
			LoadBalancerUnit: fmt.Sprintf("warp-%s-lb-%s.service", strings.TrimSpace(environment), strings.TrimSpace(interfaceName)),
			AddressFamilies:  families,
		}
	}
	return byHost, true, nil
}

func selectedProxyHostSettings(derived *ProxyHostSettings, serviceConfigured bool, legacy *ProxyHostSettings) *ProxyHostSettings {
	if derived != nil {
		return cloneProxyHostSettings(derived)
	}
	if serviceConfigured {
		return nil
	}
	return cloneProxyHostSettings(legacy)
}

func containsTrimmed(values []string, wanted string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) == wanted {
			return true
		}
	}
	return false
}

// assignedLBRoutingTables mirrors only warpctl's documented stable
// host/interface -> routing-table allocation. Keeping this narrow avoids
// importing a deployment binary into the reusable monitor package.
func assignedLBRoutingTables(versions []servicesVersionYaml) (map[string]int, error) {
	assignedByHost := map[string]map[int]string{}
	blockTable := map[string]int{}
	for versionIndex := len(versions) - 1; versionIndex >= 0; versionIndex-- {
		version := versions[versionIndex]
		tables, err := expandRoutingTableSpec(version.RoutingTables)
		if err != nil {
			return nil, fmt.Errorf("services.yml: version %d routing_tables: %w", versionIndex, err)
		}
		sort.Ints(tables)
		hosts := make([]string, 0, len(version.LB.Interfaces))
		for host := range version.LB.Interfaces {
			hosts = append(hosts, host)
		}
		sort.Strings(hosts)
		for _, forced := range []bool{true, false} {
			for _, host := range hosts {
				interfaces := version.LB.Interfaces[host]
				names := make([]string, 0, len(interfaces))
				for name := range interfaces {
					names = append(names, name)
				}
				sort.Strings(names)
				for _, name := range names {
					if (len(interfaces[name].ExternalPorts) > 0) != forced {
						continue
					}
					block := host + "-" + name
					assigned := assignedByHost[host]
					if assigned == nil {
						assigned = map[int]string{}
						assignedByHost[host] = assigned
					}
					table := 0
					for _, candidate := range tables {
						if assigned[candidate] == block {
							table = candidate
							break
						}
					}
					if table == 0 {
						for _, candidate := range tables {
							if _, used := assigned[candidate]; !used {
								table = candidate
								break
							}
						}
					}
					if table == 0 {
						return nil, fmt.Errorf("host %q has no free routing table for block %q", host, block)
					}
					assigned[table] = block
					blockTable[block] = table
				}
			}
		}
	}
	return blockTable, nil
}

func expandRoutingTableSpec(spec any) ([]int, error) {
	if number, ok := spec.(int); ok {
		return []int{number}, nil
	}
	text, ok := spec.(string)
	if !ok {
		return nil, fmt.Errorf("unsupported type %T", spec)
	}
	tables := []int{}
	for _, part := range strings.Split(text, ",") {
		bounds := strings.Split(strings.TrimSpace(part), "-")
		if len(bounds) < 1 || len(bounds) > 2 {
			return nil, fmt.Errorf("invalid range")
		}
		first, err := strconv.Atoi(strings.TrimSpace(bounds[0]))
		if err != nil {
			return nil, fmt.Errorf("invalid table")
		}
		last := first
		if len(bounds) == 2 {
			last, err = strconv.Atoi(strings.TrimSpace(bounds[1]))
			if err != nil || last < first {
				return nil, fmt.Errorf("invalid range")
			}
		}
		for table := first; table <= last; table++ {
			tables = append(tables, table)
		}
	}
	if len(tables) == 0 {
		return nil, fmt.Errorf("empty range")
	}
	return tables, nil
}

// loadCredentialRequirements is the proactive counterpart to SIGNALS.md
// §8.7's route-failure log classifier. Main runs every listed core and
// payment integration, so a missing resource or field is a release defect.
// Crash-report resources remain optional by contract: absence is a no-op, but
// a present partial credential is still observable.
func loadCredentialRequirements(environment string, stConfiguredEnabled bool, services []string) []CredentialRequirement {
	required := environment == "main"
	serviceEnabled := func(wanted string) bool {
		for _, service := range services {
			if service == wanted {
				return true
			}
		}
		return false
	}
	field := func(name string, path ...string) credentialFieldSpec {
		return credentialFieldSpec{name: name, path: path}
	}
	specs := []credentialRequirementSpec{
		{
			key: "database", resource: "pg.yml", purpose: "Application PostgreSQL authentication", required: required,
			fields: []credentialFieldSpec{
				field("authority", "authority"),
				field("user", "user"),
				field("password", "password"),
				field("db", "db"),
			},
		},
		{
			key: "database-maintenance", resource: "pg_maintenance.yml", purpose: "Direct PostgreSQL maintenance authentication", required: false,
			fields: []credentialFieldSpec{
				field("authority", "authority"),
				field("user", "user"),
				field("password", "password"),
				field("db", "db"),
			},
		},
		{
			key: "redis", resource: "redis.yml", purpose: "Application Redis authentication", required: required,
			// An explicitly empty password is valid for a private, deliberately
			// unauthenticated Redis deployment. Require the connection identity;
			// transport exposure/authentication policy is a separate signal.
			fields: []credentialFieldSpec{field("authority", "authority")},
		},
		{
			key: "grafana", resource: "grafana.yml", purpose: "Grafana administration, metric push, datasource, and object-storage authentication", required: required,
			fields: []credentialFieldSpec{
				field("grafana.admin_password", "grafana", "admin_password"),
				field("postgres.password", "postgres", "password"),
				field("minio.access_key", "minio", "access_key"),
				field("minio.secret_key", "minio", "secret_key"),
				field("users", "users"),
			},
		},
		{
			key: "password-auth", resource: "password.yml", purpose: "Password credential hashing", required: required,
			fields: []credentialFieldSpec{field("password.pepper", "password", "pepper")},
		},
		{
			key: "oauth-signing", resource: "auth.yml", purpose: "OAuth authorization and dedicated token signing", required: required,
			fields: []credentialFieldSpec{
				field("oauth.issuer", "oauth", "issuer"),
				field("oauth.authorization_endpoint", "oauth", "authorization_endpoint"),
				field("oauth.signer_keys", "oauth", "signer_keys"),
			},
		},
		{
			key: "apple-payment", resource: "apple.yml", purpose: "Apple subscription notification and App Store Server API reconciliation", required: required,
			fields: []credentialFieldSpec{
				field("app_store_server_api_key_id", "app_store_server_api_key_id"),
				field("issuer_id", "issuer_id"),
				field("private_key", "private_key"),
				field("app_store_notifications.bundle_id", "app_store_notifications", "bundle_id"),
				field("app_store_notifications.app_apple_id", "app_store_notifications", "app_apple_id"),
				field("app_store_notifications.environments", "app_store_notifications", "environments"),
				field("app_store_notifications.product_ids", "app_store_notifications", "product_ids"),
			},
		},
		{
			key: "google-payment", resource: "google.yml", purpose: "Google Play subscription notification and reconciliation", required: required,
			fields: []credentialFieldSpec{
				{name: "webhook.publisher_email", path: []string{"webhook", "publisher_email"}, present: credentialStringPresent},
				// the Play webhook binds each Pub/Sub push token to this
				// audience and refuses every push without it
				{name: "webhook.audience", path: []string{"webhook", "audience"}, present: credentialStringPresent},
				field("webhook.package_name", "webhook", "package_name"),
				field("oauth.client_id", "oauth", "client_id"),
				field("oauth.client_secret", "oauth", "client_secret"),
				field("oauth.refresh_token", "oauth", "refresh_token"),
			},
		},
		{
			key: "stripe-payment", resource: "stripe.yml", purpose: "Stripe checkout, webhook verification, and reconciliation", required: required,
			fields: []credentialFieldSpec{
				field("api.token", "api", "token"),
				field("api.publishable_key", "api", "publishable_key"),
				{name: "webhook.signing_secret", path: []string{"webhook", "signing_secret"}, present: credentialStringPresent},
			},
		},
		{
			key: "solana-payment", resource: "helius.yml", purpose: "Solana payment webhook verification and reconciliation", required: required,
			fields: []credentialFieldSpec{
				field("helius.api_key", "helius", "api_key"),
				{name: "helius.webhook_auth_header", path: []string{"helius", "webhook_auth_header"}, present: credentialStringPresent},
			},
		},
		{
			// optional until counsel switches the coin on (crypto_pay.yml): a
			// coin whose file is missing is off. A present partial file is
			// still observable.
			key: "monero-payment", resource: "monero.yml", purpose: "Monero view-only wallet daemon for crypto payments", required: false,
			fields: []credentialFieldSpec{
				field("monero.wallet_rpc_url", "monero", "wallet_rpc_url"),
				field("monero.wallet_rpc_user", "monero", "wallet_rpc_user"),
				field("monero.wallet_rpc_password", "monero", "wallet_rpc_password"),
				field("monero.primary_address", "monero", "primary_address"),
			},
		},
		{
			key: "zcash-payment", resource: "zcash.yml", purpose: "Zcash watch-only wallet daemon for crypto payments", required: false,
			fields: []credentialFieldSpec{
				field("zcash.wallet_rpc_url", "zcash", "wallet_rpc_url"),
				field("zcash.wallet_rpc_user", "zcash", "wallet_rpc_user"),
				field("zcash.wallet_rpc_password", "zcash", "wallet_rpc_password"),
			},
		},
		{
			key: "coinbase-payment", resource: "coinbase.yml", purpose: "Coinbase data-pack checkout and webhook verification", required: required,
			fields: []credentialFieldSpec{
				// The current exchange-rate client is unauthenticated and reads
				// only api.host. account_id, key_name, and private_key are retained
				// legacy configuration, not runtime credential prerequisites.
				field("api.host", "api", "host"),
				{name: "webhook.shared_secret", path: []string{"webhook", "shared_secret"}, present: credentialStringPresent},
			},
		},
		{
			// USDC provider payouts ended (owner decisions 2026-11-12 and
			// 2026-11-13), so the payout wallets' entity secret and wallet ids
			// are no longer read
			key: "circle-wallet", resource: "circle.yml", purpose: "Circle user-controlled wallets: balances and transfers out", required: required,
			fields: []credentialFieldSpec{
				field("circle.api_token", "circle", "api_token"),
			},
		},
		{
			key: "jwt-signing", resource: "jwt.yml", purpose: "API and client JWT signing", required: required,
			fields: []credentialFieldSpec{field("tls_key_paths", "tls_key_paths")},
		},
		{
			key: "client-ip-hash", resource: "client.yml", purpose: "Client address privacy-preserving hashing", required: required,
			fields: []credentialFieldSpec{field("client_ip_hash_pepper", "client_ip_hash_pepper")},
		},
		{
			// without it every keyed request runs unrecorded on a Redis route
			// and is refused 503 on a Postgres (money) route
			// (router/idempotency.go loadIdempotencyPepper)
			key: "http-idempotency", resource: "idempotency.yml", purpose: "HTTP idempotency record and provider key derivation", required: required,
			fields: []credentialFieldSpec{field("idempotency_pepper", "idempotency_pepper")},
		},
		{
			key: "wireguard-handoff", resource: "wireguard.yml", purpose: "WireGuard peer handoff encryption", required: required,
			fields: []credentialFieldSpec{field("handoff_encryption_key", "handoff_encryption_key")},
		},
		{
			key: "proxy-auth", resource: "proxy.yml", purpose: "Hosted proxy authentication and WireGuard identity", required: required,
			fields: []credentialFieldSpec{
				field("secrets", "secrets"),
				field("wg.private_key", "wg", "private_key"),
				field("wg.public_key", "wg", "public_key"),
			},
		},
		{
			key: "object-storage", resource: "minio.yml", purpose: "Durable object storage", required: required,
			fields: []credentialFieldSpec{
				field("access_key", "access_key"),
				field("secret_key", "secret_key"),
			},
		},
		{
			// The account message sender (SES, Pinpoint SMS) uses the AWS SDK
			// default chain, as does the extender's Route 53 publish when
			// extender.yml sets no static keys: the shared credentials file the
			// containers read through /root/.aws, the vault's .aws. No sender
			// reads aws.yml.
			key: "account-email", resource: ".aws/credentials", purpose: "Transactional account email and SMS", required: required,
			fields: []credentialFieldSpec{
				field("default.aws_access_key_id", "default", "aws_access_key_id"),
				field("default.aws_secret_access_key", "default", "aws_secret_access_key"),
			},
			parse: parseAwsSharedCredentials,
		},
		{
			key: "product-updates", resource: "brevo.yml", purpose: "Product-update delivery and webhook authentication", required: required,
			fields: []credentialFieldSpec{
				field("brevo.api_key", "brevo", "api_key"),
				field("brevo.webhook_bearers", "brevo", "webhook_bearers"),
			},
		},
		{
			key: "provider-egress", resource: "provider_egress.yml", purpose: "Provider egress result ingestion, and the monitor's reads of the verification evidence", required: required,
			fields: []credentialFieldSpec{field("ingest_secret", "ingest_secret")},
		},
		{
			key: "stats-integrity", resource: "stats.yml", purpose: "Public statistics privacy hashing", required: required,
			fields: []credentialFieldSpec{field("hmac_salt", "hmac_salt")},
		},
		{
			key: "walletconnect", resource: "walletconnect.yml", purpose: "WalletConnect project authentication", required: required,
			fields: []credentialFieldSpec{field("project_id", "project_id")},
		},
		{
			key: "apple-crash-reporting", resource: "apple-reporting.yml", purpose: "Apple crash-report retrieval", required: false,
			fields: []credentialFieldSpec{
				field("issuer_id", "issuer_id"),
				field("key_id", "key_id"),
				field("private_key", "private_key"),
			},
		},
		{
			key: "google-play-crash-reporting", resource: "google-play-reporting.json", purpose: "Google Play crash-report retrieval", required: false,
			fields: []credentialFieldSpec{
				field("client_email", "client_email"),
				field("private_key", "private_key"),
				field("private_key_id", "private_key_id"),
				field("token_uri", "token_uri"),
			},
		},
	}
	if serviceEnabled("api") {
		specs = append(specs,
			credentialRequirementSpec{
				key: "apple-sign-in", resource: "apple.yml", purpose: "Apple sign-in audience validation", required: required,
				fields: []credentialFieldSpec{
					{name: "client_id", path: []string{"client_id"}, present: credentialSignInAudiencePresent},
				},
			},
			credentialRequirementSpec{
				key: "google-sign-in", resource: "google.yml", purpose: "Google sign-in audience validation and browser authorization-code exchange", required: required,
				fields: []credentialFieldSpec{
					{name: "client_id", path: []string{"client_id"}, present: credentialSignInAudiencePresent},
					{name: "sign_in_oauth.client_id", path: []string{"sign_in_oauth", "client_id"}, present: credentialStringPresent},
					{name: "sign_in_oauth.client_secret", path: []string{"sign_in_oauth", "client_secret"}, present: credentialStringPresent},
				},
			},
		)
	}
	analyticsFields, analyticsErr := enabledAnalyticsCredentialFields()
	if len(analyticsFields) != 0 {
		specs = append(specs, credentialRequirementSpec{
			key: "analytics", resource: "analytics.yml", purpose: "Enabled search and webmaster analytics collection",
			required: required && serviceEnabled("taskworker"), fields: analyticsFields,
		})
	}
	if serviceEnabled("mcp") {
		specs = append(specs, credentialRequirementSpec{
			key: "anthropic", resource: "anthropic.yml", purpose: "MCP Anthropic provider", required: required,
			fields: []credentialFieldSpec{field("anthropic.api_key", "anthropic", "api_key")},
		})
	}
	if stConfiguredEnabled {
		specs = append(specs,
			credentialRequirementSpec{
				key: "subnet", resource: "st.yml", purpose: "Enabled subnet signing, artifact, and settlement identities", required: true,
				fields: []credentialFieldSpec{
					field("deployment_id", "deployment_id"),
					field("genesis_hash", "genesis_hash"),
					field("policy_hash", "policy_hash"),
					field("root_key", "root_key"),
					field("artifact_key", "artifact_key"),
					field("deposit_key", "deposit_key"),
				},
			},
			credentialRequirementSpec{
				key: "subnet-verification", resource: "verify.yml", purpose: "Enabled subnet route-verification signing and egress hashing", required: true,
				fields: []credentialFieldSpec{
					field("keys", "keys"),
					field("egress_hash_key", "egress_hash_key"),
				},
			},
		)
	}

	requirements := make([]CredentialRequirement, 0, len(specs))
	for _, spec := range specs {
		requirements = append(requirements, inspectCredentialRequirement(spec))
	}
	if analyticsErr != nil && serviceEnabled("taskworker") {
		requirements = append(requirements, CredentialRequirement{
			Key: "analytics", Resource: "analytics.yml", Purpose: "Search and webmaster analytics collection with taskworker listed in active service configuration",
			ActivationUnknown: true,
		})
	}
	sort.Slice(requirements, func(i, j int) bool { return requirements[i].Key < requirements[j].Key })
	return requirements
}

// enabledAnalyticsCredentialFields mirrors the controller's actual gates: a
// provider needs a credential only when global search ingestion, its API
// adapter, and at least one matching site property are all enabled. This keeps
// a deliberately unused provider from becoming a false missing-secret page.
// Unavailable or invalid Config is unknown activation, not deliberate disablement;
// discard decoder input and paths before retaining any readiness metadata.
func enabledAnalyticsCredentialFields() ([]credentialFieldSpec, error) {
	config, err := model.LoadAnalyticsConfig()
	if err != nil {
		return nil, fmt.Errorf("analytics configuration is unavailable or invalid")
	}
	if !config.Enabled || !config.Search.Enabled {
		return nil, nil
	}
	hasSiteProperty := func(property func(model.AnalyticsSiteProperties) string) bool {
		for _, site := range config.Sites {
			if strings.TrimSpace(property(site.Properties)) != "" {
				return true
			}
		}
		return false
	}
	fields := make([]credentialFieldSpec, 0, 4)
	if provider := config.Providers.Google; provider.Enabled && provider.Mode == "api" &&
		hasSiteProperty(func(properties model.AnalyticsSiteProperties) string { return properties.GoogleSearchConsole }) {
		fields = append(fields, credentialFieldSpec{
			name: "google_search_console.service_account_json", path: []string{"google_search_console", "service_account_json"},
		})
	}
	if provider := config.Providers.Bing; provider.Enabled && provider.Mode == "api" && provider.Protocol == "rest" &&
		hasSiteProperty(func(properties model.AnalyticsSiteProperties) string { return properties.BingWebmaster }) {
		fields = append(fields, credentialFieldSpec{
			name: "bing_webmaster.api_key", path: []string{"bing_webmaster", "api_key"},
		})
	}
	if provider := config.Providers.Yandex; provider.Enabled && provider.Mode == "api" &&
		hasSiteProperty(func(properties model.AnalyticsSiteProperties) string { return properties.YandexHostID }) {
		fields = append(fields,
			credentialFieldSpec{name: "yandex_webmaster.oauth_token", path: []string{"yandex_webmaster", "oauth_token"}},
			credentialFieldSpec{name: "yandex_webmaster.user_id", path: []string{"yandex_webmaster", "user_id"}},
		)
	}
	return fields, nil
}

// Parses an AWS shared credentials file into profile -> key -> value. Blank
// lines and # or ; comments are skipped; a key outside a profile, a header
// without its bracket, a line without "=" or a repeated profile or key is
// malformed, so a damaged file is never read as complete.
func parseAwsSharedCredentials(content []byte) (map[string]any, error) {
	profiles := map[string]any{}
	var profile map[string]any
	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			if !strings.HasSuffix(line, "]") {
				return nil, fmt.Errorf("aws shared credentials: unterminated profile header")
			}
			name := strings.TrimSpace(line[1 : len(line)-1])
			if _, exists := profiles[name]; name == "" || exists {
				return nil, fmt.Errorf("aws shared credentials: empty or repeated profile")
			}
			profile = map[string]any{}
			profiles[name] = profile
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" || profile == nil {
			return nil, fmt.Errorf("aws shared credentials: line outside a profile or without a value")
		}
		if _, exists := profile[key]; exists {
			return nil, fmt.Errorf("aws shared credentials: repeated key")
		}
		profile[key] = strings.TrimSpace(value)
	}
	return profiles, nil
}

func inspectCredentialRequirement(spec credentialRequirementSpec) CredentialRequirement {
	requirement := CredentialRequirement{
		Key: spec.key, Resource: spec.resource, Purpose: spec.purpose, Required: spec.required,
	}
	resource, err := server.Vault.SimpleResource(spec.resource)
	if err != nil {
		for _, field := range spec.fields {
			requirement.MissingFields = append(requirement.MissingFields, field.name)
		}
		return requirement
	}
	requirement.Present = true
	var values map[string]any
	if spec.parse != nil {
		content, readErr := resource.BytesE()
		if readErr == nil {
			values, err = spec.parse(content)
		} else {
			err = readErr
		}
	} else {
		values, err = resource.ParseE()
	}
	if err != nil {
		requirement.Malformed = true
		return requirement
	}
	for _, field := range spec.fields {
		var value any = values
		for _, component := range field.path {
			object, ok := value.(map[string]any)
			if !ok {
				value = nil
				break
			}
			value = object[component]
		}
		present := field.present
		if present == nil {
			present = credentialValuePresent
		}
		if !present(value) {
			requirement.MissingFields = append(requirement.MissingFields, field.name)
		}
	}
	sort.Strings(requirement.MissingFields)
	return requirement
}

// The Google browser exchange trims string scalars and rejects every other
// value type; a nonempty sequence, map, number, or boolean is not a client.
func credentialStringPresent(value any) bool {
	text, ok := value.(string)
	return ok && strings.TrimSpace(text) != ""
}

// Sign-in audience loaders collect string leaves from a scalar or nested
// sequence and discard blank strings. Nonstring entries alone disable the check.
func credentialSignInAudiencePresent(value any) bool {
	switch typed := value.(type) {
	case string:
		return credentialStringPresent(typed)
	case []any:
		for _, item := range typed {
			if credentialSignInAudiencePresent(item) {
				return true
			}
		}
	}
	return false
}

func credentialValuePresent(value any) bool {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed) != ""
	case []any:
		return len(typed) != 0
	case []string:
		return len(typed) != 0
	case int:
		return typed != 0
	case int64:
		return typed != 0
	case float64:
		return typed != 0
	default:
		return value != nil
	}
}

func monitorSSHKeyPaths(paths []string) []string {
	resolved := make([]string, 0, len(paths))
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(server.WarpHome(), path)
		}
		resolved = append(resolved, path)
	}
	return resolved
}

// loadGooglePlayReportingSettings is deliberately fail-soft only when the
// optional credential is absent. Once google-play-reporting.json exists, a
// malformed credential or missing application identity is retained on the
// provider settings so only §20.1 emits a visibility failure; it must not stop
// unrelated production probes from starting.
func loadGooglePlayReportingSettings() GooglePlayReportingSettings {
	credentialResource, err := server.Vault.SimpleResource("google-play-reporting.json")
	if err != nil {
		if errors.Is(err, server.ErrResourceNotFound) {
			return GooglePlayReportingSettings{}
		}
		return GooglePlayReportingSettings{
			Enabled: true, LoadError: fmt.Errorf("google-play-reporting.json is unavailable"),
		}
	}
	settings := GooglePlayReportingSettings{Enabled: true}
	var credential googlePlayReportingVault
	if err := credentialResource.UnmarshalYamlE(&credential); err != nil {
		// A YAML/JSON decoder error can quote the offending scalar. Never carry
		// credential-file contents into the monitor's Markdown visibility alert.
		settings.LoadError = fmt.Errorf("google-play-reporting.json is unreadable or malformed")
		return settings
	}
	settings.ClientEmail = strings.TrimSpace(credential.ClientEmail)
	settings.PrivateKey = credential.PrivateKey
	settings.PrivateKeyID = strings.TrimSpace(credential.PrivateKeyID)
	settings.TokenURL = strings.TrimSpace(credential.TokenURL)

	appResource, err := server.Vault.SimpleResource("google.yml")
	if err != nil {
		settings.LoadError = fmt.Errorf("google.yml is unavailable")
		return settings
	}
	var app googleAppVaultYaml
	if err := appResource.UnmarshalYamlE(&app); err != nil {
		settings.LoadError = fmt.Errorf("google.yml is unreadable or malformed")
		return settings
	}
	settings.PackageName = strings.TrimSpace(app.Webhook.PackageName)
	return settings
}

// loadAppleReportingSettings follows the same optional-resource contract as
// Google Play. App Store Connect authentication is isolated from the existing
// Sign in with Apple and App Store Server API credentials.
func loadAppleReportingSettings() AppleReportingSettings {
	credentialResource, err := server.Vault.SimpleResource("apple-reporting.yml")
	if err != nil {
		if errors.Is(err, server.ErrResourceNotFound) {
			return AppleReportingSettings{}
		}
		return AppleReportingSettings{
			Enabled: true, LoadError: fmt.Errorf("apple-reporting.yml is unavailable"),
		}
	}
	settings := AppleReportingSettings{Enabled: true}
	var credential appleReportingVault
	if err := credentialResource.UnmarshalYamlE(&credential); err != nil {
		settings.LoadError = fmt.Errorf("apple-reporting.yml is unreadable or malformed")
		return settings
	}
	settings.IssuerID = strings.TrimSpace(credential.IssuerID)
	settings.KeyID = strings.TrimSpace(credential.KeyID)
	settings.PrivateKey = credential.PrivateKey

	appResource, err := server.Vault.SimpleResource("apple.yml")
	if err != nil {
		settings.LoadError = fmt.Errorf("apple.yml is unavailable")
		return settings
	}
	var app appleAppVaultYaml
	if err := appResource.UnmarshalYamlE(&app); err != nil {
		settings.LoadError = fmt.Errorf("apple.yml is unreadable or malformed")
		return settings
	}
	if app.AppStoreNotifications.AppAppleID != 0 {
		settings.AppID = fmt.Sprintf("%d", app.AppStoreNotifications.AppAppleID)
	}
	return settings
}

// activeServiceHostsFromServices returns the active host-service placement
// without duplicating it in monitor.yml. Host keys in services.yml carry the
// environment domain while monitor inventory uses the short host name.
func activeServiceHostsFromServices(services servicesYaml, service string) (map[string]bool, error) {
	if len(services.Versions) == 0 {
		return nil, fmt.Errorf("services.yml: no active version")
	}
	service = strings.TrimSpace(service)
	if service == "" {
		return nil, fmt.Errorf("services.yml: active host service is required")
	}
	domainSuffix := "." + strings.TrimSpace(services.Domain)
	hosts := map[string]bool{}
	for configuredHost, configuredServices := range services.Versions[0].HostServices {
		host := strings.TrimSpace(configuredHost)
		if domainSuffix != "." {
			host = strings.TrimSuffix(host, domainSuffix)
		}
		for _, configuredService := range configuredServices {
			if strings.TrimSpace(configuredService) == service {
				hosts[host] = true
				break
			}
		}
	}
	return hosts, nil
}

func appendRole(roles []string, role string) []string {
	for _, existing := range roles {
		if existing == role {
			return roles
		}
	}
	return append(roles, role)
}

func activeWebsiteDomainFromServices(services servicesYaml) string {
	// ur.io is the product website whose Android and Apple association
	// contracts are committed with the site. Alternate environments that do
	// not manage it leave the focused probe deliberately unarmed.
	if _, ok := services.Domains["ur.io"]; ok {
		return "ur.io"
	}
	return ""
}

func activeManagerHostnameFromServices(services servicesYaml) string {
	domain := strings.TrimSpace(services.Domain)
	if domain == "" || len(services.Versions) == 0 {
		return ""
	}
	wanted := "manager." + domain
	for _, alias := range services.ExposeAliases {
		if strings.TrimSpace(alias) == wanted {
			return wanted
		}
	}
	for _, service := range services.Versions[0].Services {
		for _, alias := range service.ExposeAliases {
			if strings.TrimSpace(alias) == wanted {
				return wanted
			}
		}
	}
	return ""
}

func activeLogServicesFromServices(services servicesYaml) ([]string, error) {
	if len(services.Versions) == 0 {
		return nil, fmt.Errorf("services.yml: no active version")
	}
	configured := services.Versions[0].Services
	if len(configured) == 0 {
		return nil, fmt.Errorf("services.yml: active version has no services")
	}
	logServices := make([]string, 0, len(configured))
	for service := range configured {
		service = strings.TrimSpace(service)
		if service == "" || service == "lb" || service == "config-updater" {
			continue
		}
		logServices = append(logServices, service)
	}
	if len(logServices) == 0 {
		return nil, fmt.Errorf("services.yml: active version has no log-producing services")
	}
	sort.Strings(logServices)
	return logServices, nil
}

// Keep desired placement even for hosts disabled in the monitor inventory.
// Only the active version supplies authority; historic placements do not fill gaps.
// Match warp/services.HostsForService: seed LB hosts, apply host_services
// exclusions when present, then the service's optional hosts restriction.
func activeLogServiceHostsFromServices(services servicesYaml) (map[string][]string, error) {
	active, err := activeLogServicesFromServices(services)
	if err != nil {
		return nil, err
	}
	result := make(map[string][]string, len(active))
	version := services.Versions[0]
	for _, service := range active {
		serviceConfig, ok := version.Services[service]
		if !ok {
			return nil, fmt.Errorf("services.yml: ambiguous active service key")
		}
		result[service] = []string{}
		seen := map[string]bool{}
		for configuredHost := range version.LB.Interfaces {
			if enabled, present := version.HostServices[configuredHost]; present && !slices.Contains(enabled, service) {
				continue
			}
			if restricted := serviceConfig.Hosts; len(restricted) != 0 && !slices.Contains(restricted, configuredHost) {
				continue
			}
			name := strings.TrimSpace(configuredHost)
			if domain := strings.TrimSpace(services.Domain); domain != "" {
				name = strings.TrimSuffix(name, "."+domain)
			}
			if name == "" {
				return nil, fmt.Errorf("services.yml: empty active service host")
			}
			if seen[name] {
				return nil, fmt.Errorf("services.yml: ambiguous active service host")
			}
			seen[name] = true
			result[service] = append(result[service], name)
		}
		sort.Strings(result[service])
	}
	return result, nil
}

func activeLogServiceBlocksFromServices(services servicesYaml) (map[string][]string, error) {
	if len(services.Versions) == 0 {
		return nil, fmt.Errorf("services.yml: no active version")
	}
	configured := services.Versions[0].Services
	if len(configured) == 0 {
		return nil, fmt.Errorf("services.yml: active version has no services")
	}

	blocksByService := map[string][]string{}
	for service, serviceConfig := range configured {
		service = strings.TrimSpace(service)
		if service == "" || service == "lb" || service == "config-updater" {
			continue
		}
		seen := map[string]struct{}{}
		for _, weights := range serviceConfig.Blocks {
			for block := range weights {
				block = strings.TrimSpace(block)
				if block == "" {
					continue
				}
				seen[block] = struct{}{}
			}
		}
		blocks := make([]string, 0, len(seen))
		for block := range seen {
			blocks = append(blocks, block)
		}
		sort.Strings(blocks)
		blocksByService[service] = blocks
	}
	return blocksByService, nil
}

func activeEdgeIPv6FromServices(services servicesYaml) (map[string][]EdgeIPv6InterfaceSettings, error) {
	if len(services.Versions) == 0 {
		return nil, fmt.Errorf("services.yml: no active version")
	}
	domain := strings.TrimSpace(services.Domain)
	if domain == "" {
		return nil, fmt.Errorf("services.yml: domain is required for edge IPv6 SNI")
	}

	byHost := map[string][]EdgeIPv6InterfaceSettings{}
	for configuredHost, interfaces := range services.Versions[0].LB.Interfaces {
		host := strings.TrimSuffix(configuredHost, "."+domain)
		if !strings.Contains(host, "-edge-") {
			continue
		}
		for interfaceName, configured := range interfaces {
			address := strings.TrimSpace(configured.IPv6)
			if address == "" || configured.Transparent {
				continue
			}
			byHost[host] = append(byHost[host], EdgeIPv6InterfaceSettings{
				Interface:     interfaceName,
				Block:         configuredHost + "-" + interfaceName,
				Address:       address,
				ProbeHostname: "api-v6." + domain,
			})
		}
	}
	for host := range byHost {
		sort.Slice(byHost[host], func(i, j int) bool {
			return byHost[host][i].Interface < byHost[host][j].Interface
		})
	}
	return byHost, nil
}

// The public edge interfaces by host, under the inventory rules connect's
// server-directed moves read too (server.ActiveEdgeLbInterfaces).
func activePublicLBFromServices(services servicesYaml) (map[string][]PublicLBInterfaceSettings, error) {
	if len(services.Versions) == 0 {
		return nil, fmt.Errorf("services.yml: no active version")
	}
	configured := map[string]map[string]server.ServicesLbInterfaceConfig{}
	for configuredHost, interfaces := range services.Versions[0].LB.Interfaces {
		configuredInterfaces := map[string]server.ServicesLbInterfaceConfig{}
		for interfaceName, interfaceConfig := range interfaces {
			configuredInterfaces[interfaceName] = server.ServicesLbInterfaceConfig{
				Ipv4:        interfaceConfig.IPv4,
				Ipv6:        interfaceConfig.IPv6,
				Transparent: interfaceConfig.Transparent,
			}
		}
		configured[configuredHost] = configuredInterfaces
	}
	edgeInterfaces, err := server.ActiveEdgeLbInterfaces(services.Domain, configured)
	if err != nil {
		return nil, err
	}

	byHost := map[string][]PublicLBInterfaceSettings{}
	for host, interfaces := range edgeInterfaces {
		for _, edgeInterface := range interfaces {
			byHost[host] = append(byHost[host], PublicLBInterfaceSettings{
				Interface:   edgeInterface.Interface,
				IPv4Address: edgeInterface.Ipv4,
				IPv6Address: edgeInterface.Ipv6,
			})
		}
	}
	return byHost, nil
}

func loadConfig() *monitorConfig {
	settings, err := LoadSignalSettings()
	if err != nil {
		panic(err)
	}
	return configFromSignalSettings(settings)
}

// lanRoutes reads config/<env>/settings.yml and returns host name -> lan ip.
// Best-effort: returns empty on any shape mismatch, which only matters in lan
// mode.
func lanRoutes() map[string]string {
	resource, err := server.Config.SimpleResource("settings.yml")
	if err != nil {
		return map[string]string{}
	}
	return lanRoutesFromSettings(resource.Parse())
}

// lanRoutesFromSettings picks each host's lan ip from the per-host routes
// blocks. The LAN hosts share one block (a yaml anchor), but a host outside
// the LAN overrides the routes it cannot use (sille reaches the Redis hosts
// at their overlay addresses), so no single host's block is authoritative and
// the settings map has no order. Each host's lan ip is the route most blocks
// agree on; a tie goes to the first block in host-name order.
func lanRoutesFromSettings(settings map[string]any) map[string]string {
	settingsHosts := make([]string, 0, len(settings))
	for settingsHost := range settings {
		settingsHosts = append(settingsHosts, settingsHost)
	}
	sort.Strings(settingsHosts)
	votes := map[string]map[string]int{}
	candidates := map[string][]string{}
	for _, settingsHost := range settingsHosts {
		hostSettings, ok := settings[settingsHost].(map[string]any)
		if !ok {
			continue
		}
		routes, ok := hostSettings["routes"].(map[string]any)
		if !ok {
			continue
		}
		for name, value := range routes {
			ip := yamlString(value)
			if ip == "" {
				continue
			}
			if votes[name] == nil {
				votes[name] = map[string]int{}
			}
			if votes[name][ip] == 0 {
				candidates[name] = append(candidates[name], ip)
			}
			votes[name][ip]++
		}
	}
	routeIps := map[string]string{}
	for name, ips := range candidates {
		chosen := ips[0]
		for _, ip := range ips[1:] {
			if votes[name][chosen] < votes[name][ip] {
				chosen = ip
			}
		}
		routeIps[name] = chosen
	}
	return routeIps
}

func yamlString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// monitor.yml's dns_canary block (SIGNALS.md §34.1): which copy this is and where the dns API block and
// its bearer are. dns.yml gives the roots, the NS glue, the anchors and which roots' DS is published
// (ds_published, DNS-M7-04), so both copies read the one file the anchors the DS names are in.
type dnsCanaryYaml struct {
	MailAuth *MailAuthSettings `yaml:"mail_auth"`
	// site or outside
	Source string `yaml:"source"`
	ApiUrl string `yaml:"api_url"`
	// The bearer file in vault: internal-monitor.yml or internal-monitor-outside.yml.
	BearerFile      string   `yaml:"bearer_file"`
	UnboundHostPath string   `yaml:"unbound_host"`
	PublicResolvers []string `yaml:"public_resolvers"`
}

// The canary's settings from its block, dns.yml and the bearer file: nil with no block, which reports the
// canary configured off, and ConfigError set for a block that does not read, which reports it blind. The
// bearer goes to no log and no error.
func loadDnsCanarySettings(block *dnsCanaryYaml) *DnsCanarySettings {
	if block == nil {
		return nil
	}
	refuse := func(reason string) *DnsCanarySettings {
		return &DnsCanarySettings{ConfigError: reason}
	}
	settings := DefaultDnsCanarySettings()
	settings.Source = strings.TrimSpace(block.Source)
	if settings.Source != dnsservice.DnsCanarySourceSite && settings.Source != dnsservice.DnsCanarySourceOutside {
		return refuse("dns_canary.source is neither site nor outside")
	}
	settings.ApiUrl = strings.TrimSpace(block.ApiUrl)
	settings.UnboundHostPath = strings.TrimSpace(block.UnboundHostPath)
	for _, text := range block.PublicResolvers {
		address, err := netip.ParseAddrPort(strings.TrimSpace(text))
		if err != nil {
			return refuse("dns_canary.public_resolvers holds a value that is no address and port")
		}
		settings.PublicResolvers = append(settings.PublicResolvers, address)
	}
	// Use the authorities' complete inventory, including smtpedge.yml for SPF and the daily test.
	dnsSettings, err := dnshost.LoadHostDnsSettings()
	if err != nil {
		return refuse("host DNS settings do not read")
	}
	settings.Dns = dnsSettings
	settings.MailAuth = block.MailAuth
	settings.NsAddresses = dnsCanaryNsAddresses(settings.Dns)
	bearerResource, err := server.Vault.SimpleResource(strings.TrimSpace(block.BearerFile))
	if err != nil {
		return refuse("dns_canary.bearer_file is not in vault")
	}
	bearerData, err := bearerResource.BytesE()
	if err != nil {
		return refuse("dns_canary.bearer_file does not read")
	}
	if settings.Bearer, err = dnsservice.LoadDnsInternalCredential(bearerData); err != nil {
		// LoadDnsInternalCredential's error names the part, never the bearer
		return refuse(err.Error())
	}
	return settings
}

// Each NS's glue on port 53, from every root's root_records.
func dnsCanaryNsAddresses(dnsSettings *dnsservice.DnsSettings) map[string][]netip.AddrPort {
	addresses := map[string][]netip.AddrPort{}
	for _, records := range dnsSettings.RootRecords {
		for ns, glue := range records.Glue {
			for _, text := range glue {
				if address, err := netip.ParseAddr(text); err == nil {
					addresses[ns] = append(addresses[ns], netip.AddrPortFrom(address, 53))
				}
			}
		}
	}
	return addresses
}

// monitor.yml's file_clusters block (SIGNALS.md §30.1-§30.5). The clusters come from vault's
// file-clusters-monitor.yml, whose MinIO user holds admin reads alone (OPS-M2-04).
type fileClustersMonitorYaml struct {
	Enabled bool `yaml:"enabled"`
}

// monitor.yml's sidecar_dump block (SIGNALS.md §30.6).
type sidecarDumpMonitorYaml struct {
	Enabled bool `yaml:"enabled"`
}

// The vault file's service for monitor: file-clusters-monitor.yml.
const monitorFileClustersService = "monitor"

// The clusters of vault's file-clusters-monitor.yml with no check loop: each signal reads admin info itself.
func loadMonitorFileClusters() (*server.FileClusters, error) {
	settings := server.DefaultFileClusterSettings()
	settings.NoChecks = true
	return server.LoadFileClusters(context.Background(), monitorFileClustersService, settings)
}

// The storage signals' settings from the two blocks: without the file_clusters block the file-cluster and
// budget signals report themselves configured off, and with one whose vault file does not load they report
// themselves blind, its error naming no credential. Without the sidecar_dump block the dump signal reports
// itself configured off.
func loadSidecarStorageSettings(fileClusters *fileClustersMonitorYaml, sidecarDump *sidecarDumpMonitorYaml, load func() (*server.FileClusters, error)) *SidecarStorageSettings {
	settings := DefaultSidecarStorageSettings()
	settings.Gauges = defaultSidecarStorageGauges()
	settings.SidecarDump = sidecarDump != nil && sidecarDump.Enabled
	if fileClusters == nil || !fileClusters.Enabled {
		return settings
	}
	settings.FileClusters = true
	clusters, err := load()
	if err != nil {
		settings.FileClustersConfigError = "vault's file-clusters-monitor.yml did not load: " + err.Error()
		return settings
	}
	settings.AdminSource = clusters
	settings.fileClusterIds = clusters.ClusterIds()
	return settings
}

// monitor.yml's sidecar_services block (SIGNALS.md §31): each service whose §19.8 SLO row and failure warn
// this monitor reads, named as slo_table.go names it, joining as the service does.
type sidecarServicesMonitorYaml struct {
	Services []string `yaml:"services"`
	// Two routes to the same published origin, used exclusively by the recurring TLS SLO observation.
	WarmTls *SloWarmTlsSettings `yaml:"warm_tls"`
}

// §31's settings from the block: nil without one, so its signals report themselves configured off; with a
// service that has no SLO row, or one listed twice, its error, so they report themselves blind.
func loadSidecarSloSettings(block *sidecarServicesMonitorYaml) *SidecarSloSettings {
	if block == nil {
		return nil
	}
	settings := DefaultSidecarSloSettings()
	if block.WarmTls != nil {
		probe := *block.WarmTls
		if !probe.valid() {
			settings.ConfigError = "sidecar_services.warm_tls needs a server_name and two distinct IP:port endpoints"
			return settings
		}
		settings.WarmTls = &probe
	}
	seen := map[string]bool{}
	for _, service := range block.Services {
		if _, ok := sloRowOf(service); !ok {
			settings.ConfigError = fmt.Sprintf("sidecar_services names %q, which §19.8 gives no SLO row", service)
			return settings
		}
		if seen[service] {
			settings.ConfigError = fmt.Sprintf("sidecar_services names %q twice", service)
			return settings
		}
		seen[service] = true
		settings.Services = append(settings.Services, service)
	}
	return settings
}

// monitor.yml's lb_split_probe block (SIGNALS.md §32.1). Interfaces flip to the split one lb deploy at a
// time during W1's rollout, so the block names those that run it until every one does.
type lbSplitProbeYaml struct {
	// The interfaces running the split, each as <host>-<interface>, the host without the domain, as
	// sidecar.yml's drained names them; "*" names every interface of services.yml's inventory.
	Interfaces []string `yaml:"interfaces"`
	// A platform name the http servers serve, for the verified handshake. Empty takes services.yml's
	// manager hostname.
	PlatformName string `yaml:"platform_name"`
	// ipv4, ipv6 or both. Empty probes both.
	Families []string `yaml:"families"`
}

// The probe's settings from its block and services.yml: nil with no block, which reports the probe
// configured off, and ConfigError set for a block or inventory that does not read, which reports it
// blind. No error here holds an address: services.yml's parse errors are reduced to which part failed.
func loadLbSplitProbeSettings(block *lbSplitProbeYaml, servicesResource *server.SimpleResource, services servicesYaml) *LbSplitProbeSettings {
	if block == nil {
		return nil
	}
	servicesYamlBytes, err := servicesResource.BytesE()
	if err != nil {
		return &LbSplitProbeSettings{ConfigError: "services.yml does not read"}
	}
	return lbSplitProbeSettingsFrom(block, servicesYamlBytes, services, activeManagerHostnameFromServices(services))
}

// The probe's settings from the block, services.yml's bytes and its narrow view, and the manager
// hostname, which is the platform name when the block names none.
func lbSplitProbeSettingsFrom(block *lbSplitProbeYaml, servicesYamlBytes []byte, services servicesYaml, managerHostname string) *LbSplitProbeSettings {
	refuse := func(reason string) *LbSplitProbeSettings {
		return &LbSplitProbeSettings{ConfigError: reason}
	}
	settings := DefaultLbSplitProbeSettings()
	if 0 < len(block.Families) {
		settings.Families = []string{}
		for _, family := range block.Families {
			family = strings.ToLower(strings.TrimSpace(family))
			if family != lbSplitFamilyIpv4 && family != lbSplitFamilyIpv6 {
				return refuse("lb_split_probe.families holds a value that is neither ipv4 nor ipv6")
			}
			if !slices.Contains(settings.Families, family) {
				settings.Families = append(settings.Families, family)
			}
		}
	}
	settings.PlatformName = strings.ToLower(strings.TrimSpace(block.PlatformName))
	if settings.PlatformName == "" {
		settings.PlatformName = managerHostname
	}
	if len(services.Versions) == 0 || services.Versions[0].LB.TlsSplit == nil {
		return refuse("services.yml's newest version has no lb.tls_split, so no interface runs the split")
	}
	for _, root := range services.Versions[0].LB.TlsSplit.Roots {
		root = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(root)), ".")
		if root == "" {
			return refuse("services.yml's lb.tls_split holds an empty root")
		}
		if !slices.Contains(settings.Roots, root) {
			settings.Roots = append(settings.Roots, root)
		}
	}
	if len(settings.Roots) == 0 {
		return refuse("services.yml's lb.tls_split names no root")
	}
	inventory, err := server.ParseServicesLbInventory(servicesYamlBytes)
	if err != nil {
		return refuse("services.yml's lb inventory does not read")
	}
	blockInterfaces := map[string]LbSplitProbeInterface{}
	for inventoryHost, hostInterfaces := range inventory.Interfaces {
		for _, lbInterface := range hostInterfaces {
			probed := LbSplitProbeInterface{Block: lbSplitProbeBlock(inventoryHost, lbInterface.Interface)}
			if lbInterface.Ipv4 != "" {
				if probed.Ipv4, err = netip.ParseAddr(lbInterface.Ipv4); err != nil || !probed.Ipv4.Is4() {
					return refuse("services.yml's lb inventory gives interface " + probed.Block + " an ipv4 that does not parse")
				}
			}
			if lbInterface.Ipv6 != "" {
				if probed.Ipv6, err = netip.ParseAddr(lbInterface.Ipv6); err != nil || !probed.Ipv6.Is6() {
					return refuse("services.yml's lb inventory gives interface " + probed.Block + " an ipv6 that does not parse")
				}
			}
			blockInterfaces[probed.Block] = probed
		}
	}
	names := []string{}
	for _, name := range block.Interfaces {
		names = append(names, strings.TrimSpace(name))
	}
	if len(names) == 0 {
		return refuse("lb_split_probe.interfaces names no interface: list those running the split, or \"*\"")
	}
	if slices.Contains(names, "*") {
		if len(names) != 1 {
			return refuse("lb_split_probe.interfaces holds \"*\" beside other names")
		}
		names = []string{}
		for name := range blockInterfaces {
			names = append(names, name)
		}
		if len(names) == 0 {
			return refuse("services.yml's lb inventory names no interface")
		}
	}
	sort.Strings(names)
	unknownCount := 0
	for _, name := range slices.Compact(names) {
		probed, ok := blockInterfaces[name]
		if !ok {
			unknownCount++
			continue
		}
		settings.Interfaces = append(settings.Interfaces, probed)
	}
	if 0 < unknownCount {
		// the names are an operator's text and could hold an address, so only their count is told
		return refuse(fmt.Sprintf("lb_split_probe.interfaces names %d interface(s) services.yml's lb inventory does not hold as <host>-<interface>", unknownCount))
	}
	return settings
}
