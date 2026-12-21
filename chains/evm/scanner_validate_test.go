package evm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/core"
)

// TestScanner_ScanConcurrently_InvalidAddressStartsNoRPC pins 2026-12-21
// race audit F-6: scanConcurrently used to validate each address inside the
// goroutine-launch loop, so a bad address at position k returned an error
// with the first k-1 balance reads already launched and never waited for --
// they kept hitting the RPC endpoint after the caller had its answer. Every
// address is now validated before any goroutine starts, so a batch with a
// bad address must reach the endpoint zero times.
//
// The endpoint is an in-process loopback JSON-RPC stub: no third-party
// network is involved.
func TestScanner_ScanConcurrently_InvalidAddressStartsNoRPC(t *testing.T) {
	arrived := make(chan string, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		select {
		case arrived <- req.Method:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": "0x0"})
	}))
	defer srv.Close()

	client, err := ethclient.Dial(srv.URL)
	require.NoError(t, err)
	defer client.Close()

	scanner := NewScanner(&ClientSet{chains: core.ChainSet{1: {ChainID: 1}}}, 4)
	addresses := []string{
		"0x1111111111111111111111111111111111111111",
		"0x2222222222222222222222222222222222222222",
		"not-an-address",
	}
	_, _, err = scanner.scanConcurrently(context.Background(), client, core.SweepNativeToken, addresses, 18)
	require.ErrorIs(t, err, core.ErrInvalidInput)

	select {
	case method := <-arrived:
		t.Fatalf("scanConcurrently returned an invalid-address error but a %s request still reached the RPC endpoint: a goroutine was launched before validation and never waited for", method)
	case <-time.After(300 * time.Millisecond):
	}
}
