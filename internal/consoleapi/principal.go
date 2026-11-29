package consoleapi

import (
	"context"
	"errors"
	"strconv"
	"strings"
)

// Role is a console role. Ordered by what each may see; in U2a every
// endpoint is read-only and needs Viewer.
type Role string

const (
	RoleAdmin    Role = "admin"
	RoleOperator Role = "operator"
	RoleApprover Role = "approver"
	RoleViewer   Role = "viewer"
)

var knownRoles = []Role{RoleAdmin, RoleOperator, RoleApprover, RoleViewer}

// Principal is the signed-in user of one request.
type Principal struct {
	Subject  string
	Name     string
	Roles    []Role
	Tenant   string
	Accounts []string // the Gate accounts this tenant may see
}

func (p Principal) Has(r Role) bool {
	for _, x := range p.Roles {
		if x == r {
			return true
		}
	}
	return false
}

type ctxKey struct{}

func withPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

// PrincipalFrom is the request's principal; ok is false outside the auth middleware.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(Principal)
	return p, ok
}

func lookup(claims map[string]any, path string) any {
	var cur any = claims
	for _, part := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[part]
	}
	return cur
}

func stringList(v any) []string {
	switch x := v.(type) {
	case []any:
		out := []string{}
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case string:
		return strings.FieldsFunc(x, func(r rune) bool { return r == ' ' || r == ',' })
	}
	return nil
}

// rolesFrom maps the role claim (a name or dotted path; when it holds nothing,
// Keycloak's realm_access.roles) to console roles, ignoring case. With a
// prefix (e.g. "console-") only entries that start with exactly that prefix
// count, and the role is what follows it: in a realm shared with another
// product, a bare "admin" is that product's role and grants nothing here. A
// user with no known role is a Viewer; known says whether one was found.
func rolesFrom(claims map[string]any, claim, prefix string) (roles []Role, known bool) {
	raw := stringList(lookup(claims, claim))
	if len(raw) == 0 {
		raw = stringList(lookup(claims, "realm_access.roles"))
	}
	have := map[Role]bool{}
	for _, r := range raw {
		if prefix != "" {
			rest, ok := strings.CutPrefix(r, prefix)
			if !ok {
				continue
			}
			r = rest
		}
		if lower, ok := asciiLower(r); ok {
			have[Role(lower)] = true
		}
	}
	var out []Role
	for _, r := range knownRoles {
		if have[r] {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return []Role{RoleViewer}, false
	}
	return out, true
}

// asciiLower lowercases an ASCII-only role name; any other byte refuses it.
// strings.ToLower is Unicode-aware: it folds "admİn" (U+0130) to "admin", a
// name no IdP admin typed.
func asciiLower(s string) (string, bool) {
	b := []byte(s)
	for i, c := range b {
		if c >= 0x80 {
			return "", false
		}
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b), true
}

// checkRolePrefix refuses a prefix that could never match a claim entry
// (entries are split on spaces and commas).
func checkRolePrefix(p string) error {
	if strings.ContainsAny(p, " ,\t\n") {
		return errors.New("console-api: the role prefix may not contain spaces or commas: " + strconv.Quote(p))
	}
	return nil
}

// tenantFrom is the tenant claim: a string, or a list holding exactly one.
func tenantFrom(claims map[string]any, claim string) string {
	switch x := lookup(claims, claim).(type) {
	case string:
		return strings.TrimSpace(x)
	case []any:
		if len(x) == 1 {
			if s, ok := x[0].(string); ok {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func nameFrom(claims map[string]any) string {
	for _, k := range []string{"name", "preferred_username", "email", "sub"} {
		if s, ok := claims[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}
