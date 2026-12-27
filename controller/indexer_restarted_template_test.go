package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

func indexerRestartedSample() *IndexerRestartedTemplate {
	return &IndexerRestartedTemplate{IndexerRestarted: model.IndexerRestarted{
		StartTime: time.Date(2027, time.January, 2, 3, 4, 0, 0, time.UTC),
		EnclaveId: server.RequireParseId("11111111-2222-3333-4444-555555555555"),
		SidecarId: server.RequireParseId("66666666-7777-8888-9999-aaaaaaaaaaaa"),
	}}
}

// The mail says when, which enclave and which device, where the device's name is found and what to do about one that
// nobody knows, in both of its parts. It names no network and links to no page of one.
func TestIndexerRestartedTemplate(t *testing.T) {
	sample := indexerRestartedSample()
	subject, bodyHtml, bodyText, err := RenderEmailTemplate(sample)
	if err != nil {
		t.Fatal(err)
	}
	if subject != "Your URnetwork indexer enclave was started again" {
		t.Errorf("subject %q", subject)
	}
	text := strings.Join(strings.Fields(bodyText), " ")
	for _, want := range []string{sample.When(), sample.EnclaveId.String(), sample.SidecarId.String(),
		"shows the name of the device", "stop the enclave", "security@ur.io"} {
		if want == "" || !strings.Contains(bodyHtml, want) || !strings.Contains(text, want) {
			t.Errorf("%q is missing in a part", want)
		}
	}
	if strings.Contains(bodyHtml, "https://ur.io/app") || strings.Contains(text, "https://ur.io/app") {
		t.Error("the mail links into the app")
	}
	if _, named := Template(sample).(interface{ SetNetworkName(string) }); named {
		t.Error("the mail names the network")
	}
}
