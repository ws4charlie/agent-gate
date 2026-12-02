package server

import "testing"

// Two different (agent, key) pairs never build the same hold key, whatever ":" the ids hold.
func TestGatewayHoldKeyHasNoCollision(t *testing.T) {
	pairs := [][2]string{{"a:b", "c"}, {"a", "b:c"}, {"a", "1:b"}, {"a:1", "b"}, {"", "x"}, {"x", ""}}
	seen := map[string][2]string{}
	for _, p := range pairs {
		k := gatewayHoldKey(p[0], p[1])
		if q, dup := seen[k]; dup {
			t.Fatalf("%v and %v share the hold key %q", p, q, k)
		}
		seen[k] = p
	}
}
