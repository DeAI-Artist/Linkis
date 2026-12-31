package chain

import (
	"crypto/ed25519"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// SeatID identifies a seat. A seat *is* its consensus key, so the key is the
// identity: there is no separate registry mapping names to keys that could
// drift out of step with the set that actually votes.
type SeatID string

// Seat is one member of the voting set.
//
// It holds no power. Power is read from stake state at the block being voted
// on, so a seat record never has to be rewritten when a balance moves. That
// split is what lets the asset layer change voting power with no transaction
// on this chain at all.
type Seat struct {
	PubKey    string `json:"pubkey"`
	L2Address string `json:"l2_address"`
	Endpoint  string `json:"endpoint"`
	Moniker   string `json:"moniker"`
}

// ID returns the seat's identity.
func (s Seat) ID() SeatID { return SeatID(strings.ToLower(s.PubKey)) }

// Normalized lowercases the fields consensus compares, so two nodes that were
// configured with different casing still agree on the set hash.
func (s Seat) Normalized() Seat {
	s.PubKey = strings.ToLower(strings.TrimSpace(s.PubKey))
	s.L2Address = strings.ToLower(strings.TrimSpace(s.L2Address))
	s.Endpoint = strings.TrimSpace(s.Endpoint)
	s.Moniker = strings.TrimSpace(s.Moniker)
	return s
}

// Validate checks the fields consensus depends on. Endpoint and moniker are
// gossip conveniences and are not checked here, because a wrong endpoint costs
// connectivity while a wrong key costs agreement.
func (s Seat) Validate() error {
	if _, err := s.VerifyKey(); err != nil {
		return err
	}
	if _, err := normalizeEVMAddress(s.L2Address); err != nil {
		return fmt.Errorf("seat %s L2 address: %w", s.ID().Short(), err)
	}
	if len(s.Moniker) > 64 {
		return errors.New("seat moniker is longer than 64 characters")
	}
	if len(s.Endpoint) > 256 {
		return errors.New("seat endpoint is longer than 256 characters")
	}
	return nil
}

// VerifyKey decodes the seat's ed25519 public key.
func (s Seat) VerifyKey() (ed25519.PublicKey, error) {
	trimmed := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s.PubKey), "0X"), "0x")
	if len(trimmed) != ed25519.PublicKeySize*2 {
		return nil, fmt.Errorf("seat key must be %d hex characters, got %d", ed25519.PublicKeySize*2, len(trimmed))
	}
	raw, err := hex.DecodeString(strings.ToLower(trimmed))
	if err != nil {
		return nil, fmt.Errorf("seat key is not hex: %w", err)
	}
	return ed25519.PublicKey(raw), nil
}

// Short renders a seat id for logs.
func (id SeatID) Short() string {
	trimmed := strings.TrimPrefix(string(id), "0x")
	if len(trimmed) > 8 {
		trimmed = trimmed[:8]
	}
	return trimmed
}

// ActiveSeat is a seat together with the power it carries at one height.
type ActiveSeat struct {
	Seat
	Power uint64 `json:"power"`
}

// SeatSet is the voting set at one height: immutable once built.
type SeatSet struct {
	seats []ActiveSeat
	index map[SeatID]int
	total uint64
	hash  Hash
}

// NewSeatSet builds the voting set, rejecting anything that would let the same
// stake vote twice or leave the set unable to decide.
func NewSeatSet(seats []ActiveSeat) (*SeatSet, error) {
	if len(seats) == 0 {
		return nil, errors.New("voting set is empty")
	}
	ordered := make([]ActiveSeat, 0, len(seats))
	for _, seat := range seats {
		seat.Seat = seat.Seat.Normalized()
		if err := seat.Validate(); err != nil {
			return nil, err
		}
		// A seat with no stake cannot vote, so counting it in the total would
		// raise the quorum threshold with power that can never be cast and
		// halt the chain. Such a seat is simply not in the voting set.
		if seat.Power == 0 {
			continue
		}
		ordered = append(ordered, seat)
	}
	if len(ordered) == 0 {
		return nil, errors.New("no seat carries voting power")
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID() < ordered[j].ID() })

	set := &SeatSet{
		seats: ordered,
		index: make(map[SeatID]int, len(ordered)),
	}
	byStake := make(map[string]SeatID, len(ordered))
	for position, seat := range ordered {
		id := seat.ID()
		if _, clash := set.index[id]; clash {
			return nil, fmt.Errorf("seat %s appears twice", id.Short())
		}
		// Two seats bound to one stake account would turn a single balance
		// into double voting power. Refuse the set rather than inflate it.
		if other, clash := byStake[seat.L2Address]; clash {
			return nil, fmt.Errorf("seats %s and %s are both bound to stake account %s",
				other.Short(), id.Short(), seat.L2Address)
		}
		byStake[seat.L2Address] = id
		set.index[id] = position
		if set.total > ^uint64(0)-seat.Power {
			return nil, errors.New("total voting power overflows 64 bits")
		}
		set.total += seat.Power
	}
	digest, err := HashOf(ordered)
	if err != nil {
		return nil, fmt.Errorf("hashing voting set: %w", err)
	}
	set.hash = digest
	return set, nil
}

// Len reports how many seats carry power.
func (s *SeatSet) Len() int { return len(s.seats) }

// Total reports the sum of all voting power.
func (s *SeatSet) Total() uint64 { return s.total }

// Quorum is the power a decision needs: strictly more than two thirds. With
// total T it tolerates up to T-Quorum() power held by faulty seats.
func (s *SeatSet) Quorum() uint64 { return s.total*2/3 + 1 }

// Reached reports whether gathered power decides.
func (s *SeatSet) Reached(power uint64) bool { return power >= s.Quorum() }

// Power reports a seat's power, zero if it is not in the set.
func (s *SeatSet) Power(id SeatID) uint64 {
	position, ok := s.index[id]
	if !ok {
		return 0
	}
	return s.seats[position].Power
}

// Seat looks a member up.
func (s *SeatSet) Seat(id SeatID) (ActiveSeat, bool) {
	position, ok := s.index[id]
	if !ok {
		return ActiveSeat{}, false
	}
	return s.seats[position], true
}

// Has reports membership.
func (s *SeatSet) Has(id SeatID) bool { _, ok := s.index[id]; return ok }

// Seats returns the members in canonical order.
func (s *SeatSet) Seats() []ActiveSeat {
	return append([]ActiveSeat(nil), s.seats...)
}

// IDs returns the member ids in canonical order.
func (s *SeatSet) IDs() []SeatID {
	ids := make([]SeatID, 0, len(s.seats))
	for _, seat := range s.seats {
		ids = append(ids, seat.ID())
	}
	return ids
}

// Hash is the digest a block header carries to pin which set had to vote on it.
func (s *SeatSet) Hash() Hash { return s.hash }

// Proposer picks who proposes at a height and round, weighted by power.
//
// The choice is a pure function of (height, round) and the set itself: it
// carries no accumulator between blocks. That costs a little short-run
// fairness compared with a running-priority scheme, and buys the property this
// chain actually needs — a set that can gain or lose seats at any height with
// no carried-over bookkeeping to rebalance, and so nothing to get wrong.
func (s *SeatSet) Proposer(height uint64, round uint32) SeatID {
	seed := make([]byte, 8+4+HashSize)
	binary.BigEndian.PutUint64(seed[0:8], height)
	binary.BigEndian.PutUint32(seed[8:12], round)
	copy(seed[12:], s.hash[:])
	digest := HashBytes(seed)

	// Reduce the digest modulo the total power without overflowing, by folding
	// it in one byte at a time.
	var ticket uint64
	for _, b := range digest {
		ticket = (ticket<<8 | uint64(b)) % s.total
	}
	for _, seat := range s.seats {
		if ticket < seat.Power {
			return seat.ID()
		}
		ticket -= seat.Power
	}
	// Unreachable: the ticket is less than the sum of all powers.
	return s.seats[len(s.seats)-1].ID()
}

// normalizeEVMAddress lowercases and checks a 20-byte hex address.
func normalizeEVMAddress(value string) (string, error) {
	trimmed := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(value), "0X"), "0x")
	if len(trimmed) != 40 {
		return "", fmt.Errorf("address must be 40 hex characters, got %d", len(trimmed))
	}
	raw, err := hex.DecodeString(strings.ToLower(trimmed))
	if err != nil {
		return "", fmt.Errorf("address is not hex: %w", err)
	}
	// The zero address belongs to nobody: nothing can stake from it and no
	// signature recovers to it, so a seat bound to it could never hold power
	// or prove its binding. Refusing it here keeps a seat that can never mean
	// anything out of genesis and out of the seat registry.
	nonzero := byte(0)
	for _, value := range raw {
		nonzero |= value
	}
	if nonzero == 0 {
		return "", errors.New("address is the zero address")
	}
	return "0x" + hex.EncodeToString(raw), nil
}
