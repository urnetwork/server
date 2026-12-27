//go:build sidecar_pending

package model

// What the keys in a case's mails open, what a device's token doesn't, and that nobody can shut a claimant out (sidecar
// DESIGN-NAMES.md, section 3).

import (
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

const testNetworkNameClaimantEmail = "claimant@names.example"

// Claims the name by right, as reader and with the address of whoever fills the form.
func (self *testNetworkNames) sendRights(reader *NetworkNameCaseReader, name string, email string) (server.Id, error) {
	return FileNetworkNameRights(self.ctx, &NetworkNameRightsArgs{
		ActId: server.NewId().String(), Name: name, Ground: NetworkNameGroundRegistered, Mark: "Synthetic Mark", MarkOffice: "Synthetic Office",
		MarkNumber: "SYN-1", Text: "Synthetic words.", ClaimantName: "Synthetic Claimant", ContactEmail: email,
	}, reader, self.now)
}

// The kinds of the notices an address without a network was sent, in their order.
func (self *testNetworkNames) mails(address string) (kinds []string) {
	server.Db(self.ctx, func(conn server.PgConn) {
		result, err := conn.Query(self.ctx, `
			SELECT template_json::jsonb->>'kind' FROM account_message_outbox
			WHERE network_id IS NULL AND user_auth = $1 AND template_name = $2
			ORDER BY create_time
		`, address, NetworkNameNoticeTemplateName)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var kind string
				server.Raise(result.Scan(&kind))
				kinds = append(kinds, kind)
			}
		})
	})
	return
}

// A device's token, which a network gives to devices, agents and an app's users, and an API key, whatever it may do, are
// nobody in a name's cases, though each has the owner's user id.
func TestNetworkNameDeviceTokenDecidesNothing(t *testing.T) {
	runTestNetworkNames(t, func(t testing.TB, names *testNetworkNames) {
		caseId := names.fileRights(t)
		clientId := server.NewId()
		device := session.Testing_CreateClientSession(names.ctx, &session.ByJwt{
			NetworkId: names.claimantId, UserId: names.claimantSession.ByJwt.UserId, ClientId: &clientId,
		})
		if NetworkNameActs(device) || !NetworkNameActs(names.claimantSession) {
			t.Fatal("a device's token acts for its network, or the owner doesn't")
		}
		if names.caseView(t, caseId, device) != nil {
			t.Fatal("a device's token reads its network's case")
		}
		_, err := ActInNetworkNameCase(device, &NetworkNameCaseAct{CaseId: caseId, Act: "withdraw", ActId: "device-1"}, NewNetworkNameCaseReader(device, ""), names.now)
		requireNetworkNameRefusal(t, err, NetworkNameErrorNoCase)

		keyId := server.NewId()
		owner := func(apiKeyId *server.Id) *session.ClientSession {
			return session.Testing_CreateClientSession(names.ctx, &session.ByJwt{
				NetworkId: names.claimantId, UserId: names.claimantSession.ByJwt.UserId, ApiKeyId: apiKeyId,
			})
		}
		key, agentKey, token := owner(nil), owner(nil), owner(&keyId)
		key.ApiKeyAuthenticated = true
		agentKey.ApiKeyId = &keyId
		unsigned := owner(nil)
		unsigned.UnsignedIdentity = true
		for what, clientSession := range map[string]*session.ClientSession{
			"an API key": key, "a token of an agent's key": agentKey, "a token made by an API key": token, "an identity nobody signed": unsigned,
		} {
			if names.caseView(t, caseId, clientSession) != nil {
				t.Errorf("%s reads its network's case", what)
			}
			if _, err := names.sendRights(NewNetworkNameCaseReader(clientSession, ""), "ravenhill", testNetworkNameClaimantEmail); err != nil {
				t.Errorf("%s can't claim as anybody can: %v", what, err)
			}
			_, err := ActInNetworkNameCase(clientSession, &NetworkNameCaseAct{CaseId: caseId, Act: "withdraw", ActId: server.NewId().String()}, NewNetworkNameCaseReader(clientSession, ""), names.now)
			requireNetworkNameRefusal(t, err, NetworkNameErrorNoCase)
		}
		if names.caseView(t, caseId, owner(nil)) == nil {
			t.Fatal("the owner's own sign-in doesn't read the case")
		}
	})
}

// A name that waits for a claimant without a network goes only to whoever has the key of the mail that says so. The key in
// every mail before reads and answers, and once a network has the name it only reads. Its owner hears of what it did.
func TestNetworkNameThatWaitsNeedsItsOwnKey(t *testing.T) {
	runTestNetworkNames(t, func(t testing.TB, names *testNetworkNames) {
		caseId, err := names.sendRights(NewNetworkNameCaseReader(nil, ""), "ravenwood", testNetworkNameClaimantEmail)
		requireNoNetworkNameError(t, "the claim without an account", err)
		for _, kind := range []string{NetworkNameCaseEntryRightOk, NetworkNameCaseEntryAuthorityOk} {
			requireNoNetworkNameError(t, kind, NoteNetworkNameCase(names.ctx, testNetworkNameAgent, caseId, kind, "Synthetic check.", nil, names.now))
		}
		requireNoNetworkNameError(t, "telling the holder", TellNetworkNameHolder(names.ctx, testNetworkNameAgent, caseId, names.now))
		names.days(20)
		names.runCases(t)
		requireNoNetworkNameError(t, "the decision", DecideNetworkNameCase(names.ctx, testNetworkNamePerson, &NetworkNameDecision{
			CaseId: caseId, Outcome: NetworkNameDecisionUpheld, Reason: "Synthetic reason.",
		}, names.now))
		names.days(7)
		names.runCases(t)

		read := func(takeKey string) (*NetworkNameCaseReader, *NetworkNameCaseView) {
			reader := NewNetworkNameCaseReader(names.claimantSession, NetworkNameCaseKey(caseId))
			reader.TakeKey = takeKey
			return reader, GetNetworkNameCase(names.ctx, caseId, reader, names.now)
		}
		_, view := read("")
		if view == nil || view.TakeUntil == nil {
			t.Fatalf("the name doesn't wait: %+v", view)
		}
		holdMs := view.TakeUntil.UnixMilli()
		for what, key := range map[string]string{
			"the key of every mail": "", "the case's key again": NetworkNameCaseKey(caseId), "a key of an earlier time": NetworkNameTakeKey(caseId, holdMs-1),
			"another case's key": NetworkNameTakeKey(server.NewId(), holdMs),
		} {
			reader, view := read(key)
			if view.CanTake {
				t.Errorf("%s: the case offers the name", what)
			}
			_, err := ActInNetworkNameCase(names.claimantSession, &NetworkNameCaseAct{CaseId: caseId, Act: "take", ActId: server.NewId().String()}, reader, names.now)
			requireNetworkNameRefusal(t, err, NetworkNameErrorNotAllowed)
		}
		reader, view := read(NetworkNameTakeKey(caseId, holdMs))
		if !view.CanTake {
			t.Fatal("the mail's own key doesn't offer the name")
		}
		_, err = ActInNetworkNameCase(names.claimantSession, &NetworkNameCaseAct{CaseId: caseId, Act: "take", ActId: "take-1"}, reader, names.now)
		requireNoNetworkNameError(t, "taking the name", err)
		if name := networkNameOf(names.ctx, names.claimantId); name != "ravenwood" {
			t.Fatalf("the claimant is %q", name)
		}
		if kinds := names.mails(testNetworkNameClaimantEmail); !slices.Contains(kinds, NetworkNameNoticeTake) || kinds[len(kinds)-1] != NetworkNameNoticeActed {
			t.Errorf("the claimant's address was sent %q", kinds)
		}
		// the name has a network now, whose sign-in it takes from here on
		stranger := NewNetworkNameCaseReader(nil, NetworkNameCaseKey(caseId))
		if view := GetNetworkNameCase(names.ctx, caseId, stranger, names.now); view == nil || view.CanAnswer || view.CanAppeal || view.CanWithdraw || view.CanTake {
			t.Errorf("the key alone sees %+v", view)
		}
		_, err = ActInNetworkNameCase(session.Testing_CreateClientSession(names.ctx, nil), &NetworkNameCaseAct{CaseId: caseId, Act: "appeal", ActId: "late-1", Text: "Synthetic words."}, stranger, names.now)
		requireNetworkNameRefusal(t, err, NetworkNameErrorNotAllowed)
	})
}

// Claims that anybody sends, for the same name or with the claimant's address, keep nobody from claiming. What the claimant
// sent counts for them: signed in by the network, else once the mail's key was used.
func TestNetworkNameClaimantIsShutOutByNobody(t *testing.T) {
	runTestNetworkNames(t, func(t testing.TB, names *testNetworkNames) {
		nobody := NewNetworkNameCaseReader(nil, "")
		for i := range 12 {
			names.now = names.now.Add(time.Second)
			_, err := names.sendRights(nobody, "ravenwood", testNetworkNameClaimantEmail)
			requireNoNetworkNameError(t, "a stranger's claim", err)
			if i < 3 {
				server.Tx(names.ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(
						names.ctx, `UPDATE network_name_case SET decision = $1, state = $2, close_time = $3 WHERE close_time IS NULL`,
						NetworkNameDecisionRefused, NetworkNameCaseClosed, names.now,
					))
				})
			}
		}
		names.now = names.now.Add(time.Second)
		own, err := names.sendRights(nobody, "ravenwood", testNetworkNameClaimantEmail)
		requireNoNetworkNameError(t, "the claimant's own claim", err)
		_, err = names.sendRights(NewNetworkNameCaseReader(names.claimantSession, ""), "ravenwood", testNetworkNameClaimantEmail)
		requireNoNetworkNameError(t, "the claimant's claim, signed in", err)

		// one open claim for a claimant and a name
		_, err = names.sendRights(NewNetworkNameCaseReader(names.claimantSession, ""), "ravenwood", "other@names.example")
		requireNetworkNameRefusal(t, err, NetworkNameErrorClaimOpen)
		if GetNetworkNameCase(names.ctx, own, NewNetworkNameCaseReader(nil, NetworkNameCaseKey(own)), names.now) == nil {
			t.Fatal("the mail's key doesn't open the case")
		}
		again, err := names.sendRights(nobody, "ravenwood", testNetworkNameClaimantEmail)
		requireNoNetworkNameError(t, "the same claim again", err)
		if kinds := names.mails(testNetworkNameClaimantEmail); again != own || kinds[len(kinds)-1] != NetworkNameNoticeCaseAgain {
			t.Errorf("sending it again made the case %s of %s, and sent %q", again, own, kinds)
		}
		sent := len(names.mails(testNetworkNameClaimantEmail))
		_, err = names.sendRights(nobody, "ravenwood", testNetworkNameClaimantEmail)
		requireNoNetworkNameError(t, "the same claim once more", err)
		if len(names.mails(testNetworkNameClaimantEmail)) != sent {
			t.Error("an open case is mailed again twice in a day")
		}

		// and an address's own limit holds once its key was used
		for _, name := range []string{"ravenhill", "ravenmoor", "ravendale", "ravenfield"} {
			caseId, err := names.sendRights(nobody, name, testNetworkNameClaimantEmail)
			requireNoNetworkNameError(t, name, err)
			GetNetworkNameCase(names.ctx, caseId, NewNetworkNameCaseReader(nil, NetworkNameCaseKey(caseId)), names.now)
		}
		_, err = names.sendRights(nobody, "ravenbrook", testNetworkNameClaimantEmail)
		requireNetworkNameRefusal(t, err, NetworkNameErrorLimit)
	})
}
