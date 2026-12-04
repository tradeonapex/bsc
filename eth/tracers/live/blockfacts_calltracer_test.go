package live

import (
	"encoding/json"
	"math/big"
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/params"
)

// callTracerFrame is the part of callTracer's frame that decides a value frame.
type callTracerFrame struct {
	Type  string            `json:"type"`
	From  common.Address    `json:"from"`
	To    common.Address    `json:"to"`
	Value *hexutil.Big      `json:"value"`
	Error string            `json:"error"`
	Calls []callTracerFrame `json:"calls"`
}

// valueFrames lists f's non-reverted value frames in entry order. callTracer sets an error only on
// a frame that reverted, and a reverted frame undoes its whole subtree.
func (f callTracerFrame) valueFrames(out []ValueFrame) []ValueFrame {
	if f.Error != "" {
		return out
	}
	kinds := map[string]FrameKind{"CALL": FrameCall, "CREATE": FrameCreate, "CREATE2": FrameCreate2, "SELFDESTRUCT": FrameSelfdestruct}
	if kind, ok := kinds[f.Type]; ok && f.Value != nil && f.Value.ToInt().Sign() > 0 {
		out = append(out, ValueFrame{Kind: kind, From: f.From, To: f.To, Value: f.Value})
	}
	for _, sub := range f.Calls {
		out = sub.valueFrames(out)
	}
	return out
}

// valueFramesChain is a genesis and a chain of value-moving transactions, one per frame shape.
type valueFramesChain struct {
	genesis *core.Genesis
	engine  *beacon.Beacon
	blocks  []*types.Block
}

// Each block holds rounds copies of the transaction set.
func newValueFramesChain(t testing.TB, blocks, rounds int) valueFramesChain {
	t.Helper()
	var (
		key, _    = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
		sender    = crypto.PubkeyToAddress(key.PublicKey)
		router    = common.HexToAddress("0x00000000000000000000000000000000000a0000")
		forwarder = common.HexToAddress("0x00000000000000000000000000000000000b0000")
		sink      = common.HexToAddress("0x00000000000000000000000000000000000c0000")
		reverter  = common.HexToAddress("0x00000000000000000000000000000000000d0000")
		destroyer = common.HexToAddress("0x00000000000000000000000000000000000e0000")
		recipient = common.HexToAddress("0x00000000000000000000000000000000000000aa")
		config    = *params.AllEthashProtocolChanges
		engine    = beacon.New(ethash.NewFaker())
		signer    = types.LatestSigner(&config)
	)
	// forwarder sends 10 to sink, then makes the frames that move no coin.
	forwarderCode := program.New().
		Call(nil, sink, 10, 0, 0, 0, 0).Op(vm.POP).
		StaticCall(nil, sink, 0, 0, 0, 0).Op(vm.POP).
		DelegateCall(nil, sink, 0, 0, 0, 0).Op(vm.POP).
		CallCode(nil, sink, 1, 0, 0, 0, 0).Op(vm.POP).
		Call(nil, sink, 0, 0, 0, 0, 0).Op(vm.POP).
		Op(vm.STOP).Bytes()
	// reverter sends 3 to sink, then reverts.
	reverterCode := program.New().Call(nil, sink, 3, 0, 0, 0, 0).Op(vm.POP).Push(0).Push(0).Op(vm.REVERT).Bytes()
	// router: 100 to forwarder, 5 to reverter (reverts), CREATE2 with 7, then destroyer self-destructs.
	routerCode := program.New().
		Call(nil, forwarder, 100, 0, 0, 0, 0).Op(vm.POP).
		Call(nil, reverter, 5, 0, 0, 0, 0).Op(vm.POP).
		Mstore([]byte{byte(vm.STOP)}, 0).Push(1).Push(1).Push(0).Push(7).Op(vm.CREATE2).Op(vm.POP).
		Call(nil, destroyer, 0, 0, 0, 0, 0).Op(vm.POP).
		Op(vm.STOP).Bytes()
	genesis := &core.Genesis{Config: &config, GasLimit: 60_000_000, Alloc: types.GenesisAlloc{
		sender:    {Balance: big.NewInt(params.Ether)},
		router:    {Balance: big.NewInt(params.Ether), Code: routerCode},
		forwarder: {Balance: big.NewInt(params.Ether), Code: forwarderCode},
		sink:      {Code: []byte{byte(vm.STOP)}},
		reverter:  {Balance: big.NewInt(params.Ether), Code: reverterCode},
		destroyer: {Balance: big.NewInt(50), Code: program.New().Selfdestruct(sink).Bytes()},
	}}

	nonce := uint64(0)
	_, chain, _ := core.GenerateChainWithGenesis(genesis, engine, blocks, func(i int, b *core.BlockGen) {
		add := func(to *common.Address, value int64, gas uint64, data []byte) {
			tx, err := types.SignTx(types.NewTx(&types.LegacyTx{Nonce: nonce, To: to, Value: big.NewInt(value), Gas: gas, GasPrice: b.BaseFee(), Data: data}), signer, key)
			if err != nil {
				t.Fatal(err)
			}
			b.AddTx(tx)
			nonce++
		}
		for range rounds {
			add(&router, 1000, 1_000_000, nil)           // nested value calls, a reverted subtree, CREATE2, SELFDESTRUCT
			add(&reverter, 5, 1_000_000, nil)            // a top-level revert
			add(&recipient, 1000, params.TxGas, nil)     // a plain transfer
			add(&sink, 0, 100_000, nil)                  // no value at all
			add(nil, 77, 100_000, []byte{byte(vm.STOP)}) // a top-level create with value
		}
	})
	return valueFramesChain{genesis: genesis, engine: engine, blocks: chain}
}

// import inserts the chain into a fresh node whose live tracer is hooks.
func (vc valueFramesChain) importWith(t testing.TB, hooks *tracing.Hooks) {
	t.Helper()
	options := core.DefaultConfig().WithStateScheme(rawdb.PathScheme)
	options.VmConfig = vm.Config{Tracer: hooks}
	chain, err := core.NewBlockChain(rawdb.NewMemoryDatabase(), vc.genesis, vc.engine, options)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.Stop()
	if n, err := chain.InsertChain(vc.blocks); err != nil {
		t.Fatalf("block %d: %v", n, err)
	}
}

// TestImportFramesMatchCallTracer imports a chain with clickBlockFacts and callTracer driven by the
// same execution, and checks that every transaction's frames are callTracer's value frames.
func TestImportFramesMatchCallTracer(t *testing.T) {
	activeBlockFacts.Store(nil)
	t.Cleanup(func() { activeBlockFacts.Store(nil) })

	facts, err := tracers.LiveDirectory.New(BlockFactsName, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	var (
		chainConfig *params.ChainConfig
		call        *tracers.Tracer
		pre         *tracers.Tracer
		txHash      common.Hash
		calls       = make(map[common.Hash]json.RawMessage)
		pres        = make(map[common.Hash]json.RawMessage)
	)
	hooks := &tracing.Hooks{
		OnBlockchainInit: func(cfg *params.ChainConfig) { chainConfig = cfg; facts.OnBlockchainInit(cfg) },
		OnBlockStart:     facts.OnBlockStart,
		OnBlockEnd:       facts.OnBlockEnd,
		OnOpcode: func(pc uint64, op byte, gas, cost uint64, scope tracing.OpContext, rData []byte, depth int, err error) {
			facts.OnOpcode(pc, op, gas, cost, scope, rData, depth, err)
			pre.OnOpcode(pc, op, gas, cost, scope, rData, depth, err)
		},
		OnTxStart: func(env *tracing.VMContext, tx *types.Transaction, from common.Address) {
			facts.OnTxStart(env, tx, from)
			txHash = tx.Hash()
			if call, err = tracers.DefaultDirectory.New("callTracer", &tracers.Context{TxHash: txHash}, json.RawMessage(`{}`), chainConfig); err != nil {
				t.Fatal(err)
			}
			call.OnTxStart(env, tx, from)
			if pre, err = tracers.DefaultDirectory.New("prestateTracer", &tracers.Context{TxHash: txHash}, blockFactsReadSetConfig, chainConfig); err != nil {
				t.Fatal(err)
			}
			pre.OnTxStart(env, tx, from)
		},
		OnTxEnd: func(receipt *types.Receipt, err error) {
			facts.OnTxEnd(receipt, err)
			call.OnTxEnd(receipt, err)
			result, rerr := call.GetResult()
			if rerr != nil {
				t.Fatal(rerr)
			}
			calls[txHash] = result
			pre.OnTxEnd(receipt, err)
			if pres[txHash], rerr = pre.GetResult(); rerr != nil {
				t.Fatal(rerr)
			}
		},
		OnEnter: func(depth int, typ byte, from, to common.Address, input []byte, gas uint64, value *big.Int) {
			facts.OnEnter(depth, typ, from, to, input, gas, value)
			call.OnEnter(depth, typ, from, to, input, gas, value)
		},
		OnExit: func(depth int, output []byte, gasUsed uint64, err error, reverted bool) {
			facts.OnExit(depth, output, gasUsed, err, reverted)
			call.OnExit(depth, output, gasUsed, err, reverted)
		},
	}
	vc := newValueFramesChain(t, 2, 1)
	vc.importWith(t, hooks)

	// Frames per transaction, in block order. In block 2 the CREATE2 address is taken, so the
	// create reverts, and the destroyer is gone, so the call to it moves nothing.
	wantCounts := [][]int{{5, 0, 1, 0, 1}, {3, 0, 1, 0, 1}}
	for b, block := range vc.blocks {
		sealed := lookupBlockFacts(block.Hash())
		if len(sealed) != len(block.Transactions()) {
			t.Fatalf("block %d: %d transactions sealed of %d", block.NumberU64(), len(sealed), len(block.Transactions()))
		}
		for i, tx := range sealed {
			var top callTracerFrame
			if err := json.Unmarshal(calls[tx.hash], &top); err != nil {
				t.Fatal(err)
			}
			want := top.valueFrames(nil)
			if !reflect.DeepEqual(tx.frames, want) {
				t.Errorf("block %d tx %d:\n got %s\nwant %s", block.NumberU64(), i, frameJSON(t, tx.frames), frameJSON(t, want))
			}
			if !jsonEqual(t, tx.calls, calls[tx.hash]) {
				t.Errorf("block %d tx %d: recorded calls differ from callTracer:\n got %s\nwant %s", block.NumberU64(), i, tx.calls, calls[tx.hash])
			}
			if !jsonEqual(t, tx.pre, pres[tx.hash]) {
				t.Errorf("block %d tx %d: recorded read set differs from prestateTracer:\n got %s\nwant %s", block.NumberU64(), i, tx.pre, pres[tx.hash])
			}
			if len(tx.frames) != wantCounts[b][i] {
				t.Errorf("block %d tx %d: %d frames, want %d: %s", block.NumberU64(), i, len(tx.frames), wantCounts[b][i], frameJSON(t, tx.frames))
			}
		}
	}
}

// jsonEqual reports whether a and b hold the same JSON value.
func jsonEqual(t *testing.T, a, b json.RawMessage) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatalf("%s: %v", a, err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	return reflect.DeepEqual(x, y)
}

// TestImportReadSetHoldsTheSlotOfAnSStoreThatRanOutOfGas imports a transaction whose SSTORE runs
// out of gas. geth's prestate tracer skips the failed opcode, so its read set lacks the slot. The
// recorded read set holds it, at its value before the transaction.
func TestImportReadSetHoldsTheSlotOfAnSStoreThatRanOutOfGas(t *testing.T) {
	activeBlockFacts.Store(nil)
	t.Cleanup(func() { activeBlockFacts.Store(nil) })
	var (
		key, _  = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
		sender  = crypto.PubkeyToAddress(key.PublicKey)
		slotter = common.HexToAddress("0x00000000000000000000000000000000000f0000")
		config  = *params.AllEthashProtocolChanges
		engine  = beacon.New(ethash.NewFaker())
		signer  = types.LatestSigner(&config)
		one     = common.BigToHash(big.NewInt(1))
	)
	// slotter writes zero over a non-zero slot 0: a cold reset costs 5000 gas.
	genesis := &core.Genesis{Config: &config, Alloc: types.GenesisAlloc{
		sender:  {Balance: big.NewInt(params.Ether)},
		slotter: {Code: program.New().Push(0).Push(0).Op(vm.SSTORE).Op(vm.STOP).Bytes(), Storage: map[common.Hash]common.Hash{{}: one}},
	}}
	_, blocks, receipts := core.GenerateChainWithGenesis(genesis, engine, 1, func(i int, b *core.BlockGen) {
		// The pushes cost 6 gas, leaving 2000 for the SSTORE.
		tx, err := types.SignTx(types.NewTx(&types.LegacyTx{Nonce: 0, To: &slotter, Gas: params.TxGas + 2006, GasPrice: b.BaseFee()}), signer, key)
		if err != nil {
			t.Fatal(err)
		}
		b.AddTx(tx)
	})
	if receipts[0][0].Status != types.ReceiptStatusFailed {
		t.Fatal("the SSTORE did not run out of gas")
	}
	hooks, err := tracers.LiveDirectory.New(BlockFactsName, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	hooks.OnClose = nil // the chain stops before the read below; the collector must stay
	valueFramesChain{genesis: genesis, engine: engine, blocks: blocks}.importWith(t, hooks)

	sealed := lookupBlockFacts(blocks[0].Hash())
	if len(sealed) != 1 {
		t.Fatalf("%d transactions sealed, want 1", len(sealed))
	}
	var pre map[common.Address]struct {
		Storage map[common.Hash]common.Hash `json:"storage"`
	}
	if err := json.Unmarshal(sealed[0].pre, &pre); err != nil {
		t.Fatal(err)
	}
	if got := pre[slotter].Storage[common.Hash{}]; got != one {
		t.Fatalf("read set slot 0 of the slotter = %s, want %s; read set %s", got, one, sealed[0].pre)
	}
}

// BenchmarkImportBlockFacts measures what the collector adds to a block import: the same chain of
// 100-transaction blocks is imported with no tracer, and with the collector.
func BenchmarkImportBlockFacts(b *testing.B) {
	const blocks = 20
	for _, traced := range []bool{false, true} {
		name := map[bool]string{false: "no-tracer", true: "collector"}[traced]
		b.Run(name, func(b *testing.B) {
			vc := newValueFramesChain(b, blocks, 20)
			b.ResetTimer()
			for range b.N {
				b.StopTimer()
				activeBlockFacts.Store(nil)
				var hooks *tracing.Hooks
				if traced {
					var err error
					if hooks, err = tracers.LiveDirectory.New(BlockFactsName, json.RawMessage(`{}`)); err != nil {
						b.Fatal(err)
					}
				}
				options := core.DefaultConfig().WithStateScheme(rawdb.PathScheme)
				options.VmConfig = vm.Config{Tracer: hooks}
				chain, err := core.NewBlockChain(rawdb.NewMemoryDatabase(), vc.genesis, vc.engine, options)
				if err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				if n, err := chain.InsertChain(vc.blocks); err != nil {
					b.Fatalf("block %d: %v", n, err)
				}
				b.StopTimer()
				chain.Stop()
			}
			b.ReportMetric(float64(b.Elapsed().Microseconds())/float64(b.N*blocks), "µs/block")
			activeBlockFacts.Store(nil)
		})
	}
}
