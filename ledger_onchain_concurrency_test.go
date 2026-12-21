package ledger_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger"
	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/internal/postgrestest"
	"github.com/azex-ai/ledger/service"
)

// TestService_EnableOnchain_ConcurrentCallsInstallExactlyOne pins 2026-12-21
// race audit F-4: EnableOnchain checked s.onchain for nil and wrote it later
// with no lock, while Onchain() and every RunInTx clone read it with no lock
// either. Concurrent EnableOnchain calls could therefore all pass the check
// and each hand back a live *service.Onchain -- the caller holding a loser
// would Run a second set of watcher/sweep loops the Service no longer knew
// about -- and -race flagged the field's reads against its write.
//
// Now the field is an atomic.Pointer written once by CompareAndSwap: exactly
// one call succeeds, every other one fails with core.ErrConflict and returns
// no instance, and every reader -- top-level and RunInTx clone alike -- sees
// that one winner.
func TestService_EnableOnchain_ConcurrentCallsInstallExactlyOne(t *testing.T) {
	ctx := context.Background()
	pool := postgrestest.SetupDB(t)
	svc, err := ledger.New(pool)
	require.NoError(t, err)

	// The explicit-unbounded-sentinel ChainSet, as in
	// TestService_EnableOnchain_RefusedOnTxBoundClone: valid enough to pass
	// EnableOnchain's validation, so every refusal below comes from the
	// at-most-once guard.
	chains := unconfiguredChainSet()
	cfg := chains[1]
	tc := cfg.CreditTokens["0xusdt"]
	tc.AutoCreditCeiling = core.UnboundedAutoCredit
	cfg.CreditTokens["0xusdt"] = tc
	chains[1] = cfg

	const callers = 8
	var (
		start   = make(chan struct{})
		wg      sync.WaitGroup
		mu      sync.Mutex
		winners []*service.Onchain
		errs    []error
	)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			onchain, enableErr := svc.EnableOnchain(chains, nil, nil, nil)
			mu.Lock()
			defer mu.Unlock()
			if enableErr != nil {
				errs = append(errs, enableErr)
				if onchain != nil {
					t.Error("a refused EnableOnchain must not hand back an instance")
				}
				return
			}
			winners = append(winners, onchain)
		}()
	}
	// Readers racing the writers: the top-level accessor and RunInTx's clone
	// copy (withTx) both read the field.
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range 20 {
				_ = svc.Onchain()
				if txErr := svc.RunInTx(ctx, func(tx *ledger.Service) error {
					_ = tx.Onchain()
					return nil
				}); txErr != nil {
					t.Error(txErr)
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()

	require.Len(t, winners, 1, "exactly one concurrent EnableOnchain may succeed")
	require.Len(t, errs, callers-1)
	for _, e := range errs {
		require.True(t, errors.Is(e, core.ErrConflict), "losers must fail with core.ErrConflict, got %v", e)
	}
	require.Same(t, winners[0], svc.Onchain(), "Onchain() must return the one instance EnableOnchain handed out")
	require.NoError(t, svc.RunInTx(ctx, func(tx *ledger.Service) error {
		require.Same(t, winners[0], tx.Onchain(), "a RunInTx clone must carry the same instance")
		return nil
	}))

	// And a later, sequential call is refused the same way.
	_, err = svc.EnableOnchain(chains, nil, nil, nil)
	require.ErrorIs(t, err, core.ErrConflict)
}
