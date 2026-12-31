package l1store

import "github.com/syndtr/goleveldb/leveldb/opt"

// Tuning, from the stress run's profiles (2026-12-09).
//
// With the defaults, a seat at 150 transactions a second spent about a third
// of its CPU compacting leveldb and most of the time executing a block reading
// tree nodes back from disk: the tree kept 10,000 nodes in memory against a
// state of hundreds of thousands, and leveldb flushed a 4 MB memtable every
// few blocks and snappy-compressed every table. None of this touches what is
// stored or how it hashes; it is how much is kept in memory and how often the
// files are rewritten.
const (
	// treeCacheNodes keeps the upper levels of the tree, and the records a
	// busy chain touches again soon after, in memory: about 2^17 nodes.
	treeCacheNodes = 100_000
)

func stateDBOptions() *opt.Options {
	return &opt.Options{
		WriteBuffer:        32 << 20,
		BlockCacheCapacity: 64 << 20,
		// State is small and rewritten constantly; compressing it costs CPU
		// on every flush and every read for space it does not need.
		Compression: opt.NoCompression,
	}
}
