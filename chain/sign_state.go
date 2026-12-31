package chain

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// SignStateFile is where a seat keeps the votes it has signed, in its home.
const SignStateFile = "sign-state.json"

// ErrMayHaveSigned is a ledger declining a vote because this seat may already
// have signed a different one at the same point and kept no record of it.
var ErrMayHaveSigned = errors.New("this seat may already have signed here")

// VoteLedger is what a seat has already said.
//
// The engine asks it before signing a vote and records the vote in it before
// the vote leaves the node. Without one, a seat that restarts mid-height comes
// back at round zero with no memory of what it said there, and asked the same
// question again signs a different answer: a new proposal carries a new
// timestamp, so it is a different block. Two signed answers to one question are
// exactly what a slashing report proves, so an honest seat would be tombstoned
// for having been restarted.
type VoteLedger interface {
	// Prior returns the vote this seat already signed at a height, round and
	// type, if it signed one. An error wrapping ErrMayHaveSigned means it may
	// have signed one that nobody recorded, and must say nothing there.
	Prior(height uint64, round uint32, kind VoteType) (Vote, bool, error)
	// Record keeps a vote durably. It returns only once the vote is safe on
	// disk; a vote that could not be recorded must not be sent.
	Record(vote Vote) error
}

// SignState is a VoteLedger kept in a file, holding every vote signed at the
// latest height this seat has voted at.
type SignState struct {
	path   string
	floor  uint32
	record signRecord
	known  bool
}

type signRecord struct {
	Height uint64 `json:"height"`
	// FloorRound marks rounds at Height that a process which kept no record
	// may have voted in. This seat abstains in every round below it.
	FloorRound uint32 `json:"floor_round,omitempty"`
	Votes      []Vote `json:"votes"`
	// Binding is what this seat is bound to at Height beyond its votes.
	Binding *Binding `json:"binding,omitempty"`
	// Revival is set on a chain that was brought back from a copy, and stays;
	// see revival.go.
	Revival *Revival `json:"revival,omitempty"`
}

// FirstRound is the round every height begins at.
func (s *SignState) FirstRound() uint32 {
	if s.record.Revival == nil {
		return 0
	}
	return s.record.Revival.Round
}

// at begins the record of a height, keeping what outlasts one.
func (s *SignState) at(height uint64) {
	s.record = signRecord{Height: height, Revival: s.record.Revival}
}

// Binding is what a seat has committed itself to at a height besides its
// votes: the block it locked on, the block it last saw a prevote quorum for,
// and the proposals it made.
//
// A vote ledger alone keeps a restarted seat from contradicting a vote, but
// not from forgetting its lock. A seat that precommitted a block and then
// restarted would come back unlocked and could prevote a different block in a
// later round; if the block it had locked on was committed by some node, the
// two quorums that rule exists to keep apart could both form, and the chain
// would fork with every seat honest. Restarts were the one fault this chain
// saw every day.
type Binding struct {
	Locked      *Block      `json:"locked,omitempty"`
	LockedRound int32       `json:"locked_round"`
	Valid       *Block      `json:"valid,omitempty"`
	ValidRound  int32       `json:"valid_round"`
	Proposals   []*Proposal `json:"proposals,omitempty"`
}

// LockLedger keeps a seat's binding across restarts. It is implemented by the
// same file that keeps its votes, so one write covers both.
type LockLedger interface {
	// Bound returns the binding kept for a height, with rounds of -1 when
	// there is none.
	Bound(height uint64) Binding
	// Bind keeps the binding for a height durably before it returns.
	Bind(height uint64, binding Binding) error
}

// Bound implements LockLedger.
func (s *SignState) Bound(height uint64) Binding {
	if !s.known || s.record.Height != height || s.record.Binding == nil {
		return Binding{LockedRound: -1, ValidRound: -1}
	}
	return *s.record.Binding
}

// Bind implements LockLedger.
func (s *SignState) Bind(height uint64, binding Binding) error {
	switch {
	case !s.known:
		// The same rule Prior applies to a home with no record: the first
		// height touched keeps the floor.
		s.record = signRecord{Height: height, FloorRound: s.floor}
		s.known = true
	case height > s.record.Height:
		s.at(height)
	case height < s.record.Height:
		return nil
	}
	kept := binding
	s.record.Binding = &kept
	return s.save()
}

// OpenSignState opens a seat's ledger at path.
//
// floor matters only when there is no file yet, which is either a key that has
// never voted or a node upgraded from a version that kept no record. In the
// second case the old process may have voted in any round it reached at the
// height it was working on, so the first height this node votes at is treated
// as signed below round floor.
func OpenSignState(path string, floor uint32) (*SignState, error) {
	state := &SignState{path: path, floor: floor}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the sign state: %w", err)
	}
	if err := json.Unmarshal(raw, &state.record); err != nil {
		// Voting without knowing what this seat has already signed is how it
		// gets slashed. Stopping is the safe answer to a damaged file.
		return nil, fmt.Errorf("sign state %s cannot be read, and this seat will not vote without it: %w", path, err)
	}
	state.known = true
	return state, nil
}

// Prior implements VoteLedger.
// VotedAt reports whether this seat has signed anything at a height. A seat
// that has must not sit idle there after a restart: the rest of the set may
// be in the middle of deciding it.
func (s *SignState) VotedAt(height uint64) bool {
	return s.known && s.record.Height == height && (len(s.record.Votes) > 0 || s.record.FloorRound > 0)
}

func (s *SignState) Prior(height uint64, round uint32, kind VoteType) (Vote, bool, error) {
	if !s.known {
		s.record = signRecord{Height: height, FloorRound: s.floor}
		s.known = true
		if err := s.save(); err != nil {
			return Vote{}, false, err
		}
	}
	if first := s.FirstRound(); round < first {
		return Vote{}, false, fmt.Errorf("%w: round %d is below %d, where heights begin since this chain was brought back",
			ErrMayHaveSigned, round, first)
	}
	switch {
	case height < s.record.Height:
		return Vote{}, false, fmt.Errorf("%w: it has voted at height %d, past %d", ErrMayHaveSigned, s.record.Height, height)
	case height > s.record.Height:
		return Vote{}, false, nil
	}
	for _, vote := range s.record.Votes {
		if vote.Round == round && vote.Type == kind {
			return vote, true, nil
		}
	}
	if round < s.record.FloorRound {
		return Vote{}, false, fmt.Errorf("%w: round %d of height %d is below the floor of %d set when no record was kept",
			ErrMayHaveSigned, round, height, s.record.FloorRound)
	}
	return Vote{}, false, nil
}

// Record implements VoteLedger.
func (s *SignState) Record(vote Vote) error {
	if !s.known || vote.Height > s.record.Height {
		s.at(vote.Height)
		s.known = true
	}
	s.record.Votes = append(s.record.Votes, vote)
	return s.save()
}

// save replaces the file atomically and waits for the disk.
func (s *SignState) save() error {
	raw, err := json.Marshal(s.record)
	if err != nil {
		return err
	}
	temporary := s.path + ".tmp"
	file, err := os.OpenFile(temporary, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("writing the sign state: %w", err)
	}
	if _, err := file.Write(raw); err != nil {
		file.Close()
		return fmt.Errorf("writing the sign state: %w", err)
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return fmt.Errorf("syncing the sign state: %w", err)
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporary, s.path); err != nil {
		return fmt.Errorf("replacing the sign state: %w", err)
	}
	directory, err := os.Open(filepath.Dir(s.path))
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}
