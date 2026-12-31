package chain

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Relaying transactions between pools.
//
// A transaction reaches one node and has to reach whichever seat proposes
// next. It used to be forwarded on its own goroutine, one request per peer,
// sent once and forgotten. Under the stress run's 150 transactions a second
// that was hundreds of small requests a second per node, and a forward that
// failed was never sent again: the peer then held that signer's later
// transactions behind a gap it would never fill, and could include none of
// them when its turn to propose came -- blocks of 0 to 10 transactions were
// committed while the other pools held thousands.
//
// Now each node gathers what it has to forward for a few milliseconds and
// sends each peer one batch, retrying a batch the peer did not take in. A
// peer turning a transaction away on its merits -- a full pool, a spent nonce
// -- is an answer, not a failure, and is not retried.

const (
	relayBatch   = 256
	relayLinger  = 20 * time.Millisecond
	relayBacklog = 16384
	relayTries   = 4
	// relayBatchLimit bounds a batch a peer will take in one request.
	relayBatchLimit = 1024
)

type relayer struct {
	in      chan Tx
	mu      sync.Mutex
	dropped uint64
	// legacy marks peers without /txs, during an upgrade from a version
	// that forwarded one transaction per request.
	legacy map[string]bool
}

func newRelayer() *relayer {
	return &relayer{in: make(chan Tx, relayBacklog), legacy: make(map[string]bool)}
}

// relayTx queues a transaction to be forwarded to every peer.
func (n *Node) relayTx(tx Tx) {
	select {
	case n.relay.in <- tx:
	default:
		n.relay.mu.Lock()
		n.relay.dropped++
		dropped := n.relay.dropped
		n.relay.mu.Unlock()
		if dropped%1000 == 1 {
			n.log.Warn("relay backlog is full; a transaction was kept here only", "dropped", dropped)
		}
	}
}

// runRelay forwards queued transactions in batches until ctx ends.
func (n *Node) runRelay(ctx context.Context) {
	for {
		var batch []Tx
		select {
		case <-ctx.Done():
			return
		case tx := <-n.relay.in:
			batch = append(batch, tx)
		}
		linger := time.NewTimer(relayLinger)
	gather:
		for len(batch) < relayBatch {
			select {
			case tx := <-n.relay.in:
				batch = append(batch, tx)
			case <-linger.C:
				break gather
			case <-ctx.Done():
				linger.Stop()
				return
			}
		}
		linger.Stop()
		raw, err := json.Marshal(batch)
		if err != nil {
			continue
		}
		var wait sync.WaitGroup
		for _, peer := range n.gossipTargets() {
			wait.Add(1)
			go func(peer string) {
				defer wait.Done()
				n.relayTo(ctx, peer, batch, raw)
			}(strings.TrimRight(peer, "/"))
		}
		wait.Wait()
	}
}

// relayTo sends one batch to one peer, retrying while the peer does not
// answer at all.
func (n *Node) relayTo(ctx context.Context, peer string, batch []Tx, raw []byte) {
	n.relay.mu.Lock()
	legacy := n.relay.legacy[peer]
	n.relay.mu.Unlock()
	if legacy {
		n.relayEach(ctx, peer, batch)
		return
	}
	backoff := 100 * time.Millisecond
	for try := 0; try < relayTries; try++ {
		status, err := n.postRelay(ctx, peer+"/txs", raw)
		switch {
		case err == nil && status < 300:
			return
		case err == nil && (status == http.StatusNotFound || status == http.StatusMethodNotAllowed):
			n.relay.mu.Lock()
			n.relay.legacy[peer] = true
			n.relay.mu.Unlock()
			n.relayEach(ctx, peer, batch)
			return
		case err == nil && status < 500 && status != http.StatusTooManyRequests:
			return // the peer read the batch and answered; nothing to retry
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff *= 2
	}
}

// relayEach is the old one-per-request forward, for a peer not yet upgraded.
func (n *Node) relayEach(ctx context.Context, peer string, batch []Tx) {
	for _, tx := range batch {
		raw, err := json.Marshal(tx)
		if err != nil {
			continue
		}
		_, _ = n.postRelay(ctx, peer+"/tx", raw)
	}
}

func (n *Node) postRelay(ctx context.Context, url string, raw []byte) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return 0, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Linkis-Relayed", "1")
	response, err := n.client.Do(request)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	return response.StatusCode, nil
}

// handleRelayedTxs takes in a batch another node forwarded. Each transaction
// is admitted exactly as one sent here directly would be; none is forwarded
// again, since the node that took it in has sent it to every peer itself.
func (n *Node) handleRelayedTxs(w http.ResponseWriter, r *http.Request) {
	var batch []Tx
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<20)).Decode(&batch); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if len(batch) > relayBatchLimit {
		writeError(w, http.StatusBadRequest, fmt.Errorf("a batch holds at most %d transactions, not %d", relayBatchLimit, len(batch)))
		return
	}
	accepted, refused := 0, 0
	for _, tx := range batch {
		if err := n.admit(tx); err != nil {
			refused++
			continue
		}
		if _, err := n.mempool.Add(tx); err != nil {
			refused++
			continue
		}
		accepted++
	}
	if accepted > 0 {
		n.wakeSoon()
	}
	writeJSON(w, http.StatusOK, map[string]any{"accepted": accepted, "refused": refused})
}
