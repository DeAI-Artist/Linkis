package chain

import (
	"crypto/ed25519"
	"fmt"
	"net/http"

	"github.com/P-HOW/linkis/internal/canonicaljson"
)

// Waking the set together.
//
// A quiet chain holds each new height until there is something to decide.
// Each seat decides that for itself, from its own pool, and the height's
// first proposer is no exception. Under load the pools differ for a moment --
// a transaction reaches one seat before the others -- and the stress run on
// linkis-2 caught the cost: the other seats started the height and waited for
// a proposal, while the proposer, whose pool held nothing it could use yet,
// kept holding. Nothing it received told it otherwise: the others had no vote
// to send until their propose timeout ran out, so the round was lost, and a
// round lost raises the next timeout. Heights of 6 to 20 seconds followed
// while every pool held thousands of transactions.
//
// So a seat that starts a held height says so. A wake names the chain, the
// height and the seat, signed with the seat's consensus key; any seat holding
// that height starts it on receipt. Waking is always safe -- it is what an
// engine that never holds does the moment a height begins -- so a wake
// carries no authority beyond its signature, which only keeps keys with no
// seat from forcing a quiet chain to make blocks.

// Wake says a seat has started a height.
type Wake struct {
	ChainID   string `json:"chain_id"`
	Height    uint64 `json:"height"`
	Seat      SeatID `json:"seat"`
	Signature Sig    `json:"signature"`
}

// wakeSignForm is what a seat signs. Its fields differ from a vote's and a
// proposal's, so no wake can be read as either.
type wakeSignForm struct {
	ChainID string `json:"chain_id"`
	Height  uint64 `json:"height"`
	Kind    string `json:"kind"`
	Seat    SeatID `json:"seat"`
}

// SignBytes is the exact message a wake's signature covers.
func (w Wake) SignBytes() ([]byte, error) {
	return canonicaljson.Marshal(wakeSignForm{ChainID: w.ChainID, Height: w.Height, Kind: "linkis/wake/v1", Seat: w.Seat})
}

// NewWake signs a wake for a height.
func NewWake(chainID string, height uint64, seat SeatID, key ed25519.PrivateKey) (Wake, error) {
	wake := Wake{ChainID: chainID, Height: height, Seat: seat}
	message, err := wake.SignBytes()
	if err != nil {
		return Wake{}, err
	}
	wake.Signature = ed25519.Sign(key, message)
	return wake, nil
}

// Verify checks a wake against the set deciding its height.
func (w Wake) Verify(chainID string, set *SeatSet) error {
	if w.ChainID != chainID {
		return fmt.Errorf("wake belongs to chain %q, not %q", w.ChainID, chainID)
	}
	if set == nil {
		return fmt.Errorf("no voting set to check a wake against")
	}
	seat, ok := set.Seat(w.Seat)
	if !ok {
		return fmt.Errorf("seat %s does not hold voting power at this height", w.Seat.Short())
	}
	key, err := seat.VerifyKey()
	if err != nil {
		return err
	}
	message, err := w.SignBytes()
	if err != nil {
		return err
	}
	if !ed25519.Verify(key, message, w.Signature) {
		return fmt.Errorf("wake from seat %s does not verify", w.Seat.Short())
	}
	return nil
}

// announceWake tells the other seats this one has started the height. Only a
// seat with a key in the set announces; a follower has nothing to start.
func (n *Node) announceWake(height uint64) {
	if n.config.Key == nil || !n.engine.Voting() {
		return
	}
	wake, err := NewWake(n.config.Genesis.Params.ChainID, height, n.config.Seat, n.config.Key)
	if err != nil {
		n.log.Warn("signing a wake", "height", height, "error", err.Error())
		return
	}
	go n.gossip("wake", wake)
}

// handleWake starts the held height a seat says it has started.
func (n *Node) handleWake(w http.ResponseWriter, r *http.Request) {
	var wake Wake
	if err := decodeBody(r, &wake); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	n.submitAs("wake", func() { n.receiveWake(wake) })
	w.WriteHeader(http.StatusAccepted)
}

// receiveWake runs on the engine's thread.
func (n *Node) receiveWake(wake Wake) {
	if wake.Height != n.engine.Height() || !n.engine.Idle() {
		return
	}
	if err := wake.Verify(n.config.Genesis.Params.ChainID, n.engine.SeatSet()); err != nil {
		n.log.Debug("refused a wake", "error", err.Error())
		return
	}
	actions, err := n.engine.Wake()
	if err != nil {
		n.log.Error("waking a held height", "height", wake.Height, "error", err.Error())
		return
	}
	n.markStarted()
	n.log.Info("started a held height", "height", wake.Height, "why", "seat "+wake.Seat.Short()+" started it")
	n.perform(actions)
}
