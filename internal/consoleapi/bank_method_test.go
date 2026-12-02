package consoleapi

import "testing"

// Every bank method's tool name is a bank approval; nothing else is.
func TestIsBankTool(t *testing.T) {
	for s, want := range map[string]bool{"mercury/ach": true, "mercury/wire": true, "mercury/card": false, "mercury/": false, "x402": false, "": false} {
		if isBankTool(s) != want {
			t.Errorf("isBankTool(%q) = %v", s, !want)
		}
	}
}
