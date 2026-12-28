package model

// What is told about a name (sidecar DESIGN-NAMES.md S8 and sections 3 and 4): a mail in the reader's language to every
// Owner and Admin of the network, or to the address a claimant without an account gave, and a prompt to the network's
// devices, whose apps read GET /network/name. Each is owed in the transaction of the step it tells of. The words are
// controller/network_name_notice.go's.
//
// No mail goes to an address under the name it is about: whoever gets the name next must not be who reads it.

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"

	"github.com/urnetwork/server"
)

const NetworkNameNoticeTemplateName = "network_name_notice"

const (
	// the holder: an X claim waits, a person decides about one, the last days, it ended, the name went, and an address
	// without its name went
	NetworkNameNoticeClaimed       = "claimed"
	NetworkNameNoticeClaimedPerson = "claimed_person"
	NetworkNameNoticeRemind        = "remind"
	NetworkNameNoticeClaimEnded    = "claim_ended"
	NetworkNameNoticeMovedFrom     = "moved_from"
	NetworkNameNoticeMovedAddress  = "moved_address"
	// the holder: a claim by right, a report's decision, another name because of one, and a name out of public lists
	NetworkNameNoticeCaseNotice = "case_notice"
	NetworkNameNoticeRename     = "rename"
	NetworkNameNoticeRenamed    = "renamed"
	NetworkNameNoticeHidden     = "hidden"

	// the claimant
	NetworkNameNoticeMovedTo    = "moved_to"
	NetworkNameNoticeLapsed     = "lapsed"
	NetworkNameNoticeCaseOpened = "case_opened"
	NetworkNameNoticeCasePerson = "case_person"
	NetworkNameNoticeAsk        = "ask"
	NetworkNameNoticeIncomplete = "incomplete"
	NetworkNameNoticeTake       = "take"
	// the claim that is still open, and what was done with the link of a mail (Reason: the act)
	NetworkNameNoticeCaseAgain = "case_again"
	NetworkNameNoticeActed     = "acted"

	// either side
	NetworkNameNoticeMessage  = "message"
	NetworkNameNoticeUpheld   = "upheld"
	NetworkNameNoticeRefused  = "refused"
	NetworkNameNoticeAppealed = "appealed"
	NetworkNameNoticeReversed = "reversed"
	NetworkNameNoticeKept     = "kept"

	// who sent a report
	NetworkNameNoticeReportDecided = "report_decided"
)

// One notice, as the outbox keeps it.
type NetworkNameNotice struct {
	Kind string `json:"kind"`
	// the network it goes to, whose language is read when it is sent. Without one, Locale is the form's
	NetworkId *server.Id `json:"network_id,omitempty"`
	Locale    string     `json:"locale,omitempty"`
	// the side it goes to
	Role string `json:"role,omitempty"`
	// it goes to the address of a form: the link to the case has the case's key
	Keyed bool `json:"keyed,omitempty"`

	Name     string `json:"name"`
	NextName string `json:"next_name,omitempty"`
	DateMs   int64  `json:"date_ms,omitempty"`
	// a NetworkNameReason* value
	Reason string `json:"reason,omitempty"`
	CaseId string `json:"case_id,omitempty"`
	// the team's words
	Text       string   `json:"text,omitempty"`
	Ground     string   `json:"ground,omitempty"`
	Mark       string   `json:"mark,omitempty"`
	MarkOffice string   `json:"mark_office,omitempty"`
	MarkNumber string   `json:"mark_number,omitempty"`
	Links      []string `json:"links,omitempty"`
	Category   string   `json:"category,omitempty"`
	// a decision that may be appealed until then
	AppealMs int64 `json:"appeal_ms,omitempty"`
}

// Prompts a network's devices to read its name again. The controller sets it (controller/network_name_notice.go); a
// process without it prompts nobody, and the apps read at their next turn.
var networkNameHint atomic.Pointer[func(networkId server.Id)]

func SetNetworkNameHint(hint func(networkId server.Id)) {
	networkNameHint.Store(&hint)
}

func hintNetworkNameInTx(tx server.PgTx, networkId server.Id) {
	server.AddTxPostCommit(tx, "network_name_hint:"+networkId.String(), func() any {
		if hint := networkNameHint.Load(); hint != nil {
			(*hint)(networkId)
		}
		return nil
	})
}

// Whether an address is under a name that is moving, in any root.
func underNetworkName(address string, name string) bool {
	domain := strings.ToLower(address[strings.LastIndex(address, "@")+1:])
	if root := DnsUserRoot(); root != "" {
		host := name + "." + dnsHostRoot(root)
		return domain == host || strings.HasSuffix(domain, "."+host)
	}
	return false
}

// Owes the notice to everybody who decides for the network, once for the step that key names, and prompts its devices.
// A nil network is nobody.
func oweNetworkNameNoticeInTx(ctx context.Context, tx server.PgTx, networkId *server.Id, notice *NetworkNameNotice, key string) {
	if networkId == nil {
		return
	}
	notice.NetworkId = networkId
	addresses := securityNoticeAuthorityRecipientsInTx(ctx, tx, *networkId)
	addNetworkNameNoticeInTx(ctx, tx, networkId, addresses, notice, key+":"+networkId.String())
	hintNetworkNameInTx(tx, *networkId)
}

func addNetworkNameNoticeInTx(ctx context.Context, tx server.PgTx, networkId *server.Id, addresses []string, notice *NetworkNameNotice, key string) {
	templateJson, err := json.Marshal(notice)
	server.Raise(err)
	for _, address := range addresses {
		if underNetworkName(address, notice.Name) {
			continue
		}
		AddAccountMessageInTx(ctx, tx, &AccountMessageArgs{
			Key:          notice.Kind + ":" + key + ":" + address,
			NetworkId:    networkId,
			UserAuth:     address,
			TemplateName: NetworkNameNoticeTemplateName,
			TemplateJson: string(templateJson),
		})
	}
}

// Owes a side of a case its notice: the claimant at the address of its form where it gave one, any other side at its
// network's.
func oweNetworkNameCaseNoticeInTx(ctx context.Context, tx server.PgTx, nameCase *NetworkNameCase, role string, notice *NetworkNameNotice, key string) {
	notice.Name = nameCase.NetworkName
	notice.CaseId = nameCase.CaseId.String()
	notice.Role = role
	key = notice.CaseId + ":" + key
	if role == NetworkNameCaseRoleHolder {
		oweNetworkNameNoticeInTx(ctx, tx, nameCase.HolderNetworkId, notice, key)
		return
	}
	if nameCase.ContactEmail == "" {
		oweNetworkNameNoticeInTx(ctx, tx, nameCase.ClaimantNetworkId, notice, key)
		return
	}
	notice.Keyed = true
	notice.Locale = nameCase.ContactLocale
	addNetworkNameNoticeInTx(ctx, tx, nil, []string{nameCase.ContactEmail}, notice, key)
	if nameCase.ClaimantNetworkId != nil {
		hintNetworkNameInTx(tx, *nameCase.ClaimantNetworkId)
	}
}
