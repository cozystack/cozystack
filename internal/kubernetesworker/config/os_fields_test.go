package config

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// The kubernetes-nodes chart refuses the OS fields on a pool with a class
// by its own list.
func TestThePoolChartRefusesEveryOSField(t *testing.T) {
	raw, err := os.ReadFile("../../../packages/apps/kubernetes-nodes/templates/_workerclass.tpl")
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range OSFields {
		object, key, nested := strings.Cut(field, ".")
		want := `"` + field + `"`
		if nested {
			want = `hasKey ($raw.` + object + ` | default dict) "` + key + `"`
		}
		if !bytes.Contains(raw, []byte(want)) {
			t.Errorf("the chart does not refuse %s", field)
		}
	}
}

// The pool schema neither declares nor accepts an OS field, so the API's
// installation defaults, which refuse a key the schema does not declare, skip
// a kubernetesnodeses entry that still sets one.
func TestThePoolSchemaDeclaresNoOSField(t *testing.T) {
	raw, err := os.ReadFile("../../../packages/apps/kubernetes-nodes/values.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	type node struct {
		Properties           map[string]node `json:"properties"`
		AdditionalProperties json.RawMessage `json:"additionalProperties"`
		PreserveUnknown      bool            `json:"x-kubernetes-preserve-unknown-fields"`
	}
	var schema node
	if err = json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	for _, field := range OSFields {
		object, key, nested := strings.Cut(field, ".")
		owner := schema
		_, declared := schema.Properties[object]
		if nested {
			owner = schema.Properties[object]
			_, declared = owner.Properties[key]
		}
		// An object that takes keys it does not list would let the field in.
		if open := strings.TrimSpace(string(owner.AdditionalProperties)); declared || owner.PreserveUnknown || (open != "" && open != "false") {
			t.Errorf("the pool schema accepts %s", field)
		}
	}
}
