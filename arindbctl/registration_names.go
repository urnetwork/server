package main

// ARIN's bulk Whois has no descr lines, but every network has its own name and
// a direct owner: the organization or, for a simple reassignment, the
// customer. Access ISPs register their hosting, colocation and server customers
// as reassignments under exactly those names, so the network name and the
// direct owner's name are read together under the token rules of the other
// registries' objects (registryAssignmentNameEvidence): a hosting token without
// an access token names hosting. Only direct ARIN registrations are read; a
// referral or registry record describes another registry, not a use.
//
// The finding is the most-specific registration's, because a child
// allocation replaces its parent's facts in the registration database: a DSL
// pool reassigned inside a block named for hosting keeps its own name. Like
// the other registries' objects it withholds the identified-ISP inference
// (augmentSubscriberDatabase) rather than excluding the space, and leaves
// reviewed registration decisions, exclusions and risk unchanged.
func arinRegistrationNameKind(networkName string, ownerName string) string {
	evidence := registryAssignmentNameEvidence{}
	evidence.add(networkName)
	evidence.add(ownerName)
	return evidence.kind()
}

// Which name carries the hosting token. A reassignment customer can be a
// private person, so a record keeps the network name and this source, never
// the owner's name; the owner handle already identifies the registration.
func arinRegistrationHostingNameSource(networkName string, ownerName string) string {
	network := registryAssignmentNameEvidence{}
	network.add(networkName)
	if network.kind() == "hosting" {
		return "network"
	}
	return "owner"
}

// The record fields of a hosting-named registration. The network name is
// bounded like the other registries' netnames.
const (
	registrationNameKindKey          = "registration_name_kind"
	registrationHostingNameKey       = "registration_hosting_name"
	registrationHostingNameSourceKey = "registration_hosting_name_source"
	registrationNameLimit            = 64
)

// The registry_assignment_source of a withheld inference whose most-specific
// ARIN registration is hosting-named.
const arinRegistryAssignmentSource = "arin"
