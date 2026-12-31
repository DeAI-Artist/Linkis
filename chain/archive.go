package chain

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// keptPage bounds one /kept answer, and one step of a backfill.
const keptPage = 10_000

// keptHeights is what /kept answers: the heights in a range whose blocks a
// node holds in full and an archive keeps for good.
type keptHeights struct {
	Heights []uint64 `json:"heights"`
}

func (n *Node) handleKept(w http.ResponseWriter, r *http.Request) {
	from, errFrom := strconv.ParseUint(r.URL.Query().Get("from"), 10, 64)
	to, errTo := strconv.ParseUint(r.URL.Query().Get("to"), 10, 64)
	if errFrom != nil || errTo != nil || from == 0 || to < from || to-from >= keptPage {
		writeError(w, http.StatusBadRequest, fmt.Errorf("from and to must name at most %d heights, from one up", keptPage))
		return
	}
	heights, err := n.blocks.Archival(from, to)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, keptHeights{Heights: heights})
}

// backfillArchive fills in the history an archive node does not hold: every
// header down to the first block, each checked against the one above it, and
// the body of every block below its own that changed something, each checked
// against its header and its quorum. A node that became an archive late, or
// started from a snapshot, ends up holding what an archive that ran from the
// first block holds, so the loss of any one archive loses nothing.
//
// It trusts nothing a peer says that it cannot check. A peer can only leave
// a block out; a block whose header names transactions is one this node knows
// to ask for whatever peers say, and the union of every archive peer's list is
// taken for the rest.
func (n *Node) backfillArchive(ctx context.Context) error {
	client := &http.Client{Timeout: 60 * time.Second}
	peers := n.archivePeers(ctx)
	if len(peers) == 0 {
		return errors.New("no archive peer to fill history in from")
	}
	for n.blocks.HeaderBase() > 1 {
		top := n.blocks.HeaderBase() - 1
		from := uint64(1)
		if top > 2000 {
			from = top - 1999
		}
		var lastErr error
		added := false
		for _, peer := range peers {
			page, err := fetchHeaders(ctx, client, peer, from, top)
			if err != nil {
				lastErr = err
				continue
			}
			descending := make([]Header, len(page.Headers))
			for index, header := range page.Headers {
				descending[len(page.Headers)-1-index] = header
			}
			seats, err := page.seatMap()
			if err == nil {
				err = n.blocks.AddHistory(descending, seats)
			}
			if err != nil {
				lastErr = fmt.Errorf("headers %d-%d from %s: %w", from, top, peer, err)
				continue
			}
			added = true
			break
		}
		if !added {
			return lastErr
		}
	}

	empty, err := TxRoot(nil)
	if err != nil {
		return err
	}
	chainID := n.config.Genesis.Params.ChainID
	base := n.blocks.Base()
	for from := uint64(1); from < base; from += keptPage {
		to := minUint64(base-1, from+keptPage-1)
		held, err := n.blocks.Kept(from, to)
		if err != nil {
			return err
		}
		have := make(map[uint64]bool, len(held))
		for _, height := range held {
			have[height] = true
		}
		offered := map[uint64][]string{}
		for _, peer := range peers {
			list, err := fetchJSON[keptHeights](ctx, client, fmt.Sprintf("%s/kept?from=%d&to=%d", peer, from, to))
			if err != nil {
				continue
			}
			for _, height := range list.Heights {
				if height >= from && height <= to && !have[height] {
					offered[height] = append(offered[height], peer)
				}
			}
		}
		for height := from; height <= to; height++ {
			if have[height] {
				continue
			}
			header, err := n.blocks.Header(height)
			if err != nil {
				return err
			}
			if header.TxRoot != empty && len(offered[height]) == 0 {
				return fmt.Errorf("block %d carries transactions and no archive peer offers it", height)
			}
		}
		heights := make([]uint64, 0, len(offered))
		for height := range offered {
			heights = append(heights, height)
		}
		sort.Slice(heights, func(i, j int) bool { return heights[i] < heights[j] })
		for _, height := range heights {
			var lastErr error
			stored := false
			for _, peer := range offered[height] {
				record, err := fetchJSON[BlockRecord](ctx, client, fmt.Sprintf("%s/block?height=%d", peer, height))
				if err == nil {
					_, err = n.blocks.AddBody(chainID, record)
				}
				if err != nil {
					lastErr = fmt.Errorf("block %d from %s: %w", height, peer, err)
					continue
				}
				stored = true
				break
			}
			if !stored {
				return lastErr
			}
		}
	}
	return n.blocks.MarkBackfilled()
}

// archivePeers lists the peers on this chain that say they are archives.
func (n *Node) archivePeers(ctx context.Context) []string {
	genesisHash, err := n.config.Genesis.Hash()
	if err != nil {
		return nil
	}
	probe := &http.Client{Timeout: 5 * time.Second}
	var peers []string
	for _, address := range n.config.Peers {
		address = strings.TrimRight(address, "/")
		status, err := fetchJSON[Status](ctx, probe, address+"/status")
		if err != nil || !status.Archive || status.ChainID != n.config.Genesis.Params.ChainID || status.GenesisHash != genesisHash {
			continue
		}
		peers = append(peers, address)
	}
	return peers
}

// fillHistory runs a backfill when this archive's history is incomplete, one
// at a time and apart from maintenance.
func (n *Node) fillHistory() {
	if !n.blocks.Archive() || n.blocks.Backfilled() || !n.backfilling.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer n.backfilling.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		started := time.Now()
		if err := n.backfillArchive(ctx); err != nil {
			n.log.Warn("filling in archive history", "error", err.Error())
			return
		}
		n.log.Info("archive history complete", "headers_from", n.blocks.HeaderBase(),
			"took", time.Since(started).Round(time.Second).String())
	}()
}
