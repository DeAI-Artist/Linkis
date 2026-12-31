package l1store

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/cosmos/iavl"
	dbm "github.com/cosmos/iavl/db"
)

const HeightKey = "protocol_config/height"

// ErrVersionUnavailable classifies an immutable IAVL version that is not
// present in this store. Callers must compare the requested version with the
// latest height before interpreting this as pruning: the same IAVL sentinel is
// also returned when a healthy endpoint has not reached a future version yet.
var ErrVersionUnavailable = iavl.ErrVersionDoesNotExist

type Entry struct {
	Key   []byte `json:"key"`
	Value []byte `json:"value"`
}

type Snapshot struct {
	Version int64          `json:"version"`
	Root    []byte         `json:"root"`
	Nodes   []SnapshotNode `json:"nodes"`
}

// SnapshotNode preserves the IAVL tree shape and each node's creation
// version. A flat key/value dump cannot reproduce an IAVL root after keys have
// been inserted or updated across multiple versions.
type SnapshotNode struct {
	Key     []byte `json:"key"`
	Value   []byte `json:"value,omitempty"`
	Version int64  `json:"version"`
	Height  int8   `json:"height"`
}

type Store struct {
	mu     sync.Mutex
	tree   *iavl.MutableTree
	db     dbm.DB
	staged int64
}

func Open(path string) (*Store, error) { return open(path, false) }

// OpenSynced opens a store whose every commit reaches the disk before it
// returns. A version that is acknowledged must survive a host crash, not only
// a killed process; without it a node can come back with state that has
// silently lost its last few heights.
func OpenSynced(path string) (*Store, error) { return open(path, path != "") }

func open(path string, synced bool) (*Store, error) {
	var database dbm.DB
	var err error
	if path == "" {
		database = dbm.NewMemDB()
	} else {
		database, err = dbm.NewGoLevelDBWithOpts("linkis", path, stateDBOptions())
		if err != nil {
			return nil, err
		}
	}
	tree := iavl.NewMutableTree(database, treeCacheNodes, false, iavl.NewNopLogger(), iavl.SyncOption(synced))
	if _, err := tree.Load(); err != nil {
		_ = database.Close()
		return nil, err
	}
	return &Store{tree: tree, db: database}, nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Close()
}

func (s *Store) LatestVersion() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tree.Version()
}

func (s *Store) Set(key, value []byte) error {
	if len(key) == 0 || len(value) == 0 {
		return errors.New("non-empty key and value required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.tree.Set(append([]byte(nil), key...), append([]byte(nil), value...))
	return err
}

// Remove deletes a key from the mutable IAVL working tree. Missing keys are
// an idempotent no-op; callers receive whether a membership was actually
// removed so consensus projections can test exact transition boundaries.
// The key is cloned because IAVL may retain the supplied slice until commit.
func (s *Store) Remove(key []byte) (bool, error) {
	if len(key) == 0 {
		return false, errors.New("non-empty key required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, removed, err := s.tree.Remove(append([]byte(nil), key...))
	return removed, err
}

func (s *Store) Get(key []byte, version int64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if version <= 0 || version == s.tree.Version() {
		value, err := s.tree.Get(key)
		return append([]byte(nil), value...), err
	}
	value, err := s.tree.GetVersioned(key, version)
	return append([]byte(nil), value...), err
}

func (s *Store) StageHeight(height int64) error {
	if height <= 0 {
		return errors.New("positive block height required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	latest := s.tree.Version()
	if latest > 0 && height != latest+1 {
		return fmt.Errorf("block height %d must follow version %d", height, latest)
	}
	if latest == 0 {
		s.tree.SetInitialVersion(uint64(height))
	}
	raw := make([]byte, 8)
	binary.BigEndian.PutUint64(raw, uint64(height))
	if _, err := s.tree.Set([]byte(HeightKey), raw); err != nil {
		return err
	}
	s.staged = height
	return nil
}

func (s *Store) WorkingHash() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.tree.WorkingHash()...)
}

func (s *Store) Commit() ([]byte, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.staged == 0 {
		return nil, 0, errors.New("block height was not staged")
	}
	hash, version, err := s.tree.SaveVersion()
	if err != nil {
		return nil, version, err
	}
	if version != s.staged {
		return nil, version, fmt.Errorf("saved version %d does not match block height %d", version, s.staged)
	}
	s.staged = 0
	return append([]byte(nil), hash...), version, nil
}

// Rollback discards every uncommitted change, returning the working tree to
// the last saved version.
//
// A BFT node must execute a proposed block in order to learn its state root
// before deciding whether to vote for it. Most proposals are accepted, but a
// node that computes a different root — or that rejects the block for any
// other reason — has to undo the execution rather than carry a half-applied
// block into the next proposal. Without this, speculative execution would be
// impossible and the state root could only ever be checked a block too late.
func (s *Store) Rollback() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tree.Rollback()
	s.staged = 0
}

func (s *Store) Root(version int64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if version <= 0 || version == s.tree.Version() {
		return append([]byte(nil), s.tree.Hash()...), nil
	}
	tree, err := s.tree.GetImmutable(version)
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), tree.Hash()...), nil
}

func (s *Store) Proof(key []byte, version int64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if version <= 0 {
		version = s.tree.Version()
	}
	tree, err := s.tree.GetImmutable(version)
	if err != nil {
		return nil, err
	}
	value, err := tree.Get(key)
	if err != nil {
		return nil, err
	}
	var proof interface{ Marshal() ([]byte, error) }
	if value == nil {
		proof, err = tree.GetNonMembershipProof(key)
	} else {
		proof, err = tree.GetMembershipProof(key)
	}
	if err != nil {
		return nil, err
	}
	return proof.Marshal()
}

func (s *Store) Entries(prefix []byte, version int64) ([]Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if version <= 0 {
		version = s.tree.Version()
	}
	if version == 0 {
		return []Entry{}, nil
	}
	tree, err := s.tree.GetImmutable(version)
	if err != nil {
		return nil, err
	}
	entries := []Entry{}
	tree.IterateRange(prefix, prefixEnd(prefix), true, func(key, value []byte) bool {
		entries = append(entries, Entry{Key: append([]byte(nil), key...), Value: append([]byte(nil), value...)})
		return false
	})
	return entries, nil
}

// EntriesAfter returns at most limit entries in lexicographic order after the
// exact cursor key. The cursor is required to remain inside prefix so callers
// cannot use a journal cursor to enumerate an unrelated state namespace.
// more reports that another bounded page is available.
func (s *Store) EntriesAfter(prefix, after []byte, version int64, limit int) ([]Entry, bool, error) {
	if len(prefix) == 0 || limit <= 0 || limit > 4096 {
		return nil, false, errors.New("non-empty prefix and bounded positive entry limit required")
	}
	if len(after) > 0 && !bytes.HasPrefix(after, prefix) {
		return nil, false, errors.New("entry cursor is outside prefix")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if version <= 0 {
		version = s.tree.Version()
	}
	if version == 0 {
		return []Entry{}, false, nil
	}
	tree, err := s.tree.GetImmutable(version)
	if err != nil {
		return nil, false, err
	}
	start := prefix
	if len(after) > 0 {
		start = after
	}
	entries := make([]Entry, 0, limit)
	more := false
	tree.IterateRange(start, prefixEnd(prefix), true, func(key, value []byte) bool {
		if len(after) > 0 && bytes.Compare(key, after) <= 0 {
			return false
		}
		if len(entries) == limit {
			more = true
			return true
		}
		entries = append(entries, Entry{Key: append([]byte(nil), key...), Value: append([]byte(nil), value...)})
		return false
	})
	return entries, more, nil
}

// CommittedView is one committed version held open for repeated point reads.
//
// Reading committed state one key at a time is deceptively expensive. A point
// read at the current height cannot use the mutable tree, which would show
// writes staged by the block being finalized, so it has to open an immutable
// tree at that version -- and opening one per key means opening thousands to
// resolve a page of journal events, where opening one would do.
type CommittedView struct {
	store *Store
	tree  *iavl.ImmutableTree
}

// ViewAt opens a committed version for repeated reads. A version of zero, or a
// store with nothing committed, yields a view in which every key is absent.
func (s *Store) ViewAt(version int64) (*CommittedView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if version <= 0 {
		version = s.tree.Version()
	}
	if version == 0 {
		return &CommittedView{store: s}, nil
	}
	tree, err := s.tree.GetImmutable(version)
	if err != nil {
		return nil, err
	}
	return &CommittedView{store: s, tree: tree}, nil
}

// Get returns the committed value for key, or nil when it is absent. It never
// sees a write staged by a block that has not committed.
func (v *CommittedView) Get(key []byte) ([]byte, error) {
	if v == nil || v.tree == nil {
		return nil, nil
	}
	v.store.mu.Lock()
	defer v.store.mu.Unlock()
	value, err := v.tree.Get(key)
	if err != nil {
		return nil, err
	}
	if value == nil {
		return nil, nil
	}
	return append([]byte(nil), value...), nil
}

// WorkingEntries returns a deterministic view of the mutable tree, including
// writes staged by the block currently being finalized. Consensus projections
// use this when a quorum can be reached by several transactions in one block;
// Entries intentionally remains committed-version-only for ABCI queries.
func (s *Store) WorkingEntries(prefix []byte) []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries := []Entry{}
	s.tree.IterateRange(prefix, prefixEnd(prefix), true, func(key, value []byte) bool {
		entries = append(entries, Entry{Key: append([]byte(nil), key...), Value: append([]byte(nil), value...)})
		return false
	})
	return entries
}

// WorkingRange returns at most limit entries of the mutable tree in key order,
// from start (inclusive) up to end (exclusive), including writes staged by the
// block being applied. It is for consensus code that must read the front of
// a namespace that may be large, where WorkingEntries would read all of it.
func (s *Store) WorkingRange(start, end []byte, limit int) []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries := []Entry{}
	if limit <= 0 {
		return entries
	}
	s.tree.IterateRange(start, end, true, func(key, value []byte) bool {
		entries = append(entries, Entry{Key: append([]byte(nil), key...), Value: append([]byte(nil), value...)})
		return len(entries) >= limit
	})
	return entries
}

func prefixEnd(prefix []byte) []byte {
	end := append([]byte(nil), prefix...)
	for i := len(end) - 1; i >= 0; i-- {
		if end[i] != 0xff {
			end[i]++
			return end[:i+1]
		}
	}
	return nil
}

func (s *Store) Export(version int64) ([]byte, error) {
	var out bytes.Buffer
	if _, err := s.ExportTo(version, &out); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// ExportTo writes the Snapshot of one committed version to w as it walks the
// tree, and returns that version's root hash.
//
// The encoding is the one Export has always produced -- Import reads either --
// but nothing is held in memory beyond one node at a time. Building the whole
// document first cost about five times the state's size: on 2026-12-09, after
// the stress runs, a seat on a 4 GB machine reached 2.3 GB taking the snapshot
// at height 16000 and was killed for it, and its restart took the same
// snapshot again and stalled the machine. The store's lock is held only to
// open the version: a committed version is immutable, and the chain goes on
// committing while it is written out.
func (s *Store) ExportTo(version int64, w io.Writer) ([]byte, error) {
	s.mu.Lock()
	if version <= 0 {
		version = s.tree.Version()
	}
	tree, err := s.tree.GetImmutable(version)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	root := append([]byte(nil), tree.Hash()...)
	exporter, err := tree.Export()
	if err != nil {
		return nil, err
	}
	defer exporter.Close()
	encodedRoot, err := json.Marshal(root)
	if err != nil {
		return nil, err
	}
	if _, err := fmt.Fprintf(w, `{"version":%d,"root":%s,"nodes":[`, version, encodedRoot); err != nil {
		return nil, err
	}
	for first := true; ; first = false {
		node, nextErr := exporter.Next()
		if errors.Is(nextErr, iavl.ErrorExportDone) {
			break
		}
		if nextErr != nil {
			return nil, nextErr
		}
		encoded, err := json.Marshal(SnapshotNode{Key: node.Key, Value: node.Value, Version: node.Version, Height: node.Height})
		if err != nil {
			return nil, err
		}
		if !first {
			if _, err := io.WriteString(w, ","); err != nil {
				return nil, err
			}
		}
		if _, err := w.Write(encoded); err != nil {
			return nil, err
		}
	}
	if _, err := io.WriteString(w, "]}"); err != nil {
		return nil, err
	}
	return root, nil
}

func (s *Store) Import(raw []byte) ([]byte, int64, error) {
	var snapshot Snapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return nil, 0, err
	}
	if snapshot.Version <= 0 || len(snapshot.Root) == 0 || len(snapshot.Nodes) == 0 {
		return nil, 0, errors.New("invalid IAVL snapshot")
	}
	// Validate the full node stream against the advertised root in memory
	// before mutating the destination database. This keeps a rejected snapshot
	// retryable on the same ABCI instance.
	validationDB := dbm.NewMemDB()
	validationTree := iavl.NewMutableTree(validationDB, 10_000, false, iavl.NewNopLogger())
	if err := importSnapshotNodes(validationTree, snapshot); err != nil {
		_ = validationDB.Close()
		return nil, 0, err
	}
	validRoot := append([]byte(nil), validationTree.Hash()...)
	validVersion := validationTree.Version()
	_ = validationDB.Close()
	if validVersion != snapshot.Version || !bytes.Equal(validRoot, snapshot.Root) {
		return nil, validVersion, errors.New("snapshot root mismatch")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tree.Version() != 0 || !s.tree.IsEmpty() {
		return nil, 0, errors.New("snapshot target must be empty")
	}
	if err := importSnapshotNodes(s.tree, snapshot); err != nil {
		return nil, 0, err
	}
	hash := append([]byte(nil), s.tree.Hash()...)
	version := s.tree.Version()
	if version != snapshot.Version || !bytes.Equal(hash, snapshot.Root) {
		return nil, version, errors.New("snapshot root mismatch")
	}
	return hash, version, nil
}

// ImportFrom restores a Snapshot read from r one node at a time, and returns
// the root and version it built.
//
// Unlike Import it does not first rebuild the whole tree in memory to check
// it, and never holds the document: a stream it rejects leaves this store
// partly written. It is for a store that is thrown away on failure, as state
// sync's staging store is. Import holds the document, decoded, plus a second
// copy of the whole tree, which on a 4 GB machine already carrying a seat is
// more than a state of a few hundred megabytes leaves room for.
func (s *Store) ImportFrom(r io.Reader) ([]byte, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tree.Version() != 0 || !s.tree.IsEmpty() {
		return nil, 0, errors.New("snapshot target must be empty")
	}
	decoder := json.NewDecoder(r)
	expect := func(want json.Delim) error {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		if delim, ok := token.(json.Delim); !ok || delim != want {
			return fmt.Errorf("snapshot: expected %q, found %v", want, token)
		}
		return nil
	}
	if err := expect('{'); err != nil {
		return nil, 0, err
	}
	var (
		version int64
		root    []byte
		nodes   int
	)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, 0, err
		}
		switch token {
		case "version":
			if err := decoder.Decode(&version); err != nil {
				return nil, 0, err
			}
		case "root":
			if err := decoder.Decode(&root); err != nil {
				return nil, 0, err
			}
		case "nodes":
			if version <= 0 {
				return nil, 0, errors.New("snapshot lists its nodes before naming a version")
			}
			importer, err := s.tree.Import(version)
			if err != nil {
				return nil, 0, err
			}
			if err := expect('['); err != nil {
				importer.Close()
				return nil, 0, err
			}
			for decoder.More() {
				var node SnapshotNode
				if err := decoder.Decode(&node); err != nil {
					importer.Close()
					return nil, 0, err
				}
				if err := importer.Add(&iavl.ExportNode{Key: node.Key, Value: node.Value, Version: node.Version, Height: node.Height}); err != nil {
					importer.Close()
					return nil, 0, err
				}
				nodes++
			}
			if err := expect(']'); err != nil {
				importer.Close()
				return nil, 0, err
			}
			if err := importer.Commit(); err != nil {
				importer.Close()
				return nil, 0, err
			}
			importer.Close()
		default:
			return nil, 0, fmt.Errorf("snapshot: unknown field %v", token)
		}
	}
	if err := expect('}'); err != nil {
		return nil, 0, err
	}
	if version <= 0 || len(root) == 0 || nodes == 0 {
		return nil, 0, errors.New("invalid IAVL snapshot")
	}
	hash := append([]byte(nil), s.tree.Hash()...)
	built := s.tree.Version()
	if built != version || !bytes.Equal(hash, root) {
		return nil, built, errors.New("snapshot root mismatch")
	}
	return hash, built, nil
}

func importSnapshotNodes(tree *iavl.MutableTree, snapshot Snapshot) error {
	importer, err := tree.Import(snapshot.Version)
	if err != nil {
		return err
	}
	defer importer.Close()
	for _, node := range snapshot.Nodes {
		if err := importer.Add(&iavl.ExportNode{Key: append([]byte(nil), node.Key...), Value: append([]byte(nil), node.Value...), Version: node.Version, Height: node.Height}); err != nil {
			return err
		}
	}
	return importer.Commit()
}

// FirstVersion is the oldest version still held, or zero on an empty store.
func (s *Store) FirstVersion() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	versions := s.tree.AvailableVersions()
	if len(versions) == 0 {
		return 0
	}
	return int64(versions[0])
}

func (s *Store) DeleteVersionsTo(version int64) error {
	if version <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tree.DeleteVersionsTo(version)
}
