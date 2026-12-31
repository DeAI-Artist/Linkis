package chain

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/P-HOW/linkis/chain/l2"
)

// Status is what a node reports about itself.
type Status struct {
	ChainID     string `json:"chain_id"`
	GenesisHash Hash   `json:"genesis_hash"`
	Height      uint64 `json:"height"`
	BlockHash   Hash   `json:"block_hash"`
	StateRoot   Hash   `json:"state_root"`
	Seat        SeatID `json:"seat"`
	Voting      bool   `json:"voting"`
	Seats       int    `json:"seats"`
	Power       uint64 `json:"power"`
	Quorum      uint64 `json:"quorum"`
	Round       uint32 `json:"round"`
	Step        string `json:"step"`
	AnchorBlock uint64 `json:"anchor_block"`
	AnchorHash  string `json:"anchor_hash"`
	Mempool     int    `json:"mempool"`
	Peers       int    `json:"peers"`
	// BlockBase is the lowest height from which this node serves every
	// block; HeaderBase the same for headers. Below them it has pruned.
	BlockBase  uint64 `json:"block_base"`
	HeaderBase uint64 `json:"header_base"`
	// Idle reports a node waiting for work before starting the next height.
	Idle bool `json:"idle"`
	// Archive reports a node that keeps every block that changed something,
	// and every header, for good.
	Archive bool `json:"archive"`
	// RevivedAt is when this seat's chain was brought back from a copy, in Unix
	// milliseconds. Heights begin at a high round since.
	RevivedAt int64 `json:"revived_at,omitempty"`
	// Superseded reports a seat that does not vote because the asset layer
	// holds a seat set this chain has not published.
	Superseded bool `json:"superseded,omitempty"`
}

func (n *Node) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /gossip/proposal", n.handleProposal)
	mux.HandleFunc("POST /gossip/vote", n.handleVote)
	mux.HandleFunc("POST /tx", n.handleSubmitTx)
	mux.HandleFunc("POST /txs", n.handleRelayedTxs)
	mux.HandleFunc("POST /gossip/wake", n.handleWake)
	mux.HandleFunc("GET /status", n.handleStatus)
	mux.HandleFunc("GET /block", n.handleBlock)
	mux.HandleFunc("GET /seats", n.handleSeats)
	mux.HandleFunc("GET /slashings", n.handleSlashings)
	mux.HandleFunc("GET /state", n.handleState)
	mux.HandleFunc("GET /result", n.handleResult)
	mux.HandleFunc("GET /genesis", n.handleGenesis)
	mux.HandleFunc("GET /headers", n.handleHeaders)
	mux.HandleFunc("GET /snapshots", n.handleSnapshots)
	mux.HandleFunc("GET /snapshot", n.handleSnapshot)
	mux.HandleFunc("GET /kept", n.handleKept)
	n.marketRoutes(mux)
	return openToPages(mux)
}

// pageRoutes are what a web page may call from any site: what clients read,
// and POST /tx, which only takes what a wallet has signed. What nodes say to
// each other is not among them.
var pageRoutes = map[string]bool{
	"/tx": true, "/status": true, "/block": true, "/seats": true, "/slashings": true, "/state": true,
	"/result": true, "/genesis": true, "/market": true, "/client": true, "/providers": true, "/job": true, "/jobs": true,
	"/rewards": true, "/epochs": true, "/claims": true,
	"/challenges": true, "/challenge/keys": true, "/challenge/sealed": true, "/challenge/answer": true,
}

// openToPages lets a browser hand those answers to a page served from
// somewhere else, and answers what it asks before a POST.
func openToPages(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if pageRoutes[r.URL.Path] {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			if r.Method == http.MethodOptions {
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST")
				w.Header().Set("Access-Control-Allow-Headers", "content-type")
				w.Header().Set("Access-Control-Max-Age", "86400")
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// writeJSON encodes a response, buffering first so that a value which cannot
// be encoded produces an error rather than a successful empty reply. Writing
// the status line before encoding would make an encoding failure look to the
// caller exactly like a record that happens to be blank.
func writeJSON(w http.ResponseWriter, code int, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"this node could not encode its answer"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(append(raw, '\n'))
}

func writeError(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func decodeBody(r *http.Request, into any) error {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, into)
}

func (n *Node) handleProposal(w http.ResponseWriter, r *http.Request) {
	var proposal Proposal
	if err := decodeBody(r, &proposal); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	handle := func() {
		n.noteProposal(&proposal, false)
		actions, err := n.engine.ReceiveProposal(&proposal)
		if err != nil {
			n.log.Debug("rejected a proposal", "error", err.Error())
			return
		}
		n.perform(actions)
	}
	n.submitAs("proposal", func() {
		if proposal.Block != nil && proposal.Block.Header.Height == n.engine.Height()+1 {
			n.hold(handle)
			return
		}
		handle()
	})
	w.WriteHeader(http.StatusAccepted)
}

func (n *Node) handleVote(w http.ResponseWriter, r *http.Request) {
	var vote Vote
	if err := decodeBody(r, &vote); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	handle := func() {
		actions, err := n.engine.ReceiveVote(vote)
		if err != nil {
			n.log.Debug("rejected a vote", "error", err.Error())
			return
		}
		n.perform(actions)
	}
	n.submitAs("vote", func() {
		if vote.Height == n.engine.Height()+1 {
			n.hold(handle)
			return
		}
		handle()
	})
	w.WriteHeader(http.StatusAccepted)
}

// handleSubmitTx takes a transaction into the mempool and gossips it onward.
func (n *Node) handleSubmitTx(w http.ResponseWriter, r *http.Request) {
	var tx Tx
	if err := decodeBody(r, &tx); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	known := false
	if digest, err := tx.TxHash(); err == nil {
		known = n.mempool.Has(digest)
	}
	if err := n.admit(tx); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	digest, err := n.mempool.Add(tx)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	// Only forward a transaction the first time it is seen, or a pool of four
	// nodes would bounce it between them for as long as it sat there.
	if !known && r.Header.Get("X-Linkis-Relayed") == "" {
		from := ""
		if caller, err := CallerIP(r, n.config.Proxies); err == nil {
			from = caller.String()
		}
		n.usage.note(tx, digest, from)
		go n.relayTx(tx)
	}
	// A held height has something to decide now.
	n.wakeSoon()
	writeJSON(w, http.StatusAccepted, map[string]any{"hash": digest, "mempool": n.mempool.Len()})
}

func (n *Node) handleStatus(w http.ResponseWriter, r *http.Request) {
	n.mu.RLock()
	parent := n.parent
	n.mu.RUnlock()

	genesisHash, _ := n.config.Genesis.Hash()
	status := Status{
		ChainID: n.config.Genesis.Params.ChainID, GenesisHash: genesisHash,
		Height: parent.Height, StateRoot: parent.StateRoot,
		Seat: n.config.Seat, Mempool: n.mempool.Len(), Peers: len(n.gossipTargets()),
		BlockBase: n.blocks.Base(), HeaderBase: n.blocks.HeaderBase(), Archive: n.blocks.Archive(),
		RevivedAt: n.revivedAt, Superseded: n.superseded.Load(),
	}
	if parent.Height > 0 {
		status.BlockHash = parent.BlockHash()
	}
	if head, err := n.state.Anchor(); err == nil {
		status.AnchorBlock, status.AnchorHash = head.Height, head.Hash
	} else {
		status.AnchorBlock, status.AnchorHash = n.config.Genesis.Anchor.Height, n.config.Genesis.Anchor.Hash
	}
	// The engine is single-threaded, so its live view is read on its own
	// thread rather than from under it.
	done := make(chan struct{})
	n.submit(func() {
		status.Round, status.Step = n.engine.Round(), n.engine.Step().String()
		status.Voting = n.engine.Voting()
		status.Idle = n.engine.Idle()
		if set := n.engine.SeatSet(); set != nil {
			status.Seats, status.Power, status.Quorum = set.Len(), set.Total(), set.Quorum()
		}
		close(done)
	})
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
	writeJSON(w, http.StatusOK, status)
}

func (n *Node) handleBlock(w http.ResponseWriter, r *http.Request) {
	raw := r.URL.Query().Get("height")
	height, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || height == 0 {
		writeError(w, http.StatusBadRequest, fmt.Errorf("height must be a positive integer"))
		return
	}
	record, err := n.blocks.Load(height)
	if errors.Is(err, ErrPruned) {
		writeError(w, http.StatusGone, err)
		return
	}
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, record)
}

// handleHeaders serves up to 2000 consecutive headers with the voting sets
// they name: what a node starting from a snapshot needs to judge evidence.
func (n *Node) handleHeaders(w http.ResponseWriter, r *http.Request) {
	from, errFrom := strconv.ParseUint(r.URL.Query().Get("from"), 10, 64)
	to, errTo := strconv.ParseUint(r.URL.Query().Get("to"), 10, 64)
	if errFrom != nil || errTo != nil || from == 0 || to < from || to-from >= 2000 {
		writeError(w, http.StatusBadRequest, fmt.Errorf("from and to must name at most 2000 heights, from one up"))
		return
	}
	headers, seats, err := n.blocks.Headers(from, to)
	if errors.Is(err, ErrPruned) {
		writeError(w, http.StatusGone, err)
		return
	}
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	page := headersPage{Headers: headers, Seats: make(map[string][]ActiveSeat, len(seats))}
	for hash, list := range seats {
		page.Seats[hash.String()] = list
	}
	writeJSON(w, http.StatusOK, page)
}

func (n *Node) handleSnapshots(w http.ResponseWriter, r *http.Request) {
	// A node that has stopped exporting offers none: what it still holds only
	// ages, and a node started from it would replay more than it need.
	if n.config.NoSnapshots {
		writeJSON(w, http.StatusOK, []SnapshotInfo{})
		return
	}
	snapshots, err := listSnapshots(n.config.Home)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if snapshots == nil {
		snapshots = []SnapshotInfo{}
	}
	writeJSON(w, http.StatusOK, snapshots)
}

func (n *Node) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	height, err := strconv.ParseUint(r.URL.Query().Get("height"), 10, 64)
	if err != nil || height == 0 {
		writeError(w, http.StatusBadRequest, fmt.Errorf("height must be a positive integer"))
		return
	}
	if n.config.NoSnapshots {
		writeError(w, http.StatusNotFound, fmt.Errorf("this node serves no snapshots"))
		return
	}
	handle, err := os.Open(snapshotPath(n.config.Home, height))
	if err != nil {
		writeError(w, http.StatusNotFound, fmt.Errorf("no snapshot at height %d", height))
		return
	}
	defer handle.Close()
	w.Header().Set("Content-Type", "application/gzip")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, handle)
}

func (n *Node) handleSeats(w http.ResponseWriter, r *http.Request) {
	set, err := n.state.SeatSet()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"hash": set.Hash(), "total_power": set.Total(), "quorum": set.Quorum(),
		"seats": set.Seats(),
	})
}

// handleSlashings lists every tombstoned seat, from committed state.
func (n *Node) handleSlashings(w http.ResponseWriter, r *http.Request) {
	entries, err := n.store.Entries([]byte(tombstonePrefix), 0)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	slashings := make([]Slashing, 0, len(entries))
	for _, entry := range entries {
		var record Slashing
		if err := json.Unmarshal(entry.Value, &record); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		slashings = append(slashings, record)
	}
	writeJSON(w, http.StatusOK, map[string]any{"slashings": slashings})
}

// handleState serves a record with its Merkle proof, so a client can check an
// answer against a block header rather than trusting the node that gave it.
func (n *Node) handleState(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("key")
	if key == "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("key is required"))
		return
	}
	version := n.store.LatestVersion()
	value, err := n.store.Get([]byte(key), version)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	root, err := n.store.Root(version)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	payload := map[string]any{
		"key": key, "height": version, "root": "0x" + fmt.Sprintf("%x", root),
		"found": len(value) > 0,
	}
	if len(value) > 0 {
		// Records are JSON. A few entries are not, such as an expiry entry's
		// fingerprint of its record; those travel as hex.
		if json.Valid(value) {
			payload["value"] = json.RawMessage(value)
		} else {
			payload["value_hex"] = "0x" + hex.EncodeToString(value)
		}
		// The proof is an ICS23 structure in protobuf form, so it travels as
		// base64 rather than pretending to be JSON.
		if proof, err := n.store.Proof([]byte(key), version); err == nil {
			payload["proof"] = base64.StdEncoding.EncodeToString(proof)
			payload["proof_format"] = "ics23-protobuf-base64"
		}
	}
	writeJSON(w, http.StatusOK, payload)
}

func (n *Node) handleResult(w http.ResponseWriter, r *http.Request) {
	digest, err := ParseHash(r.URL.Query().Get("hash"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	result, found, err := n.state.Result(digest)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]any{"hash": digest, "pending": n.mempool.Has(digest)})
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (n *Node) handleGenesis(w http.ResponseWriter, r *http.Request) {
	hash, _ := n.config.Genesis.Hash()
	writeJSON(w, http.StatusOK, map[string]any{"hash": hash, "genesis": n.config.Genesis})
}

// syncOnce pulls blocks from whichever peer is ahead.
//
// A node that fell behind, or that is joining late, catches up by fetching
// decided blocks and checking each one for itself. It never takes a peer's
// word: Adopt re-executes the block and insists on the same state root.
func (n *Node) syncOnce() {
	n.mu.Lock()
	if n.syncing {
		n.mu.Unlock()
		return
	}
	n.syncing = true
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		n.syncing = false
		n.mu.Unlock()
	}()

	if time.Now().Before(n.syncResume) {
		return
	}
	genesisHash, err := n.config.Genesis.Hash()
	if err != nil {
		return
	}
	ahead, servable := false, false
	defer func() {
		if ahead && !servable {
			n.stranded.Add(1)
			n.log.Warn("every peer ahead has pruned the next block this node needs", "height", n.Height()+1)
		} else {
			n.stranded.Store(0)
		}
	}()
	for _, peer := range n.gossipTargets() {
		status, err := n.peerStatus(peer)
		if err != nil {
			continue
		}
		if status.ChainID != n.config.Genesis.Params.ChainID {
			n.log.Warn("peer is on another chain", "peer", peer, "chain", status.ChainID)
			continue
		}
		if status.GenesisHash != genesisHash {
			// Same name, different genesis. Saying so is far more useful than
			// silently failing to agree with it forever.
			n.log.Warn("peer has a different genesis", "peer", peer,
				"theirs", status.GenesisHash.Short(), "ours", genesisHash.Short())
			continue
		}
		if status.Height > n.Height() {
			ahead = true
			if status.BlockBase <= n.Height()+1 {
				servable = true
			}
		}
		for status.Height > n.Height() {
			next := n.Height() + 1
			record, err := n.peerBlock(peer, next)
			if err != nil {
				break
			}
			took, err := n.adopt(record, next)
			if err != nil && l2.Unanswered(err) {
				// This node's own asset-layer endpoint did not answer (a rate
				// limit, an outage): the block is not at fault, and checking it
				// again through every peer at once only spends more of the
				// endpoint's allowance. Wait, longer each time it repeats.
				n.syncPause = min(max(2*n.syncPause, 4*time.Second), 60*time.Second)
				n.syncResume = time.Now().Add(n.syncPause)
				n.log.Warn("pausing catch-up: the asset layer did not answer", "height", next,
					"pause", n.syncPause.String(), "error", err.Error())
				return
			}
			if !took {
				break
			}
			n.syncPause = 0
		}
	}
}

// adopt hands a fetched block to the engine and reports whether it took, and
// if the engine refused it, why.
func (n *Node) adopt(record BlockRecord, height uint64) (bool, error) {
	type result struct {
		took bool
		err  error
	}
	outcome := make(chan result, 1)
	n.submit(func() {
		// The engine keeps a decided height as its own until the pause
		// between blocks ends, so a block it has just committed can still
		// look wanted. The committed head is the one to ask.
		if n.engine.Height() != height || n.Height() >= height {
			outcome <- result{}
			return
		}
		actions, err := n.engine.Adopt(record)
		if err != nil {
			n.log.Warn("rejected a fetched block", "height", height, "error", err.Error())
			outcome <- result{err: err}
			return
		}
		n.perform(actions)
		outcome <- result{took: true}
	})
	select {
	case got := <-outcome:
		return got.took, got.err
	case <-time.After(30 * time.Second):
		return false, nil
	}
}

func (n *Node) peerStatus(peer string) (Status, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(peer, "/")+"/status", nil)
	if err != nil {
		return Status{}, err
	}
	response, err := n.client.Do(request)
	if err != nil {
		return Status{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return Status{}, fmt.Errorf("peer %s returned HTTP %d", peer, response.StatusCode)
	}
	var status Status
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&status); err != nil {
		return Status{}, err
	}
	return status, nil
}

func (n *Node) peerBlock(peer string, height uint64) (BlockRecord, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	url := fmt.Sprintf("%s/block?height=%d", strings.TrimRight(peer, "/"), height)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return BlockRecord{}, err
	}
	response, err := n.client.Do(request)
	if err != nil {
		return BlockRecord{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return BlockRecord{}, fmt.Errorf("peer %s has no block %d", peer, height)
	}
	var record BlockRecord
	if err := json.NewDecoder(io.LimitReader(response.Body, 64<<20)).Decode(&record); err != nil {
		return BlockRecord{}, err
	}
	return record, nil
}
