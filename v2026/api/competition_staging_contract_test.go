// Staging markers are explicit wire authority, while omitted false values
// preserve the JSON identity of historical production evidence.
package api

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/urnetwork/server/v2026/model"
)

// The published strict schemas must accept staging without changing legacy
// production payloads into a different signed/content-addressed representation.
func TestCompetitionV2StagingSchemaMatchesModeBoundModels(t *testing.T) {
	spec := loadCompetitionSpec(t)
	for _, fixture := range []struct {
		schema string
		value  any
	}{
		{schema: "CompetitionEvaluationSeal", value: model.CompetitionEvaluationSeal{}},
		{schema: "CompetitionRewardDecision", value: model.CompetitionRewardDecision{}},
		{schema: "CompetitionV2RoundResult", value: model.CompetitionV2RoundResult{}},
		{schema: "CompetitionSourceActivation", value: model.CompetitionSourceActivation{}},
	} {
		schema, ok := spec.schemas[fixture.schema].(map[string]any)
		if !ok {
			t.Fatalf("missing object schema %s", fixture.schema)
		}
		properties, ok := schema["properties"].(map[string]any)
		if !ok {
			t.Fatalf("missing properties for %s", fixture.schema)
		}
		marker, ok := properties["staging"].(map[string]any)
		if !ok || marker["type"] != "boolean" || marker["default"] != false {
			t.Fatalf("missing explicit mode in %s: %+v", fixture.schema, marker)
		}
		if required, ok := schema["required"].([]any); ok {
			for _, name := range required {
				if name == "staging" {
					t.Errorf("%s would reject historical omitted-false evidence", fixture.schema)
				}
			}
		}
		value := reflect.New(reflect.TypeOf(fixture.value)).Elem()
		field, ok := value.Type().FieldByName("Staging")
		if !ok || field.Tag.Get("json") != "staging,omitempty" {
			t.Fatalf("%s changed historical JSON mode encoding", fixture.schema)
		}
		for _, staging := range []bool{false, true} {
			value.FieldByName("Staging").SetBool(staging)
			content, err := json.Marshal(value.Interface())
			if err != nil {
				t.Fatal(err)
			}
			var body map[string]any
			if err := json.Unmarshal(content, &body); err != nil {
				t.Fatal(err)
			}
			marker, present := body["staging"]
			if present != staging || staging && marker != true {
				t.Fatalf("%s mode=%t encoded as present=%t value=%v", fixture.schema, staging, present, marker)
			}
		}
	}
}
