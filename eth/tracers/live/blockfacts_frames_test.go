package live

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/metrics"
)

var (
	addrSender = common.HexToAddress("0x00000000000000000000000000000000000000e0")
	addrA      = common.HexToAddress("0x00000000000000000000000000000000000000a1")
	addrB      = common.HexToAddress("0x00000000000000000000000000000000000000b2")
	addrC      = common.HexToAddress("0x00000000000000000000000000000000000000c3")
	addrD      = common.HexToAddress("0x00000000000000000000000000000000000000d4")
)

// frameEvent is one OnEnter, or one OnExit when exit is set.
type frameEvent struct {
	exit     bool
	reverted bool
	typ      vm.OpCode
	from, to common.Address
	value    int64
}

func enter(typ vm.OpCode, from, to common.Address, value int64) frameEvent {
	return frameEvent{typ: typ, from: from, to: to, value: value}
}

func exit() frameEvent { return frameEvent{exit: true} }

func revert() frameEvent { return frameEvent{exit: true, reverted: true} }

func frame(kind FrameKind, from, to common.Address, value int64) ValueFrame {
	return ValueFrame{Kind: kind, From: from, To: to, Value: (*hexutil.Big)(big.NewInt(value))}
}

// beginTestTx starts tx on c the way onTxStart does, with a stub in place of the prestate tracer,
// which needs a live state database.
func beginTestTx(c *blockFactsCollector, tx *types.Transaction) {
	c.txHash = tx.Hash()
	c.resetFrames()
	diff := factsDiff(tx.Hash().Hex()).diff
	c.tx = &tracers.Tracer{Hooks: &tracing.Hooks{}, GetResult: func() (json.RawMessage, error) { return diff, nil }}
}

// runTestTx drives one transaction's frame hooks and ends it with txErr.
func runTestTx(c *blockFactsCollector, tx *types.Transaction, events []frameEvent, txErr error) {
	beginTestTx(c, tx)
	for _, ev := range events {
		if ev.exit {
			c.onExit(len(c.marks)-1, nil, 0, nil, ev.reverted)
			continue
		}
		c.onEnter(len(c.marks), byte(ev.typ), ev.from, ev.to, nil, 0, big.NewInt(ev.value))
	}
	c.onTxEnd(&types.Receipt{}, txErr)
}

func TestValueFrames(t *testing.T) {
	cases := []struct {
		name   string
		events []frameEvent
		want   []ValueFrame
	}{
		{
			name: "nested calls with value",
			events: []frameEvent{
				enter(vm.CALL, addrSender, addrA, 100),
				enter(vm.CALL, addrA, addrB, 10),
				enter(vm.CALL, addrB, addrC, 1),
				exit(), exit(), exit(),
			},
			want: []ValueFrame{
				frame(FrameCall, addrSender, addrA, 100),
				frame(FrameCall, addrA, addrB, 10),
				frame(FrameCall, addrB, addrC, 1),
			},
		},
		{
			name: "reverted inner frame under a successful parent",
			events: []frameEvent{
				enter(vm.CALL, addrSender, addrA, 100),
				enter(vm.CALL, addrA, addrB, 10),
				enter(vm.CALL, addrB, addrC, 5), // succeeds, but inside B's reverted subtree
				exit(),
				revert(),
				enter(vm.CALL, addrA, addrD, 3),
				exit(),
				exit(),
			},
			want: []ValueFrame{
				frame(FrameCall, addrSender, addrA, 100),
				frame(FrameCall, addrA, addrD, 3),
			},
		},
		{
			name: "top-level revert",
			events: []frameEvent{
				enter(vm.CALL, addrSender, addrA, 100),
				enter(vm.CALL, addrA, addrB, 10),
				exit(),
				revert(),
			},
			want: nil,
		},
		{
			name: "create2 with value under a zero-value call",
			events: []frameEvent{
				enter(vm.CALL, addrSender, addrA, 0),
				enter(vm.CREATE2, addrA, addrB, 7),
				exit(),
				exit(),
			},
			want: []ValueFrame{frame(FrameCreate2, addrA, addrB, 7)},
		},
		{
			name: "top-level create with value",
			events: []frameEvent{
				enter(vm.CREATE, addrSender, addrA, 9),
				exit(),
			},
			want: []ValueFrame{frame(FrameCreate, addrSender, addrA, 9)},
		},
		{
			name: "selfdestruct sends the balance",
			events: []frameEvent{
				enter(vm.CALL, addrSender, addrA, 0),
				enter(vm.SELFDESTRUCT, addrA, addrB, 50),
				exit(),
				exit(),
			},
			want: []ValueFrame{frame(FrameSelfdestruct, addrA, addrB, 50)},
		},
		{
			name: "zero-value, static, delegate and callcode frames drop; the rest number densely",
			events: []frameEvent{
				enter(vm.CALL, addrSender, addrA, 100),
				enter(vm.CALL, addrA, addrB, 0),
				exit(),
				enter(vm.STATICCALL, addrA, addrB, 0),
				exit(),
				enter(vm.DELEGATECALL, addrA, addrB, 100), // carries the parent's value
				enter(vm.CALL, addrA, addrC, 4),           // runs as A inside the delegate frame
				exit(),
				exit(),
				enter(vm.CALLCODE, addrA, addrB, 5),
				exit(),
				enter(vm.CALL, addrA, addrD, 2),
				exit(),
				exit(),
			},
			want: []ValueFrame{
				frame(FrameCall, addrSender, addrA, 100),
				frame(FrameCall, addrA, addrC, 4),
				frame(FrameCall, addrA, addrD, 2),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCollector(t, 4)
			tx := testBlock(1, 0).Transactions()[0]
			runTestTx(c, tx, tc.events, nil)
			got, ok := c.pending[tx.Hash()]
			if !ok {
				t.Fatal("transaction not recorded")
			}
			if !reflect.DeepEqual(got.frames, tc.want) {
				t.Fatalf("frames:\n got %s\nwant %s", frameJSON(t, got.frames), frameJSON(t, tc.want))
			}
		})
	}
}

func TestValueFramesResetBetweenTransactions(t *testing.T) {
	c := newTestCollector(t, 4)
	txs := testBlock(1, 0, 1).Transactions()
	runTestTx(c, txs[0], []frameEvent{enter(vm.CALL, addrSender, addrA, 1), exit()}, nil)
	runTestTx(c, txs[1], []frameEvent{enter(vm.CALL, addrSender, addrB, 2), exit()}, nil)
	if got := c.pending[txs[0].Hash()].frames; !reflect.DeepEqual(got, []ValueFrame{frame(FrameCall, addrSender, addrA, 1)}) {
		t.Fatalf("first tx frames = %s", frameJSON(t, got))
	}
	if got := c.pending[txs[1].Hash()].frames; !reflect.DeepEqual(got, []ValueFrame{frame(FrameCall, addrSender, addrB, 2)}) {
		t.Fatalf("second tx frames = %s", frameJSON(t, got))
	}
}

func TestFramesOutsideTransactionAreIgnored(t *testing.T) {
	c := newTestCollector(t, 4)
	// A system call, such as the parent block hash contract, runs with no transaction open.
	c.onEnter(0, byte(vm.CALL), addrSender, addrA, nil, 0, big.NewInt(1))
	c.onExit(0, nil, 0, nil, false)
	if len(c.frames) != 0 || len(c.marks) != 0 {
		t.Fatalf("system call recorded: frames %d, marks %d", len(c.frames), len(c.marks))
	}
}

func TestFramesOutOfStepKeepDiffAndFailFrames(t *testing.T) {
	cases := []struct {
		name   string
		events []frameEvent
	}{
		{"exit without entry", []frameEvent{exit()}},
		{"entry without exit", []frameEvent{enter(vm.CALL, addrSender, addrA, 1)}},
		{"unknown frame type", []frameEvent{enter(vm.ADD, addrSender, addrA, 1), exit()}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCollector(t, 4)
			tx := testBlock(1, 0).Transactions()[0]
			runTestTx(c, tx, tc.events, nil)
			got, ok := c.pending[tx.Hash()]
			if !ok || got.diff == nil {
				t.Fatal("the diff of a transaction with untrusted frames was dropped")
			}
			if got.framesOK || got.frames != nil {
				t.Fatalf("untrusted frames kept: framesOK %v, frames %s", got.framesOK, frameJSON(t, got.frames))
			}
		})
	}
}

// TestFailedFramesKeepPrestateAnswer seals a block whose second transaction's frame hooks went out
// of step. The prestate answer is unchanged, and only the clickBlockFacts answer is refused.
func TestFailedFramesKeepPrestateAnswer(t *testing.T) {
	c := newTestCollector(t, 4)
	block := testBlock(1, 0, 1)
	txs := block.Transactions()
	c.onBlockStart(tracing.BlockEvent{Block: block})
	runTestTx(c, txs[0], []frameEvent{enter(vm.CALL, addrSender, addrA, 1000), exit()}, nil)
	runTestTx(c, txs[1], []frameEvent{enter(vm.CALL, addrSender, addrA, 5)}, nil) // never exits
	c.onBlockEnd(nil)

	// live is nil: a request that reached it would panic, so an answer proves the buffer answered.
	api := NewBlockFactsDebugAPI(nil)
	got, err := api.TraceBlockByHash(context.Background(), block.Hash(), traceConfig(t, `{"tracer":"prestateTracer","tracerConfig":{"diffMode":true,"disableCode":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	want := `[` +
		`{"txHash":"` + txs[0].Hash().Hex() + `","result":{"post":{},"pre":{"` + txs[0].Hash().Hex() + `":{}}}},` +
		`{"txHash":"` + txs[1].Hash().Hex() + `","result":{"post":{},"pre":{"` + txs[1].Hash().Hex() + `":{}}}}` +
		`]`
	if string(body) != want {
		t.Fatalf("prestate answer changed:\n got %s\nwant %s", body, want)
	}

	refused := blockFactsFramesRefused.Snapshot().Count()
	if _, err := api.TraceBlockByHash(context.Background(), block.Hash(), traceConfig(t, `{"tracer":"clickBlockFacts"}`)); err == nil {
		t.Fatal("a block with failed frames was answered")
	}
	if n := blockFactsFramesRefused.Snapshot().Count() - refused; n != 1 {
		t.Fatalf("frames_refused rose by %d, want 1", n)
	}
}

func TestFailedTransactionRecordsNoFrames(t *testing.T) {
	c := newTestCollector(t, 4)
	tx := testBlock(1, 0).Transactions()[0]
	runTestTx(c, tx, []frameEvent{enter(vm.CALL, addrSender, addrA, 1), exit()}, errors.New("nonce too low"))
	if _, ok := c.pending[tx.Hash()]; ok {
		t.Fatal("a transaction the producer dropped was recorded")
	}
}

// sealFramesBlock seals a two-transaction block whose first transaction moves value.
func sealFramesBlock(t *testing.T) *types.Block {
	t.Helper()
	c := newTestCollector(t, 4)
	block := testBlock(1, 0, 1)
	txs := block.Transactions()
	c.onBlockStart(tracing.BlockEvent{Block: block})
	runTestTx(c, txs[0], []frameEvent{
		enter(vm.CALL, addrSender, addrA, 1000),
		enter(vm.CALL, addrA, addrB, 255),
		exit(),
		exit(),
	}, nil)
	runTestTx(c, txs[1], []frameEvent{enter(vm.CALL, addrSender, addrA, 0), exit()}, nil)
	c.onBlockEnd(nil)
	if lookupBlockFacts(block.Hash()) == nil {
		t.Fatal("block not sealed")
	}
	return block
}

// TestPrestateAnswerUnchanged pins the prestate answer to the bytes it had before frames existed.
func TestPrestateAnswerUnchanged(t *testing.T) {
	block := sealFramesBlock(t)
	txs := block.Transactions()
	got, err := NewBlockFactsDebugAPI(nil).TraceBlockByHash(context.Background(), block.Hash(), traceConfig(t, `{"tracer":"prestateTracer","tracerConfig":{"diffMode":true,"disableCode":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got.([]BlockFactsTx); !ok {
		t.Fatalf("answer type %T, want []BlockFactsTx", got)
	}
	body, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	want := `[` +
		`{"txHash":"` + txs[0].Hash().Hex() + `","result":{"post":{},"pre":{"` + txs[0].Hash().Hex() + `":{}}}},` +
		`{"txHash":"` + txs[1].Hash().Hex() + `","result":{"post":{},"pre":{"` + txs[1].Hash().Hex() + `":{}}}}` +
		`]`
	if string(body) != want {
		t.Fatalf("prestate answer changed:\n got %s\nwant %s", body, want)
	}
}

func TestBlockFactsAnswerCarriesDiffAndFrames(t *testing.T) {
	block := sealFramesBlock(t)
	txs := block.Transactions()
	got, err := NewBlockFactsDebugAPI(nil).TraceBlockByHash(context.Background(), block.Hash(), traceConfig(t, `{"tracer":"clickBlockFacts"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	want := `[` +
		`{"txHash":"` + txs[0].Hash().Hex() + `","result":{"diff":{"post":{},"pre":{"` + txs[0].Hash().Hex() + `":{}}},"frames":[` +
		`{"kind":"call","from":"0x00000000000000000000000000000000000000e0","to":"0x00000000000000000000000000000000000000a1","value":"0x3e8"},` +
		`{"kind":"call","from":"0x00000000000000000000000000000000000000a1","to":"0x00000000000000000000000000000000000000b2","value":"0xff"}]}},` +
		`{"txHash":"` + txs[1].Hash().Hex() + `","result":{"diff":{"post":{},"pre":{"` + txs[1].Hash().Hex() + `":{}}},"frames":[]}}` +
		`]`
	if string(body) != want {
		t.Fatalf("clickBlockFacts answer:\n got %s\nwant %s", body, want)
	}
}

func TestBlockFactsAnswerMissIsAnError(t *testing.T) {
	newTestCollector(t, 4)
	// live is nil: a request that reached it would panic, so an error proves the buffer answered.
	_, err := NewBlockFactsDebugAPI(nil).TraceBlockByHash(context.Background(), common.HexToHash("0x01"), traceConfig(t, `{"tracer":"clickBlockFacts"}`))
	if err == nil {
		t.Fatal("a block outside the buffer was answered")
	}
}

func TestBlockFactsTraceConfig(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		want    bool
		wantErr bool
	}{
		{"bare tracer", `{"tracer":"clickBlockFacts"}`, true, false},
		{"empty tracer config and a timeout", `{"tracer":"clickBlockFacts","timeout":"10s","tracerConfig":{}}`, true, false},
		{"null tracer config", `{"tracer":"clickBlockFacts","tracerConfig":null}`, true, false},
		{"no config", ``, false, false},
		{"prestate request", `{"tracer":"prestateTracer","tracerConfig":{"diffMode":true,"disableCode":true}}`, false, false},
		{"tracer option", `{"tracer":"clickBlockFacts","tracerConfig":{"diffMode":true}}`, true, true},
		{"tracer config not an object", `{"tracer":"clickBlockFacts","tracerConfig":[1]}`, true, true},
		{"logger option", `{"tracer":"clickBlockFacts","enableMemory":true}`, true, true},
		{"chain overrides", `{"tracer":"clickBlockFacts","overrides":{"chainId":1}}`, true, true},
	}
	for _, tc := range cases {
		got, err := blockFactsTraceConfig(traceConfig(t, tc.body))
		if got != tc.want || (err != nil) != tc.wantErr {
			t.Errorf("%s: blockFactsTraceConfig = %v, %v; want %v, error %v", tc.name, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestBlockFactsRequestWithOptionsIsAnError(t *testing.T) {
	block := sealFramesBlock(t)
	// live is nil: a request handed to it would panic, so an error proves it never got there.
	_, err := NewBlockFactsDebugAPI(nil).TraceBlockByHash(context.Background(), block.Hash(), traceConfig(t, `{"tracer":"clickBlockFacts","tracerConfig":{"onlyTopCall":true}}`))
	if err == nil || err.Error() != "blockfacts: clickBlockFacts takes no options" {
		t.Fatalf("err = %v, want takes no options", err)
	}
}

// TestBlockFactsRequestsLeavePrestateCounters checks that clickBlockFacts requests count only in
// their own counters: served and fallback measure the prestate path.
func TestBlockFactsRequestsLeavePrestateCounters(t *testing.T) {
	block := sealFramesBlock(t)
	api := NewBlockFactsDebugAPI(nil)
	request := traceConfig(t, `{"tracer":"clickBlockFacts"}`)
	counters := []*metrics.Counter{blockFactsServed, blockFactsFallback, blockFactsFramesServed, blockFactsFramesMiss}
	before := make([]int64, len(counters))
	for i, c := range counters {
		before[i] = c.Snapshot().Count()
	}
	if _, err := api.TraceBlockByHash(context.Background(), block.Hash(), request); err != nil {
		t.Fatal(err)
	}
	if _, err := api.TraceBlockByHash(context.Background(), common.HexToHash("0x01"), request); err == nil {
		t.Fatal("a block outside the buffer was answered")
	}
	for i, want := range []int64{0, 0, 1, 1} {
		if got := counters[i].Snapshot().Count() - before[i]; got != want {
			t.Errorf("counter %d rose by %d, want %d (served, fallback, frames_served, frames_miss)", i, got, want)
		}
	}
}

func TestValueFrameCopiesValue(t *testing.T) {
	c := newTestCollector(t, 4)
	tx := testBlock(1, 0).Transactions()[0]
	beginTestTx(c, tx)
	value := big.NewInt(1000)
	c.onEnter(0, byte(vm.CALL), addrSender, addrA, nil, 0, value)
	value.SetInt64(1)
	c.onExit(0, nil, 0, nil, false)
	c.onTxEnd(&types.Receipt{}, nil)
	if got := c.pending[tx.Hash()].frames[0].Value.ToInt(); got.Int64() != 1000 {
		t.Fatalf("frame value = %v, want 1000: the hook's pointer was kept", got)
	}
}

// BenchmarkFrameHooksPerBlock measures the frame hooks alone over one block of 300 transactions,
// each opening 12 frames, 3 of them with value and one reverted subtree.
func BenchmarkFrameHooksPerBlock(b *testing.B) {
	activeBlockFacts.Store(nil)
	b.Cleanup(func() { activeBlockFacts.Store(nil) })
	if _, err := newBlockFactsCollector(json.RawMessage(`{}`)); err != nil {
		b.Fatal(err)
	}
	c := activeBlockFacts.Load()
	nonces := make([]uint64, 300)
	for i := range nonces {
		nonces[i] = uint64(i)
	}
	txs := testBlock(1, nonces...).Transactions()
	events := []frameEvent{
		enter(vm.CALL, addrSender, addrA, 100),
		enter(vm.STATICCALL, addrA, addrB, 0), exit(),
		enter(vm.STATICCALL, addrA, addrB, 0), exit(),
		enter(vm.CALL, addrA, addrB, 0),
		enter(vm.DELEGATECALL, addrB, addrC, 0), exit(),
		enter(vm.CALL, addrB, addrC, 7), exit(),
		exit(),
		enter(vm.CALL, addrA, addrD, 0),
		enter(vm.CALL, addrD, addrC, 3), exit(),
		revert(),
		enter(vm.STATICCALL, addrA, addrB, 0), exit(),
		enter(vm.STATICCALL, addrA, addrB, 0), exit(),
		enter(vm.CALL, addrA, addrSender, 90), exit(),
		enter(vm.STATICCALL, addrA, addrB, 0), exit(),
		exit(),
	}
	values := make([]*big.Int, len(events))
	for i, ev := range events {
		values[i] = big.NewInt(ev.value)
	}
	diff := factsDiff("x").diff
	stub := &tracers.Tracer{Hooks: &tracing.Hooks{}, GetResult: func() (json.RawMessage, error) { return diff, nil }}
	receipt := &types.Receipt{}
	b.ReportAllocs()
	for range b.N {
		for _, tx := range txs {
			c.txHash = tx.Hash()
			c.resetFrames()
			c.tx = stub
			for i, ev := range events {
				if ev.exit {
					c.onExit(len(c.marks)-1, nil, 0, nil, ev.reverted)
				} else {
					c.onEnter(len(c.marks), byte(ev.typ), ev.from, ev.to, nil, 0, values[i])
				}
			}
			c.onTxEnd(receipt, nil)
		}
		clear(c.pending)
	}
}

func frameJSON(t *testing.T, frames []ValueFrame) string {
	t.Helper()
	b, err := json.Marshal(frames)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
