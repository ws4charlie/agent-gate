package consoleapi

import (
	"os"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v2"
)

// TestSpecMatchesRoutes keeps api/console-v1.yaml and the server in step:
// the same paths, methods and query parameters, and every operation
// documents 401 and 403. The console generates its client from the spec.
func TestSpecMatchesRoutes(t *testing.T) {
	raw, err := os.ReadFile("../../api/console-v1.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		OpenAPI string `yaml:"openapi"`
		Paths   map[string]map[string]struct {
			OperationID string `yaml:"operationId"`
			Parameters  []struct {
				Name string `yaml:"name"`
				In   string `yaml:"in"`
			} `yaml:"parameters"`
			Responses map[string]any `yaml:"responses"`
		} `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(spec.OpenAPI, "3.1") {
		t.Errorf("openapi %q, want 3.1", spec.OpenAPI)
	}
	s := &Server{}
	inCode := map[string]Route{}
	for _, r := range s.Routes() {
		inCode[strings.ToLower(r.Method)+" "+r.Path] = r
	}
	inSpec := map[string]bool{}
	ops := map[string]bool{}
	for path, methods := range spec.Paths {
		for method, op := range methods {
			key := method + " " + path
			inSpec[key] = true
			r, ok := inCode[key]
			if !ok {
				t.Errorf("the spec has %s; the server does not", key)
				continue
			}
			if op.OperationID == "" || ops[op.OperationID] {
				t.Errorf("%s: missing or repeated operationId %q", key, op.OperationID)
			}
			ops[op.OperationID] = true
			var q []string
			for _, p := range op.Parameters {
				if p.In == "query" {
					q = append(q, p.Name)
				}
			}
			sort.Strings(q)
			want := slices.Clone(r.Query)
			sort.Strings(want)
			if strings.Join(q, ",") != strings.Join(want, ",") {
				t.Errorf("%s: spec query parameters %v, server %v", key, q, want)
			}
			for _, code := range []string{"200", "401", "403"} {
				if _, ok := op.Responses[code]; !ok {
					t.Errorf("%s: no %s response in the spec", key, code)
				}
			}
		}
	}
	for key := range inCode {
		if !inSpec[key] {
			t.Errorf("the server has %s; the spec does not", key)
		}
	}
}
