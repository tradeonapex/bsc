package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/tracers"
)

func newTestCollector(t *testing.T) *blockFactsCollector {
	t.Helper()
	activeBlockFacts.Store(nil)
	t.Cleanup(func() { activeBlockFacts.Store(nil) })
	if _, err := newBlockFactsCollector(json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	return activeBlockFacts.Load()
}

// testBlock is block number, with header time number, holding one transaction per nonce.
func testBlock(number int64, nonces ...uint64) *types.Block {
	txs := make(types.Transactions, len(nonces))
	for i, n := range nonces {
		txs[i] = types.NewTx(&types.LegacyTx{Nonce: n, GasPrice: big.NewInt(1), Gas: 21000})
	}
	header := &types.Header{Number: big.NewInt(number), Time: uint64(number)}
	return types.NewBlockWithHeader(header).WithBody(types.Body{Transactions: txs})
}

func factsDiff(s string) txFacts {
	return txFacts{diff: json.RawMessage(`{"post":{},"pre":{"` + s + `":{}}}`), framesOK: true}
}

func TestSealKeepsOnlyBlockTransactionsInOrder(t *testing.T) {
	c := newTestCollector(t)
	block := testBlock(1, 1, 2)
	txs := block.Transactions()
	c.pending[txs[1].Hash()] = factsDiff("b")
	c.pending[txs[0].Hash()] = factsDiff("a")
	c.pending[common.HexToHash("0xdead")] = factsDiff("rolled-back")

	sealViaHooks(c, block)

	got := lookupBlockFacts(block.Hash())
	if len(got) != 2 || got[0].hash != txs[0].Hash() || got[1].hash != txs[1].Hash() {
		t.Fatalf("facts not aligned with block order: %+v", got)
	}
	if len(c.pending) != 0 {
		t.Fatalf("pending not cleared: %d left", len(c.pending))
	}
}

func TestSealSkipsBlockWithMissingTransaction(t *testing.T) {
	c := newTestCollector(t)
	block := testBlock(1, 1, 2)
	c.pending[block.Transactions()[0].Hash()] = factsDiff("a")

	sealViaHooks(c, block)

	if got := lookupBlockFacts(block.Hash()); got != nil {
		t.Fatalf("partial block served: %+v", got)
	}
	if len(c.pending) != 0 {
		t.Fatalf("pending not cleared: %d left", len(c.pending))
	}
}

func TestMemoryEvictsByBlockTimeAndKeepsAResealedBlockOnce(t *testing.T) {
	store, err := newBlockStore(storeConfig{memoryWindow: 2 * time.Second, diskWindow: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	b1, b2, b3, b5 := testBlock(1), testBlock(2), testBlock(3), testBlock(5)
	for _, b := range []*types.Block{b1, b2, b2, b3, b5} { // a reorg rebuilt b2
		store.put(&sealedBlock{hash: b.Hash(), time: b.Time()})
	}
	// Block 5 is newest, so the window keeps times 3 to 5.
	if store.get(b1.Hash()) != nil || store.get(b2.Hash()) != nil {
		t.Fatal("blocks older than the window stay in memory")
	}
	if store.get(b3.Hash()) == nil || store.get(b5.Hash()) == nil {
		t.Fatal("blocks inside the window are missing")
	}
	if len(store.order) != 2 {
		t.Fatalf("memory holds %d entries, want 2", len(store.order))
	}
}

func TestDiskServesWhatMemoryEvictedAndSurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	cfg := storeConfig{memoryWindow: time.Second, diskWindow: time.Hour, diskPath: dir}
	store, err := newBlockStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	old, newer := testBlock(1, 0), testBlock(10)
	tx := sealedTx{hash: old.Transactions()[0].Hash(), txFacts: factsDiff("a")}
	tx.pre, tx.calls = json.RawMessage(`{"pre":1}`), json.RawMessage(`{"calls":1}`)
	store.put(&sealedBlock{hash: old.Hash(), time: old.Time(), txs: []sealedTx{tx}})
	store.put(&sealedBlock{hash: newer.Hash(), time: newer.Time()})
	store.close() // writes what is queued

	store, err = newBlockStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.close()
	got := store.get(old.Hash())
	if got == nil || len(got.txs) != 1 {
		t.Fatalf("disk lost the evicted block: %+v", got)
	}
	if g := got.txs[0]; g.hash != tx.hash || string(g.diff) != string(tx.diff) || string(g.pre) != `{"pre":1}` || string(g.calls) != `{"calls":1}` || !g.framesOK {
		t.Fatalf("disk changed the facts: %+v", g)
	}
}

func TestDiskPrunesBlocksOlderThanItsWindow(t *testing.T) {
	store, err := newBlockStore(storeConfig{memoryWindow: time.Second, diskWindow: 10 * time.Second, diskPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer store.close()
	old, kept := testBlock(5), testBlock(20)
	store.write(&sealedBlock{hash: old.Hash(), time: old.Time()})
	store.write(&sealedBlock{hash: kept.Hash(), time: kept.Time()})
	store.prune(25) // the window keeps times 15 to 25
	if _, err := store.disk.Get(blockKey(old.Hash())); err == nil {
		t.Fatal("a block older than the window stays on disk")
	}
	if _, err := store.disk.Get(blockKey(kept.Hash())); err != nil {
		t.Fatal("a block inside the window left the disk")
	}
	if ok, _ := store.disk.Has(timeKey(old.Time(), old.Hash())); ok {
		t.Fatal("the pruned block's time key stays")
	}
}

// traceConfig decodes body the way the RPC server decodes a debug_traceBlockByHash config.
func traceConfig(t *testing.T, body string) *tracers.TraceConfig {
	t.Helper()
	if body == "" {
		return nil
	}
	var cfg tracers.TraceConfig
	if err := json.Unmarshal([]byte(body), &cfg); err != nil {
		t.Fatal(err)
	}
	return &cfg
}

func TestSealedTraceConfigMatchesOnlyTheRecordedTrace(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"indexer request", `{"tracer":"prestateTracer","tracerConfig":{"diffMode":true,"disableCode":true}}`, true},
		{"key order and timeout do not matter", `{"tracer":"prestateTracer","timeout":"10s","tracerConfig":{"disableCode":true,"diffMode":true}}`, true},
		{"no config", ``, false},
		{"default tracer", `{}`, false},
		{"other tracer", `{"tracer":"callTracer","tracerConfig":{"diffMode":true,"disableCode":true}}`, false},
		{"not diff mode", `{"tracer":"prestateTracer","tracerConfig":{"disableCode":true}}`, false},
		{"with code", `{"tracer":"prestateTracer","tracerConfig":{"diffMode":true}}`, false},
		{"extra option", `{"tracer":"prestateTracer","tracerConfig":{"diffMode":true,"disableCode":true,"disableStorage":true}}`, false},
		{"chain overrides", `{"tracer":"prestateTracer","overrides":{"chainId":1},"tracerConfig":{"diffMode":true,"disableCode":true}}`, false},
	}
	for _, tc := range cases {
		if got := sealedTraceConfig(traceConfig(t, tc.body)); got != tc.want {
			t.Errorf("%s: sealedConfig = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestTraceBlockByHashServesSealedBlock(t *testing.T) {
	c := newTestCollector(t)
	block := testBlock(1, 0, 1)
	for _, tx := range block.Transactions() {
		c.pending[tx.Hash()] = factsDiff(tx.Hash().Hex())
	}
	sealViaHooks(c, block)

	// live is nil: a request that reached it would panic, so a pass proves the buffer answered.
	api := NewBlockFactsDebugAPI(nil)
	got, err := api.TraceBlockByHash(context.Background(), block.Hash(), traceConfig(t, `{"tracer":"prestateTracer","tracerConfig":{"diffMode":true,"disableCode":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	facts, ok := got.([]BlockFactsTx)
	if !ok || len(facts) != 2 || facts[1].TxHash != block.Transactions()[1].Hash() {
		t.Fatalf("got %v, want the two sealed transactions in block order", got)
	}
}

// sealViaHooks runs block through the block hooks the chain fires on import.
func sealViaHooks(c *blockFactsCollector, block *types.Block) {
	if c == nil {
		return
	}
	pending := maps.Clone(c.pending)
	c.onBlockStart(tracing.BlockEvent{Block: block})
	maps.Copy(c.pending, pending)
	c.onBlockEnd(nil)
}

func TestFailedBlockIsNotStored(t *testing.T) {
	c := newTestCollector(t)
	block := testBlock(1, 0)
	c.onBlockStart(tracing.BlockEvent{Block: block})
	c.pending[block.Transactions()[0].Hash()] = factsDiff("a")
	c.onBlockEnd(errors.New("bad block"))
	if lookupBlockFacts(block.Hash()) != nil {
		t.Fatal("a failed block was stored")
	}
	if len(c.pending) != 0 {
		t.Fatalf("pending not cleared: %d left", len(c.pending))
	}
}

func TestBlockTracesAnswerServesEachTransactionsTraceAndRefusesAnUntracedOne(t *testing.T) {
	c := newTestCollector(t)
	traced, untraced := testBlock(1, 0), testBlock(2, 1)
	f := factsDiff("a")
	f.pre = json.RawMessage(`{"r":1}`)
	f.calls = json.RawMessage(`{"type":"CALL","from":"0x00000000000000000000000000000000000000a1","to":"0x00000000000000000000000000000000000000b2","gas":"0x10","gasUsed":"0x8","input":"0x","calls":[{"type":"STATICCALL","from":"0x00000000000000000000000000000000000000b2","to":"0x00000000000000000000000000000000000000c3","gas":"0x4","gasUsed":"0x2","input":"0x01","calls":[{"type":"CALL","from":"0x00000000000000000000000000000000000000c3","to":"0x00000000000000000000000000000000000000d4","gas":"0x1","gasUsed":"0x1","input":"0x","error":"out of gas"}]},{"type":"DELEGATECALL","from":"0x00000000000000000000000000000000000000b2","to":"0x00000000000000000000000000000000000000e5","gas":"0x3","gasUsed":"0x1","input":"0x"}]}`)
	c.pending[traced.Transactions()[0].Hash()] = f
	sealViaHooks(c, traced)
	c.pending[untraced.Transactions()[0].Hash()] = factsDiff("b")
	sealViaHooks(c, untraced)

	// live is nil: a request that reached it would panic, so a pass proves the store answered.
	api := NewBlockFactsDebugAPI(nil)
	got, err := api.TraceBlockByHash(context.Background(), traced.Hash(), traceConfig(t, `{"tracer":"clickBlockTraces"}`))
	if err != nil {
		t.Fatal(err)
	}
	txs, ok := got.([]BlockTracesTx)
	if !ok || len(txs) != 1 || string(txs[0].Result.Pre) != `{"r":1}` || string(txs[0].Result.Diff) != string(f.diff) {
		t.Fatalf("got %+v, want the sealed diff and read set", got)
	}
	// The frames come flat, in entry order, each at its depth.
	var shape []string
	for _, frame := range txs[0].Result.Calls {
		shape = append(shape, fmt.Sprintf("%s@%d%s", frame.Type, frame.Depth, frame.Error))
	}
	if want := "CALL@0 STATICCALL@1 CALL@2out of gas DELEGATECALL@1"; strings.Join(shape, " ") != want {
		t.Fatalf("frames %v, want %s", shape, want)
	}
	if txs[0].Result.Frames == nil || len(txs[0].Result.Frames) != 0 {
		t.Fatalf("frames %v, want the recorded empty list", txs[0].Result.Frames)
	}
	if _, err := api.TraceBlockByHash(context.Background(), untraced.Hash(), traceConfig(t, `{"tracer":"clickBlockTraces"}`)); err == nil {
		t.Fatal("a block with an untraced transaction was served")
	}
	if _, err := api.TraceBlockByHash(context.Background(), common.HexToHash("0x01"), traceConfig(t, `{"tracer":"clickBlockTraces"}`)); err == nil {
		t.Fatal("a block in neither tier was served")
	}
}

func TestFlattenKeepsADeepCallChainFlat(t *testing.T) {
	const depth = 1024
	raw := strings.Repeat(`{"type":"CALL","from":"0x00000000000000000000000000000000000000a1","input":"0x","calls":[`, depth) +
		`{"type":"CALL","from":"0x00000000000000000000000000000000000000a1","input":"0x"}` + strings.Repeat(`]}`, depth)
	frames, err := flattenCalls(json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != depth+1 || frames[depth].Depth != depth {
		t.Fatalf("%d frames, the last at depth %d; want %d frames, the last at %d", len(frames), frames[len(frames)-1].Depth, depth+1, depth)
	}
}

func TestConfigRefusesAnUnknownKey(t *testing.T) {
	activeBlockFacts.Store(nil)
	t.Cleanup(func() { activeBlockFacts.Store(nil) })
	if _, err := newBlockFactsCollector(json.RawMessage(`{"capacity":1024}`)); err == nil {
		t.Fatal("a config with capacity started a collector")
	}
}

func TestClosingTheStoreTwiceDoesNothing(t *testing.T) {
	store, err := newBlockStore(storeConfig{memoryWindow: time.Second, diskWindow: time.Hour, diskPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	store.close()
	store.close()
}

func TestBlockTracesRefuseABlockWhoseFramesFailed(t *testing.T) {
	c := newTestCollector(t)
	block := testBlock(1, 0)
	f := factsDiff("a")
	f.pre = json.RawMessage(`{}`)
	f.calls = json.RawMessage(`{"type":"CALL","from":"0x00000000000000000000000000000000000000a1","input":"0x"}`)
	f.framesOK = false
	c.pending[block.Transactions()[0].Hash()] = f
	sealViaHooks(c, block)
	if _, err := NewBlockFactsDebugAPI(nil).TraceBlockByHash(context.Background(), block.Hash(), traceConfig(t, `{"tracer":"clickBlockTraces"}`)); err == nil {
		t.Fatal("a block whose frames failed was served")
	}
}
