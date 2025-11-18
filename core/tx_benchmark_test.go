// Copyright 2015 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// This benchmark compares transaction execution time between:
// - Baseline (standard geth execution)
// - Forerunner (with preplay, cmpreuse, and parallel optimizations)
//
// This version loads real transaction data from uniswap-t100-c20.json

package core_test

import (
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/cmpreuse"
	"github.com/ethereum/go-ethereum/cmpreuse/cmptypes"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	corepkg "github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/optipreplayer/cache"
	"github.com/ethereum/go-ethereum/params"
)

// JSON structures for loading test data
type JSONTestEnv struct {
	CurrentBaseFee       string `json:"currentBaseFee"`
	CurrentCoinbase      string `json:"currentCoinbase"`
	CurrentDifficulty    string `json:"currentDifficulty"`
	CurrentExcessBlobGas string `json:"currentExcessBlobGas"`
	CurrentGasLimit      string `json:"currentGasLimit"`
	CurrentNumber        string `json:"currentNumber"`
	CurrentTimestamp     string `json:"currentTimestamp"`
}

type JSONTestAccount struct {
	Balance string            `json:"balance"`
	Code    string            `json:"code"`
	Nonce   string            `json:"nonce"`
	Storage map[string]string `json:"storage"`
}

type JSONTestTransaction struct {
	Data      string `json:"data"`
	GasLimit  string `json:"gasLimit"`
	GasPrice  string `json:"gasPrice"`
	Nonce     string `json:"nonce"`
	SecretKey string `json:"secretKey"`
	To        string `json:"to"`
	Value     string `json:"value"`
}

type JSONTestCase struct {
	Env         JSONTestEnv                `json:"env"`
	Pre         map[string]JSONTestAccount `json:"pre"`
	Transaction []JSONTestTransaction      `json:"transaction"`
}

type JSONTest struct {
	TestCases map[string]JSONTestCase
}

var (
	routerAddress = common.HexToAddress("0xff00000000000000000000000000000000000022")
	helperAddress = common.HexToAddress("0xff00000000000000000000000000000000000011")
	// aggAddress (0x33e) is an auxiliary contract invoked by the helper when
	// relaying ERC20 transfers in the reference fixture. It needs the same
	// allowances as the router for the simulated state to match mainnet.
	aggAddress    = common.HexToAddress("0x000000000000000000000000000000000000033e")
	extraSpenders = []common.Address{helperAddress, aggAddress}
)

// UnmarshalJSON implements custom JSON unmarshaling
func (t *JSONTest) UnmarshalJSON(data []byte) error {
	t.TestCases = make(map[string]JSONTestCase)
	return json.Unmarshal(data, &t.TestCases)
}

func decodeSwapPath(data []byte) ([]common.Address, error) {
	if len(data) < 4+32*5 {
		return nil, fmt.Errorf("transaction data too short")
	}
	params := data[4:]
	if len(params) < 32*5 {
		return nil, fmt.Errorf("invalid encoded params")
	}
	offset := new(big.Int).SetBytes(params[64:96])
	if !offset.IsUint64() {
		return nil, fmt.Errorf("path offset too large")
	}
	off := int(offset.Uint64())
	if off < 0 || off+32 > len(params) {
		return nil, fmt.Errorf("path offset out of bounds")
	}
	pathData := params[off:]
	length := new(big.Int).SetBytes(pathData[:32])
	if !length.IsUint64() {
		return nil, fmt.Errorf("path length too large")
	}
	count := int(length.Uint64())
	if count < 0 {
		return nil, fmt.Errorf("invalid path length")
	}
	result := make([]common.Address, 0, count)
	for i := 0; i < count; i++ {
		start := 32 + i*32
		end := start + 32
		if end > len(pathData) {
			return nil, fmt.Errorf("path data truncated")
		}
		result = append(result, common.BytesToAddress(pathData[start+12:end]))
	}
	return result, nil
}

func allowanceSlotKey(owner, spender common.Address) string {
	slot := make([]byte, 32)
	slot[31] = 1
	ownerSlot := crypto.Keccak256Hash(append(common.LeftPadBytes(owner.Bytes(), 32), slot...))
	spenderSlot := crypto.Keccak256Hash(append(common.LeftPadBytes(spender.Bytes(), 32), ownerSlot.Bytes()...))
	return strings.ToLower(spenderSlot.Hex())
}

func injectHelperAllowances(test *JSONTestCase, owner common.Address, tokens []common.Address) {
	if len(tokens) == 0 {
		return
	}
	routerKey := allowanceSlotKey(owner, routerAddress)
	for _, tokenAddr := range tokens {
		key := strings.ToLower(tokenAddr.Hex())
		account, ok := test.Pre[key]
		if !ok {
			continue
		}
		if account.Storage == nil {
			account.Storage = make(map[string]string)
		}
		routerAllowance, ok := account.Storage[routerKey]
		if !ok || routerAllowance == "" {
			continue
		}
		for _, spender := range extraSpenders {
			allowanceKey := allowanceSlotKey(owner, spender)
			if _, exists := account.Storage[allowanceKey]; exists {
				continue
			}
			account.Storage[allowanceKey] = routerAllowance
		}
		test.Pre[key] = account
	}
}

// loadJSONTest loads the JSON test file
func loadJSONTest(filename string) (*JSONTestCase, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, fmt.Errorf("failed to read file: %v", err)
	}

	var test JSONTest
	if err := json.Unmarshal(data, &test); err != nil {
		return nil, fmt.Errorf("failed to parse JSON: %v", err)
	}

	// Get the first test case
	for _, testCase := range test.TestCases {
		return &testCase, nil
	}

	return nil, fmt.Errorf("no test cases found")
}

// setupTestEnvFromJSON creates a test environment from JSON data
func setupTestEnvFromJSON(jsonTest *JSONTestCase) (*corepkg.BlockChain, error) {
	db := rawdb.NewMemoryDatabase()

	// Parse coinbase
	coinbase := common.HexToAddress(jsonTest.Env.CurrentCoinbase)

	// Build genesis allocations from pre-state
	alloc := corepkg.GenesisAlloc{}
	for addrHex, account := range jsonTest.Pre {
		addr := common.HexToAddress(addrHex)

		balance := big.NewInt(0)
		if account.Balance != "" && account.Balance != "0x" {
			balance, _ = math.ParseBig256(account.Balance)
		}

		code := common.FromHex(account.Code)

		nonce := uint64(0)
		if account.Nonce != "" && account.Nonce != "0x" && account.Nonce != "0x00" {
			nonceVal, _ := math.ParseUint64(account.Nonce)
			nonce = nonceVal
		}

		storage := make(map[common.Hash]common.Hash)
		for key, value := range account.Storage {
			storage[common.HexToHash(key)] = common.HexToHash(value)
		}

		alloc[addr] = corepkg.GenesisAccount{
			Balance: balance,
			Code:    code,
			Nonce:   nonce,
			Storage: storage,
		}
	}

	// Create genesis
	gspec := corepkg.Genesis{
		Config:   params.TestChainConfig,
		Coinbase: coinbase,
		Alloc:    alloc,
	}

	gspec.MustCommit(db)
	blockchain, _ := corepkg.NewBlockChain(db, nil, gspec.Config, ethash.NewFaker(), vm.Config{}, nil)

	msraCache := cache.NewGlobalCache(60*6, 60*6000, 6144, "")
	msraCache.Synced = func() bool { return true }
	cmpReuse := cmpreuse.NewCmpreuse()
	cmpReuse.MSRACache = msraCache
	blockchain.Cmpreuse = cmpReuse
	blockchain.MSRACache = msraCache
	if blockchain.Warmuper != nil {
		blockchain.Warmuper.SetGlobalCache(msraCache)
	}

	return blockchain, nil
}

// createTransactionFromJSON creates a transaction from JSON data
func createTransactionFromJSON(jsonTx *JSONTestTransaction) (*types.Transaction, *ecdsa.PrivateKey, error) {
	// Parse private key
	keyBytes := common.Hex2Bytes(jsonTx.SecretKey[2:])
	privateKey, err := crypto.ToECDSA(keyBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid private key: %v", err)
	}

	// Parse transaction fields
	nonce, _ := math.ParseUint64(jsonTx.Nonce)
	gasLimit, _ := math.ParseUint64(jsonTx.GasLimit)
	gasPrice, _ := math.ParseBig256(jsonTx.GasPrice)
	value, _ := math.ParseBig256(jsonTx.Value)

	to := common.HexToAddress(jsonTx.To)
	data := common.Hex2Bytes(jsonTx.Data[2:])

	// Create transaction
	tx := types.NewTransaction(nonce, to, value, gasLimit, gasPrice, data)

	// Sign transaction
	signer := types.HomesteadSigner{}
	signedTx, err := types.SignTx(tx, signer, privateKey)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to sign transaction: %v", err)
	}

	return signedTx, privateKey, nil
}

// executeTransaction executes a transaction using the provided MSRAVM configuration.
func executeTransaction(bc *corepkg.BlockChain, tx *types.Transaction, statedb *state.StateDB, header *types.Header, msraCfg vm.MSRAVMConfig) (uint64, bool, error) {
	chainCfg := bc.Config()
	signer := types.MakeSigner(chainCfg, header.Number)
	msg, err := tx.AsMessage(signer)
	if err != nil {
		return 0, false, err
	}

	vmConfig := vm.Config{
		MSRAVMSettings: msraCfg,
		ExtraEips:      []int{3855},
	}

	statedb.Prepare(tx.Hash(), header.Hash(), 0)

	context := corepkg.NewEVMContext(msg, header, bc, nil)
	vmenv := vm.NewEVM(context, statedb, chainCfg, vmConfig)

	gp := new(corepkg.GasPool)
	gp.AddGas(header.GasLimit)
	ret, gasUsed, failed, err := corepkg.ApplyMessage(vmenv, msg, gp)
	if err != nil {
		return gasUsed, failed, err
	}
	if failed {
		return gasUsed, failed, fmt.Errorf("transaction execution reverted")
	}
	_ = ret
	return gasUsed, false, nil
}

func headerFromEnv(env JSONTestEnv) (*types.Header, error) {
	gasLimit, ok := math.ParseUint64(env.CurrentGasLimit)
	if !ok {
		return nil, fmt.Errorf("invalid gas limit: %s", env.CurrentGasLimit)
	}
	blockNum, ok := math.ParseUint64(env.CurrentNumber)
	if !ok {
		return nil, fmt.Errorf("invalid block number: %s", env.CurrentNumber)
	}
	timestamp, ok := math.ParseUint64(env.CurrentTimestamp)
	if !ok {
		return nil, fmt.Errorf("invalid timestamp: %s", env.CurrentTimestamp)
	}
	diff := big.NewInt(0)
	if env.CurrentDifficulty != "" && env.CurrentDifficulty != "0x" {
		val, ok := math.ParseBig256(env.CurrentDifficulty)
		if !ok {
			return nil, fmt.Errorf("invalid difficulty: %s", env.CurrentDifficulty)
		}
		diff = val
	}

	header := &types.Header{
		Number:     new(big.Int).SetUint64(blockNum),
		GasLimit:   gasLimit,
		Time:       timestamp,
		Difficulty: diff,
		Coinbase:   common.HexToAddress(env.CurrentCoinbase),
	}
	return header, nil
}

// TestRealTxTiming splits the benchmark into three focused subtests:
// - Native execution time (baseline geth behaviour)
// - Forerunner optimization time (preplay/cache population)
// - Forerunner execution time using the optimized cache entry
func TestRealTxTiming(t *testing.T) {
	t.Run("NativeTime", func(t *testing.T) {
		fixture := newBenchmarkFixture(t)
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
		t.Logf("Native average duration over %d runs: %s (gas=%d failed=%t)",
			iterations, average, expectedGas, expectedFailed)
	})

	t.Run("OptimizationTime", func(t *testing.T) {
		fixture := newBenchmarkFixture(t)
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
		t.Logf("Optimization average duration over %d runs: %s (cache entry approx size=%d bytes)",
			iterations, average, cacheSizeBytes)
	})

	t.Run("ForerunnerOptimizedExecutionTime", func(t *testing.T) {
		fixture := newBenchmarkFixture(t)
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
		t.Logf("Forerunner optimized execution average duration over %d runs: %s (gas=%d failed=%t cache entry approx size=%d bytes)",
			iterations, average, expectedGas, expectedFailed, cacheSizeBytes)
	})
}

type benchmarkFixture struct {
	testCase *JSONTestCase
	tx       *types.Transaction
	bc       *corepkg.BlockChain
	header   *types.Header
}

// newBenchmarkFixture creates a fixture for Uniswap swap transactions.
// This is kept for backward compatibility and calls the generic factory.
func newBenchmarkFixture(t *testing.T) *benchmarkFixture {
	return newBenchmarkFixtureFromFile(t, "uniswap-t100-c20.json")
}

// newBenchmarkFixtureFromFile creates a benchmark fixture from a JSON test file.
// It automatically detects the transaction type and handles it appropriately:
// - Uniswap swaps (0x38ed1739): requires swap path decoding and allowance injection
// - ERC20 transfers (0xa9059cbb): simple transfer, no special handling needed
func newBenchmarkFixtureFromFile(t *testing.T, filename string) *benchmarkFixture {
	t.Helper()

	jsonTest, err := loadJSONTest(filename)
	if err != nil {
		t.Fatalf("failed to load JSON test: %v", err)
	}
	if len(jsonTest.Transaction) == 0 {
		t.Fatalf("no transactions found in JSON file")
	}

	tx, privateKey, err := createTransactionFromJSON(&jsonTest.Transaction[0])
	if err != nil {
		t.Fatalf("failed to create transaction: %v", err)
	}

	// Detect transaction type by function selector (first 4 bytes of data)
	data := tx.Data()
	if len(data) >= 4 {
		selector := string(data[:4])

		// 0x38ed1739 = swapExactTokensForTokens (Uniswap V2 Router)
		// Requires swap path decoding and helper allowance injection
		if selector == "\x38\xed\x17\x39" {
			path, err := decodeSwapPath(data)
			if err != nil {
				t.Fatalf("failed to decode swap path: %v", err)
			}
			sender := crypto.PubkeyToAddress(privateKey.PublicKey)
			injectHelperAllowances(jsonTest, sender, path)
		}
		// 0xa9059cbb = transfer (ERC20)
		// No special handling needed - direct transfer from sender
		// Other function selectors will be handled as-is
	}

	bc, err := setupTestEnvFromJSON(jsonTest)
	if err != nil {
		t.Fatalf("failed to setup test environment: %v", err)
	}

	header, err := headerFromEnv(jsonTest.Env)
	if err != nil {
		t.Fatalf("failed to build header from env: %v", err)
	}

	parent := bc.CurrentBlock()
	header.ParentHash = parent.Hash()
	header.Root = parent.Root()
	header.UncleHash = types.EmptyUncleHash
	header.TxHash = types.EmptyRootHash
	header.ReceiptHash = types.EmptyRootHash
	header.Bloom = types.Bloom{}
	header.GasUsed = 0
	header.Extra = nil
	header.MixDigest = common.Hash{}
	header.Nonce = types.BlockNonce{}

	return &benchmarkFixture{
		testCase: jsonTest,
		tx:       tx,
		bc:       bc,
		header:   header,
	}
}

func (f *benchmarkFixture) Close() {
	f.bc.Stop()
}

// approximateSize walks the value graph and provides a rough in-memory size.
// It is intentionally best-effort and only used for informative logging.
func approximateSize(value interface{}) uintptr {
	visited := make(map[uintptr]struct{})
	return deepSize(reflect.ValueOf(value), visited)
}

func deepSize(value reflect.Value, visited map[uintptr]struct{}) uintptr {
	if !value.IsValid() {
		return 0
	}

	switch value.Kind() {
	case reflect.Interface:
		size := value.Type().Size()
		if value.IsNil() {
			return size
		}
		return size + deepSize(value.Elem(), visited)
	case reflect.Ptr, reflect.UnsafePointer:
		size := value.Type().Size()
		if value.IsNil() {
			return size
		}
		ptr := value.Pointer()
		if ptr == 0 {
			return size
		}
		if _, seen := visited[ptr]; seen {
			return size
		}
		visited[ptr] = struct{}{}
		return size + deepSize(value.Elem(), visited)
	case reflect.Slice:
		size := value.Type().Size()
		if value.IsNil() {
			return size
		}
		ptr := value.Pointer()
		if ptr != 0 {
			if _, seen := visited[ptr]; seen {
				return size
			}
			visited[ptr] = struct{}{}
		}
		for i := 0; i < value.Len(); i++ {
			size += deepSize(value.Index(i), visited)
		}
		return size
	case reflect.Array:
		size := value.Type().Size()
		for i := 0; i < value.Len(); i++ {
			size += deepSize(value.Index(i), visited)
		}
		return size
	case reflect.Map:
		size := value.Type().Size()
		if value.IsNil() {
			return size
		}
		if ptr := safePointer(value); ptr != 0 {
			if _, seen := visited[ptr]; seen {
				return size
			}
			visited[ptr] = struct{}{}
		}
		iter := value.MapRange()
		for iter.Next() {
			size += deepSize(iter.Key(), visited)
			size += deepSize(iter.Value(), visited)
		}
		return size
	case reflect.Struct:
		size := value.Type().Size()
		for i := 0; i < value.NumField(); i++ {
			size += deepSize(value.Field(i), visited)
		}
		return size
	case reflect.String:
		size := value.Type().Size()
		if value.Len() == 0 {
			return size
		}
		ptr := value.Pointer()
		if ptr != 0 {
			if _, seen := visited[ptr]; seen {
				return size + uintptr(value.Len())
			}
			visited[ptr] = struct{}{}
		}
		return size + uintptr(value.Len())
	default:
		return value.Type().Size()
	}
}

func safePointer(value reflect.Value) uintptr {
	if !value.IsValid() || value.IsNil() || value.Kind() != reflect.Map {
		return 0
	}

	var ptr uintptr
	func() {
		defer func() {
			if recover() != nil {
				ptr = 0
			}
		}()
		ptr = value.Pointer()
	}()
	return ptr
}
