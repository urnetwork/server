package grafana

// Alert routing for the env Grafana, reconciled through Grafana's provisioning
// API as the grafana admin (`bringyourctl grafana reconcile-alerting`, also run
// by `load-defaults`). The file-provisioned alert rules live in the warp repo
// (warp/grafana/alerting); contact points and the notification-policy tree
// live in the Grafana database, so writes here survive Grafana redeploys.
// Writes send X-Disable-Provenance so the routing stays editable in the UI,
// which is also the rollback path.
//
// Six pieces are managed:
//   - the canonical child route for service=sim-latency warn and page alerts,
//     through the existing native main receiver, never an unconfigured email
//     transport; the support address identifies incident ownership;
//   - the Slack default contact point, when vault monitor.yml carries
//     alerts.slack_webhook_url. It becomes the root receiver, so every alert
//     that matches no child route reaches Slack. Before it, the root routed to
//     a receiver without integrations, and no alert reached anyone;
//   - the Watchdog heartbeat (owner, 2026-11-16), when vault monitor.yml
//     carries alerts.watchdog_heartbeat_url: a webhook contact point to an
//     external heartbeat check, and the first child route, which sends it the
//     always-firing Watchdog rule (warp grafana/alerting/watchdog.yml) every
//     5 minutes and nothing else. The check pages when the pings stop, so a
//     silent alerting path (every Grafana, its Mimir queries, its
//     notifications or its egress) pages someone. The rule's DatasourceError
//     is not the Watchdog and goes to Slack. Without the url, the heartbeat's
//     contact point and route are left as they are;
//   - the settlement page route (owner, 2026-12-14: "We can't keep missing
//     epoch closes"), when vault monitor.yml carries alerts.slack_webhook_url:
//     a Slack contact point on the same webhook that mentions the channel, and
//     a child route, first after the Watchdog's, that sends it every page of
//     the SN25 settlement services (sn-settlement, sn-settlement-v2,
//     sn-settlement-v2-watcher) and repeats one still firing every hour. On
//     2026-12-11 StLedgerV2CommitWindowAtRisk fired from 19:21Z into the root
//     receiver beside every other alert, without a mention and with Grafana's
//     4-hour repeat; it was read at 22:22Z, 14 minutes before epoch 9's commit
//     window closed with no root. Warnings of those services stay on the
//     default receiver. Without the url, the route and contact point are left
//     as they are;
//   - the validator page route (owner, 2026-12-16: "Validator pages @channel +
//     email"), written with the settlement page route: a second child route,
//     right after it, that sends every page of the SN25 validator services
//     (sn-validator, sn-validator-api) to the same settlement page receiver,
//     so they get the same channel mention, the same email and the same
//     hourly repeat. One receiver keeps the page contacts in one place. On
//     2026-12-15 SnRuntimeUpgradePending fired 95 minutes before runtime 506
//     was enacted, and again before 507, into the root receiver beside every
//     other alert, unmentioned; it reached no one who acts before either
//     enactment. Warnings of those services stay on the default receiver;
//   - the settlement page email (owner, 2026-12-14: "Slack @channel + email
//     me"), when vault monitor.yml also carries alerts.settlement_page_email:
//     an email integration beside the Slack one in the settlement page
//     contact point, so the same pages reach the inbox too, on the route's
//     hourly repeat. The address is private and lives only in the vault;
//     nothing here names it, and no output prints it. Without it, settlement
//     pages reach Slack only, and an email integration an earlier reconcile
//     wrote is left as it is. Grafana sends it only through its [smtp]
//     transport, so the reconcile also reports whether that is enabled.
//
// The webhook and heartbeat URLs are credentials. Each is sent only in its
// contact-point write. Grafana error text can quote a URL, so the exported
// functions redact every error they return once, at their boundary: of both
// URLs, their paths, and anything shaped like a Slack webhook, and of the
// settlement page addresses. Only then is the error bounded to
// alertRoutingErrorLimit bytes, so the bound cannot cut a secret in half.
// Inside the package, errors quote Grafana's body whole.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/server/v2026"
)

const (
	// Historical email identities remain readable, but reconciliation neither
	// creates nor rewrites this contact point. Only its exact old route migrates.
	CompetitionAlertContactUid  = "sim-latency-support-email"
	CompetitionAlertContactName = "sim-latency-support"
	CompetitionIncidentContact  = "support@ur.xyz"
	// The contact point for every alert that no child route matches. The uid
	// names its single Slack integration; the name is the receiver.
	DefaultAlertContactUid  = "urnetwork-default-slack"
	DefaultAlertContactName = "urnetwork-default"
	// The heartbeat's contact point: the uid names its single webhook
	// integration; the name is the receiver, which only the Watchdog route
	// names.
	WatchdogAlertContactUid  = "urnetwork-watchdog-webhook"
	WatchdogAlertContactName = "urnetwork-watchdog"
	// The rule's title, which Grafana makes its alertname, and its service.
	// The route matches both, so the rule's DatasourceError (alertname
	// DatasourceError, the same service) is not a heartbeat.
	WatchdogAlertName    = "Watchdog"
	WatchdogAlertService = "watchdog"
	// The settlement pages' contact point: the uid names its Slack
	// integration, which mentions the channel; the name is the receiver, which
	// only the settlement page route names.
	SettlementPageAlertContactUid  = "urnetwork-settlement-page-slack"
	SettlementPageAlertContactName = "urnetwork-settlement-page"
	// The settlement page receiver's email integration, written beside the
	// Slack one when vault monitor.yml carries alerts.settlement_page_email.
	SettlementPageEmailContactUid = "urnetwork-settlement-page-email"
	// Grafana's email transport as the reconcile read it, when it wrote the
	// settlement page email: its [smtp] section enabled, disabled, or not
	// readable.
	EmailTransportEnabled  = "enabled"
	EmailTransportDisabled = "disabled"
	EmailTransportUnknown  = "unknown"
	// The services whose pages the route takes: the epoch steps
	// (warp grafana/alerting/sn-epoch-steps.yml), the v2 commit window
	// (st-ledger-v2.yml) and the v2 watcher (settlement-v2-watcher.yml).
	SettlementPageAlertServices = "sn-settlement|sn-settlement-v2|sn-settlement-v2-watcher"
	// The services whose pages the validator page route sends to the
	// settlement page receiver: the SN25 validator and its api upload lane
	// (warp grafana/alerting/sn-validator.yml, sn-validator-api.yml,
	// sn-validator-authority.yml and sn-runtime-upgrade.yml).
	ValidatorPageAlertServices = "sn-validator|sn-validator-api"
	// A page is sent 30 seconds after it fires, each epoch's step on its own,
	// and again every hour while it fires. Validator pages use the same
	// timing, one group per alert name.
	settlementPageGroupWait      = "30s"
	settlementPageGroupInterval  = "5m"
	settlementPageRepeatInterval = "1h"
	// A ping every repeat interval, checked at each group interval, while any
	// Grafana keeps the Watchdog firing. The external check's period must
	// exceed it: 5 minutes with a 10-minute grace pages about 15 minutes
	// after the last ping.
	watchdogGroupWait         = "30s"
	watchdogGroupInterval     = "1m"
	watchdogRepeatInterval    = "5m"
	alertRoutingResponseLimit = 1024 * 1024
	// bytes of an error an exported function returns, after redaction
	alertRoutingErrorLimit = 1024
	// Grafana 13 removed the legacy receivers/test route (410). Contact-point
	// tests use the notifications app's receiver test subresource, addressed
	// by the receiver uid (the raw url-safe base64 of its name). Org 1 is the
	// default namespace.
	grafanaReceiversApiPath = "/apis/notifications.alerting.grafana.app/v1beta1/namespaces/default/receivers"
)

// Anything shaped like a Slack incoming webhook, for redaction of text that
// may quote one the caller did not configure.
var slackWebhookPattern = regexp.MustCompile(`(?i)https?://[^\s"'<>]*hooks\.slack(?:-gov)?\.com/[^\s"'<>]*`)

type grafanaProvisioningClient struct {
	baseUrl  string
	username string
	password string
	http     *http.Client
}

type grafanaContactPoint struct {
	Uid                   string          `json:"uid"`
	Name                  string          `json:"name"`
	Type                  string          `json:"type"`
	Settings              map[string]any  `json:"settings"`
	SecureFields          map[string]bool `json:"secureFields,omitempty"`
	DisableResolveMessage bool            `json:"disableResolveMessage"`
}

// Optional integrations for the reconcile. An empty SlackWebhookUrl leaves the
// root receiver as it is; an empty WatchdogHeartbeatUrl leaves the heartbeat's
// contact point and route as they are; an empty SettlementPageEmail leaves
// settlement pages on Slack only.
type AlertRoutingSettings struct {
	SlackWebhookUrl      string
	WatchdogHeartbeatUrl string
	// One or more addresses, separated by ";", that settlement and validator
	// pages also email. Private: only vault monitor.yml
	// alerts.settlement_page_email sets it, and the package has no default.
	SettlementPageEmail string
}

// The reconciled default route, without secrets.
type AlertRoutingResult struct {
	PreviousDefaultReceiver string
	DefaultReceiver         string
	// false when no contact point carries the default receiver's name. Grafana
	// then delivers every unrouted alert to a receiver without integrations,
	// which reaches no one.
	DefaultReceiverHasIntegrations bool
	SlackConfigured                bool
	// the Watchdog route and its heartbeat contact point were written
	WatchdogConfigured bool
	// the settlement and validator page routes and their contact point were
	// written
	SettlementPageConfigured bool
	// the settlement page email integration was written beside the Slack one,
	// and to how many addresses
	SettlementPageEmailConfigured bool
	SettlementPageEmailAddresses  int
	// with the email written, Grafana's email transport: EmailTransportEnabled,
	// EmailTransportDisabled (the email cannot be sent) or
	// EmailTransportUnknown; else empty
	EmailTransport string
}

// Grafana's verdict on one test notification. Error is redacted.
type AlertTestResult struct {
	Status   string
	Duration string
	Error    string
}

// AlertRoutingSettingsFromMonitorVault reads the default alert webhook from a
// vault monitor.yml document: alerts.slack_webhook_url, the key the monitor's
// Slack notifier also reads (monitor/config.go), the Watchdog's
// alerts.watchdog_heartbeat_url, the external check's ping url, and
// alerts.settlement_page_email, the addresses settlement and validator pages
// also email. A decode failure names only line numbers, because YAML errors
// can quote document values.
func AlertRoutingSettingsFromMonitorVault(data []byte) (AlertRoutingSettings, error) {
	var document struct {
		Alerts struct {
			SlackWebhookUrl      string `yaml:"slack_webhook_url"`
			WatchdogHeartbeatUrl string `yaml:"watchdog_heartbeat_url"`
			SettlementPageEmail  string `yaml:"settlement_page_email"`
		} `yaml:"alerts"`
	}
	if err := yaml.Unmarshal(data, &document); err != nil {
		lines := regexp.MustCompile(`line \d+`).FindAllString(err.Error(), 8)
		if len(lines) == 0 {
			return AlertRoutingSettings{}, errors.New("vault monitor.yml is not valid YAML")
		}
		return AlertRoutingSettings{}, fmt.Errorf("vault monitor.yml is not valid YAML (%s)", strings.Join(lines, ", "))
	}
	return AlertRoutingSettings{
		SlackWebhookUrl:      strings.TrimSpace(document.Alerts.SlackWebhookUrl),
		WatchdogHeartbeatUrl: strings.TrimSpace(document.Alerts.WatchdogHeartbeatUrl),
		SettlementPageEmail:  strings.TrimSpace(document.Alerts.SettlementPageEmail),
	}, nil
}

// ReconcileAlertRouting converges the managed contact points and the live
// notification-policy tree. It reads and preserves every unrelated contact
// point and route, then replaces the tree through Grafana's atomic policy
// endpoint. Competition alerts use the existing configured native main Slack
// integration; unrelated and historical email contacts are left unchanged.
// With a Slack webhook, the Slack default contact point is written
// (always: Grafana redacts the stored URL, so a changed vault URL cannot be
// detected) and becomes the root receiver. Without one, the root receiver is
// unchanged and the result reports whether it has any integration. Without a
// configured native main integration, competition reconciliation refuses
// before policy mutation instead of creating an unusable email destination.
// With a heartbeat url, its webhook contact point is written (always, like
// Slack's) and the Watchdog route goes first in the tree, replacing any
// top-level route to the heartbeat's receiver. With a Slack webhook, the
// settlement page contact point is written the same way, and its two routes,
// the settlement pages' and the validator pages', go first, or second and
// third after the Watchdog's, replacing any top-level route to its receiver.
// With the settlement page email as well, its email integration is written
// beside the Slack one in that contact point, and Grafana's email transport
// is read and reported; without it, settlement and validator pages reach
// Slack only, and an email integration written earlier is left as it is.
func ReconcileAlertRouting(
	ctx context.Context,
	grafanaUrl string,
	username string,
	password string,
	settings AlertRoutingSettings,
) (_ AlertRoutingResult, returnErr error) {
	slackWebhookUrl := strings.TrimSpace(settings.SlackWebhookUrl)
	watchdogHeartbeatUrl := strings.TrimSpace(settings.WatchdogHeartbeatUrl)
	settlementPageEmail := strings.TrimSpace(settings.SettlementPageEmail)
	settlementPageAddresses := []string{}
	defer func() {
		if returnErr != nil {
			// the addresses are private, not credentials, but no error names
			// them; the longest first, so none is left in part
			message := returnErr.Error()
			addresses := slices.Clone(settlementPageAddresses)
			slices.SortFunc(addresses, func(a string, b string) int { return len(b) - len(a) })
			for _, address := range addresses {
				message = strings.ReplaceAll(message, address, "[redacted]")
			}
			returnErr = boundaryError(errors.New(message), slackWebhookUrl, watchdogHeartbeatUrl)
		}
	}()
	if slackWebhookUrl != "" {
		if err := validateSlackWebhookUrl(slackWebhookUrl); err != nil {
			return AlertRoutingResult{}, err
		}
	}
	if watchdogHeartbeatUrl != "" {
		if err := validateWatchdogHeartbeatUrl(watchdogHeartbeatUrl); err != nil {
			return AlertRoutingResult{}, err
		}
	}
	if settlementPageEmail != "" {
		addresses, err := parseSettlementPageEmail(settlementPageEmail)
		if err != nil {
			return AlertRoutingResult{}, err
		}
		settlementPageAddresses = addresses
	}
	client, err := newGrafanaProvisioningClient(grafanaUrl, username, password)
	if err != nil {
		return AlertRoutingResult{}, err
	}
	contacts, err := client.readContactPoints(ctx)
	if err != nil {
		return AlertRoutingResult{}, err
	}
	defaultReceiver := ""
	plannedContacts := contacts
	if slackWebhookUrl != "" {
		defaultReceiver = DefaultAlertContactName
		plannedContacts = make([]grafanaContactPoint, 0, len(contacts)+1)
		found := false
		for _, contact := range contacts {
			if contact.Uid == DefaultAlertContactUid {
				if found {
					return AlertRoutingResult{}, errors.New("Grafana managed main integration identity is duplicated")
				}
				found = true
				plannedContacts = append(plannedContacts, defaultSlackContact(slackWebhookUrl))
			} else {
				plannedContacts = append(plannedContacts, contact)
			}
		}
		if !found {
			plannedContacts = append(plannedContacts, defaultSlackContact(slackWebhookUrl))
		}
	} else if !configuredDefaultAlertContact(contacts) {
		return AlertRoutingResult{}, errors.New("competition alerts require the configured existing main Slack integration")
	}
	if watchdogHeartbeatUrl != "" {
		plannedContacts, err = withWatchdogContact(plannedContacts, watchdogHeartbeatUrl)
		if err != nil {
			return AlertRoutingResult{}, err
		}
	}
	if slackWebhookUrl != "" {
		plannedContacts, err = withSettlementPageContact(plannedContacts, slackWebhookUrl, settlementPageAddresses)
		if err != nil {
			return AlertRoutingResult{}, err
		}
	}
	policy, previousDefaultReceiver, err := client.competitionPolicy(ctx, defaultReceiver)
	if err != nil {
		return AlertRoutingResult{}, err
	}
	if slackWebhookUrl != "" {
		// competitionPolicy always leaves a routes list
		routes, _ := policy["routes"].([]any)
		policy["routes"] = withPageRoutes(routes)
	}
	if watchdogHeartbeatUrl != "" {
		// competitionPolicy always leaves a routes list
		routes, _ := policy["routes"].([]any)
		policy["routes"] = withWatchdogRoute(routes)
	}
	contactsJson, err := json.Marshal(plannedContacts)
	if err != nil {
		return AlertRoutingResult{}, errors.New("Grafana planned integrations cannot be encoded")
	}
	policyJson, err := json.Marshal(policy)
	if err != nil {
		return AlertRoutingResult{}, errors.New("Grafana planned policy cannot be encoded")
	}
	if err := ValidateCompetitionAlertRouting(contactsJson, policyJson); err != nil {
		return AlertRoutingResult{}, err
	}
	if slackWebhookUrl != "" {
		if err := client.reconcileDefaultSlackContact(ctx, contacts, slackWebhookUrl); err != nil {
			return AlertRoutingResult{}, err
		}
		if err := client.upsertContact(ctx, contacts, settlementPageContact(slackWebhookUrl), "settlement page"); err != nil {
			return AlertRoutingResult{}, err
		}
		if 0 < len(settlementPageAddresses) {
			if err := client.upsertContact(ctx, contacts, settlementPageEmailContact(settlementPageAddresses), "settlement page email"); err != nil {
				return AlertRoutingResult{}, err
			}
		}
	}
	// the contact point exists before the policy that names it
	if watchdogHeartbeatUrl != "" {
		if err := client.upsertContact(ctx, contacts, watchdogContact(watchdogHeartbeatUrl), "Watchdog heartbeat"); err != nil {
			return AlertRoutingResult{}, err
		}
	}
	if err := client.writeCompetitionPolicy(ctx, policy); err != nil {
		return AlertRoutingResult{}, err
	}
	result := AlertRoutingResult{
		PreviousDefaultReceiver:  previousDefaultReceiver,
		DefaultReceiver:          previousDefaultReceiver,
		SlackConfigured:          slackWebhookUrl != "",
		WatchdogConfigured:       watchdogHeartbeatUrl != "",
		SettlementPageConfigured: slackWebhookUrl != "",
	}
	if slackWebhookUrl != "" && 0 < len(settlementPageAddresses) {
		result.SettlementPageEmailConfigured = true
		result.SettlementPageEmailAddresses = len(settlementPageAddresses)
		result.EmailTransport = client.emailTransport(ctx)
	}
	if result.SlackConfigured {
		result.DefaultReceiver = DefaultAlertContactName
		result.DefaultReceiverHasIntegrations = true
		return result, nil
	}
	for _, contact := range contacts {
		if contact.Name == result.DefaultReceiver {
			result.DefaultReceiverHasIntegrations = true
		}
	}
	return result, nil
}

// SendDefaultAlertTest asks Grafana to send one test notification through the
// default contact point's Slack integration. The request names the stored
// integration and marks its url as a stored secure field, so Grafana posts to
// the webhook it already holds and the credential never crosses this client.
// settings.SlackWebhookUrl, when set, is used only to redact Grafana's error
// text. A delivery failure is a "failure" result, not an error.
func SendDefaultAlertTest(
	ctx context.Context,
	grafanaUrl string,
	username string,
	password string,
	settings AlertRoutingSettings,
) (_ AlertTestResult, returnErr error) {
	slackWebhookUrl := strings.TrimSpace(settings.SlackWebhookUrl)
	defer func() {
		if returnErr != nil {
			returnErr = boundaryError(returnErr, slackWebhookUrl)
		}
	}()
	client, err := newGrafanaProvisioningClient(grafanaUrl, username, password)
	if err != nil {
		return AlertTestResult{}, err
	}
	integrationUid := DefaultAlertContactUid
	request := map[string]any{
		"integration": map[string]any{
			"uid":  integrationUid,
			"type": "slack",
			// empty selects the integration type's current schema version
			"version":      "",
			"settings":     map[string]any{},
			"secureFields": map[string]bool{"url": true},
		},
		"alert": map[string]any{
			"labels": map[string]string{
				"alertname": "UrnetworkDefaultContactTest",
				"severity":  "warn",
			},
			"annotations": map[string]string{
				"summary":     "Test notification for the urnetwork default contact point",
				"description": "Sent by bringyourctl grafana test-alert through Grafana's stored Slack integration. No action is needed.",
			},
		},
	}
	receiverUid := base64.RawURLEncoding.EncodeToString([]byte(DefaultAlertContactName))
	status, body, err := client.request(ctx, http.MethodPost, grafanaReceiversApiPath+"/"+receiverUid+"/test", request)
	if err != nil {
		return AlertTestResult{}, err
	}
	if status != http.StatusOK {
		return AlertTestResult{}, fmt.Errorf("test Grafana default contact point: HTTP %d: %s", status, strings.TrimSpace(string(body)))
	}
	var response struct {
		Status   string  `json:"status"`
		Duration string  `json:"duration"`
		Error    *string `json:"error"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return AlertTestResult{}, fmt.Errorf("decode Grafana contact point test: %w", err)
	}
	result := AlertTestResult{
		Status:   response.Status,
		Duration: response.Duration,
	}
	if response.Error != nil {
		result.Error = boundedErrorBody([]byte(redactSlackWebhook(*response.Error, slackWebhookUrl)))
	}
	if result.Status != "success" && result.Status != "failure" {
		return AlertTestResult{}, fmt.Errorf("Grafana contact point test returned status %q", boundedErrorBody([]byte(result.Status)))
	}
	return result, nil
}

func newGrafanaProvisioningClient(grafanaUrl string, username string, password string) (*grafanaProvisioningClient, error) {
	parsed, err := url.Parse(grafanaUrl)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil || (parsed.Path != "" && parsed.Path != "/") {
		return nil, errors.New("Grafana URL must be an absolute origin without userinfo or a path")
	}
	hostname := parsed.Hostname()
	address := net.ParseIP(hostname)
	if parsed.Scheme != "https" &&
		!(parsed.Scheme == "http" && (hostname == "localhost" || (address != nil && address.IsLoopback()))) {
		return nil, errors.New("Grafana URL requires HTTPS outside loopback tests")
	}
	if username == "" || password == "" {
		return nil, errors.New("Grafana administrator credentials are required")
	}
	return &grafanaProvisioningClient{
		baseUrl:  strings.TrimSuffix(parsed.String(), "/"),
		username: username,
		password: password,
		http: &http.Client{
			Transport: server.NewHttpTransport(),
			Timeout:   30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// The webhook must be an absolute https URL without userinfo. The error never
// quotes it, since url.Parse errors embed their input.
func validateSlackWebhookUrl(webhookUrl string) error {
	parsed, err := url.Parse(webhookUrl)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil {
		return errors.New("alerts.slack_webhook_url must be an absolute https URL without userinfo")
	}
	return nil
}

// The heartbeat must be an absolute https URL without userinfo. The error
// never quotes it, since url.Parse errors embed their input.
func validateWatchdogHeartbeatUrl(heartbeatUrl string) error {
	parsed, err := url.Parse(heartbeatUrl)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil {
		return errors.New("alerts.watchdog_heartbeat_url must be an absolute https URL without userinfo")
	}
	return nil
}

// Removes each configured credential url (the Slack webhook, the heartbeat),
// its path, and anything shaped like a Slack webhook from text that may leave
// this package.
func redactSlackWebhook(text string, secretUrls ...string) string {
	for _, secretUrl := range secretUrls {
		if secretUrl == "" {
			continue
		}
		text = strings.ReplaceAll(text, secretUrl, "[redacted]")
		if parsed, err := url.Parse(secretUrl); err == nil && parsed.Path != "" && parsed.Path != "/" {
			text = strings.ReplaceAll(text, parsed.Path, "[redacted]")
		}
	}
	return slackWebhookPattern.ReplaceAllString(text, "[redacted]")
}

func (self *grafanaProvisioningClient) readContactPoints(ctx context.Context) ([]grafanaContactPoint, error) {
	status, body, err := self.request(ctx, http.MethodGet, "/api/v1/provisioning/contact-points", nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("read Grafana contact points: HTTP %d", status)
	}
	contacts := []grafanaContactPoint{}
	if err := json.Unmarshal(body, &contacts); err != nil {
		return nil, fmt.Errorf("decode Grafana contact points: %w", err)
	}
	return contacts, nil
}

// Stored secure-field markers and nonempty redacted URLs prove configuration
// without loading a webhook or assigning an operator-owned integration.
func configuredDefaultAlertContact(contacts []grafanaContactPoint) bool {
	found := false
	configured := false
	for _, contact := range contacts {
		if contact.Uid != DefaultAlertContactUid {
			continue
		}
		if found || contact.Name != DefaultAlertContactName || contact.Type != "slack" {
			return false
		}
		found = true
		storedUrl, _ := contact.Settings["url"].(string)
		configured = strings.TrimSpace(storedUrl) != "" || contact.SecureFields["url"]
	}
	return found && configured
}

// Upserts the Slack integration of the default contact point. Resolve messages
// stay on, so a cleared alert is announced as well as a firing one. Only this
// uid is managed: another integration an operator adds under the same name is
// part of the same receiver and is kept.
func (self *grafanaProvisioningClient) reconcileDefaultSlackContact(ctx context.Context, contacts []grafanaContactPoint, slackWebhookUrl string) error {
	return self.upsertContact(ctx, contacts, defaultSlackContact(slackWebhookUrl), "default Slack")
}

// Writes one managed integration by its uid: an update when contacts has it,
// else a create. what names it in the error.
func (self *grafanaProvisioningClient) upsertContact(ctx context.Context, contacts []grafanaContactPoint, desired grafanaContactPoint, what string) error {
	found := false
	for _, contact := range contacts {
		if contact.Uid == desired.Uid {
			found = true
		}
	}
	method := http.MethodPost
	requestPath := "/api/v1/provisioning/contact-points"
	if found {
		method = http.MethodPut
		requestPath += "/" + desired.Uid
	}
	status, body, err := self.request(ctx, method, requestPath, desired)
	if err != nil {
		return err
	}
	if status < 200 || 300 <= status {
		return fmt.Errorf("write Grafana %s contact point: HTTP %d: %s", what, status, strings.TrimSpace(string(body)))
	}
	return nil
}

// The heartbeat's webhook. A resolve would reach the check as one more ping,
// so resolve messages are off: a Watchdog that stops is silence.
func watchdogContact(heartbeatUrl string) grafanaContactPoint {
	return grafanaContactPoint{
		Uid:                   WatchdogAlertContactUid,
		Name:                  WatchdogAlertContactName,
		Type:                  "webhook",
		Settings:              map[string]any{"url": heartbeatUrl, "httpMethod": http.MethodPost},
		DisableResolveMessage: true,
	}
}

// The planned contact points with the heartbeat's webhook in place of its
// uid's, or added. Another integration under the heartbeat's name would be
// notified every 5 minutes too, so one is refused rather than kept.
func withWatchdogContact(contacts []grafanaContactPoint, heartbeatUrl string) ([]grafanaContactPoint, error) {
	planned := make([]grafanaContactPoint, 0, len(contacts)+1)
	found := false
	for _, contact := range contacts {
		switch {
		case contact.Uid == WatchdogAlertContactUid:
			if found {
				return nil, errors.New("Grafana Watchdog heartbeat integration identity is duplicated")
			}
			found = true
			planned = append(planned, watchdogContact(heartbeatUrl))
		case contact.Name == WatchdogAlertContactName:
			return nil, errors.New("Grafana Watchdog heartbeat receiver has an integration this reconcile does not manage")
		default:
			planned = append(planned, contact)
		}
	}
	if !found {
		planned = append(planned, watchdogContact(heartbeatUrl))
	}
	return planned, nil
}

// The routes with the Watchdog route first, in place of every top-level route
// to the heartbeat's receiver. First, so no other route takes the Watchdog;
// its matchers take nothing else, the rule's DatasourceError included. The
// Watchdog's alerts from every Grafana are one group.
func withWatchdogRoute(routes []any) []any {
	planned := []any{map[string]any{
		"receiver": WatchdogAlertContactName,
		"object_matchers": [][]string{
			{"alertname", "=", WatchdogAlertName},
			{"service", "=", WatchdogAlertService},
		},
		"group_by":        []string{"alertname"},
		"group_wait":      watchdogGroupWait,
		"group_interval":  watchdogGroupInterval,
		"repeat_interval": watchdogRepeatInterval,
	}}
	for _, value := range routes {
		if route, ok := value.(map[string]any); ok && route["receiver"] == WatchdogAlertContactName {
			continue
		}
		planned = append(planned, value)
	}
	return planned
}

// The settlement pages' Slack integration: the default webhook, with a
// mention of the channel so a page reaches every member's devices.
func settlementPageContact(slackWebhookUrl string) grafanaContactPoint {
	return grafanaContactPoint{
		Uid:                   SettlementPageAlertContactUid,
		Name:                  SettlementPageAlertContactName,
		Type:                  "slack",
		Settings:              map[string]any{"url": slackWebhookUrl, "mentionChannel": "channel"},
		DisableResolveMessage: false,
	}
}

// The settlement pages' email integration: the same pages as the Slack one,
// through the same route and its hourly repeat. Resolve messages stay on, as
// Slack's do, so the inbox also hears that a page cleared.
func settlementPageEmailContact(addresses []string) grafanaContactPoint {
	return grafanaContactPoint{
		Uid:                   SettlementPageEmailContactUid,
		Name:                  SettlementPageAlertContactName,
		Type:                  "email",
		Settings:              map[string]any{"addresses": strings.Join(addresses, ";")},
		DisableResolveMessage: false,
	}
}

// The planned contact points with the settlement page integrations in place
// of their uids', or added: the Slack one always, the email one with
// addresses. Without addresses, an email integration an earlier reconcile
// wrote is kept as it is. Another integration under the receiver's name would
// be notified of every settlement page too, so one is refused rather than
// kept.
func withSettlementPageContact(contacts []grafanaContactPoint, slackWebhookUrl string, emailAddresses []string) ([]grafanaContactPoint, error) {
	planned := make([]grafanaContactPoint, 0, len(contacts)+2)
	slackFound, emailFound := false, false
	for _, contact := range contacts {
		switch {
		case contact.Uid == SettlementPageAlertContactUid:
			if slackFound {
				return nil, errors.New("Grafana settlement page integration identity is duplicated")
			}
			slackFound = true
			planned = append(planned, settlementPageContact(slackWebhookUrl))
		case contact.Uid == SettlementPageEmailContactUid:
			if emailFound {
				return nil, errors.New("Grafana settlement page email integration identity is duplicated")
			}
			emailFound = true
			if len(emailAddresses) == 0 {
				planned = append(planned, contact)
			} else {
				planned = append(planned, settlementPageEmailContact(emailAddresses))
			}
		case contact.Name == SettlementPageAlertContactName:
			return nil, errors.New("Grafana settlement page receiver has an integration this reconcile does not manage")
		default:
			planned = append(planned, contact)
		}
	}
	if !slackFound {
		planned = append(planned, settlementPageContact(slackWebhookUrl))
	}
	if !emailFound && 0 < len(emailAddresses) {
		planned = append(planned, settlementPageEmailContact(emailAddresses))
	}
	return planned, nil
}

// The settlement page addresses: one or more bare addresses, split as
// Grafana's email integration splits them (";", "," or a newline), each once.
// The error never quotes the value, which is private.
func parseSettlementPageEmail(value string) ([]string, error) {
	invalid := errors.New(`alerts.settlement_page_email must be one or more bare email addresses, separated by ";"`)
	addresses := []string{}
	seen := map[string]bool{}
	for _, part := range strings.FieldsFunc(value, func(r rune) bool { return r == ';' || r == ',' || r == '\n' }) {
		address := strings.TrimSpace(part)
		if address == "" {
			continue
		}
		parsed, err := mail.ParseAddress(address)
		if err != nil || parsed.Name != "" || parsed.Address != address {
			return nil, invalid
		}
		if !seen[address] {
			seen[address] = true
			addresses = append(addresses, address)
		}
	}
	if len(addresses) == 0 {
		return nil, invalid
	}
	return addresses, nil
}

// Grafana's email transport as its settings report it: whether its [smtp]
// section is enabled. Grafana sends no email without it, and the contact
// point API accepts an email integration either way. Read-only, and never an
// error: a response that cannot be read is EmailTransportUnknown.
func (self *grafanaProvisioningClient) emailTransport(ctx context.Context) string {
	status, body, err := self.request(ctx, http.MethodGet, "/api/admin/settings", nil)
	if err != nil || status != http.StatusOK {
		return EmailTransportUnknown
	}
	var settings struct {
		Smtp map[string]any `json:"smtp"`
	}
	if err := json.Unmarshal(body, &settings); err != nil {
		return EmailTransportUnknown
	}
	enabled, ok := settings.Smtp["enabled"].(string)
	if !ok {
		return EmailTransportUnknown
	}
	// the values Grafana's ini reader takes as a bool
	switch strings.ToLower(strings.TrimSpace(enabled)) {
	case "true", "t", "1", "yes", "y", "on":
		return EmailTransportEnabled
	case "false", "f", "0", "no", "n", "off", "":
		return EmailTransportDisabled
	default:
		return EmailTransportUnknown
	}
}

// The routes with the page routes first, the settlement page route and then
// the validator page route, in place of every top-level route to their
// receiver. First, so no manual route takes a settlement or validator page;
// withWatchdogRoute then puts the Watchdog's before them. Their matchers
// exclude sim-latency, so they never shadow the competition route, and their
// services are disjoint, so their order between them does not matter.
func withPageRoutes(routes []any) []any {
	planned := []any{
		map[string]any{
			"receiver": SettlementPageAlertContactName,
			"object_matchers": [][]string{
				{"service", "=~", SettlementPageAlertServices},
				{"severity", "=", "page"},
			},
			"group_by":        []string{"alertname", "epoch", "step"},
			"group_wait":      settlementPageGroupWait,
			"group_interval":  settlementPageGroupInterval,
			"repeat_interval": settlementPageRepeatInterval,
		},
		map[string]any{
			"receiver": SettlementPageAlertContactName,
			"object_matchers": [][]string{
				{"service", "=~", ValidatorPageAlertServices},
				{"severity", "=", "page"},
			},
			"group_by":        []string{"alertname"},
			"group_wait":      settlementPageGroupWait,
			"group_interval":  settlementPageGroupInterval,
			"repeat_interval": settlementPageRepeatInterval,
		},
	}
	for _, value := range routes {
		if route, ok := value.(map[string]any); ok && route["receiver"] == SettlementPageAlertContactName {
			continue
		}
		planned = append(planned, value)
	}
	return planned
}

// Planning and the existing native upsert share exactly one managed integration shape.
func defaultSlackContact(slackWebhookUrl string) grafanaContactPoint {
	return grafanaContactPoint{
		Uid:                   DefaultAlertContactUid,
		Name:                  DefaultAlertContactName,
		Type:                  "slack",
		Settings:              map[string]any{"url": slackWebhookUrl},
		DisableResolveMessage: false,
	}
}

// Plans the managed change without mutations so reachability is proved before even a contact write.
func (self *grafanaProvisioningClient) competitionPolicy(ctx context.Context, defaultReceiver string) (map[string]any, string, error) {
	status, body, err := self.request(ctx, http.MethodGet, "/api/v1/provisioning/policies", nil)
	if err != nil {
		return nil, "", err
	}
	if status != http.StatusOK {
		return nil, "", fmt.Errorf("read Grafana notification policy: HTTP %d", status)
	}
	policy := map[string]any{}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(&policy); err != nil {
		return nil, "", fmt.Errorf("decode Grafana notification policy: %w", err)
	}
	var trailing any
	if decoder.Decode(&trailing) != io.EOF {
		return nil, "", errors.New("Grafana notification policy has trailing JSON")
	}
	previousDefaultReceiver, ok := policy["receiver"].(string)
	if !ok || previousDefaultReceiver == "" {
		return nil, "", errors.New("Grafana notification policy has no default receiver")
	}
	routes := []any{}
	if value, ok := policy["routes"]; ok {
		var routesOk bool
		routes, routesOk = value.([]any)
		if !routesOk {
			return nil, "", errors.New("Grafana notification policy routes are malformed")
		}
	}
	kept := make([]any, 0, len(routes)+1)
	for _, route := range routes {
		if !managedCompetitionRoute(route) {
			kept = append(kept, route)
		}
	}
	kept = append(kept, map[string]any{
		"receiver": DefaultAlertContactName,
		"object_matchers": [][]string{
			{"service", "=", "sim-latency"},
			{"severity", "=~", "warn|page"},
		},
	})
	policy["routes"] = kept
	if defaultReceiver != "" {
		policy["receiver"] = defaultReceiver
	}
	return policy, previousDefaultReceiver, nil
}

// Commits only a completely validated plan; caller validation also precedes any native contact upsert.
func (self *grafanaProvisioningClient) writeCompetitionPolicy(ctx context.Context, policy map[string]any) error {
	status, body, err := self.request(ctx, http.MethodPut, "/api/v1/provisioning/policies", policy)
	if err != nil {
		return err
	}
	if status < 200 || 300 <= status {
		return fmt.Errorf("write Grafana notification policy: HTTP %d: %s", status, strings.TrimSpace(string(body)))
	}
	return nil
}

// Only exact canonical old-email/new-main signatures are controller-owned;
// extra matchers, grouping, timing, continuation or child routes are manual.
func managedCompetitionRoute(value any) bool {
	route, ok := value.(map[string]any)
	if !ok || len(route) != 2 {
		return false
	}
	receiver, _ := route["receiver"].(string)
	if receiver != CompetitionAlertContactName && receiver != DefaultAlertContactName {
		return false
	}
	matchers, ok := route["object_matchers"].([]any)
	if !ok || len(matchers) != 2 {
		return false
	}
	service, severity := false, false
	for _, matcherValue := range matchers {
		matcher, ok := matcherValue.([]any)
		if !ok || len(matcher) != 3 {
			return false
		}
		name, _ := matcher[0].(string)
		operator, _ := matcher[1].(string)
		value, _ := matcher[2].(string)
		switch {
		case !service && name == "service" && operator == "=" && value == "sim-latency":
			service = true
		case !severity && name == "severity" && operator == "=~" && value == "warn|page":
			severity = true
		default:
			return false
		}
	}
	return service && severity
}

func (self *grafanaProvisioningClient) request(ctx context.Context, method string, requestPath string, requestBody any) (int, []byte, error) {
	var encoded []byte
	headers := map[string]string{"Accept": "application/json"}
	if requestBody != nil {
		var err error
		encoded, err = json.Marshal(requestBody)
		if err != nil {
			return 0, nil, err
		}
		headers["Content-Type"] = "application/json"
		headers["X-Disable-Provenance"] = "true"
	}
	// retries the load balancer's 429 (and 502-504 for GET); see grafanaSend
	statusCode, body, err := grafanaSend(ctx, self.http, method, self.baseUrl+requestPath, self.username, self.password, encoded, headers, int64(alertRoutingResponseLimit))
	if errors.Is(err, errGrafanaResponseTooLarge) {
		return 0, nil, errors.New("Grafana provisioning response exceeded the size limit")
	}
	return statusCode, body, err
}

func boundedErrorBody(body []byte) string {
	const limit = 512
	message := strings.TrimSpace(string(body))
	if limit < len(message) {
		message = message[:limit]
	}
	return message
}

// An error leaving an exported function: redacted of each credential url
// first, then bounded.
func boundaryError(err error, secretUrls ...string) error {
	message := redactSlackWebhook(err.Error(), secretUrls...)
	if alertRoutingErrorLimit < len(message) {
		message = strings.ToValidUTF8(message[:alertRoutingErrorLimit], "")
	}
	return errors.New(message)
}
