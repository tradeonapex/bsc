package live

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	cockroachpebble "github.com/cockroachdb/pebble"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/golang/snappy"
)

// Sealed blocks live in two tiers. Memory holds the most recent ones and answers the live feed.
// Disk holds a longer window, so a consumer that falls behind, or a node that restarts, still
// finds the blocks it needs. Both evict by block time, oldest first.

const (
	defaultMemoryWindow = 3 * time.Minute
	defaultDiskWindow   = 6 * time.Hour
	// diskQueue is how many sealed blocks wait for the disk writer. A full queue drops the block
	// from disk only; memory still serves it.
	diskQueue = 1024
	// pruneEvery is how often the disk tier deletes the blocks older than its window.
	pruneEvery = time.Minute
)

var (
	blockFactsDiskWritten = metrics.NewRegisteredCounter("click/blockfacts/disk_written", nil)
	blockFactsDiskDropped = metrics.NewRegisteredCounter("click/blockfacts/disk_dropped", nil)
	blockFactsDiskServed  = metrics.NewRegisteredCounter("click/blockfacts/disk_served", nil)
	blockFactsDiskPruned  = metrics.NewRegisteredCounter("click/blockfacts/disk_pruned", nil)
	blockFactsDiskFailed  = metrics.NewRegisteredCounter("click/blockfacts/disk_failed", nil)
)

// Disk keys. A block's facts are under blockKey; timeKey orders the blocks by time for pruning.
var (
	blockPrefix = []byte("b")
	timePrefix  = []byte("t")
)

// sealedBlock is one block whose every transaction has its facts.
type sealedBlock struct {
	hash common.Hash
	time uint64 // the block's header time, unix seconds
	txs  []sealedTx
}

// storeConfig sets the two tiers.
type storeConfig struct {
	memoryWindow time.Duration
	diskWindow   time.Duration
	// diskPath is the disk tier's directory. Empty turns the disk tier off.
	diskPath string
}

// blockStore holds the sealed blocks. put runs on the import goroutine; get runs on RPC goroutines.
type blockStore struct {
	memoryWindow time.Duration
	diskWindow   time.Duration

	mu     sync.RWMutex
	memory map[common.Hash]*sealedBlock
	order  []*sealedBlock // memory's blocks in seal order; the oldest is evicted first
	newest uint64         // the newest sealed block's time

	disk   ethdb.KeyValueStore // nil when the disk tier is off
	writes chan *sealedBlock
	quit   chan struct{}
	done   sync.WaitGroup
	closed atomic.Bool
}

func newBlockStore(cfg storeConfig) (*blockStore, error) {
	s := &blockStore{
		memoryWindow: cfg.memoryWindow,
		diskWindow:   cfg.diskWindow,
		memory:       make(map[common.Hash]*sealedBlock),
		quit:         make(chan struct{}),
	}
	if cfg.diskPath == "" {
		log.Warn("blockfacts: no disk path, so only memory holds sealed blocks", "window", cfg.memoryWindow)
		return s, nil
	}
	db, err := pebble.New(cfg.diskPath, 64, 64, "click/blockfacts/disk/", false)
	if err != nil {
		return nil, fmt.Errorf("blockfacts: open disk tier at %s: %w", cfg.diskPath, err)
	}
	s.disk = db
	s.writes = make(chan *sealedBlock, diskQueue)
	s.done.Add(1)
	go s.diskLoop()
	return s, nil
}

// put stores b in memory, queues it for disk, and evicts the memory blocks older than the window.
// A block sealed again after a reorg replaces its earlier facts.
func (s *blockStore) put(b *sealedBlock) {
	s.mu.Lock()
	if _, ok := s.memory[b.hash]; ok {
		for i, held := range s.order {
			if held.hash == b.hash {
				s.order[i] = b
			}
		}
	} else {
		s.order = append(s.order, b)
	}
	s.memory[b.hash] = b
	s.newest = max(s.newest, b.time)
	cut := 0
	for cut < len(s.order) && s.order[cut].time+uint64(s.memoryWindow/time.Second) < s.newest {
		delete(s.memory, s.order[cut].hash)
		cut++
	}
	s.order = s.order[cut:]
	s.mu.Unlock()

	if s.writes == nil {
		return
	}
	select {
	case s.writes <- b:
	default:
		blockFactsDiskDropped.Inc(1)
	}
}

// get returns the block with hash from memory, else from disk, else nil.
func (s *blockStore) get(hash common.Hash) *sealedBlock {
	s.mu.RLock()
	b := s.memory[hash]
	s.mu.RUnlock()
	if b != nil || s.disk == nil {
		return b
	}
	raw, err := s.disk.Get(blockKey(hash))
	if errors.Is(err, cockroachpebble.ErrNotFound) {
		return nil
	}
	if err != nil {
		log.Error("blockfacts: disk read failed", "hash", hash, "err", err)
		blockFactsDiskFailed.Inc(1)
		return nil
	}
	b, err = decodeSealedBlock(hash, raw)
	if err != nil {
		log.Error("blockfacts: a block on disk does not decode", "hash", hash, "err", err)
		blockFactsDiskFailed.Inc(1)
		return nil
	}
	blockFactsDiskServed.Inc(1)
	return b
}

// close stops the disk writer after it writes what is queued, and closes the disk tier. A second
// call does nothing.
func (s *blockStore) close() {
	if s.disk == nil || !s.closed.CompareAndSwap(false, true) {
		return
	}
	close(s.quit)
	s.done.Wait()
	if err := s.disk.Close(); err != nil {
		log.Error("blockfacts: closing the disk tier failed", "err", err)
	}
}

// diskLoop writes each queued block and prunes the blocks older than the disk window.
func (s *blockStore) diskLoop() {
	defer s.done.Done()
	prune := time.NewTicker(pruneEvery)
	defer prune.Stop()
	var newest uint64
	for {
		select {
		case b := <-s.writes:
			s.write(b)
			newest = max(newest, b.time)
		case <-prune.C:
			s.prune(newest)
		case <-s.quit:
			for {
				select {
				case b := <-s.writes:
					s.write(b)
				default:
					return
				}
			}
		}
	}
}

func (s *blockStore) write(b *sealedBlock) {
	raw, err := encodeSealedBlock(b)
	if err != nil {
		log.Error("blockfacts: a sealed block does not encode", "hash", b.hash, "err", err)
		blockFactsDiskFailed.Inc(1)
		return
	}
	batch := s.disk.NewBatch()
	if err := batch.Put(blockKey(b.hash), raw); err != nil {
		log.Error("blockfacts: disk write failed", "hash", b.hash, "err", err)
		blockFactsDiskFailed.Inc(1)
		return
	}
	if err := batch.Put(timeKey(b.time, b.hash), nil); err != nil {
		log.Error("blockfacts: disk write failed", "hash", b.hash, "err", err)
		blockFactsDiskFailed.Inc(1)
		return
	}
	if err := batch.Write(); err != nil {
		log.Error("blockfacts: disk write failed", "hash", b.hash, "err", err)
		blockFactsDiskFailed.Inc(1)
		return
	}
	blockFactsDiskWritten.Inc(1)
}

// prune deletes every block whose time is older than newest minus the disk window. The window
// follows the newest block written, not the wall clock, so a node that stood still keeps its
// blocks.
func (s *blockStore) prune(newest uint64) {
	window := uint64(s.diskWindow / time.Second)
	if newest <= window {
		return
	}
	cutoff := newest - window
	it := s.disk.NewIterator(timePrefix, nil)
	defer it.Release()
	batch := s.disk.NewBatch()
	pruned := 0
	for it.Next() {
		key := it.Key()
		if len(key) != len(timePrefix)+8+common.HashLength {
			log.Error("blockfacts: a disk time key has the wrong length", "len", len(key))
			blockFactsDiskFailed.Inc(1)
			continue
		}
		if binary.BigEndian.Uint64(key[len(timePrefix):]) >= cutoff {
			break
		}
		hash := common.BytesToHash(key[len(timePrefix)+8:])
		if err := batch.Delete(blockKey(hash)); err != nil {
			log.Error("blockfacts: disk prune failed", "err", err)
			blockFactsDiskFailed.Inc(1)
			return
		}
		if err := batch.Delete(common.CopyBytes(key)); err != nil {
			log.Error("blockfacts: disk prune failed", "err", err)
			blockFactsDiskFailed.Inc(1)
			return
		}
		pruned++
	}
	if err := it.Error(); err != nil {
		log.Error("blockfacts: disk prune iteration failed", "err", err)
		blockFactsDiskFailed.Inc(1)
		return
	}
	if err := batch.Write(); err != nil {
		log.Error("blockfacts: disk prune failed", "err", err)
		blockFactsDiskFailed.Inc(1)
		return
	}
	blockFactsDiskPruned.Inc(int64(pruned))
}

func blockKey(hash common.Hash) []byte {
	return append(append([]byte{}, blockPrefix...), hash.Bytes()...)
}

func timeKey(t uint64, hash common.Hash) []byte {
	key := append([]byte{}, timePrefix...)
	key = binary.BigEndian.AppendUint64(key, t)
	return append(key, hash.Bytes()...)
}

// diskBlock is a sealed block as the disk tier holds it, snappy-compressed JSON.
type diskBlock struct {
	Time uint64   `json:"time"`
	Txs  []diskTx `json:"txs"`
}

type diskTx struct {
	Hash     common.Hash     `json:"hash"`
	Diff     json.RawMessage `json:"diff"`
	FramesOK bool            `json:"framesOk"`
	Frames   []ValueFrame    `json:"frames,omitempty"`
	Pre      json.RawMessage `json:"pre,omitempty"`
	Calls    json.RawMessage `json:"calls,omitempty"`
}

func encodeSealedBlock(b *sealedBlock) ([]byte, error) {
	out := diskBlock{Time: b.time, Txs: make([]diskTx, len(b.txs))}
	for i, tx := range b.txs {
		out.Txs[i] = diskTx{Hash: tx.hash, Diff: tx.diff, FramesOK: tx.framesOK, Frames: tx.frames, Pre: tx.pre, Calls: tx.calls}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return snappy.Encode(nil, raw), nil
}

func decodeSealedBlock(hash common.Hash, compressed []byte) (*sealedBlock, error) {
	raw, err := snappy.Decode(nil, compressed)
	if err != nil {
		return nil, fmt.Errorf("snappy: %w", err)
	}
	var in diskBlock
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, fmt.Errorf("json: %w", err)
	}
	b := &sealedBlock{hash: hash, time: in.Time, txs: make([]sealedTx, len(in.Txs))}
	for i, tx := range in.Txs {
		b.txs[i] = sealedTx{hash: tx.Hash, txFacts: txFacts{diff: tx.Diff, framesOK: tx.FramesOK, frames: tx.Frames, pre: tx.Pre, calls: tx.Calls}}
	}
	return b, nil
}
