package mobile

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

type rpcCall struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
}

// fakeChainIDServer answers eth_chainId with Base Sepolia (0x14a34) and returns
// null for any other method. It accepts single and batch JSON-RPC requests.
func fakeChainIDServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		answer := func(c rpcCall) map[string]any {
			var result any
			if c.Method == "eth_chainId" {
				result = "0x14a34"
			}
			return map[string]any{"jsonrpc": "2.0", "id": c.ID, "result": result}
		}
		w.Header().Set("Content-Type", "application/json")
		var batch []rpcCall
		if len(body) > 0 && body[0] == '[' {
			if err := json.Unmarshal(body, &batch); err != nil {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			out := make([]map[string]any, 0, len(batch))
			for _, c := range batch {
				out = append(out, answer(c))
			}
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		var single rpcCall
		if err := json.Unmarshal(body, &single); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(answer(single))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestNewSDKEnablesNearRelay checks that NewSDK wires the NEAR client, so the
// sender can select a NEAR relay. It fails if the SetNearClient call is removed.
func TestNewSDKEnablesNearRelay(t *testing.T) {
	srv := fakeChainIDServer(t)

	sdk, err := NewSDK(Config{
		DataDir:       t.TempDir(),
		EthNodeURL:    srv.URL,
		ChainID:       84532,
		DiamondAddr:   "0x0000000000000000000000000000000000000001",
		MorTokenAddr:  "0x0000000000000000000000000000000000000002",
		BlockscoutURL: "http://127.0.0.1:1",
		LogLevel:      "error",
	})
	if err != nil {
		t.Fatalf("NewSDK: %v", err)
	}
	defer sdk.Shutdown()

	// CanRelay with isTee=true is true only when a NEAR client is set.
	if !sdk.proxySender.CanRelay(common.Address{}, common.Hash{}, true) {
		t.Fatal("NewSDK left the sender without a NEAR client")
	}
}
