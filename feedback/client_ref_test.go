package feedback

// A client_ref is an id: with or without its dashes, in a header, a body or a query, it names one post.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

func TestFeedbackClientRefIsOneInEitherSpelling(t *testing.T) {
	service := &FeedbackService{settings: DefaultFeedbackSettings()}
	device := &FeedbackCaller{MemberId: &server.Id{1}, scopes: []string{sidecar.AclFeedbackScopeSend, sidecar.AclFeedbackScopeAuto}}
	plain := testFeedbackClientRef()
	dashed := server.RequireParseId(plain).String()
	spellings := []string{plain, dashed, strings.ToUpper(plain), strings.ToUpper(dashed)}
	for _, header := range spellings {
		for _, ref := range spellings {
			data, err := json.Marshal(testFeedbackBody(ref, "", "The person's words.", ""))
			if err != nil {
				t.Fatal(err)
			}
			message, invalid := service.parseMessage(device, testFeedbackRequest(header, "human", "none"), data, "")
			if invalid != nil || message.ClientRef != plain {
				t.Fatalf("a message under %s that names %s: %+v %v", header, ref, message, invalid)
			}
			data, err = json.Marshal(testFeedbackReport(ref, "support_log", "events_dropped"))
			if err != nil {
				t.Fatal(err)
			}
			report, invalid := service.parseReport(device, testFeedbackRequest(header, "auto", "none"), data)
			if invalid != nil || report.ClientRef != plain {
				t.Fatalf("a report under %s that names %s: %+v %v", header, ref, report, invalid)
			}
		}
		key, clientRef, index, ok := feedbackAttachmentKey(header + "-3")
		if !ok || key != plain+"-3" || clientRef != plain || index != 3 {
			t.Fatalf("the attachment key %s-3: %s %s %d %t", header, key, clientRef, index, ok)
		}
	}
	// another post's ref, and what is no id
	for _, ref := range []string{testFeedbackClientRef(), "", plain[1:], plain + "0", strings.Replace(dashed, "-", "", 1), "{" + dashed + "}"} {
		data, err := json.Marshal(testFeedbackBody(ref, "", "The person's words.", ""))
		if err != nil {
			t.Fatal(err)
		}
		if _, invalid := service.parseMessage(device, testFeedbackRequest(plain, "human", "none"), data, ""); invalid == nil || invalid.Field != "client_ref" {
			t.Fatalf("a body that names %q: %v", ref, invalid)
		}
	}
	for _, key := range []string{"", plain, dashed, plain + "-", plain + "-123", dashed + "-a", plain[1:] + "-1"} {
		if _, _, _, ok := feedbackAttachmentKey(key); ok {
			t.Fatalf("%q was taken as an attachment key", key)
		}
	}
}
