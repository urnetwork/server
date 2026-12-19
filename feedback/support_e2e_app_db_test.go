//go:build sidecar_pending && sidecar_testhooks && !android && !ios && !sdk_mobile_bind && !ios_extension && !sidecar_http && !js

// Only the hosted test build exposes the app wrapper over an existing device.
package feedback

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// The app sees all three messages and the response, without operator attribution.
func TestSupportEndToEndWithTheApp(t *testing.T) {
	testSupportConversation(t, func(t testing.TB, core *sidecar.Sidecar, want []string) {
		app := sdk.NewSidecarSupportForTest(t, core)
		data, err := app.Conversation("")
		if err != nil {
			t.Fatal(err)
		}
		var conversation struct {
			Items []struct {
				Messages []*sidecar.SupportReadMessage `json:"messages"`
			} `json:"items"`
		}
		if json.Unmarshal([]byte(data), &conversation) != nil || len(conversation.Items) != 3 || strings.Contains(data, "Synthetic operator") {
			t.Fatal("app conversation has the wrong scope or disclosed the operator")
		}
		texts := []string{}
		for _, item := range conversation.Items {
			for _, message := range item.Messages {
				texts = append(texts, message.Text)
			}
		}
		slices.Sort(texts)
		expected := slices.Clone(want)
		slices.Sort(expected)
		if !slices.Equal(texts, expected) {
			t.Fatal("app missed a message or a reply")
		}
	})
}
