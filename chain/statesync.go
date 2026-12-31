package chain

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/P-HOW/linkis/internal/l1store"
)

// History windows, in heights. They are variables only so tests can shrink
// them; nothing changes them in a running node.
var (
	// FullWindow is how far back every block is kept in full, and so how far
	// behind a node can fall and still catch up block by block.
	FullWindow uint64 = 10_000
	// HeaderWindow is how far back every header is kept: past the furthest
	// evidence can reach, so any node can judge any admissible report.
	HeaderWindow = MaxEvidenceAge + 1_000
	// StateVersionsKept is how many recent state versions a node keeps.
	// Nothing in consensus reads older ones.
	StateVersionsKept int64 = 1_000
	// SnapshotEvery is how often a node exports its state for others to
	// start from.
	SnapshotEvery uint64 = 1_000
)

const (
	// snapshotsKept is how many exports a node holds.
	snapshotsKept = 2
	// DefaultTrustingPeriod bounds how old a trusted header may be. It must
	// stay inside the asset layer's unstaking lock: a set whose stake has
	// been withdrawn could sign anything at no cost.
	DefaultTrustingPeriod = 6 * 24 * time.Hour
)

// ErrNeedsStateSync reports a node that has fallen behind every peer's kept
// history. It cannot catch up block by block and must restart from a
// snapshot; returning it lets the process exit and do that on the way back.
var ErrNeedsStateSync = errors.New("peers have pruned the blocks this node needs; it must restart from a snapshot")

// SnapshotInfo describes one exported state.
type SnapshotInfo struct {
	Height    uint64 `json:"height"`
	Block     Hash   `json:"block"`
	StateRoot Hash   `json:"state_root"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
}

func snapshotDir(home string) string { return filepath.Join(home, "snapshots") }

func snapshotPath(home string, height uint64) string {
	return filepath.Join(snapshotDir(home), fmt.Sprintf("%020d.snap.gz", height))
}

// writeFileSynced writes a file under a temporary name, syncs it, renames it
// into place and syncs the directory, so it is either whole or absent.
func writeFileSynced(path string, data []byte) error {
	temporary := path + ".partial"
	handle, err := os.OpenFile(temporary, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := handle.Write(data); err != nil {
		handle.Close()
		return err
	}
	if err := handle.Sync(); err != nil {
		handle.Close()
		return err
	}
	if err := handle.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// takeSnapshot exports the state at a height, checked against the header
// that height was decided with.
func (n *Node) takeSnapshot(height uint64) error {
	header, err := n.blocks.Header(height)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(snapshotDir(n.config.Home), 0o700); err != nil {
		return err
	}
	// Streamed straight to disk through gzip: the state is never held whole in
	// memory (see l1store.Store.ExportTo).
	final := snapshotPath(n.config.Home, height)
	temporary := final + ".partial"
	handle, err := os.OpenFile(temporary, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	abandon := func(err error) error {
		handle.Close()
		os.Remove(temporary)
		return err
	}
	digest := sha256.New()
	counted := &countingWriter{}
	packer := gzip.NewWriter(io.MultiWriter(handle, digest, counted))
	buffered := bufio.NewWriterSize(packer, 1<<20)
	root, err := n.store.ExportTo(int64(height), buffered)
	if err != nil {
		return abandon(fmt.Errorf("exporting state %d: %w", height, err))
	}
	if !bytes.Equal(root, header.StateRoot[:]) {
		return abandon(fmt.Errorf("exported state %d does not match its header's state root", height))
	}
	if err := buffered.Flush(); err != nil {
		return abandon(err)
	}
	if err := packer.Close(); err != nil {
		return abandon(err)
	}
	if err := handle.Sync(); err != nil {
		return abandon(err)
	}
	if err := handle.Close(); err != nil {
		os.Remove(temporary)
		return err
	}
	if err := os.Rename(temporary, final); err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(final)); err != nil {
		return err
	}
	info := SnapshotInfo{Height: height, Block: header.BlockHash(), StateRoot: header.StateRoot,
		Size: counted.n, SHA256: hex.EncodeToString(digest.Sum(nil))}
	meta, err := json.Marshal(info)
	if err != nil {
		return err
	}
	if err := writeFileSynced(strings.TrimSuffix(snapshotPath(n.config.Home, height), ".snap.gz")+".json", meta); err != nil {
		return err
	}
	n.log.Info("took a state snapshot", "height", height, "bytes", info.Size)
	snapshots, err := listSnapshots(n.config.Home)
	if err != nil {
		return err
	}
	for index, old := range snapshots {
		if index < snapshotsKept {
			continue
		}
		base := strings.TrimSuffix(snapshotPath(n.config.Home, old.Height), ".snap.gz")
		_ = os.Remove(base + ".snap.gz")
		_ = os.Remove(base + ".json")
	}
	return nil
}

// listSnapshots reads the snapshots in a home, newest first.
func listSnapshots(home string) ([]SnapshotInfo, error) {
	entries, err := os.ReadDir(snapshotDir(home))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []SnapshotInfo
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(snapshotDir(home), entry.Name()))
		if err != nil {
			continue
		}
		var info SnapshotInfo
		if json.Unmarshal(raw, &info) != nil {
			continue
		}
		if _, err := os.Stat(snapshotPath(home, info.Height)); err != nil {
			continue
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Height > out[j].Height })
	return out, nil
}

// maintain takes snapshots and prunes history. It runs off the engine's
// thread, one pass at a time, and each step bounds how much it does per pass
// so it never holds a store for long.
func (n *Node) maintain() {
	if !n.maintaining.CompareAndSwap(false, true) {
		return
	}
	defer n.maintaining.Store(false)
	top := n.blocks.Height()
	if top == 0 {
		return
	}
	if due := top - top%SnapshotEvery; !n.config.NoSnapshots && due > 0 && due > n.lastSnapshot.Load() && n.store.LatestVersion() >= int64(due) {
		if err := n.takeSnapshot(due); err != nil {
			n.log.Warn("taking a state snapshot", "height", due, "error", err.Error())
		} else {
			n.lastSnapshot.Store(due)
		}
	}
	// A few thousand heights a pass, so the first pass on a long chain does
	// not hold the block store while the engine waits to write.
	const perPass = 4096
	if top > FullWindow {
		full := top - FullWindow
		headers := uint64(0)
		if top > HeaderWindow {
			headers = top - HeaderWindow
		}
		full = minUint64(full, n.blocks.Base()+perPass)
		headers = minUint64(headers, n.blocks.HeaderBase()+perPass)
		if pruned, err := n.blocks.Prune(full, headers); err != nil {
			n.log.Warn("pruning blocks", "error", err.Error())
		} else if pruned > 0 {
			n.log.Info("pruned blocks", "count", pruned, "full_from", n.blocks.Base(), "headers_from", n.blocks.HeaderBase())
		}
	}
	n.fillHistory()
	latest := n.store.LatestVersion()
	if latest > StateVersionsKept {
		first := n.firstVersion.Load()
		if first == 0 {
			first = n.store.FirstVersion()
			n.firstVersion.Store(first)
		}
		to := latest - StateVersionsKept
		// The newest snapshot's version must outlive its export.
		if snap := int64(n.lastSnapshot.Load()); snap > 0 && to >= snap && latest-snap < StateVersionsKept {
			to = snap - 1
		}
		to = minInt64(to, first+500)
		if to >= first && to > 0 {
			if err := n.store.DeleteVersionsTo(to); err != nil {
				n.log.Warn("pruning state versions", "to", to, "error", err.Error())
			} else {
				n.firstVersion.Store(to + 1)
			}
		}
	}
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// Trust is a header a node starting from a snapshot is told to believe: a
// height and the hash of the block there, read from any node the operator
// trusts. It must be recent, see DefaultTrustingPeriod.
type Trust struct {
	Height uint64
	Hash   Hash
}

// headersPage is what /headers returns.
type headersPage struct {
	Headers []Header                `json:"headers"`
	Seats   map[string][]ActiveSeat `json:"seats"`
}

type syncPeer struct {
	address string
	status  Status
}

// StateSync brings a node's home up to a peer's snapshot when it cannot catch
// up block by block: when it is empty and the peers no longer hold the chain
// from genesis, or when it has fallen behind every peer's kept history. It
// reports whether it installed a snapshot.
//
// Nothing is taken on a peer's word. The snapshot's block is proved by a
// commit that enough of a trusted voting set signed, its state by the root in
// that block's header, and the headers below it by the hash each next header
// names. The trusted set is the operator's Trust if given, else the node's
// own last block, and either must be inside the trusting period. The new
// state is built beside the old and swapped in last, so a crash at any point
// leaves either the old home or the new one.
func StateSync(ctx context.Context, config NodeConfig, trust *Trust, trustingPeriod time.Duration) (bool, error) {
	if err := finishStateSync(config.Home); err != nil {
		return false, err
	}
	if trustingPeriod <= 0 {
		trustingPeriod = DefaultTrustingPeriod
	}
	client := &http.Client{Timeout: 60 * time.Second}
	genesisHash, err := config.Genesis.Hash()
	if err != nil {
		return false, err
	}
	// What this node already holds.
	var own *Header
	var ownSet *SeatSet
	ownBase := uint64(1)
	if _, err := os.Stat(filepath.Join(config.Home, "blocks")); err == nil {
		blocks, err := OpenBlockStore(filepath.Join(config.Home, "blocks"))
		if err != nil {
			return false, err
		}
		ownBase = blocks.Base()
		if top := blocks.Height(); top > 0 {
			header, err := blocks.Header(top)
			if err == nil {
				own = &header
				ownSet, err = blocks.SeatSetAt(top)
			}
			if err != nil {
				blocks.Close()
				return false, err
			}
		}
		blocks.Close()
	}
	ownTop := uint64(0)
	if own != nil {
		ownTop = own.Height
	}
	// What this node can rebuild alone: its state, carried to its top block by
	// replaying every block after the state's version. Once the state is lost
	// or damaged below the pruned part of its own blocks, no replay can bring
	// it back and only a snapshot will, even with no peer ahead of it.
	lost := false
	if ownTop > 0 {
		version, err := stateVersion(config.Home)
		if err != nil {
			return false, err
		}
		lost = version < ownTop && version+1 < ownBase
	}
	// A short look at each peer: one that is down or cut off must not hold up
	// the start of a node that needs nothing from it.
	probe := &http.Client{Timeout: 5 * time.Second}
	var peers []syncPeer
	for _, address := range config.Peers {
		status, err := fetchJSON[Status](ctx, probe, strings.TrimRight(address, "/")+"/status")
		if err != nil || status.ChainID != config.Genesis.Params.ChainID || status.GenesisHash != genesisHash {
			continue
		}
		peers = append(peers, syncPeer{address: strings.TrimRight(address, "/"), status: status})
	}
	if len(peers) == 0 {
		if lost {
			return false, errors.New("this node's state is behind its pruned blocks and no peer answers to sync it from")
		}
		return false, nil
	}
	reachable := false
	ahead := false
	for _, peer := range peers {
		if peer.status.Height > ownTop {
			ahead = true
			if peer.status.BlockBase <= ownTop+1 {
				reachable = true
			}
		}
	}
	if !lost && (!ahead || reachable) {
		return false, nil // replay and block-by-block catch-up will do
	}

	// The trusted header and set.
	var trusted Header
	var trustedSet *SeatSet
	switch {
	case trust != nil:
		for _, peer := range peers {
			page, err := fetchHeaders(ctx, client, peer.address, trust.Height, trust.Height)
			if err != nil || len(page.Headers) != 1 || page.Headers[0].BlockHash() != trust.Hash {
				continue
			}
			set, err := setFromPage(page, page.Headers[0])
			if err != nil {
				continue
			}
			trusted, trustedSet = page.Headers[0], set
			break
		}
		if trustedSet == nil {
			return false, fmt.Errorf("no peer holds the trusted header %d %s", trust.Height, trust.Hash.Short())
		}
	case own != nil:
		trusted, trustedSet = *own, ownSet
	default:
		return false, errors.New("this home is empty and the peers have pruned the chain from genesis: " +
			"start it with a trusted height and block hash from a node you trust")
	}
	if age := time.Since(time.UnixMilli(trusted.Time)); age > trustingPeriod {
		return false, fmt.Errorf("the trusted header %d is %s old, past the %s trusting period: "+
			"start with a recent trusted height and block hash", trusted.Height, age.Round(time.Minute), trustingPeriod)
	}

	var lastErr error
	for _, peer := range peers {
		installed, err := syncFrom(ctx, client, config, peer, trusted, trustedSet)
		if installed {
			return true, nil
		}
		if err != nil {
			lastErr = fmt.Errorf("from %s: %w", peer.address, err)
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no peer offers a snapshot this node can prove")
	}
	return false, lastErr
}

// stateVersion is the last height whose state the home holds, 0 for none.
func stateVersion(home string) (uint64, error) {
	path := filepath.Join(home, "state")
	if _, err := os.Stat(path); err != nil {
		return 0, nil
	}
	store, err := l1store.OpenSynced(path)
	if err != nil {
		return 0, err
	}
	defer store.Close()
	if latest := store.LatestVersion(); latest > 0 {
		return uint64(latest), nil
	}
	return 0, nil
}

func syncFrom(ctx context.Context, client *http.Client, config NodeConfig, peer syncPeer, trusted Header, trustedSet *SeatSet) (bool, error) {
	snapshots, err := fetchJSON[[]SnapshotInfo](ctx, client, peer.address+"/snapshots")
	if err != nil {
		return false, err
	}
	if len(snapshots) == 0 {
		return false, errors.New("it offers no snapshot")
	}
	info := snapshots[0]
	for _, candidate := range snapshots {
		if candidate.Height > info.Height {
			info = candidate
		}
	}
	record, err := fetchJSON[BlockRecord](ctx, client, fmt.Sprintf("%s/block?height=%d", peer.address, info.Height))
	if err != nil {
		return false, err
	}
	if record.Block == nil || record.Commit == nil || record.Block.Header.Height != info.Height {
		return false, fmt.Errorf("its block %d is incomplete", info.Height)
	}
	header := record.Block.Header
	set, err := record.SeatSet()
	if err != nil {
		return false, err
	}
	if set.Hash() != header.Seats || record.Commit.Block != header.BlockHash() {
		return false, fmt.Errorf("its block %d does not match its own commit or voting set", info.Height)
	}
	if _, err := record.Commit.Verify(config.Genesis.Params.ChainID, set); err != nil {
		return false, err
	}
	switch {
	case info.Height == trusted.Height:
		if header.BlockHash() != trusted.BlockHash() {
			return false, errors.New("its block at the trusted height is not the trusted one")
		}
	case info.Height > trusted.Height:
		// Skipping verification: more than a third of the trusted set's power
		// signed the later block, so at least one honest seat of the trusted
		// set vouches for it.
		var vouched uint64
		for _, signature := range record.Commit.Votes {
			vouched += trustedSet.Power(signature.Seat)
		}
		if vouched*3 <= trustedSet.Total() {
			return false, fmt.Errorf("only %d of the trusted set's %d power signed block %d",
				vouched, trustedSet.Total(), info.Height)
		}
	default:
		// The snapshot is older than the trusted header: walk the hashes back.
		page, err := fetchHeaderRange(ctx, client, peer.address, info.Height, trusted.Height)
		if err != nil {
			return false, err
		}
		if len(page.Headers) == 0 || page.Headers[len(page.Headers)-1].BlockHash() != trusted.BlockHash() {
			return false, errors.New("its headers do not lead to the trusted one")
		}
		for index := len(page.Headers) - 1; index > 0; index-- {
			if page.Headers[index].Parent != page.Headers[index-1].BlockHash() {
				return false, fmt.Errorf("its header %d does not name header %d", page.Headers[index].Height, page.Headers[index-1].Height)
			}
		}
		if page.Headers[0].BlockHash() != header.BlockHash() {
			return false, fmt.Errorf("its block %d is not the one the trusted header descends from", info.Height)
		}
	}
	if header.BlockHash() != info.Block || header.StateRoot != info.StateRoot {
		return false, errors.New("its snapshot description does not match its block")
	}

	// The state itself.
	packed, err := fetchBytes(ctx, client, fmt.Sprintf("%s/snapshot?height=%d", peer.address, info.Height), info.Size)
	if err != nil {
		return false, err
	}
	sum := sha256.Sum256(packed)
	if hex.EncodeToString(sum[:]) != info.SHA256 {
		return false, errors.New("its snapshot does not match the checksum it described")
	}
	reader, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return false, err
	}

	staging := filepath.Join(config.Home, ".statesync")
	if err := os.RemoveAll(staging); err != nil {
		return false, err
	}
	if err := os.MkdirAll(staging, 0o700); err != nil {
		return false, err
	}
	state, err := l1store.OpenSynced(filepath.Join(staging, "state"))
	if err != nil {
		return false, err
	}
	// Streamed into the staging store, which is discarded if anything below
	// fails (see l1store.Store.ImportFrom).
	root, version, err := state.ImportFrom(io.LimitReader(reader, 4<<30))
	state.Close()
	if err != nil {
		return false, fmt.Errorf("importing its snapshot: %w", err)
	}
	if version != int64(info.Height) || !bytes.Equal(root, header.StateRoot[:]) {
		return false, fmt.Errorf("its snapshot builds state root %x at %d, not the header's %s", root, version, header.StateRoot.Short())
	}
	blocks, err := OpenBlockStore(filepath.Join(staging, "blocks"))
	if err != nil {
		return false, err
	}
	if err := blocks.Persist(record.Block, record.Commit, set); err != nil {
		blocks.Close()
		return false, err
	}
	// Headers back through the evidence window, so this node judges every
	// admissible report exactly as the rest of the set does.
	floor := uint64(1)
	if info.Height > HeaderWindow {
		floor = info.Height - HeaderWindow
	}
	if peer.status.HeaderBase > floor {
		floor = peer.status.HeaderBase
	}
	for top := info.Height - 1; top >= floor && top > 0; {
		from := floor
		if top+1 > floor+2000 {
			from = top + 1 - 2000
		}
		page, err := fetchHeaders(ctx, client, peer.address, from, top)
		if err != nil {
			blocks.Close()
			return false, err
		}
		descending := make([]Header, len(page.Headers))
		for index, header := range page.Headers {
			descending[len(page.Headers)-1-index] = header
		}
		seats, err := page.seatMap()
		if err != nil {
			blocks.Close()
			return false, err
		}
		if err := blocks.AddHistory(descending, seats); err != nil {
			blocks.Close()
			return false, err
		}
		if from == floor {
			break
		}
		top = from - 1
	}
	blocks.Close()

	// Swap it in. The marker says what to finish if this is interrupted.
	if err := writeFileSynced(filepath.Join(config.Home, "statesync.json"),
		[]byte(fmt.Sprintf(`{"height":%d}`, info.Height))); err != nil {
		return false, err
	}
	if err := finishStateSync(config.Home); err != nil {
		return false, err
	}
	return true, nil
}

// finishStateSync completes an interrupted swap of a staged snapshot into a
// home. It does nothing when no swap was started.
func finishStateSync(home string) error {
	marker := filepath.Join(home, "statesync.json")
	if _, err := os.Stat(marker); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	staging := filepath.Join(home, ".statesync")
	for _, part := range []string{"state", "blocks"} {
		staged := filepath.Join(staging, part)
		if _, err := os.Stat(staged); errors.Is(err, os.ErrNotExist) {
			continue // already moved
		}
		live := filepath.Join(home, part)
		retired := live + ".pre-statesync"
		if _, err := os.Stat(live); err == nil {
			_ = os.RemoveAll(retired)
			if err := os.Rename(live, retired); err != nil {
				return err
			}
		}
		if err := os.Rename(staged, live); err != nil {
			return err
		}
	}
	if err := syncDir(home); err != nil {
		return err
	}
	if err := os.Remove(marker); err != nil {
		return err
	}
	_ = os.RemoveAll(staging)
	_ = os.RemoveAll(filepath.Join(home, "state.pre-statesync"))
	_ = os.RemoveAll(filepath.Join(home, "blocks.pre-statesync"))
	return syncDir(home)
}

func (p headersPage) seatMap() (map[Hash][]ActiveSeat, error) {
	out := make(map[Hash][]ActiveSeat, len(p.Seats))
	for key, seats := range p.Seats {
		hash, err := ParseHash(key)
		if err != nil {
			return nil, err
		}
		out[hash] = seats
	}
	return out, nil
}

func setFromPage(page headersPage, header Header) (*SeatSet, error) {
	seats, err := page.seatMap()
	if err != nil {
		return nil, err
	}
	set, err := NewSeatSet(seats[header.Seats])
	if err != nil {
		return nil, err
	}
	if set.Hash() != header.Seats {
		return nil, errors.New("the voting set sent does not hash to the header")
	}
	return set, nil
}

func fetchHeaders(ctx context.Context, client *http.Client, peer string, from, to uint64) (headersPage, error) {
	page, err := fetchJSON[headersPage](ctx, client, fmt.Sprintf("%s/headers?from=%d&to=%d", peer, from, to))
	if err != nil {
		return headersPage{}, err
	}
	if uint64(len(page.Headers)) != to-from+1 {
		return headersPage{}, fmt.Errorf("asked for headers %d-%d and got %d", from, to, len(page.Headers))
	}
	for index, header := range page.Headers {
		if header.Height != from+uint64(index) {
			return headersPage{}, errors.New("headers came out of order")
		}
	}
	return page, nil
}

// fetchHeaderRange reads [from, to] in pages.
func fetchHeaderRange(ctx context.Context, client *http.Client, peer string, from, to uint64) (headersPage, error) {
	out := headersPage{Seats: map[string][]ActiveSeat{}}
	for start := from; start <= to; start += 2000 {
		end := minUint64(start+1999, to)
		page, err := fetchHeaders(ctx, client, peer, start, end)
		if err != nil {
			return headersPage{}, err
		}
		out.Headers = append(out.Headers, page.Headers...)
		for key, seats := range page.Seats {
			out.Seats[key] = seats
		}
	}
	return out, nil
}

func fetchJSON[T any](ctx context.Context, client *http.Client, url string) (T, error) {
	var out T
	raw, err := fetchBytes(ctx, client, url, 64<<20)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("decoding %s: %w", url, err)
	}
	return out, nil
}

func fetchBytes(ctx context.Context, client *http.Client, url string, limit int64) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 512))
		return nil, fmt.Errorf("%s returned HTTP %d: %s", url, response.StatusCode, strings.TrimSpace(string(body)))
	}
	if limit <= 0 {
		limit = 64 << 20
	}
	return io.ReadAll(io.LimitReader(response.Body, limit+1))
}

// countingWriter counts what passes through it.
type countingWriter struct{ n int64 }

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}
