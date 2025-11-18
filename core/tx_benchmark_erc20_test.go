// Copyright 2015 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// This benchmark tests ERC20 transfer transactions with Forerunner optimizations.
// It provides a comparison between:
// - Baseline (standard geth execution)
// - Forerunner (with preplay, cmpreuse, and parallel optimizations)

package core_test

import (
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/cmpreuse/cmptypes"
	corepkg "github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
)

// TestERC20TxTiming tests ERC20 transfer transactions with the same methodology
// as Uniswap swaps, but without the complexity of swap path decoding and
// helper allowance injection.
func TestERC20TxTiming(t *testing.T) {
	t.Run("NativeTime", func(t *testing.T) {
		fixture := newERC20BenchmarkFixture(t)
		defer fixture.Close()

		const iterations = 100
		nativeCfg := vm.MSRAVMConfig{
			EnablePreplay:     false,
			CmpReuse:          false,
			HasherParallelism: 0,
			PipelinedBloom:    false,
		}

		var (
			totalDuration  time.Duration
			expectedGas    uint64
			expectedFailed bool
		)

		for i := 0; i < iterations; i++ {
			statedb, err := state.New(fixture.bc.CurrentBlock().Root(), fixture.bc.StateCache())
			if err != nil {
				t.Fatalf("failed to create state db: %v", err)
			}

			start := time.Now()
			gasUsed, failed, err := executeTransaction(fixture.bc, fixture.tx, statedb, fixture.header, nativeCfg)
			duration := time.Since(start)
			if err != nil {
				t.Fatalf("native execution failed on iteration %d: %v", i, err)
			}

			if i == 0 {
				expectedGas = gasUsed
				expectedFailed = failed
			} else if expectedGas != gasUsed || expectedFailed != failed {
				t.Fatalf("native mismatch on iteration %d: expected (gas=%d failed=%t), got (gas=%d failed=%t)",
					i, expectedGas, expectedFailed, gasUsed, failed)
			}
			totalDuration += duration
		}

		average := totalDuration / iterations
		t.Logf("ERC20 Native average duration over %d runs: %s (gas=%d failed=%t)",
			iterations, average, expectedGas, expectedFailed)
	})

	t.Run("OptimizationTime", func(t *testing.T) {
		fixture := newERC20BenchmarkFixture(t)
		defer fixture.Close()

		const iterations = 5
		optimizedCfg := vm.MSRAVMConfig{
			EnablePreplay:     true,
			CmpReuse:          true,
			HasherParallelism: 16,
			PipelinedBloom:    true,
			NoOverMatching:    true,
			ParallelizeReuse:  false,
		}
		cfgCopy := vm.Config{MSRAVMSettings: optimizedCfg}
		chainCfg := fixture.bc.Config()

		var totalDuration time.Duration
		for i := 0; i < iterations; i++ {
			fixture.bc.MSRACache.RemoveTxPreplay(fixture.tx.Hash())

			warmDB, err := state.New(fixture.bc.CurrentBlock().Root(), fixture.bc.StateCache())
			if err != nil {
				t.Fatalf("warm-up statedb creation failed: %v", err)
			}
			warmRW := state.NewRWStateDB(warmDB)
			warmGP := new(corepkg.GasPool)
			warmGP.AddGas(fixture.header.GasLimit)
			warmUsed := uint64(0)

			start := time.Now()
			receipt, err := fixture.bc.Cmpreuse.PreplayTransaction(chainCfg, fixture.bc, nil, warmGP, warmRW, fixture.header,
				fixture.tx, &warmUsed, cfgCopy, 0, nil, 0, true, false)
			duration := time.Since(start)
			if err != nil {
				t.Fatalf("optimization preplay failed on iteration %d: %v", i, err)
			}
			if receipt == nil {
				t.Fatalf("optimization preplay returned nil receipt on iteration %d", i)
			}
			totalDuration += duration
		}

		average := totalDuration / iterations
		txPreplay := fixture.bc.MSRACache.PeekTxPreplayInProcessForDebug(fixture.tx.Hash())
		if txPreplay == nil {
			t.Fatalf("cache entry missing after optimization")
		}
		cacheSizeBytes := uint64(approximateSize(txPreplay.PreplayResults))
		t.Logf("ERC20 Optimization average duration over %d runs: %s (cache entry approx size=%d bytes)",
			iterations, average, cacheSizeBytes)
	})

	t.Run("ForerunnerOptimizedExecutionTime", func(t *testing.T) {
		fixture := newERC20BenchmarkFixture(t)
		defer fixture.Close()

		const iterations = 100
		optimizedCfg := vm.MSRAVMConfig{
			EnablePreplay:     true,
			CmpReuse:          true,
			HasherParallelism: 16,
			PipelinedBloom:    true,
			NoOverMatching:    true,
			ParallelizeReuse:  false,
		}
		cfgCopy := vm.Config{MSRAVMSettings: optimizedCfg}
		chainCfg := fixture.bc.Config()

		// Populate cache once so ApplyTransaction can hit it.
		warmDB, err := state.New(fixture.bc.CurrentBlock().Root(), fixture.bc.StateCache())
		if err != nil {
			t.Fatalf("warm-up statedb creation failed: %v", err)
		}
		warmRW := state.NewRWStateDB(warmDB)
		warmGP := new(corepkg.GasPool)
		warmGP.AddGas(fixture.header.GasLimit)
		warmUsed := uint64(0)
		if _, err := fixture.bc.Cmpreuse.PreplayTransaction(chainCfg, fixture.bc, nil, warmGP, warmRW, fixture.header,
			fixture.tx, &warmUsed, cfgCopy, 0, nil, 0, true, false); err != nil {
			t.Fatalf("forerunner warm-up preplay failed: %v", err)
		}

		getHashFunc := corepkg.GetHashFn(fixture.header, fixture.bc)
		chainRules := chainCfg.Rules(fixture.header.Number)
		precompiles := vm.GetPrecompiledMapping(&chainRules)
		signer := types.MakeSigner(chainCfg, fixture.header.Number)

		var (
			totalDuration  time.Duration
			expectedGas    uint64
			expectedFailed bool
		)

		for i := 0; i < iterations; i++ {
			execDB, err := state.New(fixture.bc.CurrentBlock().Root(), fixture.bc.StateCache())
			if err != nil {
				t.Fatalf("failed to create execution state db: %v", err)
			}
			gp := new(corepkg.GasPool)
			gp.AddGas(fixture.header.GasLimit)
			usedGas := uint64(0)

			start := time.Now()
			receipt, err, reuseStatus, endTime := fixture.bc.Cmpreuse.ApplyTransaction(chainCfg, fixture.bc, nil, gp, execDB, fixture.header,
				fixture.tx, &usedGas, &cfgCopy, nil, getHashFunc, precompiles, nil, signer)
			if err != nil {
				t.Fatalf("forerunner execution failed on iteration %d: %v", i, err)
			}
			if reuseStatus.BaseStatus != cmptypes.Hit {
				t.Fatalf("forerunner iteration %d did not hit cache (status=%v)", i, reuseStatus.BaseStatus)
			}
			duration := endTime.Sub(start)
			failed := receipt.Status == types.ReceiptStatusFailed

			if i == 0 {
				expectedGas = receipt.GasUsed
				expectedFailed = failed
			} else if expectedGas != receipt.GasUsed || expectedFailed != failed {
				t.Fatalf("forerunner mismatch on iteration %d: expected (gas=%d failed=%t), got (gas=%d failed=%t)",
					i, expectedGas, expectedFailed, receipt.GasUsed, failed)
			}
			totalDuration += duration
		}

		average := totalDuration / iterations
		cacheSizeBytes := uint64(0)
		if txPreplay := fixture.bc.MSRACache.PeekTxPreplayInProcessForDebug(fixture.tx.Hash()); txPreplay != nil {
			cacheSizeBytes = uint64(approximateSize(txPreplay.PreplayResults))
		}
		t.Logf("ERC20 Forerunner optimized execution average duration over %d runs: %s (gas=%d failed=%t cache entry approx size=%d bytes)",
			iterations, average, expectedGas, expectedFailed, cacheSizeBytes)
	})
}

// newERC20BenchmarkFixture creates a benchmark fixture for ERC20 transfer transactions.
// Unlike Uniswap swaps, ERC20 transfers don't require:
// - Swap path decoding
// - Helper/aggregator allowance injection
// They are simpler direct transfers that still benefit from Forerunner optimizations.
func newERC20BenchmarkFixture(t *testing.T) *benchmarkFixture {
	// The generic factory function automatically detects ERC20 transfers (0xa9059cbb)
	// and skips the Uniswap-specific processing
	return newBenchmarkFixtureFromFile(t, "m2m-erc20-t10-c50.json")
}
