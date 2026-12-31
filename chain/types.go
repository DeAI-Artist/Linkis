package chain

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/P-HOW/linkis/chain/l2"
	"github.com/P-HOW/linkis/internal/canonicaljson"
	"github.com/P-HOW/linkis/internal/merkle"
)

// Sig is a signature, carried as hex so a block on disk stays legible.
type Sig []byte

func (s Sig) String() string { return "0x" + hex.EncodeToString(s) }

func (s Sig) MarshalJSON() ([]byte, error) { return json.Marshal(s.String()) }

func (s *Sig) UnmarshalJSON(raw []byte) error {
	var encoded string
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return err
	}
	trimmed := strings.TrimPrefix(strings.TrimPrefix(encoded, "0X"), "0x")
	decoded, err := hex.DecodeString(strings.ToLower(trimmed))
	if err != nil {
		return fmt.Errorf("signature is not hex: %w", err)
	}
	*s = decoded
	return nil
}

// Anchor is this chain's agreement about the asset layer.
//
// It states: as of this block, the EVM chain's block Height has hash Hash, and
// Events are exactly the StakeVault stake events in the range left open by the
// parent block up to and including Height.
//
// Both halves matter. The hash pins which fork of the EVM chain is being
// described, so a node that read a reorged branch disagrees instead of
// silently importing the wrong balances. The event list is exhaustive over the
// range, so there is no way to anchor a convenient subset and leave an
// inconvenient unstake out.
type Anchor struct {
	Contract string     `json:"contract"`
	Height   uint64     `json:"height"`
	Hash     string     `json:"hash"`
	Events   []l2.Event `json:"events"`
	// StakeTotal is every observable unit of stake the contract holds at
	// Height, and StakeTotalKnown says whether the contract could state it.
	//
	// It is not the voting set's total. Stake can sit in an account that holds
	// no seat, and when it does the paying contract's two-thirds bar is higher
	// than this chain's own, because the contract can only divide by all the
	// stake it holds. Carrying the figure in the anchor -- where every seat
	// checks it against its own endpoint, like every other anchored fact --
	// lets the chain decline to attest a payment the contract would refuse,
	// instead of discovering it from a reverted transaction. A contract too
	// old to answer leaves this unknown, and an unknown denominator makes
	// nothing claimable.
	StakeTotal      uint64 `json:"stake_total"`
	StakeTotalKnown bool   `json:"stake_total_known"`
	// Positions are direct reads of the contract at Height, for seats whose
	// stake this chain has never seen.
	//
	// Events alone are not enough. A seat can claim its place with stake that
	// was deposited long before this chain existed, and no anchor will ever
	// carry that deposit because anchors only carry what is new. Without a way
	// to read a balance outright, such a seat would sit in the set holding no
	// power for ever, and the chain would be unable to admit anyone whose
	// stake predates it. Which addresses are read is fixed by state, and every
	// seat confirms each figure against its own endpoint, so this is a second
	// way of learning the same facts, not a way around the quorum.
	Positions []StakePosition `json:"positions"`
	// Providers are the provider registry's changes since the last anchor that
	// carried any, read at Height. Nil when there are none, and always before
	// the market opens, so older anchors encode, and hash, as they did.
	Providers *ProviderChanges `json:"providers,omitempty"`
}

// StakePosition is the contract's own account of one address at one block.
type StakePosition struct {
	Account   string `json:"account"`
	Staked    string `json:"staked"`
	Units     uint64 `json:"units"`
	Available uint64 `json:"available"`
	Reserved  uint64 `json:"reserved"`
	UnlockAt  uint64 `json:"unlock_at"`
	// Frozen is the vault's frozen(account). Omitted when false, so an anchor
	// written before freezing existed encodes, and hashes, as it did.
	Frozen bool `json:"frozen,omitempty"`
}

// Normalized collapses an empty event list to nil.
//
// An empty slice and a nil slice are the same anchor but not the same JSON,
// and the anchor is hashed into the header. Without one canonical form, a
// proposer that built an empty list and a verifier that read nil would
// disagree about a block they both consider correct.
func (a Anchor) Normalized() Anchor {
	if len(a.Events) == 0 {
		a.Events = nil
	}
	if len(a.Positions) == 0 {
		a.Positions = nil
	}
	return a
}

// AnchorHash digests the anchor for the header.
func (a Anchor) AnchorHash() (Hash, error) { return HashOf(a.Normalized()) }

// legacyAnchor is the anchor as it was hashed before the staked total joined
// it. Blocks built by nodes of that era name this digest in their headers.
type legacyAnchor struct {
	Contract  string          `json:"contract"`
	Height    uint64          `json:"height"`
	Hash      string          `json:"hash"`
	Events    []l2.Event      `json:"events"`
	Positions []StakePosition `json:"positions"`
}

// matchesHeader reports whether a header's anchor digest commits to this
// anchor.
//
// An anchor that states no total has two encodings with the same meaning: the
// current one, which spells the unknown total out, and the one written before
// the total existed, which leaves it out. Both are accepted, because both
// commit to exactly the same facts, and refusing the older one would leave
// every block built before the total existed impossible to sync. An anchor
// that does state a total has only the current encoding.
func (a Anchor) matchesHeader(want Hash) (bool, error) {
	current, err := a.AnchorHash()
	if err != nil {
		return false, err
	}
	if current == want {
		return true, nil
	}
	if a.StakeTotalKnown || a.StakeTotal != 0 {
		return false, nil
	}
	normalized := a.Normalized()
	legacy, err := HashOf(legacyAnchor{
		Contract: normalized.Contract, Height: normalized.Height, Hash: normalized.Hash,
		Events: normalized.Events, Positions: normalized.Positions,
	})
	if err != nil {
		return false, err
	}
	return legacy == want, nil
}

// Validate checks the anchor on its own and against the head it extends.
func (a Anchor) Validate(parent AnchorHead) error {
	a = a.Normalized()
	contract, err := normalizeEVMAddress(a.Contract)
	if err != nil {
		return fmt.Errorf("anchor contract: %w", err)
	}
	if contract != parent.Contract {
		return fmt.Errorf("anchor contract %s does not match the chain's stake contract %s", contract, parent.Contract)
	}
	if len(a.Hash) != 66 || !strings.HasPrefix(a.Hash, "0x") {
		return errors.New("anchor needs the 32-byte hash of the EVM block it names")
	}
	if a.Providers != nil {
		if parent.ProviderRegistry == "" {
			return errors.New("anchor carries provider changes, and this chain reads no provider registry yet")
		}
		if a.Providers.UpTo <= parent.ProviderChanges || a.Providers.UpTo-parent.ProviderChanges > maxProviderChanges {
			return fmt.Errorf("anchor reads the provider registry up to change %d from %d", a.Providers.UpTo, parent.ProviderChanges)
		}
	}
	if a.Height < parent.Height {
		return fmt.Errorf("anchor height %d goes backwards from %d", a.Height, parent.Height)
	}
	if a.Height == parent.Height {
		// Nothing new was confirmed on the asset layer. That is an ordinary
		// block: this chain keeps making progress at its own pace, and simply
		// has nothing to add about the other one. Direct reads are still
		// allowed, because a seat may join while the asset layer is quiet.
		if a.Hash != parent.Hash {
			return errors.New("anchor stands still but names a different EVM block")
		}
		if len(a.Events) != 0 {
			return errors.New("anchor stands still but carries events")
		}
		return a.validatePositions()
	}
	var previous l2.Event
	for position, event := range a.Events {
		if event.Contract != contract {
			return fmt.Errorf("anchored event %d comes from %s, not the stake contract", position, event.Contract)
		}
		if event.BlockNumber <= parent.Height || event.BlockNumber > a.Height {
			return fmt.Errorf("anchored event %d sits at EVM block %d, outside (%d, %d]",
				position, event.BlockNumber, parent.Height, a.Height)
		}
		if position > 0 && !previous.Before(event) {
			return fmt.Errorf("anchored event %d is out of log order", position)
		}
		previous = event
	}
	return a.validatePositions()
}

// validatePositions checks the direct reads on their own terms.
func (a Anchor) validatePositions() error {
	seen := make(map[string]struct{}, len(a.Positions))
	previous := ""
	for index, position := range a.Positions {
		account, err := normalizeEVMAddress(position.Account)
		if err != nil {
			return fmt.Errorf("anchored position %d: %w", index, err)
		}
		if _, clash := seen[account]; clash {
			return fmt.Errorf("anchor reads %s twice", account)
		}
		seen[account] = struct{}{}
		// Address order is fixed so two honest proposers produce the same
		// bytes from the same state.
		if account <= previous {
			return fmt.Errorf("anchored positions are not in address order at %d", index)
		}
		previous = account
		if _, err := decimalAmount("anchored staked balance", position.Staked); err != nil {
			return fmt.Errorf("anchored position %s: %w", account, err)
		}
		if position.Available+position.Reserved != position.Units {
			return fmt.Errorf("anchored position %s holds %d units but accounts for %d and %d",
				account, position.Units, position.Available, position.Reserved)
		}
	}
	return nil
}

// Header is what a seat signs over. Every part of a block is committed here,
// either directly or through a root, so a signature on the header is a
// signature on the whole block.
type Header struct {
	ChainID string `json:"chain_id"`
	Height  uint64 `json:"height"`
	// Time is unix milliseconds. It is the proposer's clock, bounded by the
	// parent's time, and nothing in state may depend on it beyond ordering.
	Time       int64  `json:"time"`
	Proposer   SeatID `json:"proposer"`
	Parent     Hash   `json:"parent"`
	LastCommit Hash   `json:"last_commit"`
	// Seats pins the voting set that had to agree on this block, so a verifier
	// checking the commit cannot be fooled into using a different set.
	Seats  Hash `json:"seats"`
	TxRoot Hash `json:"tx_root"`
	Anchor Hash `json:"anchor"`
	// StateRoot is the state *after* this block. Committing it here, rather
	// than one height late, means a prevote is a statement about the result of
	// execution: a seat that computes a different root does not vote for the
	// block, instead of discovering the divergence a block later.
	StateRoot Hash `json:"state_root"`
}

// BlockHash is the block's identity.
func (h Header) BlockHash() Hash { return MustHashOf(h) }

// Block is a header with the body it commits to.
type Block struct {
	Header Header `json:"header"`
	Txs    []Tx   `json:"txs"`
	Anchor Anchor `json:"anchor"`
	// LastCommit carries the quorum that decided the parent. It is nil only at
	// height 1, whose parent is genesis and needs no commit.
	LastCommit *Commit `json:"last_commit"`
}

// TxRoot roots the transaction list, matching what the header must carry.
func TxRoot(txs []Tx) (Hash, error) {
	if len(txs) == 0 {
		return ZeroHash, nil
	}
	leaves := make([][]byte, 0, len(txs))
	for position, tx := range txs {
		raw, err := canonicaljson.Marshal(tx)
		if err != nil {
			return ZeroHash, fmt.Errorf("encoding transaction %d: %w", position, err)
		}
		// The tree takes fixed-width leaves, and hashing each transaction
		// first also means the root commits to the transaction without
		// carrying its bytes.
		leaf := HashBytes(raw)
		leaves = append(leaves, leaf[:])
	}
	tree, err := merkle.New(leaves)
	if err != nil {
		return ZeroHash, fmt.Errorf("rooting transactions: %w", err)
	}
	var root Hash
	copy(root[:], tree.Root())
	return root, nil
}

// CheckBody verifies that the body is the one the header commits to. It does
// not execute anything; it only establishes that header and body belong
// together, so later checks can work from the header alone.
func (b *Block) CheckBody() error {
	txRoot, err := TxRoot(b.Txs)
	if err != nil {
		return err
	}
	if txRoot != b.Header.TxRoot {
		return fmt.Errorf("transaction root %s does not match the header's %s", txRoot.Short(), b.Header.TxRoot.Short())
	}
	matches, err := b.Anchor.matchesHeader(b.Header.Anchor)
	if err != nil {
		return err
	}
	if !matches {
		anchorHash, err := b.Anchor.AnchorHash()
		if err != nil {
			return err
		}
		return fmt.Errorf("anchor hash %s does not match the header's %s", anchorHash.Short(), b.Header.Anchor.Short())
	}
	var commitHash Hash
	if b.LastCommit != nil {
		if commitHash, err = HashOf(b.LastCommit); err != nil {
			return fmt.Errorf("hashing the parent commit: %w", err)
		}
	}
	if commitHash != b.Header.LastCommit {
		return fmt.Errorf("parent commit hash %s does not match the header's %s", commitHash.Short(), b.Header.LastCommit.Short())
	}
	return nil
}

// VoteType separates the two rounds of agreement. Prevotes find out what the
// set can agree on; precommits bind seats to it.
type VoteType string

const (
	Prevote   VoteType = "PREVOTE"
	Precommit VoteType = "PRECOMMIT"
)

// Vote is one seat's statement in one step of one round.
type Vote struct {
	ChainID string   `json:"chain_id"`
	Height  uint64   `json:"height"`
	Round   uint32   `json:"round"`
	Type    VoteType `json:"type"`
	// Block is the zero hash when a seat votes for nothing, which is how a
	// round ends without a decision instead of stalling.
	Block     Hash   `json:"block"`
	Seat      SeatID `json:"seat"`
	Signature Sig    `json:"signature"`
}

// voteSignForm is the vote without its signature: exactly what gets signed.
type voteSignForm struct {
	Block   Hash     `json:"block"`
	ChainID string   `json:"chain_id"`
	Height  uint64   `json:"height"`
	Round   uint32   `json:"round"`
	Seat    SeatID   `json:"seat"`
	Type    VoteType `json:"type"`
}

// SignBytes is the canonical message a seat signs.
//
// The seat id is inside the signed bytes, so a signature cannot be lifted off
// one seat's vote and replayed as another's. So are the chain id, height,
// round and step, so it cannot be replayed on another chain or at another
// point in this one.
func (v Vote) SignBytes() ([]byte, error) {
	return canonicaljson.Marshal(voteSignForm{
		Block: v.Block, ChainID: v.ChainID, Height: v.Height,
		Round: v.Round, Seat: v.Seat, Type: v.Type,
	})
}

// Sign fills in the signature.
func (v *Vote) Sign(key ed25519.PrivateKey) error {
	if v.Type != Prevote && v.Type != Precommit {
		return fmt.Errorf("unknown vote type %q", v.Type)
	}
	message, err := v.SignBytes()
	if err != nil {
		return err
	}
	v.Signature = ed25519.Sign(key, message)
	return nil
}

// Verify checks the signature against the seat the vote claims to come from.
func (v Vote) Verify(set *SeatSet) error {
	if v.Type != Prevote && v.Type != Precommit {
		return fmt.Errorf("unknown vote type %q", v.Type)
	}
	seat, ok := set.Seat(v.Seat)
	if !ok {
		return fmt.Errorf("seat %s does not hold voting power at this height", v.Seat.Short())
	}
	key, err := seat.VerifyKey()
	if err != nil {
		return err
	}
	message, err := v.SignBytes()
	if err != nil {
		return err
	}
	if !ed25519.Verify(key, message, v.Signature) {
		return fmt.Errorf("seat %s signature does not verify", v.Seat.Short())
	}
	return nil
}

// CommitSig is one seat's precommit, kept without the fields the commit
// already states.
type CommitSig struct {
	Seat      SeatID `json:"seat"`
	Signature Sig    `json:"signature"`
}

// Commit is the quorum of precommits that decided a block. It is the proof a
// syncing node checks: given the seat set of that height, a commit is
// self-contained evidence that the block was agreed.
type Commit struct {
	Height uint64      `json:"height"`
	Round  uint32      `json:"round"`
	Block  Hash        `json:"block"`
	Votes  []CommitSig `json:"votes"`
}

// Verify checks every signature against the set that had to vote, and returns
// the power behind the commit. It refuses anything short of a quorum, so a
// caller cannot accidentally accept a commit that merely looks populated.
func (c *Commit) Verify(chainID string, set *SeatSet) (uint64, error) {
	if c.Block.IsZero() {
		return 0, errors.New("a commit must name a block")
	}
	if set.Hash() == ZeroHash {
		return 0, errors.New("commit verified against an unbuilt seat set")
	}
	var power uint64
	seen := make(map[SeatID]struct{}, len(c.Votes))
	for _, signature := range c.Votes {
		if _, duplicate := seen[signature.Seat]; duplicate {
			return 0, fmt.Errorf("seat %s signed the commit twice", signature.Seat.Short())
		}
		seen[signature.Seat] = struct{}{}
		vote := Vote{
			ChainID: chainID, Height: c.Height, Round: c.Round,
			Type: Precommit, Block: c.Block, Seat: signature.Seat, Signature: signature.Signature,
		}
		if err := vote.Verify(set); err != nil {
			return 0, err
		}
		power += set.Power(signature.Seat)
	}
	if !set.Reached(power) {
		return 0, fmt.Errorf("commit carries %d of the %d voting power needed", power, set.Quorum())
	}
	return power, nil
}

// Canonical sorts the signatures so two nodes that gathered the same
// precommits in a different order produce the same commit hash.
func (c *Commit) Canonical() {
	sort.Slice(c.Votes, func(i, j int) bool { return c.Votes[i].Seat < c.Votes[j].Seat })
}
