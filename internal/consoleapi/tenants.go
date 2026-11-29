package consoleapi

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
)

// Tenants maps a tenant id (the token's tenant claim) to the Gate account ids
// it may see. Every query filters by those accounts.
type Tenants map[string][]string

var tenantID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// LoadTenants reads a JSON file: {"acme": ["<account id>", ...], ...}.
func LoadTenants(path string) (Tenants, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("console-api: tenants: %w", err)
	}
	return ParseTenants(raw)
}

func ParseTenants(raw []byte) (Tenants, error) {
	var t Tenants
	if err := json.Unmarshal(raw, &t); err != nil {
		return nil, fmt.Errorf("console-api: tenants: %w", err)
	}
	if len(t) == 0 {
		return nil, fmt.Errorf("console-api: tenants: no tenant is configured")
	}
	owner := map[string]string{}
	ids := make([]string, 0, len(t))
	for id := range t {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if !tenantID.MatchString(id) {
			return nil, fmt.Errorf("console-api: tenants: bad tenant id %q", id)
		}
		if len(t[id]) == 0 {
			return nil, fmt.Errorf("console-api: tenants: %s has no account", id)
		}
		for _, a := range t[id] {
			if a == "" {
				return nil, fmt.Errorf("console-api: tenants: %s has an empty account id", id)
			}
			// One account belongs to one tenant: two tenants sharing one would
			// see each other's data.
			if o, ok := owner[a]; ok && o != id {
				return nil, fmt.Errorf("console-api: tenants: account %s is listed for both %s and %s", a, o, id)
			}
			owner[a] = id
		}
	}
	return t, nil
}
