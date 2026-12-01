package x402

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/rpc"
)

// A failed evm_mine is logged at debug level without the node's URL: a
// provider's URL carries its key (G5 fix1).
func TestMineNowNeverLogsTheRPCURL(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	down := httptest.NewServer(http.NotFoundHandler())
	down.Close() // a closed port: a transport error (*url.Error)
	answers := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope sekret-key", http.StatusBadGateway)
	}))
	t.Cleanup(answers.Close)

	for _, base := range []string{down.URL, answers.URL} {
		raw := strings.Replace(base, "http://", "http://user:sekret-pass@", 1) + "/v2/sekret-key?apikey=sekret-q"
		rc, err := rpc.DialContext(context.Background(), raw)
		if err != nil {
			t.Fatal(err)
		}
		logs.Reset()
		(&Node{RPC: rc}).mineNow()
		rc.Close()
		out := logs.String()
		if !strings.Contains(out, "evm_mine before settlement failed") {
			t.Fatalf("no debug line: %q", out)
		}
		for _, secret := range []string{"sekret", base[len("http://"):]} {
			if strings.Contains(out, secret) {
				t.Errorf("log carries %q: %s", secret, out)
			}
		}
	}
}
