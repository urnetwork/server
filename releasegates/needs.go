package releasegates

// What the gates need before they open, each by a short name, with who brings it and how it is seen.

import (
	"fmt"
	"strings"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
)

// One thing that has to be there first.
type Need struct {
	// what it is, for a person
	Text string
	// who brings it
	Who string
	// Looks it up: whether it is there, and what is missing. Nil for what only a person can see, which release.yml says.
	look func(facts *Facts) (missing string)
}

const (
	whoOwner    = "the owner"
	whoOperator = "the operator"
	whoCounsel  = "the owner's counsel"
)

// By name.
var Needs = map[string]*Need{
	"new_servers":  {Text: "every host of api, connect, taskworker, evs, gkm, sockets, dns, compute and the edges runs this release (warpctl ls versions <env>)", Who: whoOperator},
	"own_networks": {Text: "our own test networks went through every page with everything open, on this day or the day before", Who: whoOwner},

	"storage_computers": {Text: "the storage computers and each service's user there", Who: whoOwner, look: files("file-clusters-api.yml", "file-clusters-evs.yml", "file-clusters-gkm.yml", "file-clusters-taskworker.yml", "evs-receipt-keys.json")},
	"evs_blocks":        {Text: "`blocks` in evs' line", Who: whoOperator, look: lookEvsBlocks},
	"storage_checked":   {Text: "filecluster-suite passed on the storage computers, and file_clusters in sidecar.yml says so", Who: whoOperator, look: lookFileClusters},
	"storage_home":      {Text: "a build with which people bring their storage home", Who: "the build", look: lookStorageHome},
	"auth_features":     {Text: "auth_features names every feature of this release for each of the five services", Who: whoOperator, look: lookAuthFeatures},

	"push_keys":            {Text: "Apple's push key and Google's Firebase account in wake-vendors.yml (OWNER-STEPS.md, N13)", Who: whoOwner, look: lookPushKeys},
	"zone_keys":            {Text: "the zone's keys from the ceremony with two people, and the edges' credentials", Who: whoOwner, look: files("dns-zsk.private", "internal-dnsedge.yml", "internal-verify.yml", "internal-gate-dns.yml")},
	"zone_answers":         {Text: "each edge host's signer runs, and the zone answers at two of our addresses", Who: whoOperator},
	"edge_network":         {Text: "the account urnetwork_edge, and its network in sidecar.yml's urnetwork_edge", Who: whoOwner, look: lookEdgeNetwork},
	"certificate_accounts": {Text: "an account at one certificate company at least", Who: whoOwner, look: lookCertificateAccounts},
	"mail_certificate":     {Text: "our own certificate for the mail servers' names (warpctl certs issue <env>)", Who: whoOperator, look: files("platform-mail.pem", "platform-mail.key", "internal-gate-mxedge.yml")},
	"mail_computers":       {Text: "the sending addresses with their names in smtpedge.yml", Who: whoOwner, look: configFiles("smtpedge.yml")},
	"port_25":              {Text: "the provider opened port 25 for the sending addresses and set their reverse names", Who: "the owner, and the provider of the addresses"},

	"compute_files":  {Text: "the compute service's own files", Who: whoOwner, look: files("compute-providers.yml", "internal-gate-compute.yml")},
	"search_files":   {Text: "the paying wallet's keys, the signer's two computers and their database (OWNER-ONLY.md, \"To open web search\")", Who: whoOwner, look: files("searchsigner-keys.yml", "searchsigner-server.yml", "searchsigner-base.yml", "compute-searchsigner-client.yml", "pg-searchsigner.yml", "redis-searchsigner.yml")},
	"search_letters": {Text: "Brave and Parallel answered our letters with yes", Who: "Brave, Parallel, and the owner who asks them"},
	"search_trial":   {Text: "the paid trial passed for the engines that searchsigner.yml has on", Who: whoOwner},

	"contract_files": {Text: "connect's credential at api, on every connect host", Who: whoOperator, look: files("internal-gate-connect.yml", "internal-gate-verify.yml")},
	"contract_block": {Text: "one connect block has served with the gate on, a plain VPN and two devices of a test account over it", Who: whoOperator},
	"contract_speed": {Text: "the speed test of contracts passed (RELEASE-ORDER.md, 8.2)", Who: "the builder"},

	"api_build":       {Text: "an api built with API_ENROLLMENT := open", Who: "the build", look: lookEnrollment},
	"limited_sign_in": {Text: "full_sign_ins_since in sidecar.yml, a moment that has passed, with ur.io's limited sign-in on every host before it", Who: whoOperator, look: lookFullSignIns},
	"clean_apps":      {Text: "the desktop apps, the browser extension and ur of this release are out in every store", Who: "the owner, and the stores that review them"},
	"counsel_holds":   {Text: "the owner's counsel confirmed the orders to keep records", Who: whoCounsel},
}

// The vault's files by name. None is opened.
func files(names ...string) func(facts *Facts) string {
	return func(facts *Facts) string {
		return missingFiles(facts.VaultFile, "the vault", names)
	}
}

func configFiles(names ...string) func(facts *Facts) string {
	return func(facts *Facts) string {
		return missingFiles(facts.ConfigFile, "the config", names)
	}
}

func missingFiles(look func(name string) (byteCount int64, there bool), where string, names []string) string {
	missing := []string{}
	for _, name := range names {
		if byteCount, there := look(name); !there || byteCount == 0 {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return where + " lacks " + strings.Join(missing, ", ")
}

func lookEvsBlocks(facts *Facts) string {
	if _, ok := facts.Next.EvsBlocks(); ok {
		return ""
	}
	if facts.EvsBlocks <= 0 {
		return "the line has none, and services.yml has no evs block"
	}
	return fmt.Sprintf("the line has none; by services.yml it is `blocks: %d`", facts.EvsBlocks)
}

func lookFileClusters(facts *Facts) string {
	if len(facts.FileClusters) == 0 {
		return "file_clusters is not in the file, so nothing is deleted for real"
	}
	for _, id := range facts.FileClusters {
		if cluster, ok := facts.Next.FileCluster(id); !ok || cluster.SettlePassedBuild == "" || cluster.HddCapacityOps <= 0 {
			return "the cluster " + id + " has no build that passed, or no measured speed"
		}
	}
	return ""
}

func lookStorageHome(facts *Facts) string {
	if facts.StorageHome {
		return ""
	}
	return "this build lets nobody bring storage home, so its files would be deleted with no way to keep them"
}

func lookAuthFeatures(facts *Facts) string {
	lacking := []string{}
	for _, service := range []string{"api", server.SidecarGateEvs, server.SidecarGateGkm, server.SidecarGateMxedge, server.SidecarGateCompute} {
		if features := sidecar.AuthFeaturesImplemented() &^ facts.Next.ServiceAuthFeatures(service); features != 0 {
			lacking = append(lacking, fmt.Sprintf("%s lacks %s", service, features))
		}
	}
	return strings.Join(lacking, "; ")
}

// An empty `{}` keeps the taskworker's fragment whole until the accounts exist.
func lookPushKeys(facts *Facts) string {
	if byteCount, there := facts.VaultFile("wake-vendors.yml"); !there || byteCount < 64 {
		return "wake-vendors.yml has no key"
	}
	return ""
}

func lookEdgeNetwork(facts *Facts) string {
	if _, ok := facts.Next.UrnetworkEdge(); ok {
		return ""
	}
	return "sidecar.yml has no urnetwork_edge"
}

func lookCertificateAccounts(facts *Facts) string {
	if missing := missingFiles(facts.VaultFile, "the vault", []string{"internal-certs.yml"}); missing != "" {
		return missing
	}
	for _, name := range []string{"certs-account-letsencrypt.yml", "certs-account-gts.yml", "certs-account-zerossl.yml"} {
		if byteCount, there := facts.VaultFile(name); there && byteCount != 0 {
			return ""
		}
	}
	return "the vault has no account at a certificate company"
}

func lookEnrollment(facts *Facts) string {
	if facts.EnrollBuild {
		return ""
	}
	return "cli/api/enrollment.mk says closed"
}

func lookFullSignIns(facts *Facts) string {
	if _, ok := facts.Next.FullSignInsSince(facts.Now); ok {
		return ""
	}
	return "it is not in the file, or still to come"
}
