// Package releasegates is the list of everything the release opens and of what each gate needs first, in one place: the
// lines of config/<env>/sidecar.yml, the two of dns.yml and searchsigner.yml beside it, the orders to keep records, and
// enrollment at api. `sidecarctl release gates` asks it; no service does.
//
// The first release opens everything for everybody on one day, our own test networks some hours earlier (owner decisions
// 1580 and 1588), so the list holds no share of the networks and no "later". A gate may still have to wait for something
// that a person brings, a key, a host, an answer of another company. That need stands here by name with who brings it,
// and a file that opens the gate without it is refused.
//
// A need is seen in the vault's file names, in the config or in the program itself. One that only a person can see stands
// in config/<env>/release.yml with their name and the day. No secret is opened and no host is reached.
package releasegates

import "slices"

// How far one line of the config opens.
type Reach int

const (
	Closed Reach = iota
	// for the networks that the line names, our own test networks
	Listed
	// for a share of the networks by percent, which no release opens to
	Share
	Everybody
)

// One gate of the release.
type Gate struct {
	// as the file spells it
	Name string
	// the file of config/<env> that has it
	File string
	// what a person has once it is open
	Gives string
	// the gates that have to be open as far as this one
	After []string
	// the names of what has to be there first (needs.go)
	Needs []string
	// what is needed only once it opens for everybody
	NeedsForAll []string
	// how it is closed in an accident, who does it and how fast
	Brake string
}

const (
	SidecarFile      = "sidecar.yml"
	DnsFile          = "dns.yml"
	SearchSignerFile = "searchsigner.yml"
	AbuseFile        = "abuse.yml"
	// what a person says is there (confirmed.go)
	ConfirmedFile = "release.yml"
)

// The gates that no switch of sidecar.yml is, by their own names.
const (
	GateDelegated = "delegated"
	GateSearch    = "signing_enabled"
	GateHolds     = "holds_enabled"
	// full_sign_ins_since for everybody, in an api built with API_ENROLLMENT := open; preview_networks for our own
	GateEnroll   = "enrollment"
	GateGrace    = "downgrade_grace"
	GateDeletion = "format2 purge and drop"
)

const liveSwitch = "whoever is on duty: warpctl switches close <env> %s --why=<why>, within a minute"

// Every gate, in the order in which they open where one waits for another.
var Gates = []Gate{
	{Name: "push", File: SidecarFile, Gives: "a device hears at once of a change on another one", Needs: []string{"new_servers"}, Brake: liveSwitch},
	{Name: "wake", File: SidecarFile, Gives: "a closed phone hears of a mail or an approval", Needs: []string{"new_servers", "push_keys"}, Brake: liveSwitch},
	{Name: "bridge", File: SidecarFile, Gives: "one's own devices reach each other's names and ports", Needs: []string{"new_servers"}, Brake: liveSwitch},
	{Name: "gkm", File: SidecarFile, Gives: "the keys of what our servers store", Needs: []string{"new_servers", "storage_computers"}, NeedsForAll: []string{"own_networks"}, Brake: liveSwitch},
	{Name: "format2", File: SidecarFile, Gives: "the storage format of this release, without which no key, calendar or sign-in is saved", Needs: []string{"new_servers"}, Brake: "none: an older format is no way back"},
	{Name: "evs", File: SidecarFile, Gives: "storage with us", After: []string{"gkm", "format2"}, Needs: []string{"new_servers", "storage_computers", "evs_blocks", "auth_features"}, NeedsForAll: []string{"own_networks"},
		Brake: "whoever is on duty: warpctl switches close <env> evs.writes --why=<why>, within a minute; files are still read"},
	{Name: GateDeletion, File: SidecarFile, Gives: "what a person deletes is gone and counts no more", After: []string{"evs"}, Needs: []string{"storage_checked"},
		Brake: "whoever is on duty: warpctl switches close <env> format2.deletes --why=<why>, within a minute, and nothing more is deleted"},
	{Name: "sockets", File: SidecarFile, Gives: "published pages, mail and webhooks reach a device", Needs: []string{"new_servers"}, NeedsForAll: []string{"own_networks"}, Brake: liveSwitch},
	{Name: "dns", File: SidecarFile, Gives: "names of one's own under our zone", Needs: []string{"new_servers", "zone_keys"}, Brake: "whoever is on duty: warpctl switches close <env> dns.writes --why=<why>, within a minute; the names go on answering"},
	{Name: "dnsedge", File: SidecarFile, Gives: "our edges answer the zone", After: []string{"dns"}, Needs: []string{"new_servers", "zone_keys", "zone_answers"}, Brake: "the operator: the line, and each connect block starts again"},
	{Name: GateDelegated, File: DnsFile, Gives: "a Team sets one entry for its mail domain in place of many", After: []string{"dns", "dnsedge"}, Needs: []string{"new_servers"}, Brake: "the operator: the line, and dns and connect start again"},
	{Name: "tlsedge", File: SidecarFile, Gives: "a published name answers its visitors", After: []string{"sockets", "dns"}, Needs: []string{"new_servers", "edge_network"}, NeedsForAll: []string{"own_networks"}, Brake: liveSwitch},
	{Name: "certs", File: SidecarFile, Gives: "a certificate for a person's own domain", After: []string{"tlsedge"}, Needs: []string{"new_servers", "certificate_accounts"}, Brake: liveSwitch},
	{Name: "mxedge", File: SidecarFile, Gives: "mail from outside arrives", After: []string{"sockets", "dns"}, Needs: []string{"new_servers", "edge_network", "mail_certificate"}, NeedsForAll: []string{"own_networks"}, Brake: liveSwitch},
	{Name: "smtpedge", File: SidecarFile, Gives: "mail goes out to the internet", After: []string{"mxedge"}, Needs: []string{"new_servers", "edge_network", "mail_computers", "port_25"}, NeedsForAll: []string{"own_networks"}, Brake: liveSwitch},
	{Name: "compute", File: SidecarFile, Gives: "one's own provider keys; and the models, computers and searches of each seller that is open", Needs: []string{"new_servers", "compute_files"}, NeedsForAll: []string{"own_networks"}, Brake: liveSwitch},
	{Name: GateSearch, File: SearchSignerFile, Gives: "web search", After: []string{"compute"}, Needs: []string{"search_files", "search_letters", "search_trial"},
		Brake: "the owner or the builder: signing_enabled: false, and searchsigner starts again; no money leaves then"},
	{Name: "acl_contract_gate", File: SidecarFile, Gives: "our servers hold a Team's access rules, and sharing with other networks works", Needs: []string{"new_servers", "contract_files", "contract_block"},
		Brake: "the operator: the line, and connect starts again block by block; the devices go on checking by themselves"},
	{Name: "escrow_draw_order", File: SidecarFile, Gives: "a Team's credit is used in the promised order", Needs: []string{"new_servers", "contract_speed"}, Brake: "whoever is on duty: warpctl switches close <env> escrow_draw_order --why=<why>, only until the first Team is sold"},
	{Name: "storage_move", File: SidecarFile, Gives: "a network moves its storage to our servers, as a paid plan with storage needs", After: []string{"evs", "gkm"}, Needs: []string{"new_servers"}, Brake: liveSwitch},
	{Name: GateGrace, File: SidecarFile, Gives: "a person is told before files are deleted after a plan's end, and they are deleted then", After: []string{"evs"}, Needs: []string{"storage_home"}, Brake: "whoever is on duty: warpctl switches close <env> downgrade_grace --why=<why>, within a minute; nothing is sent or deleted"},
	{Name: "availability", File: SidecarFile, Gives: "every app says that Sidecar can be set up", After: []string{"evs", "gkm", "sockets", "dns", "mxedge", "push"}, Needs: []string{"new_servers", "auth_features"}, Brake: liveSwitch},
	{Name: GateEnroll, File: SidecarFile, Gives: "everybody can set up a device", After: []string{"availability", "evs", "gkm", "sockets", "dns", "mxedge"}, Needs: []string{"auth_features"}, NeedsForAll: []string{"own_networks", "api_build", "limited_sign_in", "clean_apps"},
		Brake: "none: it never closes again, since networks that have devices could add and renew none"},
	{Name: GateHolds, File: AbuseFile, Gives: "we can keep data that a court orders us to keep", Needs: []string{"counsel_holds"}, Brake: "the owner: holds_enabled: false"},
}

// The gates that open by network, which a file for our own test networks names them in.
var byNetwork = []string{"evs", "format2", "gkm", "sockets", "tlsedge", "mxedge", "smtpedge", "compute"}

// The gate of that name, nil for none.
func GateOf(name string) *Gate {
	i := slices.IndexFunc(Gates, func(gate Gate) bool { return gate.Name == name })
	if i < 0 {
		return nil
	}
	return &Gates[i]
}
