package scim

// What a PATCH asks for, read from its operations alone (scim.go's scimPatchActive and scimGroupPatch): an IdP is
// answered that its change is taken, so a person it took out of a group, or out of the team, is out whichever of RFC
// 7644's forms it wrote.

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

func scimTestPatch(t *testing.T, operations string) *scimPatchRequest {
	t.Helper()
	request := &scimPatchRequest{}
	if err := json.Unmarshal([]byte(`{"schemas":["`+schemaPatchOp+`"],"Operations":[`+operations+`]}`), request); err != nil {
		t.Fatalf("%s: %v", operations, err)
	}
	return request
}

// The operations of a group's PATCH apply in their order, and the last one that names a member decides.
func TestScimGroupPatchAppliesInOrder(t *testing.T) {
	alice, bob, carol := server.NewId(), server.NewId(), server.NewId()
	members := func(memberIds ...server.Id) string {
		values := []map[string]string{}
		for _, memberId := range memberIds {
			values = append(values, map[string]string{"value": memberId.String()})
		}
		b, _ := json.Marshal(values)
		return string(b)
	}
	add := func(memberIds ...server.Id) string {
		return fmt.Sprintf(`{"op":"add","path":"members","value":%s}`, members(memberIds...))
	}
	remove := func(memberId server.Id) string {
		return fmt.Sprintf(`{"op":"remove","path":"members[value eq \"%s\"]"}`, memberId)
	}
	replace := func(memberIds ...server.Id) string {
		return fmt.Sprintf(`{"op":"replace","path":"members","value":%s}`, members(memberIds...))
	}
	for _, c := range []struct {
		name       string
		operations string
		op         model.NetworkScimGroupOp
		set        []server.Id
		added      []server.Id
		removed    []server.Id
		// the displayName set, "" for none
		displayName string
	}{
		{name: "an add and a remove", operations: add(alice) + "," + remove(bob), op: model.NetworkScimGroupOpPatch, added: []server.Id{alice}, removed: []server.Id{bob}},
		{name: "added, then taken out", operations: add(alice, bob) + "," + remove(bob), op: model.NetworkScimGroupOpPatch, added: []server.Id{alice}, removed: []server.Id{bob}},
		{name: "taken out, then added", operations: remove(bob) + "," + add(bob), op: model.NetworkScimGroupOpPatch, added: []server.Id{bob}},
		{name: "replaced, then one taken out", operations: replace(alice, bob) + "," + remove(bob), op: model.NetworkScimGroupOpReplace, set: []server.Id{alice}},
		{name: "added, then replaced without", operations: add(bob) + "," + replace(alice), op: model.NetworkScimGroupOpReplace, set: []server.Id{alice}},
		{name: "replaced, then one added", operations: replace(alice) + "," + add(carol), op: model.NetworkScimGroupOpReplace, set: []server.Id{alice, carol}},
		{name: "all taken out", operations: `{"op":"remove","path":"members"}`, op: model.NetworkScimGroupOpReplace, set: []server.Id{}},
		{name: "all taken out by a null", operations: add(alice) + `,{"op":"remove","path":"members","value":null}`, op: model.NetworkScimGroupOpReplace, set: []server.Id{}},
		{name: "a name added, and one taken out", operations: remove(bob) + `,{"op":"add","path":"displayName","value":"platform"}`, op: model.NetworkScimGroupOpPatch, removed: []server.Id{bob}, displayName: "platform"},
		{name: "a replace with no path", operations: fmt.Sprintf(`{"op":"replace","value":{"displayName":"platform","members":%s}}`, members(alice)), op: model.NetworkScimGroupOpReplace, set: []server.Id{alice}, displayName: "platform"},
		{name: "a replace with no path and no members", operations: fmt.Sprintf(`{"op":"replace","value":{"displayName":"platform","members":%s}}`, members()), op: model.NetworkScimGroupOpReplace, set: []server.Id{}, displayName: "platform"},
		{name: "a name alone with no path", operations: `{"op":"replace","value":{"displayName":"platform"}}`, op: model.NetworkScimGroupOpPatch, displayName: "platform"},
		{name: "an add with no path", operations: fmt.Sprintf(`{"op":"add","value":{"members":%s}}`, members(alice)), op: model.NetworkScimGroupOpPatch, added: []server.Id{alice}},
		{name: "a replace with no path whose names carry their schema", operations: fmt.Sprintf(`{"op":"replace","value":{"%s:displayName":"platform","%s:members":%s}}`, schemaGroup, schemaGroup, members(alice)), op: model.NetworkScimGroupOpReplace, set: []server.Id{alice}, displayName: "platform"},
		{name: "all taken out by a replace with null", operations: add(alice) + `,{"op":"replace","path":"members","value":null}`, op: model.NetworkScimGroupOpReplace, set: []server.Id{}},
		{name: "all taken out by a replace with no path and null members", operations: `{"op":"replace","value":{"displayName":"platform","members":null}}`, op: model.NetworkScimGroupOpReplace, set: []server.Id{}, displayName: "platform"},
		{name: "null members added with no path", operations: add(alice) + `,{"op":"add","value":{"displayName":"platform","members":null}}`, op: model.NetworkScimGroupOpPatch, added: []server.Id{alice}, displayName: "platform"},
		{name: "a null name with no path", operations: fmt.Sprintf(`{"op":"replace","value":{"displayName":null,"members":%s}}`, members(alice)), op: model.NetworkScimGroupOpReplace, set: []server.Id{alice}},
		{name: "a path with its schema", operations: fmt.Sprintf(`{"op":"remove","path":"%s:members","value":%s}`, schemaGroup, members(bob)), op: model.NetworkScimGroupOpPatch, removed: []server.Id{bob}},
	} {
		request := &scimRequest{service: &service{settings: DefaultScimSettings()}}
		groupId := server.NewId()
		detail, err := request.scimGroupPatch(scimTestPatch(t, c.operations), groupId)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		displayName := ""
		if detail.DisplayName != nil {
			displayName = *detail.DisplayName
		}
		if detail.GroupId != groupId || detail.Op != c.op || !slices.Equal(detail.MemberIds, c.set) || !slices.Equal(detail.AddMemberIds, c.added) || !slices.Equal(detail.RemoveMemberIds, c.removed) || displayName != c.displayName {
			t.Errorf("%s: %+v", c.name, detail)
		}
	}
}

// active=false reaches the person however the IdP names the attribute, and no other operation reads as one.
func TestScimPatchActiveInEveryForm(t *testing.T) {
	inactive, active := false, true
	for _, c := range []struct {
		operations string
		active     *bool
	}{
		{operations: `{"op":"replace","path":"active","value":false}`, active: &inactive},
		{operations: `{"op":"Replace","path":"active","value":"False"}`, active: &inactive},
		{operations: `{"op":"replace","value":{"active":false}}`, active: &inactive},
		{operations: `{"op":"replace","path":"` + schemaUser + `:active","value":false}`, active: &inactive},
		{operations: `{"op":"replace","value":{"` + schemaUser + `:active":false}}`, active: &inactive},
		{operations: `{"op":"add","path":"active","value":true}`, active: &active},
		{operations: `{"op":"replace","path":"displayName","value":"synthetic"}`},
	} {
		got, err := scimPatchActive(scimTestPatch(t, c.operations), DefaultScimSettings().PatchMaxOperationCount)
		if err != nil {
			t.Fatalf("%s: %v", c.operations, err)
		}
		if (got == nil) != (c.active == nil) || got != nil && *got != *c.active {
			t.Errorf("%s: %v", c.operations, got)
		}
	}
}
