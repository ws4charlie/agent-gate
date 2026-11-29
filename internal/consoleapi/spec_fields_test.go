package consoleapi

import (
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v2"
)

// TestSpecSchemasMatchViews is the field-level drift check: the JSON fields
// a response struct writes are exactly the properties its schema in
// api/console-v1.yaml lists, and each of them is required.
func TestSpecSchemasMatchViews(t *testing.T) {
	raw, err := os.ReadFile("../../api/console-v1.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Required   []string               `yaml:"required"`
				Properties map[string]interface{} `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	for name, v := range map[string]any{"Payment": paymentView{}, "Approval": approvalView{}, "AccountPolicy": accountPolicyView{}, "Wallet": walletView{}} {
		sc, ok := spec.Components.Schemas[name]
		if !ok {
			t.Errorf("no schema %s", name)
			continue
		}
		var props []string
		for p := range sc.Properties {
			props = append(props, p)
		}
		fields := jsonFields(reflect.TypeOf(v))
		sort.Strings(props)
		req := append([]string(nil), sc.Required...)
		sort.Strings(req)
		if strings.Join(fields, ",") != strings.Join(props, ",") {
			t.Errorf("%s: the server writes %v, the spec lists %v", name, fields, props)
		}
		if strings.Join(fields, ",") != strings.Join(req, ",") {
			t.Errorf("%s: the server writes %v, the spec requires %v", name, fields, req)
		}
	}
}

// jsonFields are the JSON names a struct writes, sorted.
func jsonFields(t reflect.Type) []string {
	var out []string
	for i := 0; i < t.NumField(); i++ {
		tag := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]
		if tag != "" && tag != "-" {
			out = append(out, tag)
		}
	}
	sort.Strings(out)
	return out
}
