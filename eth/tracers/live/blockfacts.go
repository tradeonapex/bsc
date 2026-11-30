// blockfacts records each block's per-transaction state diff during the node's only execution of
// the block, the import, and serves it as the answer to debug_traceBlockByHash.
//
// The diff is geth's prestateTracer in diff mode without code, the exact payload the indexer
// requests from debug_traceBlockByHash. Serving it from here spares the node a second execution.
// Next to the diff, each transaction keeps its value frames: the native-coin transfers made by
// call frames that did not revert.
package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/eth/tracers/logger"
	_ "github.com/ethereum/go-ethereum/eth/tracers/native" // registers prestateTracer
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/params"
)

// BlockFactsName is the live tracer name for --vmtrace.
const BlockFactsName = "clickBlockFacts"

const blockFactsCapacity = 1024

// blockFactsPrestateConfig must match BlockDiff::tracer_options in the indexer.
var blockFactsPrestateConfig = json.RawMessage(`{"diffMode":true,"disableCode":true}`)

var (
	blockFactsSealed     = metrics.NewRegisteredCounter("click/blockfacts/sealed", nil)
	blockFactsIncomplete = metrics.NewRegisteredCounter("click/blockfacts/incomplete", nil)
	blockFactsTxFailed   = metrics.NewRegisteredCounter("click/blockfacts/tx_trace_failed", nil)
	blockFactsServed     = metrics.NewRegisteredCounter("click/blockfacts/served", nil)
	blockFactsFallback   = metrics.NewRegisteredCounter("click/blockfacts/fallback", nil)

	// The clickBlockFacts counters. served and fallback above count only the prestate request.
	blockFactsFramesServed  = metrics.NewRegisteredCounter("click/blockfacts/frames_served", nil)
	blockFactsFramesMiss    = metrics.NewRegisteredCounter("click/blockfacts/frames_miss", nil)    // block not in the buffer
	blockFactsFramesRefused = metrics.NewRegisteredCounter("click/blockfacts/frames_refused", nil) // block buffered, a tx's frames failed
	blockFactsFramesFailed  = metrics.NewRegisteredCounter("click/blockfacts/frames_failed", nil)  // per tx, when it is recorded
)

// activeBlockFacts is the process's one collector. The API reaches it here, because the live
// tracer directory hands the chain only the hooks.
var activeBlockFacts atomic.Pointer[blockFactsCollector]

func init() {
	tracers.LiveDirectory.Register(BlockFactsName, newBlockFactsCollector)
}

// BlockFactsTx is one transaction's diff, in debug_traceBlockByHash's per-transaction shape.
type BlockFactsTx struct {
	TxHash common.Hash     `json:"txHash"`
	Result json.RawMessage `json:"result"`
}

// BlockFactsFramesTx is one transaction's facts, in the clickBlockFacts tracer's answer.
type BlockFactsFramesTx struct {
	TxHash common.Hash      `json:"txHash"`
	Result BlockFactsResult `json:"result"`
}

// BlockFactsResult is everything the collector records for one transaction.
type BlockFactsResult struct {
	// Diff is the prestate diff, byte for byte the result of the prestate answer.
	Diff json.RawMessage `json:"diff"`
	// Frames are the value frames that did not revert, in entry order.
	Frames []ValueFrame `json:"frames"`
}

// FrameKind is the kind of call frame that moved native coin.
type FrameKind string

const (
	FrameCall         FrameKind = "call"
	FrameCreate       FrameKind = "create"
	FrameCreate2      FrameKind = "create2"
	FrameSelfdestruct FrameKind = "selfdestruct"
)

// ValueFrame is one native-coin transfer made by one call frame.
type ValueFrame struct {
	Kind  FrameKind      `json:"kind"`
	From  common.Address `json:"from"`
	To    common.Address `json:"to"`
	Value *hexutil.Big   `json:"value"`
}

// txFacts is what the collector records for one transaction.
type txFacts struct {
	diff json.RawMessage
	// framesOK is false when the frame hooks went out of step. frames is then not served; the
	// diff still is. A transaction that moved no coin has framesOK set and no frames.
	framesOK bool
	frames   []ValueFrame
}

// sealedTx is one transaction of a sealed block.
type sealedTx struct {
	hash common.Hash
	txFacts
}

type blockFactsConfig struct {
	// Capacity is how many recent blocks stay servable.
	Capacity int `json:"capacity"`
}

// blockFactsCollector builds each block's facts as the block executes.
//
// The hooks run on the import goroutine, one block at a time, so tx state needs no lock. mu guards only the served blocks, which the RPC reads concurrently.
type blockFactsCollector struct {
	chainConfig *params.ChainConfig

	block   *types.Block    // block executing now, from OnBlockStart
	tx      *tracers.Tracer // prestate tracer of the transaction executing now
	txHash  common.Hash
	pending map[common.Hash]txFacts // facts of transactions that succeeded, by tx hash

	// frames holds the value frames of the transaction executing now, in entry order. marks holds,
	// for each open frame, the length of frames at its entry, so a revert cuts off its subtree.
	frames       []ValueFrame
	marks        []int
	framesBroken bool // the frame hooks went out of step, so frames are not trusted

	mu       sync.RWMutex
	blocks   map[common.Hash][]sealedTx
	ring     []common.Hash // block hashes in insertion order; the oldest is evicted first
	next     int
	capacity int
}

func newBlockFactsCollector(raw json.RawMessage) (*tracing.Hooks, error) {
	cfg := blockFactsConfig{Capacity: blockFactsCapacity}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("blockfacts: parse config: %w", err)
	}
	if cfg.Capacity <= 0 {
		return nil, fmt.Errorf("blockfacts: capacity must be positive, got %d", cfg.Capacity)
	}
	c := &blockFactsCollector{
		pending:  make(map[common.Hash]txFacts),
		blocks:   make(map[common.Hash][]sealedTx, cfg.Capacity),
		ring:     make([]common.Hash, cfg.Capacity),
		capacity: cfg.Capacity,
	}
	if !activeBlockFacts.CompareAndSwap(nil, c) {
		return nil, errors.New("blockfacts: a collector already exists in this process")
	}
	return &tracing.Hooks{
		OnBlockchainInit: c.onBlockchainInit,
		OnTxStart:        c.onTxStart,
		OnTxEnd:          c.onTxEnd,
		OnOpcode:         c.onOpcode,
		OnEnter:          c.onEnter,
		OnExit:           c.onExit,
		OnBlockStart:     c.onBlockStart,
		OnBlockEnd:       c.onBlockEnd,
	}, nil
}

func (c *blockFactsCollector) onBlockchainInit(chainConfig *params.ChainConfig) {
	c.chainConfig = chainConfig
}

func (c *blockFactsCollector) onTxStart(env *tracing.VMContext, tx *types.Transaction, from common.Address) {
	c.txHash = tx.Hash()
	c.resetFrames()
	t, err := tracers.DefaultDirectory.New("prestateTracer", &tracers.Context{TxHash: c.txHash}, blockFactsPrestateConfig, c.chainConfig)
	if err != nil {
		log.Error("blockfacts: prestate tracer unavailable", "tx", c.txHash, "err", err)
		blockFactsTxFailed.Inc(1)
		c.tx = nil
		return
	}
	c.tx = t
	if t.OnTxStart != nil {
		t.OnTxStart(env, tx, from)
	}
}

func (c *blockFactsCollector) onTxEnd(receipt *types.Receipt, err error) {
	t := c.tx
	c.tx = nil
	if t == nil {
		return
	}
	if t.OnTxEnd != nil {
		t.OnTxEnd(receipt, err)
	}
	// An error means the block producer dropped the transaction, so it has no diff to keep.
	if err != nil {
		return
	}
	result, rerr := t.GetResult()
	if rerr != nil {
		log.Error("blockfacts: prestate result unavailable", "tx", c.txHash, "err", rerr)
		blockFactsTxFailed.Inc(1)
		return
	}
	if c.framesBroken || len(c.marks) != 0 {
		log.Error("blockfacts: call frames out of step, frames not served", "tx", c.txHash, "open", len(c.marks))
		blockFactsFramesFailed.Inc(1)
		c.pending[c.txHash] = txFacts{diff: result}
		return
	}
	var frames []ValueFrame
	if len(c.frames) > 0 {
		frames = append(make([]ValueFrame, 0, len(c.frames)), c.frames...)
	}
	c.pending[c.txHash] = txFacts{diff: result, framesOK: true, frames: frames}
}

func (c *blockFactsCollector) resetFrames() {
	c.frames = c.frames[:0]
	c.marks = c.marks[:0]
	c.framesBroken = false
}

// onEnter opens a frame, and records it when it moves native coin. The import also runs system
// calls outside any transaction; they have no prestate tracer, so they are ignored.
func (c *blockFactsCollector) onEnter(depth int, typ byte, from common.Address, to common.Address, input []byte, gas uint64, value *big.Int) {
	if c.tx == nil {
		return
	}
	c.marks = append(c.marks, len(c.frames))
	var kind FrameKind
	switch op := vm.OpCode(typ); op {
	case vm.CALL:
		kind = FrameCall
	case vm.CREATE:
		kind = FrameCreate
	case vm.CREATE2:
		kind = FrameCreate2
	case vm.SELFDESTRUCT:
		kind = FrameSelfdestruct
	case vm.STATICCALL, vm.DELEGATECALL, vm.CALLCODE:
		return // these move no coin between two accounts
	default:
		log.Error("blockfacts: unknown call frame type", "tx", c.txHash, "type", op, "depth", depth)
		c.framesBroken = true
		return
	}
	if value == nil || value.Sign() == 0 {
		return
	}
	c.frames = append(c.frames, ValueFrame{Kind: kind, From: from, To: to, Value: (*hexutil.Big)(new(big.Int).Set(value))})
}

// onExit closes a frame. A reverted frame drops every value frame of its subtree.
func (c *blockFactsCollector) onExit(depth int, output []byte, gasUsed uint64, err error, reverted bool) {
	if c.tx == nil {
		return
	}
	n := len(c.marks)
	if n == 0 {
		log.Error("blockfacts: call frame exit without entry", "tx", c.txHash, "depth", depth)
		c.framesBroken = true
		return
	}
	mark := c.marks[n-1]
	c.marks = c.marks[:n-1]
	if reverted {
		c.frames = c.frames[:mark]
	}
}

func (c *blockFactsCollector) onOpcode(pc uint64, op byte, gas, cost uint64, scope tracing.OpContext, rData []byte, depth int, err error) {
	if t := c.tx; t != nil && t.OnOpcode != nil {
		t.OnOpcode(pc, op, gas, cost, scope, rData, depth, err)
	}
}

// onBlockStart drops any diffs left by a block that never ended, and remembers the block to seal.
func (c *blockFactsCollector) onBlockStart(ev tracing.BlockEvent) {
	clear(c.pending)
	c.block = ev.Block
}

// onBlockEnd seals the block that just executed. A block that failed is not stored.
//
// It runs after the block is written, a few microseconds after the chain event that drives newHeads.
// A client that asks the instant newHeads arrives can miss the block, and must fall back.
func (c *blockFactsCollector) onBlockEnd(err error) {
	block := c.block
	c.block = nil
	if err != nil || block == nil {
		clear(c.pending)
		return
	}
	c.seal(block)
}

// seal stores the facts of block, which has just executed.
//
// A transaction is kept only if it is in the final block, at its receipt position. That drops
// transactions the producer executed and then rolled back, whatever rule rolled them back. A
// block with any transaction missing is not stored, so the indexer falls back to
// debug_traceBlockByHash instead of reading a partial diff.
func (c *blockFactsCollector) seal(block *types.Block) {
	defer clear(c.pending)

	txs := block.Transactions()
	facts := make([]sealedTx, len(txs))
	for i, tx := range txs {
		f, ok := c.pending[tx.Hash()]
		if !ok {
			log.Error("blockfacts: transaction has no diff, block not served", "block", block.Hash(), "number", block.Number(), "tx", tx.Hash(), "index", i)
			blockFactsIncomplete.Inc(1)
			return
		}
		facts[i] = sealedTx{hash: tx.Hash(), txFacts: f}
	}

	hash := block.Hash()
	c.mu.Lock()
	defer c.mu.Unlock()
	// A reorg can rebuild a block already buffered; it keeps its ring slot.
	if _, ok := c.blocks[hash]; ok {
		c.blocks[hash] = facts
		blockFactsSealed.Inc(1)
		return
	}
	if evicted := c.ring[c.next]; evicted != (common.Hash{}) {
		delete(c.blocks, evicted)
	}
	c.ring[c.next] = hash
	c.next = (c.next + 1) % c.capacity
	c.blocks[hash] = facts
	blockFactsSealed.Inc(1)
}

// lookupBlockFacts returns the facts of the block with hash, or nil when it is not buffered.
func lookupBlockFacts(hash common.Hash) []sealedTx {
	c := activeBlockFacts.Load()
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.blocks[hash]
}

// BlockFactsDebugAPI overrides debug_traceBlockByHash. It answers the indexer's prestate diff
// request and the clickBlockFacts request from the sealed blocks, and sends every other request to
// geth's live tracer.
//
// Register it after geth's debug APIs: the RPC server keeps the last method registered under a
// name. It has exactly one exported method, so it replaces no other debug method.
type BlockFactsDebugAPI struct {
	live *tracers.API
}

// NewBlockFactsDebugAPI wraps live, the tracer API that serves every request the sealed blocks cannot.
func NewBlockFactsDebugAPI(live *tracers.API) *BlockFactsDebugAPI {
	return &BlockFactsDebugAPI{live: live}
}

// TraceBlockByHash returns the sealed facts of the block with hash when config asks for exactly
// what the collector recorded, and a live trace otherwise. The prestate answer has the live
// answer's shape. Only the buffer holds the clickBlockFacts answer, so a miss there is an error,
// and so is a block with any transaction whose frames failed, and a request with options.
func (a *BlockFactsDebugAPI) TraceBlockByHash(ctx context.Context, hash common.Hash, config *tracers.TraceConfig) (any, error) {
	isFacts, err := blockFactsTraceConfig(config)
	if err != nil {
		return nil, err
	}
	if isFacts {
		facts := lookupBlockFacts(hash)
		if facts == nil {
			blockFactsFramesMiss.Inc(1)
			return nil, fmt.Errorf("%s: block %s is not in the buffer", BlockFactsName, hash)
		}
		out := make([]BlockFactsFramesTx, len(facts))
		for i, f := range facts {
			if !f.framesOK {
				blockFactsFramesRefused.Inc(1)
				return nil, fmt.Errorf("%s: block %s: transaction %s has no trusted frames", BlockFactsName, hash, f.hash)
			}
			frames := f.frames
			if frames == nil {
				frames = []ValueFrame{}
			}
			out[i] = BlockFactsFramesTx{TxHash: f.hash, Result: BlockFactsResult{Diff: f.diff, Frames: frames}}
		}
		blockFactsFramesServed.Inc(1)
		return out, nil
	}
	if sealedTraceConfig(config) {
		if facts := lookupBlockFacts(hash); facts != nil {
			blockFactsServed.Inc(1)
			out := make([]BlockFactsTx, len(facts))
			for i, f := range facts {
				out[i] = BlockFactsTx{TxHash: f.hash, Result: f.diff}
			}
			return out, nil
		}
		blockFactsFallback.Inc(1)
	}
	return a.live.TraceBlockByHash(ctx, hash, config)
}

// blockFactsTraceConfig reports whether config asks for the clickBlockFacts tracer. That tracer
// takes no options, so a request with any is an error. The timeout is ignored, as for the
// prestate request.
func blockFactsTraceConfig(config *tracers.TraceConfig) (bool, error) {
	if config == nil || config.Tracer == nil || *config.Tracer != BlockFactsName {
		return false, nil
	}
	var opts map[string]any
	if len(config.TracerConfig) != 0 {
		if err := json.Unmarshal(config.TracerConfig, &opts); err != nil {
			return true, fmt.Errorf("blockfacts: %s tracerConfig: %w", BlockFactsName, err)
		}
	}
	if (config.Config != nil && *config.Config != (logger.Config{})) || len(opts) != 0 {
		return true, fmt.Errorf("blockfacts: %s takes no options", BlockFactsName)
	}
	return true, nil
}

// sealedTraceConfig reports whether config asks for the prestate diff the collector records. The
// timeout is ignored, because a buffered answer needs no execution time.
func sealedTraceConfig(config *tracers.TraceConfig) bool {
	if config == nil || config.Tracer == nil || *config.Tracer != "prestateTracer" {
		return false
	}
	if config.Config != nil && *config.Config != (logger.Config{}) {
		return false
	}
	var got, want map[string]any
	if err := json.Unmarshal(config.TracerConfig, &got); err != nil {
		return false
	}
	if err := json.Unmarshal(blockFactsPrestateConfig, &want); err != nil {
		panic(fmt.Sprintf("blockfacts: blockFactsPrestateConfig is not valid JSON: %v", err))
	}
	return reflect.DeepEqual(got, want)
}
