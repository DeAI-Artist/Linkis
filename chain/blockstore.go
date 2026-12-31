package chain

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// BlockRecord is a block together with everything needed to check it without
// having the chain's state: the quorum that decided it and the voting set that
// quorum was drawn from.
//
// Storing the set with the block is what makes a block independently
// verifiable, and it is also what lets a node restart: the set that decided
// the parent cannot be re-derived from current state once membership has moved
// on, and this chain lets membership move at any height.
type BlockRecord struct {
	Block  *Block       `json:"block"`
	Commit *Commit      `json:"commit"`
	Seats  []ActiveSeat `json:"seats"`
}

// SeatSet rebuilds the voting set that decided this block.
func (r BlockRecord) SeatSet() (*SeatSet, error) { return NewSeatSet(r.Seats) }

// ErrPruned reports a block this node once held and has since let go of.
var ErrPruned = errors.New("this node has pruned that block")

// errNoBlock reports a height this node has never held.
var errNoBlock = errors.New("this node holds no block at that height")

// BlockStore keeps committed blocks in a leveldb database.
//
// Every write is synced before it returns. A block is written before the state
// it produces is committed, and that order only protects anything if the block
// has actually reached the disk: kill -9 leaves the page cache to finish the
// job, a host crash does not.
//
// A block is stored in parts so nothing is kept twice:
//
//   - the header, under h/<height>;
//   - the body (transactions, anchor and the parent's commit), under b/<height>;
//   - a commit under c/<height>, only while no stored block carries it: the
//     next block's last_commit is a quorum for this one, so the top block is
//     the only one that normally needs its own;
//   - each distinct voting set once, under s/<set hash>. It changes rarely and
//     used to be repeated in every block file.
//
// History is bounded. Full records are kept for a recent window, headers for
// the longer window evidence can reach back into, and beyond that only blocks
// that changed something: transactions, asset-layer events, balance readings
// or the voting set. An empty block past the window carries nothing a
// commit-verified block on either side of it does not, because in a BFT chain
// each block is proved by its own quorum, not by the blocks around it.
type BlockStore struct {
	db *leveldb.DB
	mu sync.Mutex
	// top is the highest stored height. base is the lowest height from which
	// every full record up to top is held; headers the same for headers.
	// Below them, some records remain: the ones worth keeping for ever.
	top     uint64
	base    uint64
	headers uint64
	// archive keeps every block that changed something, and every header,
	// for good. A seat keeps only what consensus and evidence need.
	archive bool
	// sweptAs is the rule the history below the base was last swept for,
	// 'a' for an archive's and 's' for a seat's, and sweepFrom where that
	// sweep resumes, 0 once it is done. A sweep runs once after each change
	// of rule, a bounded stretch at a time; after that the window's own
	// pruning applies the rule to each height as it leaves.
	sweptAs   byte
	sweepFrom uint64
}

// sweepPerPass bounds the stored bodies one sweep pass reads, so the first
// pass on a large archive does not hold the store while the engine waits.
var sweepPerPass = 4096

var (
	metaTop     = []byte("m/top")
	metaBase    = []byte("m/base")
	metaHeaders = []byte("m/headers")
	// metaBackfilled marks an archive whose history below its own blocks has
	// been filled in from other archives.
	metaBackfilled = []byte("m/backfilled")
	metaSwept      = []byte("m/swept")
	synced         = &opt.WriteOptions{Sync: true}
)

// storedBody is everything in a block except its header.
type storedBody struct {
	Txs        []Tx    `json:"txs"`
	Anchor     Anchor  `json:"anchor"`
	LastCommit *Commit `json:"last_commit"`
}

// carriesWork reports whether a block changed anything beyond its height.
func (b storedBody) carriesWork() bool {
	return len(b.Txs) > 0 || len(b.Anchor.Events) > 0 || len(b.Anchor.Positions) > 0
}

func heightKey(prefix byte, height uint64) []byte {
	key := make([]byte, 10)
	key[0], key[1] = prefix, '/'
	binary.BigEndian.PutUint64(key[2:], height)
	return key
}

func seatsKey(hash Hash) []byte { return append([]byte("s/"), hash[:]...) }

// OpenBlockStore opens or creates the block store in dir.
//
// A directory written by the earlier one-file-per-block store is migrated in
// place: every block is copied into the database, checked, synced, and only
// then are the files removed. An interrupted migration simply runs again.
func OpenBlockStore(dir string) (*BlockStore, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("block store needs a directory")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("creating block store: %w", err)
	}
	db, err := leveldb.OpenFile(filepath.Join(dir, "db"), &opt.Options{WriteBuffer: 16 << 20, BlockCacheCapacity: 16 << 20})
	if err != nil {
		return nil, fmt.Errorf("opening block store: %w", err)
	}
	store := &BlockStore{db: db}
	for key, into := range map[string]*uint64{string(metaTop): &store.top, string(metaBase): &store.base, string(metaHeaders): &store.headers} {
		raw, err := db.Get([]byte(key), nil)
		if errors.Is(err, leveldb.ErrNotFound) {
			continue
		}
		if err != nil || len(raw) != 8 {
			db.Close()
			return nil, fmt.Errorf("reading block store metadata %s: %v", key, err)
		}
		*into = binary.BigEndian.Uint64(raw)
	}
	if raw, err := db.Get(metaSwept, nil); err == nil && len(raw) == 9 {
		store.sweptAs, store.sweepFrom = raw[0], binary.BigEndian.Uint64(raw[1:])
	} else if err != nil && !errors.Is(err, leveldb.ErrNotFound) {
		db.Close()
		return nil, fmt.Errorf("reading block store metadata %s: %v", metaSwept, err)
	}
	if err := store.migrate(dir); err != nil {
		db.Close()
		return nil, err
	}
	return store, nil
}

// Close releases the database.
func (b *BlockStore) Close() error { return b.db.Close() }

func (b *BlockStore) putMeta(batch *leveldb.Batch) {
	for key, value := range map[string]uint64{string(metaTop): b.top, string(metaBase): b.base, string(metaHeaders): b.headers} {
		raw := make([]byte, 8)
		binary.BigEndian.PutUint64(raw, value)
		batch.Put([]byte(key), raw)
	}
}

// migrate moves blocks written one file per height into the database.
func (b *BlockStore) migrate(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("reading block store: %w", err)
	}
	var heights []uint64
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() {
			continue
		}
		if strings.HasSuffix(name, ".json.partial") {
			// A write the old store never finished: the block was not kept.
			_ = os.Remove(filepath.Join(dir, name))
			continue
		}
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		height, err := strconv.ParseUint(strings.TrimSuffix(name, ".json"), 10, 64)
		if err != nil {
			continue
		}
		heights = append(heights, height)
	}
	if len(heights) == 0 {
		return nil
	}
	sort.Slice(heights, func(i, j int) bool { return heights[i] < heights[j] })
	file := func(height uint64) string { return filepath.Join(dir, fmt.Sprintf("%020d.json", height)) }
	for index, height := range heights {
		if height <= b.top {
			continue // copied by an earlier, interrupted run
		}
		if height != b.top+1 && !(b.top == 0 && index == 0) {
			return fmt.Errorf("block files skip from %d to %d", b.top, height)
		}
		raw, err := os.ReadFile(file(height))
		if err != nil {
			return fmt.Errorf("reading block file %d: %w", height, err)
		}
		var record BlockRecord
		if err := json.Unmarshal(raw, &record); err != nil {
			return fmt.Errorf("decoding block file %d: %w", height, err)
		}
		if record.Block == nil || record.Block.Header.Height != height || record.Commit == nil {
			return fmt.Errorf("block file %d holds the wrong block", height)
		}
		set, err := record.SeatSet()
		if err != nil {
			return fmt.Errorf("block file %d: %w", height, err)
		}
		// Synced only every few hundred blocks and at the end: a synced write
		// also makes every earlier one in the log durable.
		last := index == len(heights)-1
		if err := b.persist(record.Block, record.Commit, set, last || height%512 == 0); err != nil {
			return fmt.Errorf("migrating block %d: %w", height, err)
		}
	}
	// Check what was written before any file goes.
	for _, height := range heights {
		raw, err := os.ReadFile(file(height))
		if err != nil {
			return err
		}
		var original BlockRecord
		if err := json.Unmarshal(raw, &original); err != nil {
			return err
		}
		copied, err := b.Load(height)
		if err != nil {
			return fmt.Errorf("migrated block %d does not read back: %w", height, err)
		}
		if copied.Block.Header.BlockHash() != original.Block.Header.BlockHash() {
			return fmt.Errorf("migrated block %d reads back as a different block", height)
		}
		if copied.Commit == nil || copied.Commit.Block != original.Block.Header.BlockHash() {
			return fmt.Errorf("migrated block %d lost its commit", height)
		}
	}
	for _, height := range heights {
		if err := os.Remove(file(height)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("removing migrated block file %d: %w", height, err)
		}
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	handle, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer handle.Close()
	return handle.Sync()
}

// Height reports the highest stored block.
func (b *BlockStore) Height() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.top
}

// Base reports the lowest height from which every block up to the top is
// held in full. Peers can be served any height from here on.
func (b *BlockStore) Base() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.base
}

// HeaderBase reports the lowest height from which every header is held.
func (b *BlockStore) HeaderBase() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.headers
}

// Persist stores a decided block, synced to disk before it returns.
func (b *BlockStore) Persist(block *Block, commit *Commit, seats *SeatSet) error {
	return b.persist(block, commit, seats, true)
}

func (b *BlockStore) persist(block *Block, commit *Commit, seats *SeatSet, sync bool) error {
	if block == nil || commit == nil || seats == nil {
		return errors.New("a stored block needs its commit and its voting set")
	}
	height := block.Header.Height
	if commit.Block != block.Header.BlockHash() {
		return fmt.Errorf("the commit for height %d names another block", height)
	}
	if seats.Hash() != block.Header.Seats {
		return fmt.Errorf("the voting set stored with height %d is not the one its header names", height)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.top != 0 && height != b.top+1 {
		if height <= b.top {
			if existing, err := b.header(height); err == nil && existing.BlockHash() == block.Header.BlockHash() {
				return nil // the same block again, as replay after a crash can do
			}
		}
		return fmt.Errorf("block %d does not follow the stored top %d", height, b.top)
	}
	header, err := json.Marshal(block.Header)
	if err != nil {
		return err
	}
	body, err := json.Marshal(storedBody{Txs: block.Txs, Anchor: block.Anchor, LastCommit: block.LastCommit})
	if err != nil {
		return err
	}
	ownCommit, err := json.Marshal(commit)
	if err != nil {
		return err
	}
	batch := new(leveldb.Batch)
	batch.Put(heightKey('h', height), header)
	batch.Put(heightKey('b', height), body)
	batch.Put(heightKey('c', height), ownCommit)
	if has, err := b.db.Has(seatsKey(seats.Hash()), nil); err != nil {
		return err
	} else if !has {
		raw, err := json.Marshal(seats.Seats())
		if err != nil {
			return err
		}
		batch.Put(seatsKey(seats.Hash()), raw)
	}
	// The parent's commit now travels in this block, unless the parent's own
	// body is gone, in which case its separate commit is all that proves it.
	if height > 1 && block.LastCommit != nil && block.LastCommit.Height == height-1 {
		if has, _ := b.db.Has(heightKey('b', height-1), nil); has {
			batch.Delete(heightKey('c', height-1))
		}
	}
	top, base, headers := b.top, b.base, b.headers
	if b.top == 0 {
		b.base, b.headers = height, height
	}
	b.top = height
	b.putMeta(batch)
	options := synced
	if !sync {
		options = nil
	}
	if err := b.db.Write(batch, options); err != nil {
		b.top, b.base, b.headers = top, base, headers
		return fmt.Errorf("writing block %d: %w", height, err)
	}
	return nil
}

func (b *BlockStore) header(height uint64) (Header, error) {
	raw, err := b.db.Get(heightKey('h', height), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		if height == 0 || height > b.top {
			return Header{}, errNoBlock
		}
		return Header{}, ErrPruned
	}
	if err != nil {
		return Header{}, err
	}
	var header Header
	if err := json.Unmarshal(raw, &header); err != nil {
		return Header{}, fmt.Errorf("decoding header %d: %w", height, err)
	}
	if header.Height != height {
		return Header{}, fmt.Errorf("header stored at %d is for height %d", height, header.Height)
	}
	return header, nil
}

func (b *BlockStore) body(height uint64) (storedBody, bool, error) {
	raw, err := b.db.Get(heightKey('b', height), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return storedBody{}, false, nil
	}
	if err != nil {
		return storedBody{}, false, err
	}
	var body storedBody
	if err := json.Unmarshal(raw, &body); err != nil {
		return storedBody{}, false, fmt.Errorf("decoding block body %d: %w", height, err)
	}
	return body, true, nil
}

func (b *BlockStore) seats(hash Hash) ([]ActiveSeat, error) {
	raw, err := b.db.Get(seatsKey(hash), nil)
	if err != nil {
		return nil, fmt.Errorf("voting set %s: %w", hash.Short(), err)
	}
	var seats []ActiveSeat
	if err := json.Unmarshal(raw, &seats); err != nil {
		return nil, err
	}
	return seats, nil
}

// commitFor finds a quorum for a height: its own stored commit, or the one
// the next block carries.
func (b *BlockStore) commitFor(height uint64) (*Commit, error) {
	raw, err := b.db.Get(heightKey('c', height), nil)
	if err == nil {
		var commit Commit
		if err := json.Unmarshal(raw, &commit); err != nil {
			return nil, err
		}
		return &commit, nil
	}
	if !errors.Is(err, leveldb.ErrNotFound) {
		return nil, err
	}
	next, found, err := b.body(height + 1)
	if err != nil {
		return nil, err
	}
	if !found || next.LastCommit == nil {
		return nil, ErrPruned
	}
	return next.LastCommit, nil
}

// Load reads a block with its commit and voting set.
func (b *BlockStore) Load(height uint64) (BlockRecord, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.load(height)
}

func (b *BlockStore) load(height uint64) (BlockRecord, error) {
	header, err := b.header(height)
	if err != nil {
		return BlockRecord{}, fmt.Errorf("block %d: %w", height, err)
	}
	body, found, err := b.body(height)
	if err != nil {
		return BlockRecord{}, err
	}
	if !found {
		return BlockRecord{}, fmt.Errorf("block %d: %w", height, ErrPruned)
	}
	commit, err := b.commitFor(height)
	if err != nil {
		return BlockRecord{}, fmt.Errorf("commit for block %d: %w", height, err)
	}
	seats, err := b.seats(header.Seats)
	if err != nil {
		return BlockRecord{}, err
	}
	block := &Block{Header: header, Txs: body.Txs, Anchor: body.Anchor, LastCommit: body.LastCommit}
	if commit.Block != header.BlockHash() {
		return BlockRecord{}, fmt.Errorf("the commit held for block %d names another block", height)
	}
	return BlockRecord{Block: block, Commit: commit, Seats: seats}, nil
}

// Header reads one header, which outlives its block's body.
func (b *BlockStore) Header(height uint64) (Header, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.header(height)
}

// SeatSetAt is the voting set that decided a height, read from that height's
// header. It is the set the engine used: the header pins its hash.
func (b *BlockStore) SeatSetAt(height uint64) (*SeatSet, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	header, err := b.header(height)
	if err != nil {
		return nil, fmt.Errorf("header %d: %w", height, err)
	}
	seats, err := b.seats(header.Seats)
	if err != nil {
		return nil, err
	}
	set, err := NewSeatSet(seats)
	if err != nil {
		return nil, err
	}
	if set.Hash() != header.Seats {
		return nil, fmt.Errorf("the voting set stored for height %d does not hash to its header", height)
	}
	return set, nil
}

// Head reads the highest block, reporting false on an empty store.
func (b *BlockStore) Head() (BlockRecord, bool, error) {
	height := b.Height()
	if height == 0 {
		return BlockRecord{}, false, nil
	}
	record, err := b.Load(height)
	if err != nil {
		return BlockRecord{}, false, err
	}
	return record, true, nil
}

// Prune lets go of history below two floors: full records below fullFloor and
// headers below headerFloor, which may be lower. A block that changed
// something keeps its full record and header whatever its age, and so do the
// last block before the voting set changes and the first after. The top is
// never pruned.
//
// It is safe to interrupt: each batch is synced together with the floor it
// moved, and a batch that never landed is simply done again.
func (b *BlockStore) Prune(fullFloor, headerFloor uint64) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if fullFloor > b.top {
		fullFloor = b.top
	}
	if headerFloor > fullFloor {
		headerFloor = fullFloor
	}
	if b.archive {
		headerFloor = b.headers
	}
	pruned := 0
	const perBatch = 1024
	for b.base < fullFloor {
		batch := new(leveldb.Batch)
		end := minUint64(b.base+perBatch, fullFloor)
		for height := b.base; height < end; height++ {
			body, found, err := b.body(height)
			if err != nil {
				return pruned, err
			}
			if !found {
				continue
			}
			keep, err := b.worthKeeping(height, body)
			if err != nil {
				return pruned, err
			}
			if keep {
				// Its quorum travels in the next block's body, which may be
				// about to go: give it its own copy first.
				if has, _ := b.db.Has(heightKey('c', height), nil); !has {
					commit, err := b.commitFor(height)
					if err != nil {
						return pruned, fmt.Errorf("keeping the commit of block %d: %w", height, err)
					}
					raw, err := json.Marshal(commit)
					if err != nil {
						return pruned, err
					}
					batch.Put(heightKey('c', height), raw)
				}
				continue
			}
			batch.Delete(heightKey('b', height))
			batch.Delete(heightKey('c', height))
			pruned++
		}
		b.base = end
		b.putMeta(batch)
		if err := b.db.Write(batch, synced); err != nil {
			return pruned, fmt.Errorf("pruning blocks below %d: %w", end, err)
		}
	}
	swept, err := b.sweep(sweepPerPass)
	pruned += swept
	if err != nil {
		return pruned, err
	}
	// Headers go once evidence can no longer reach them, except those of the
	// blocks kept in full.
	for b.headers < headerFloor {
		batch := new(leveldb.Batch)
		end := minUint64(b.headers+perBatch, headerFloor)
		for height := b.headers; height < end; height++ {
			if _, found, err := b.body(height); err != nil {
				return pruned, err
			} else if !found {
				batch.Delete(heightKey('h', height))
			}
		}
		b.headers = end
		b.putMeta(batch)
		if err := b.db.Write(batch, synced); err != nil {
			return pruned, fmt.Errorf("pruning headers below %d: %w", end, err)
		}
	}
	return pruned, nil
}

// SetArchive chooses what this store keeps past the window: as an archive,
// every block that changed something and every header; otherwise only what
// consensus and evidence need, which is the first block, the blocks on each
// side of every change of voting set, and headers back through the evidence
// window. A store that was an archive sheds what it no longer needs at its
// next pruning.
func (b *BlockStore) SetArchive(archive bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.archive = archive
}

// Archive reports whether this store keeps history for good.
func (b *BlockStore) Archive() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.archive
}

// sweep drops the bodies below the base that this store does not keep under
// its rule: what an earlier, wider rule kept, what it kept as an archive, or
// what an archive was sent that it has no use for. It reads at most limit
// bodies a call and resumes where it stopped, across restarts. A store that
// becomes a seat also forgets that its history was ever filled in, so it is
// filled in again should it become an archive once more.
func (b *BlockStore) sweep(limit int) (int, error) {
	mode := byte('s')
	if b.archive {
		mode = 'a'
	}
	if b.sweptAs == mode && b.sweepFrom == 0 {
		return 0, nil
	}
	batch := new(leveldb.Batch)
	if b.sweptAs != mode {
		b.sweptAs, b.sweepFrom = mode, 2
		if mode == 's' {
			batch.Delete(metaBackfilled)
		}
	}
	from, next, dropped := max(b.sweepFrom, 2), uint64(0), 0
	if from < b.base {
		iterator := b.db.NewIterator(&util.Range{Start: heightKey('b', from), Limit: heightKey('b', b.base)}, nil)
		read := 0
		for iterator.Next() {
			height := binary.BigEndian.Uint64(iterator.Key()[2:])
			if read == limit {
				next = height
				break
			}
			read++
			var body storedBody
			if err := json.Unmarshal(iterator.Value(), &body); err != nil {
				iterator.Release()
				return 0, fmt.Errorf("decoding block body %d: %w", height, err)
			}
			keep, err := b.worthKeeping(height, body)
			if err != nil {
				iterator.Release()
				return 0, err
			}
			if !keep {
				batch.Delete(heightKey('b', height))
				batch.Delete(heightKey('c', height))
				if height < b.headers {
					batch.Delete(heightKey('h', height))
				}
				dropped++
			}
		}
		iterator.Release()
		if err := iterator.Error(); err != nil {
			return 0, err
		}
	}
	marker := make([]byte, 9)
	marker[0] = mode
	binary.BigEndian.PutUint64(marker[1:], next)
	batch.Put(metaSwept, marker)
	if err := b.db.Write(batch, synced); err != nil {
		return 0, fmt.Errorf("sweeping kept blocks: %w", err)
	}
	b.sweepFrom = next
	return dropped, nil
}

// Swept reports whether the history below the base has been swept for the
// store's present rule.
func (b *BlockStore) Swept() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sweptAs == map[bool]byte{true: 'a', false: 's'}[b.archive] && b.sweepFrom == 0
}

// Archival lists the heights from from to to, inclusive, whose blocks this
// store holds in full and an archive keeps for good: what an archive filling
// in its history asks for, which leaves out the empty blocks of this store's
// window.
func (b *BlockStore) Archival(from, to uint64) ([]uint64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	heights := []uint64{}
	if to < from {
		return heights, nil
	}
	iterator := b.db.NewIterator(&util.Range{Start: heightKey('b', from), Limit: heightKey('b', to+1)}, nil)
	defer iterator.Release()
	for iterator.Next() {
		height := binary.BigEndian.Uint64(iterator.Key()[2:])
		var body storedBody
		if err := json.Unmarshal(iterator.Value(), &body); err != nil {
			return nil, fmt.Errorf("decoding block body %d: %w", height, err)
		}
		keep, err := b.keeps(height, body, true)
		if err != nil {
			return nil, err
		}
		if keep {
			heights = append(heights, height)
		}
	}
	return heights, iterator.Error()
}

// Kept lists the heights from from to to, inclusive, whose blocks this store
// holds in full.
func (b *BlockStore) Kept(from, to uint64) ([]uint64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	heights := []uint64{}
	if to < from {
		return heights, nil
	}
	iterator := b.db.NewIterator(&util.Range{Start: heightKey('b', from), Limit: heightKey('b', to+1)}, nil)
	defer iterator.Release()
	for iterator.Next() {
		heights = append(heights, binary.BigEndian.Uint64(iterator.Key()[2:]))
	}
	return heights, iterator.Error()
}

// AddBody stores a block below the base that this store has the header of but
// not the body, as an archive filling in history from another does. The body
// has to be the one the stored header commits to, and its quorum has to come
// from the voting set that header names. A block the store would not keep
// under its rule is checked the same and not stored; stored reports which.
func (b *BlockStore) AddBody(chainID string, record BlockRecord) (stored bool, err error) {
	if record.Block == nil || record.Commit == nil {
		return false, errors.New("a block to add needs its body and its commit")
	}
	height := record.Block.Header.Height
	b.mu.Lock()
	defer b.mu.Unlock()
	if height == 0 || height >= b.base {
		return false, fmt.Errorf("block %d is not below this store's base %d", height, b.base)
	}
	header, err := b.header(height)
	if err != nil {
		return false, fmt.Errorf("no header to check block %d against: %w", height, err)
	}
	hash := header.BlockHash()
	if record.Block.Header.BlockHash() != hash {
		return false, fmt.Errorf("block %d is not the one this store's header names", height)
	}
	if err := record.Block.CheckBody(); err != nil {
		return false, fmt.Errorf("block %d: %w", height, err)
	}
	set, err := record.SeatSet()
	if err != nil {
		return false, err
	}
	if set.Hash() != header.Seats {
		return false, fmt.Errorf("block %d comes with a voting set its header does not name", height)
	}
	if record.Commit.Block != hash || record.Commit.Height != height {
		return false, fmt.Errorf("the commit sent with block %d is for another block", height)
	}
	if _, err := record.Commit.Verify(chainID, set); err != nil {
		return false, fmt.Errorf("the commit sent with block %d: %w", height, err)
	}
	kept := storedBody{Txs: record.Block.Txs, Anchor: record.Block.Anchor, LastCommit: record.Block.LastCommit}
	if keep, err := b.worthKeeping(height, kept); err != nil || !keep {
		return false, err
	}
	body, err := json.Marshal(kept)
	if err != nil {
		return false, err
	}
	commit, err := json.Marshal(record.Commit)
	if err != nil {
		return false, err
	}
	batch := new(leveldb.Batch)
	batch.Put(heightKey('b', height), body)
	batch.Put(heightKey('c', height), commit)
	if has, err := b.db.Has(seatsKey(header.Seats), nil); err != nil {
		return false, err
	} else if !has {
		raw, err := json.Marshal(set.Seats())
		if err != nil {
			return false, err
		}
		batch.Put(seatsKey(header.Seats), raw)
	}
	if err := b.db.Write(batch, synced); err != nil {
		return false, err
	}
	return true, nil
}

// Backfilled reports whether this store's history below its own blocks has
// been filled in.
func (b *BlockStore) Backfilled() bool {
	has, err := b.db.Has(metaBackfilled, nil)
	return err == nil && has
}

// MarkBackfilled records that this store's history is complete.
func (b *BlockStore) MarkBackfilled() error {
	return b.db.Put(metaBackfilled, []byte{1}, synced)
}

// worthKeeping reports whether a block stays in full past the window.
func (b *BlockStore) worthKeeping(height uint64, body storedBody) (bool, error) {
	return b.keeps(height, body, b.archive)
}

// keeps reports whether a block stays in full past the window under a seat's
// rule or, with archive, an archive's.
func (b *BlockStore) keeps(height uint64, body storedBody, archive bool) (bool, error) {
	if height == 1 || (archive && body.carriesWork()) {
		return true, nil
	}
	header, err := b.header(height)
	if err != nil {
		return false, err
	}
	for _, neighbour := range []uint64{height - 1, height + 1} {
		if neighbour == 0 || neighbour > b.top {
			continue
		}
		other, err := b.header(neighbour)
		if errors.Is(err, ErrPruned) {
			continue
		}
		if err != nil {
			return false, err
		}
		if other.Seats != header.Seats {
			return true, nil
		}
	}
	return false, nil
}

// AddHistory stores headers below the lowest one held, each checked against
// the hash its successor names, so a node started from a snapshot can judge
// evidence from before it. headers must run downwards and end directly below
// HeaderBase.
func (b *BlockStore) AddHistory(headers []Header, seats map[Hash][]ActiveSeat) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(headers) == 0 {
		return nil
	}
	next, err := b.header(b.headers)
	if err != nil {
		return fmt.Errorf("the lowest held header: %w", err)
	}
	batch := new(leveldb.Batch)
	written := map[Hash]bool{}
	for _, header := range headers {
		if header.Height+1 != next.Height || header.BlockHash() != next.Parent {
			return fmt.Errorf("header %d is not the parent of header %d", header.Height, next.Height)
		}
		if !written[header.Seats] {
			if has, _ := b.db.Has(seatsKey(header.Seats), nil); !has {
				list, ok := seats[header.Seats]
				if !ok {
					return fmt.Errorf("no voting set came with header %d", header.Height)
				}
				set, err := NewSeatSet(list)
				if err != nil {
					return err
				}
				if set.Hash() != header.Seats {
					return fmt.Errorf("the voting set sent for header %d does not hash to it", header.Height)
				}
				raw, err := json.Marshal(set.Seats())
				if err != nil {
					return err
				}
				batch.Put(seatsKey(header.Seats), raw)
			}
			written[header.Seats] = true
		}
		raw, err := json.Marshal(header)
		if err != nil {
			return err
		}
		batch.Put(heightKey('h', header.Height), raw)
		next = header
	}
	b.headers = next.Height
	b.putMeta(batch)
	return b.db.Write(batch, synced)
}

// Headers reads the headers in [from, to] with the voting sets they name.
func (b *BlockStore) Headers(from, to uint64) ([]Header, map[Hash][]ActiveSeat, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var headers []Header
	seats := map[Hash][]ActiveSeat{}
	for height := from; height <= to; height++ {
		header, err := b.header(height)
		if err != nil {
			return nil, nil, fmt.Errorf("header %d: %w", height, err)
		}
		if _, have := seats[header.Seats]; !have {
			list, err := b.seats(header.Seats)
			if err != nil {
				return nil, nil, err
			}
			seats[header.Seats] = list
		}
		headers = append(headers, header)
	}
	return headers, seats, nil
}

func minUint64(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}
