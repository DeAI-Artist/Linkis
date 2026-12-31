package chain

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// StateExpiry removes records nobody needs any more from state, so state
// grows with what is live rather than with everything that ever happened.
//
// Only finished records expire, and only once Retention has passed since they
// finished: a transaction's result, a closed session, a closed request with
// its execution, rating and closeout, an execution that was replaced or
// rejected, a cashout whose asset-layer expiry has passed, and a job that was
// completed or failed. The blocks that
// carried them stay on archive nodes (see BlockStore), so nothing is lost to
// history; it only stops being part of the state every seat carries and every
// snapshot copies.
//
// Everything that money or the voting set depends on stays: seats, stake,
// nonces, jails, tombstones, freezes, published seat sets and reward roots,
// and the registry of actors, services, providers and workers.
type StateExpiry struct {
	// From is the block time, unix milliseconds, of the first block the rule
	// applies to. On a new chain it is the genesis time.
	From int64 `json:"from"`
	// RetentionMillis is how long a finished record is kept.
	RetentionMillis int64 `json:"retention_millis"`
}

// When expiry starts on the chains that predate it, unix milliseconds. Each
// is set after every seat of that chain runs a binary that knows it.
const (
	expiryFromLinkis2 int64 = 1796832900000 // 2026-12-09T16:15:00Z
	expiryFromLocal   int64 = 1796832600000 // 2026-12-09T16:10:00Z
)

// DefaultRetention is how long a new chain keeps a finished record: long
// enough for every daily reward settlement, a month of audit, and a client
// that comes back for a transaction's result well after sending it.
const DefaultRetention = 30 * 24 * time.Hour

// MinRetention is the shortest retention a genesis may ask for.
const MinRetention = time.Hour

// MaxExpiriesPerBlock bounds the records one block removes, so a backlog can
// never make a block too slow to agree on. Whatever is left goes in the
// blocks after it.
const MaxExpiriesPerBlock = 512

// Validate checks the rule is usable.
func (e StateExpiry) Validate() error {
	if e.From < 0 {
		return errors.New("state expiry cannot start before 1970")
	}
	if e.RetentionMillis < MinRetention.Milliseconds() {
		return fmt.Errorf("state expiry must keep records at least %s", MinRetention)
	}
	return nil
}

// scheduledExpiry starts expiry on the chains that were running before it
// existed. It is a network upgrade: every seat has to run a binary that knows
// the entry before From passes. A seat that does not computes a different
// state root at the first block after From and stops agreeing; it does not
// fork. A chain is named by its id and genesis time together, so a later
// chain reusing an id does not inherit the entry.
var scheduledExpiry = []struct {
	chainID     string
	genesisTime int64
	rule        StateExpiry
}{
	// linkis-2, the cloud chain on the GCP VMs.
	{"linkis-2", 1796791988624, StateExpiry{From: expiryFromLinkis2, RetentionMillis: DefaultRetention.Milliseconds()}},
	// linkis-local-1, the local devnet. It keeps records for one hour so that
	// expiry can be watched happening on a live chain.
	{"linkis-local-1", 1796738672709, StateExpiry{From: expiryFromLocal, RetentionMillis: time.Hour.Milliseconds()}},
}

// expiry is the rule this chain follows, or nil for none.
func (g Genesis) expiry() *StateExpiry {
	if g.Params.StateExpiry != nil {
		rule := *g.Params.StateExpiry
		return &rule
	}
	for _, entry := range scheduledExpiry {
		if entry.chainID == g.Params.ChainID && entry.genesisTime == g.Time {
			rule := entry.rule
			return &rule
		}
	}
	return nil
}

// The kinds of record that expire, and where each lives.
const (
	expireResult    = "result"
	expireSession   = "session"
	expireRequest   = "request"
	expireExecution = "execution"
	expireCashout   = "cashout"
	expireJob       = "job"
	expireChallenge = "challenge"
	expirePenalty   = "penalty"

	expiryPrefix     = "expiry/"
	expiryStartedKey = "expiry_started"
)

var expiryTargets = map[string]string{
	expireResult:    resultPrefix,
	expireSession:   sessionPrefix,
	expireRequest:   requestPrefix,
	expireExecution: executionPrefix,
	expireCashout:   cashoutPrefix,
	expireJob:       jobPrefix,
	expireChallenge: challengePrefix,
	expirePenalty:   penaltyPrefix,
}

// expiryClock is set on the state while a block that follows the rule is
// being applied.
type expiryClock struct {
	rule StateExpiry
	now  int64
}

// expiryKey orders entries by due time: a fixed-width decimal sorts the way
// the number does, so the entries due by a time are one range of keys.
func expiryKey(due int64, kind, id string) []byte {
	return []byte(fmt.Sprintf("%s%020d/%s/%s", expiryPrefix, due, kind, id))
}

// fingerprint is what an expiry entry remembers of the record it was made
// for. A record that has changed since, or that was made again under the same
// id, no longer matches it, and is left alone. A cashout is matched on the
// digest its signatures cover, because the signatures themselves are added to
// the record after it is scheduled.
func fingerprint(kind string, raw []byte) ([]byte, error) {
	if kind == expireCashout {
		var record Cashout
		if err := json.Unmarshal(raw, &record); err != nil {
			return nil, fmt.Errorf("decoding a cashout to schedule: %w", err)
		}
		return append([]byte(nil), record.MessageHash[:]...), nil
	}
	if kind == expireJob || kind == expireChallenge || kind == expirePenalty {
		// A finished job can still be reviewed, and a penalty is signed, which
		// changes the record and not its age.
		return []byte{1}, nil
	}
	digest := HashBytes(raw)
	return append([]byte(nil), digest[:]...), nil
}

// scheduleExpiry marks a finished record to go once the retention period has
// passed from now.
func (s *State) scheduleExpiry(kind, id string) error {
	if s.expiry == nil {
		return nil
	}
	return s.scheduleExpiryFrom(kind, id, s.expiry.now)
}

// scheduleExpiryFrom marks a record to go once the retention period has passed
// from a moment of its own, or from now if that moment has already gone by.
func (s *State) scheduleExpiryFrom(kind, id string, from int64) error {
	if s.expiry == nil {
		return nil
	}
	prefix, known := expiryTargets[kind]
	if !known {
		return fmt.Errorf("records of kind %q do not expire", kind)
	}
	raw, err := s.get(prefix + id)
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		return nil
	}
	mark, err := fingerprint(kind, raw)
	if err != nil {
		return err
	}
	if from < s.expiry.now {
		from = s.expiry.now
	}
	return s.store.Set(expiryKey(from+s.expiry.rule.RetentionMillis, kind, id), mark)
}

// startExpiry schedules the finished records a chain already holds when the
// rule begins on it. It runs once, in the first block the rule applies to,
// and reads every record of the kinds that expire. On a new chain that block
// is the first and the state is empty; on a chain that adopted the rule late
// it is a cost paid once.
func startExpiry(state *State) error {
	if started, err := state.get(expiryStartedKey); err != nil {
		return err
	} else if len(started) > 0 {
		return nil
	}
	for _, entry := range state.store.WorkingEntries([]byte(resultPrefix)) {
		if err := state.scheduleExpiry(expireResult, strings.TrimPrefix(string(entry.Key), resultPrefix)); err != nil {
			return err
		}
	}
	for _, entry := range state.store.WorkingEntries([]byte(sessionPrefix)) {
		var session Session
		if err := json.Unmarshal(entry.Value, &session); err != nil {
			return fmt.Errorf("decoding %s: %w", entry.Key, err)
		}
		if session.Closed {
			if err := state.scheduleExpiry(expireSession, session.ID); err != nil {
				return err
			}
		}
	}
	current := map[string]bool{}
	for _, entry := range state.store.WorkingEntries([]byte(requestPrefix)) {
		var request Request
		if err := json.Unmarshal(entry.Value, &request); err != nil {
			return fmt.Errorf("decoding %s: %w", entry.Key, err)
		}
		if request.ExecutionID != "" {
			current[request.ExecutionID] = true
		}
		if request.Status == RequestClosed {
			if err := state.scheduleExpiry(expireRequest, request.ID); err != nil {
				return err
			}
		}
	}
	for _, entry := range state.store.WorkingEntries([]byte(executionPrefix)) {
		var execution Execution
		if err := json.Unmarshal(entry.Value, &execution); err != nil {
			return fmt.Errorf("decoding %s: %w", entry.Key, err)
		}
		// An execution its request no longer points at was replaced or
		// rejected; the one it does point at goes with the request.
		if !current[execution.ID] {
			if err := state.scheduleExpiry(expireExecution, execution.ID); err != nil {
				return err
			}
		}
	}
	for _, entry := range state.store.WorkingEntries([]byte(cashoutPrefix)) {
		var cashout Cashout
		if err := json.Unmarshal(entry.Value, &cashout); err != nil {
			return fmt.Errorf("decoding %s: %w", entry.Key, err)
		}
		if err := state.scheduleExpiryFrom(expireCashout, cashout.ID, cashout.Expiry); err != nil {
			return err
		}
	}
	return state.put(expiryStartedKey, state.expiry.now)
}

// expireDue removes what has come due by now, oldest first, at most
// MaxExpiriesPerBlock records. It reports how many entries it settled.
func expireDue(state *State) (int, error) {
	end := []byte(fmt.Sprintf("%s%020d", expiryPrefix, state.expiry.now+1))
	entries := state.store.WorkingRange([]byte(expiryPrefix), end, MaxExpiriesPerBlock)
	for _, entry := range entries {
		parts := strings.SplitN(strings.TrimPrefix(string(entry.Key), expiryPrefix), "/", 3)
		if len(parts) == 3 {
			if err := expireRecord(state, parts[1], parts[2], entry.Value); err != nil {
				return 0, err
			}
		}
		if _, err := state.store.Remove(entry.Key); err != nil {
			return 0, err
		}
	}
	return len(entries), nil
}

// expireRecord removes one record, and with a request everything that belongs
// to it, if it is still the record the entry was made for.
func expireRecord(state *State, kind, id string, mark []byte) error {
	prefix, known := expiryTargets[kind]
	if !known {
		return nil
	}
	raw, err := state.get(prefix + id)
	if err != nil || len(raw) == 0 {
		return err
	}
	current, err := fingerprint(kind, raw)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, mark) {
		return nil
	}
	if kind == expireRequest {
		var request Request
		if err := json.Unmarshal(raw, &request); err != nil {
			return fmt.Errorf("decoding request %s: %w", id, err)
		}
		for _, key := range []string{closeoutPrefix + id, ratingPrefix + id} {
			if _, err := state.store.Remove([]byte(key)); err != nil {
				return err
			}
		}
		if request.ExecutionID != "" {
			execution, found, err := getRecord[Execution](state, executionPrefix+request.ExecutionID)
			if err != nil {
				return err
			}
			if found && execution.RequestID == id {
				if _, err := state.store.Remove([]byte(executionPrefix + request.ExecutionID)); err != nil {
					return err
				}
			}
		}
	}
	_, err = state.store.Remove([]byte(prefix + id))
	return err
}
