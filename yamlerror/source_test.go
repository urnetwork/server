package yamlerror

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Why the error of a decode is right as it is.
const (
	// the error is this package's
	namesTheLine = "yamlerror"
	// the caller says something of its own and drops the decoder's error
	ownText = "own text"
	// a file that anyone may read: a public config, a catalog, a source manifest
	publicFile = "public file"
	// a tool run by hand on the operator's own file, which its text says
	shownOnPurpose = "shown on purpose"
)

// Every file of the module that decodes yaml itself, instead of through
// server.Vault and server.Config, with how many times it does.
var yamlDecodeSources = map[string]struct {
	count  int
	reason string
}{
	"abuse_config.go":                                 {1, publicFile},
	"arindbctl/build.go":                              {1, publicFile},
	"arindbctl/geoip_credentials.go":                  {1, ownText},
	"arindbctl/refresh.go":                            {1, ownText},
	"arindbctl/subscriber_origin.go":                  {1, ownText},
	"bringyourctl/release_preflight_checks.go":        {1, publicFile},
	"bringyourctl/release_preflight_dns.go":           {1, namesTheLine},
	"certs_config.go":                                 {1, publicFile},
	"computehost/gamma_signer.go":                     {1, ownText},
	"connect/exchange_record_format.go":               {1, publicFile},
	"connect/front_load.go":                           {1, ownText},
	"connect/private_heap_profile_config.go":          {1, ownText},
	"connect/session_admission_origin.go":             {1, publicFile},
	"controller/abuse_mailbox_seal.go":                {2, ownText},
	"controller/abuse_notice_controller.go":           {1, ownText},
	"controller/abuse_staff_controller.go":            {1, namesTheLine},
	"controller/payin_sweep_config.go":                {3, ownText},
	"controller/provider_egress_catalog_last_good.go": {1, publicFile},
	"controller/provider_work_original.go":            {1, publicFile},
	"controller/sn_claim_relay_chain.go":              {1, ownText},
	"controller/sn_fleet_relay.go":                    {1, ownText},
	"controller/st_config_inspection.go":              {1, ownText},
	"controller/st_golive_check.go":                   {1, shownOnPurpose},
	"controller/st_reserved_attempt_upload.go":        {1, ownText},
	"echctl/main.go":                                  {1, ownText},
	"env.go":                                          {2, namesTheLine},
	"env_test_vault.go":                               {1, ownText},
	"evshost/block_config.go":                         {1, publicFile},
	"file_cluster_suite.go":                           {2, namesTheLine},
	"geo/places.go":                                   {1, publicFile},
	"grafana/alert_routing.go":                        {1, namesTheLine},
	"internal_gate.go":                                {2, namesTheLine},
	"local/fs55/main.go":                              {1, ownText},
	"local/sidecar-gate/escrow_gate.go":               {1, publicFile},
	"local/sidecar-gate/main.go":                      {1, publicFile},
	"local/sidecar-gate/trace.go":                     {2, publicFile},
	"local/sidecar-migrations/check_tables.go":        {1, publicFile},
	"local/sn25golive/gas.go":                         {2, shownOnPurpose},
	"local/sn25golive/stcheck.go":                     {4, shownOnPurpose},
	"mail_measures_postmaster.go":                     {1, ownText},
	"mail_measures_snds.go":                           {1, ownText},
	"mailcheck/settings.go":                           {1, ownText},
	"model/abuse_flagger_model.go":                    {1, namesTheLine},
	"model/connect_control_limit.go":                  {1, publicFile},
	"model/egress_index.go":                           {1, publicFile},
	"model/mail_dns_provider_model.go":                {1, ownText},
	"model/network_client_proxy_model.go":             {1, namesTheLine},
	"model/network_client_proxy_openvpn_model.go":     {2, namesTheLine},
	"model/network_degradation_model.go":              {1, publicFile},
	"model/pro_sidecar.go":                            {1, publicFile},
	"model/sales_webhook.go":                          {1, ownText},
	"model/smtp_x_ur_ref_key_file.go":                 {1, ownText},
	"model/subscription_redis_recovery.go":            {1, ownText},
	"model/subscription_redis_selection.go":           {1, publicFile},
	"model/test_balance_drain_model.go":               {1, namesTheLine},
	"monitor/config.go":                               {1, namesTheLine},
	"monitor/contract_degradation_source.go":          {1, ownText},
	"monitor/lbalt_status.go":                         {1, ownText},
	"monitor/mail_auth_config.go":                     {1, ownText},
	"monitor/mimir_publisher_settings.go":             {1, ownText},
	"monitor/subnet_artifact_settings.go":             {1, ownText},
	"monitor/subnet_correctness_settings.go":          {1, ownText},
	"monitor/subnet_replay_settings.go":               {1, ownText},
	"nginx/ech.go":                                    {1, ownText},
	"platformauth/platformauth.go":                    {2, ownText},
	"provider_payout_transition.go":                   {1, publicFile},
	"releasegates/facts.go":                           {2, publicFile},
	"searchsignerhost/config.go":                      {2, publicFile},
	"searchsignerhost/host.go":                        {1, ownText},
	"service_client_source.go":                        {1, publicFile},
	"services_lb_inventory.go":                        {2, namesTheLine},
	"services_lb_mail.go":                             {1, namesTheLine},
	"sidecar_config.go":                               {1, publicFile},
	"sidecarctl/cmd_certs_renew.go":                   {1, ownText},
	"sidecarctl/cmd_internal_bearer_keygen.go":        {5, ownText},
	"sidecarctl/cmd_services_missing.go":              {1, publicFile},
	"sidecart3/capture_stores.go":                     {1, publicFile},
	"socketshost/browser_origins.go":                  {1, publicFile},
	"st_operator_gas_policy.go":                       {1, publicFile},
	"test_env_child.go":                               {2, ownText},
	"usagearchivectl/main.go":                         {1, namesTheLine},
	"yamlerror/yamlerror.go":                          {1, namesTheLine},
}

var yamlDecodeCall = regexp.MustCompile(`\byaml\.(?:Unmarshal|NewDecoder)\(`)

// A file that decodes yaml itself decides what the error says. A new one, or one
// more decode in a listed one, is looked at once: for a file of the vault, or any
// other that not everyone may read, the error is Decode's or a text of its own.
func TestEveryYamlDecodeHasAnErrorThatWasLookedAt(t *testing.T) {
	counts := map[string]int{}
	err := filepath.WalkDir("..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := filepath.ToSlash(strings.TrimPrefix(path, ".."+string(filepath.Separator)))
		if entry.IsDir() {
			if name == "third_party" || path != ".." && strings.HasPrefix(entry.Name(), ".") {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if count := len(yamlDecodeCall.FindAll(source, -1)); 0 < count {
			counts[name] = count
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if counts["env.go"] == 0 {
		t.Fatal("the walk did not reach the module's own files")
	}
	for _, name := range slices.Sorted(maps.Keys(counts)) {
		source, ok := yamlDecodeSources[name]
		if !ok {
			t.Errorf("%s decodes yaml itself: give it yamlerror.Decode's error or a text of its own, then list it here", name)
		} else if source.count != counts[name] {
			t.Errorf("%s decodes yaml %d times, %d are listed: look at the error of each, then change the count", name, counts[name], source.count)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(yamlDecodeSources)) {
		if _, err := os.Stat(filepath.Dir(filepath.Join("..", name))); err == nil && counts[name] == 0 {
			t.Errorf("%s no longer decodes yaml: take it off the list", name)
		}
	}
}
