package cashout

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/P-HOW/linkis/internal/canonicaljson"
	"github.com/P-HOW/linkis/internal/quorum"
)

type Status string

const (
	Created               Status = "CREATED"
	Attesting             Status = "ATTESTING"
	FinalizedL1           Status = "FINALIZED_ON_L1"
	SubmittedEVM          Status = "SUBMITTED_TO_EVM"
	ExecutedEVM           Status = "EXECUTED_ON_EVM"
	FailedRetryable       Status = "FAILED_RETRYABLE"
	Expired               Status = "EXPIRED"
	FailureCashoutExpired        = "cashout_expired"
)

// PendingEVMSubmission identifies the two L1 states from which a Relayer may
// submit the immutable cashout message. FailedRetryable deliberately remains
// eligible after PostgreSQL/outbox disaster recovery; SubmittedEVM,
// ExecutedEVM and Expired require observation/finality handling instead of a
// blind replacement transaction.
func PendingEVMSubmission(status Status) bool {
	return status == FinalizedL1 || status == FailedRetryable
}

var (
	ErrReplayRejected    = errors.New("cashout replay rejected")
	ErrConflictingReplay = fmt.Errorf("%w: cashout ID conflict", ErrReplayRejected)
	ErrNonceReplay       = fmt.Errorf("%w: nonce already used", ErrReplayRejected)
	ErrFinalizedReplay   = fmt.Errorf("%w: finalized cashout rejects new attestations", ErrReplayRejected)
)

type Message struct {
	ProtocolVersion     string    `json:"protocol_version"`
	SourceNetworkID     uint64    `json:"source_network_id"`
	SourceL1Height      int64     `json:"source_l1_height"`
	SourceAppHash       string    `json:"source_app_hash"`
	CashoutID           string    `json:"cashout_id"`
	Recipient           string    `json:"recipient"`
	Amount              string    `json:"amount"`
	Nonce               uint64    `json:"nonce"`
	DestinationChainID  uint64    `json:"destination_chain_id"`
	DestinationContract string    `json:"destination_contract"`
	Expiry              time.Time `json:"expiry"`
}

type Record struct {
	Account       string      `json:"account"`
	Message       Message     `json:"message"`
	Status        Status      `json:"status"`
	CreatedAt     time.Time   `json:"created_at,omitempty"`
	FinalizedL1At time.Time   `json:"finalized_l1_at,omitempty"`
	SubmittedAt   time.Time   `json:"submitted_at,omitempty"`
	ExecutedAt    time.Time   `json:"executed_at,omitempty"`
	FailedAt      time.Time   `json:"failed_at,omitempty"`
	FailureCode   string      `json:"failure_code,omitempty"`
	Signatures    []Signature `json:"-"`
	Voters        []string    `json:"-"`
}
type Manager struct {
	mu     sync.RWMutex
	active map[string]ed25519.PublicKey
	// weights is the committed stake weight of every signer. A cashout
	// finalizes on a strict two-thirds majority of that weight, so a large
	// and a small holder are no longer interchangeable signatures.
	weights   *quorum.WeightSet
	claimable map[string]*big.Int
	credits   map[string]credit
	records   map[string]Record
	nonces    map[uint64]string
}

type credit struct {
	account string
	amount  string
}

// reachedThreshold reports whether the signatures carry a strict two-thirds
// majority of the committed stake weight. A manager with no committed weight
// set never reaches it, so an unconfigured membership cannot finalize.
func (m *Manager) reachedThreshold(sigs []Signature) bool {
	if m.weights == nil {
		return false
	}
	signers := make([]string, 0, len(sigs))
	for _, sig := range sigs {
		signers = append(signers, sig.Signer)
	}
	return m.weights.Reached(signers)
}

// NewManager opens a manager over signers that carry no stake record, which is
// the equal-weight case of NewWeightedManager.
func NewManager(active map[string]ed25519.PublicKey) *Manager {
	ids := make([]string, 0, len(active))
	for id := range active {
		ids = append(ids, id)
	}
	// An empty membership has no weight set, and every threshold check then
	// fails closed rather than finalizing on no stake at all.
	weights, _ := quorum.EqualWeights(ids)
	manager, _ := NewWeightedManager(active, weights)
	return manager
}

// NewWeightedManager opens a manager whose cashout threshold is a strict
// two-thirds majority of the staked weight in weights.
func NewWeightedManager(active map[string]ed25519.PublicKey, weights *quorum.WeightSet) (*Manager, error) {
	keys := make(map[string]ed25519.PublicKey, len(active))
	for id, key := range active {
		keys[id] = append(ed25519.PublicKey(nil), key...)
	}
	return &Manager{active: keys, weights: weights, claimable: map[string]*big.Int{}, credits: map[string]credit{}, records: map[string]Record{}, nonces: map[uint64]string{}}, nil
}

// ReplayCoordinatorProjection updates one L1-ordered Coordinator seat. A key
// rotation or revocation invalidates that signer's attestations on pending
// cashouts, because those bytes were authorized by a key that is no longer
// active. Finalized records are immutable protocol history and deliberately
// retain the exact threshold evidence that finalized them.
func (m *Manager) ReplayCoordinatorProjection(id string, key ed25519.PublicKey, active bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	current, exists := m.active[id]
	rotated := active && exists && !bytes.Equal(current, key)
	if active {
		m.active[id] = append(ed25519.PublicKey(nil), key...)
	} else {
		delete(m.active, id)
	}
	if active && !rotated {
		return
	}

	for cashoutID, record := range m.records {
		if record.Status != Created && record.Status != Attesting {
			continue
		}
		filtered := record.Signatures[:0]
		removed := false
		for _, signature := range record.Signatures {
			if signature.Signer == id {
				removed = true
				continue
			}
			filtered = append(filtered, signature)
		}
		if !removed {
			continue
		}
		record.Signatures = filtered
		if len(filtered) == 0 {
			record.Status = Created
		} else {
			record.Status = Attesting
		}
		m.records[cashoutID] = record
	}
}

func (m *Manager) Credit(account string, amount *big.Int) error {
	if account == "" || amount == nil || amount.Sign() <= 0 {
		return errors.New("invalid credit")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.claimable[account] == nil {
		m.claimable[account] = new(big.Int)
	}
	m.claimable[account].Add(m.claimable[account], amount)
	return nil
}

// CreditSettlement is the production credit boundary. A finalized 4-of-5
// reward-credit record supplies settlementID, making replay idempotent and
// conflicting reuse fail closed. Credit remains for isolated package tests and
// migration tooling; Coordinator HTTP never exposes it directly.
func (m *Manager) CreditSettlement(settlementID, account string, amount *big.Int) error {
	if settlementID == "" || strings.Contains(settlementID, "/") || account == "" || amount == nil || amount.Sign() <= 0 {
		return errors.New("invalid settlement credit")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	value := credit{account: account, amount: amount.String()}
	if existing, ok := m.credits[settlementID]; ok {
		if existing == value {
			return nil
		}
		return errors.New("settlement credit conflict")
	}
	if m.claimable[account] == nil {
		m.claimable[account] = new(big.Int)
	}
	m.claimable[account].Add(m.claimable[account], amount)
	m.credits[settlementID] = value
	return nil
}
func (m *Manager) Create(account string, message Message) (Record, error) {
	return m.create(account, message, time.Time{})
}

// CreateAt is the runtime entry point. Supplying the consensus/API clock makes
// expiry validation deterministic while keeping Create available for journal
// replay of historical records.
func (m *Manager) CreateAt(account string, message Message, now time.Time) (Record, error) {
	if now.IsZero() {
		return Record{}, errors.New("cashout creation time required")
	}
	return m.create(account, message, now)
}

func (m *Manager) create(account string, message Message, now time.Time) (Record, error) {
	if account == "" {
		return Record{}, errors.New("account required")
	}
	var err error
	message, err = CanonicalMessage(message)
	if err != nil {
		return Record{}, err
	}
	amount, ok := new(big.Int).SetString(message.Amount, 10)
	if !ok || amount.Sign() <= 0 {
		return Record{}, errors.New("invalid amount")
	}
	if !now.IsZero() && !now.Before(message.Expiry) {
		return Record{}, errors.New("cashout expiry must be in the future")
	}
	expected, err := CashoutID(message)
	if err != nil {
		return Record{}, err
	}
	if message.CashoutID == "" {
		message.CashoutID = expected
	} else if message.CashoutID != expected {
		return Record{}, errors.New("cashout ID mismatch")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.records[message.CashoutID]; ok {
		if existing.Account == account && existing.Message == message {
			return cloneRecord(existing), nil
		}
		return Record{}, ErrConflictingReplay
	}
	if existing := m.nonces[message.Nonce]; existing != "" {
		return Record{}, ErrNonceReplay
	}
	balance := m.claimable[account]
	if balance == nil || balance.Cmp(amount) < 0 {
		return Record{}, errors.New("insufficient claimable reward")
	}
	balance.Sub(balance, amount)
	record := Record{Account: account, Message: message, Status: Created, CreatedAt: now.UTC()}
	m.records[message.CashoutID] = record
	m.nonces[message.Nonce] = message.CashoutID
	return cloneRecord(record), nil
}
func (m *Manager) Vote(id, signer string, signature []byte, now time.Time) (Record, error) {
	return m.VoteAtomic(id, signer, signature, now, nil)
}

// ReplayVoteAtomic applies an attestation already ordered by L1. Signers race,
// so L1 can legitimately contain further valid attestations after the
// threshold was reached -- the threshold is a share of the stake, not a count,
// so how many that is depends on who signed. The attestation remains in the L1
// journal, while the materialized record preserves the exact signatures that
// crossed the threshold.
func (m *Manager) ReplayVoteAtomic(id, signer string, signature []byte, now time.Time, persist func(Record) error) (Record, error) {
	record, err := m.VoteAtomic(id, signer, signature, now, persist)
	if !errors.Is(err, ErrFinalizedReplay) {
		return record, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.records[id]
	if !ok {
		return Record{}, errors.New("cashout not found")
	}
	// Expired can mean either pre-threshold attestation expiry or a later
	// relayer expiry. Only a record that demonstrably reached quorum may use
	// this replay path.
	if !m.reachedThreshold(record.Signatures) {
		return Record{}, ErrFinalizedReplay
	}
	key, active := m.active[signer]
	if !active {
		return Record{}, errors.New("inactive signer")
	}
	digest, digestErr := Digest(record.Message)
	if digestErr != nil {
		return Record{}, digestErr
	}
	if !ed25519.Verify(key, digest, signature) {
		return Record{}, errors.New("bad signature")
	}
	for _, existing := range record.Signatures {
		if existing.Signer != signer {
			continue
		}
		return cloneRecord(record), nil
	}
	// Ordered replay has restored the key active at this exact journal position.
	// Verify the audit vote, then leave threshold-crossing evidence immutable.
	return cloneRecord(record), nil
}

// VoteAtomic commits a threshold-crossing attestation only after its durable
// publication side effects succeed. Earlier non-threshold votes remain normal
// L1 state, while a failed fourth vote can be retried without hidden mutation.
func (m *Manager) VoteAtomic(id, signer string, signature []byte, now time.Time, persist func(Record) error) (Record, error) {
	if now.IsZero() {
		return Record{}, errors.New("cashout attestation time required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.records[id]
	if !ok {
		return Record{}, errors.New("cashout not found")
	}
	finalized := record.Status == FinalizedL1
	if record.Status == SubmittedEVM || record.Status == ExecutedEVM || record.Status == FailedRetryable {
		return Record{}, ErrFinalizedReplay
	}
	if !finalized && record.Status != Created && record.Status != Attesting {
		return Record{}, errors.New("cashout no longer accepts attestations")
	}
	if !finalized && !now.Before(record.Message.Expiry) {
		record.Status = Expired
		record.FailedAt = notBefore(now.UTC(), record.CreatedAt)
		record.FailureCode = "cashout_attestation_expired"
		m.records[id] = record
		amount, _ := new(big.Int).SetString(record.Message.Amount, 10)
		if m.claimable[record.Account] == nil {
			m.claimable[record.Account] = new(big.Int)
		}
		m.claimable[record.Account].Add(m.claimable[record.Account], amount)
		return Record{}, errors.New("cashout expired")
	}
	key, ok := m.active[signer]
	if !ok {
		return Record{}, errors.New("inactive signer")
	}
	digest, err := Digest(record.Message)
	if err != nil {
		return Record{}, err
	}
	if !ed25519.Verify(key, digest, signature) {
		return Record{}, errors.New("bad signature")
	}
	for _, existing := range record.Signatures {
		if existing.Signer == signer {
			if string(existing.Value) == string(signature) {
				return cloneRecord(record), nil
			}
			return Record{}, errors.New("signer equivocation")
		}
	}
	if finalized {
		return Record{}, ErrFinalizedReplay
	}
	record.Signatures = append(record.Signatures, Signature{Signer: signer, Value: append([]byte(nil), signature...)})
	sort.Slice(record.Signatures, func(i, j int) bool { return record.Signatures[i].Signer < record.Signatures[j].Signer })
	record.Status = Attesting
	if m.reachedThreshold(record.Signatures) {
		record.Status = FinalizedL1
		record.FinalizedL1At = notBefore(now.UTC(), record.CreatedAt)
		if persist != nil {
			if err := persist(cloneRecord(record)); err != nil {
				return Record{}, err
			}
		}
	}
	m.records[id] = record
	return cloneRecord(record), nil
}
func (m *Manager) Get(id string) (Record, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, ok := m.records[id]
	return cloneRecord(r), ok
}
func (m *Manager) List() []Record {
	m.mu.RLock()
	ids := make([]string, 0, len(m.records))
	for id := range m.records {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]Record, 0, len(ids))
	for _, id := range ids {
		out = append(out, cloneRecord(m.records[id]))
	}
	m.mu.RUnlock()
	return out
}
func (m *Manager) MarkSubmitted(id string) error {
	return m.MarkSubmittedAtomic(id, nil)
}
func (m *Manager) MarkFailed(id string, retryable bool) error {
	return m.MarkFailedAtomic(id, retryable, nil)
}
func (m *Manager) MarkSubmittedAtomic(id string, persist func() error) error {
	return m.markAtomic(id, SubmittedEVM, time.Time{}, "", persist, FinalizedL1, FailedRetryable)
}
func (m *Manager) MarkFailedAtomic(id string, retryable bool, persist func() error) error {
	to := Expired
	code := "evm_transaction_failed"
	if retryable {
		to = FailedRetryable
		code = "evm_transaction_failed_retryable"
	}
	return m.markAtomic(id, to, time.Time{}, code, persist, SubmittedEVM)
}
func (m *Manager) MarkExecuted(id string) error {
	return m.MarkExecutedAtomic(id, nil)
}
func (m *Manager) MarkExecutedAtomic(id string, persist func() error) error {
	return m.markAtomic(id, ExecutedEVM, time.Time{}, "", persist, SubmittedEVM)
}

func (m *Manager) MarkSubmittedAtomicAt(id string, now time.Time, persist func() error) error {
	if now.IsZero() {
		return errors.New("cashout submission time required")
	}
	return m.markAtomic(id, SubmittedEVM, now, "", persist, FinalizedL1, FailedRetryable)
}

func (m *Manager) MarkFailedAtomicAt(id string, retryable bool, now time.Time, persist func() error) error {
	if now.IsZero() {
		return errors.New("cashout failure time required")
	}
	to, code := Expired, "evm_transaction_failed"
	if retryable {
		to, code = FailedRetryable, "evm_transaction_failed_retryable"
	}
	return m.markAtomic(id, to, now, code, persist, SubmittedEVM)
}

// ExpireAtomicAt terminates an unexecuted cashout only after its signed EVM
// deadline. The locked L1 reward is returned exactly once; the terminal status
// and refund are committed under the same manager lock as the persistence hook.
func (m *Manager) ExpireAtomicAt(id string, now time.Time, persist func() error) error {
	if now.IsZero() {
		return errors.New("cashout expiry time required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.records[id]
	if !ok {
		return errors.New("cashout not found")
	}
	if record.Status == Expired {
		if persist != nil {
			return persist()
		}
		return nil
	}
	if now.Before(record.Message.Expiry) {
		return errors.New("cashout has not expired")
	}
	switch record.Status {
	case Created, Attesting, FinalizedL1, SubmittedEVM, FailedRetryable:
	default:
		return errors.New("invalid cashout expiry transition")
	}
	amount, ok := new(big.Int).SetString(record.Message.Amount, 10)
	if !ok || amount.Sign() <= 0 {
		return errors.New("invalid locked cashout amount")
	}
	if persist != nil {
		if err := persist(); err != nil {
			return err
		}
	}
	if m.claimable[record.Account] == nil {
		m.claimable[record.Account] = new(big.Int)
	}
	m.claimable[record.Account].Add(m.claimable[record.Account], amount)
	record.Status = Expired
	record.FailedAt = notBefore(now.UTC(), record.CreatedAt, record.FinalizedL1At, record.SubmittedAt)
	record.FailureCode = FailureCashoutExpired
	m.records[id] = record
	return nil
}

func (m *Manager) MarkExecutedAtomicAt(id string, now time.Time, persist func() error) error {
	if now.IsZero() {
		return errors.New("cashout execution time required")
	}
	return m.markAtomic(id, ExecutedEVM, now, "", persist, SubmittedEVM)
}

func (m *Manager) markAtomic(id string, to Status, at time.Time, failureCode string, persist func() error, allowed ...Status) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.records[id]
	if !ok {
		return errors.New("cashout not found")
	}
	if record.Status == to {
		if persist != nil {
			return persist()
		}
		return nil
	}
	valid := false
	for _, status := range allowed {
		valid = valid || record.Status == status
	}
	if !valid {
		return errors.New("invalid cashout lifecycle transition")
	}
	if persist != nil {
		if err := persist(); err != nil {
			return err
		}
	}
	record.Status = to
	switch to {
	case SubmittedEVM:
		record.SubmittedAt = notBefore(at.UTC(), record.CreatedAt, record.FinalizedL1At, record.FailedAt)
	case ExecutedEVM:
		record.ExecutedAt = notBefore(at.UTC(), record.CreatedAt, record.FinalizedL1At, record.SubmittedAt)
	case FailedRetryable, Expired:
		record.FailedAt = notBefore(at.UTC(), record.CreatedAt, record.FinalizedL1At, record.SubmittedAt)
		record.FailureCode = failureCode
	}
	m.records[id] = record
	return nil
}

func notBefore(value time.Time, lowerBounds ...time.Time) time.Time {
	for _, lower := range lowerBounds {
		if !lower.IsZero() && value.Before(lower) {
			value = lower
		}
	}
	return value
}
func (m *Manager) Claimable(account string) *big.Int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.claimable[account] == nil {
		return new(big.Int)
	}
	return new(big.Int).Set(m.claimable[account])
}
func CashoutID(message Message) (string, error) {
	copy := normalizeMessageHex(message)
	copy.CashoutID = ""
	if err := validateMessage(copy, false); err != nil {
		return "", err
	}
	return rawCashoutID(copy)
}

func rawCashoutID(message Message) (string, error) {
	raw, err := canonicaljson.Marshal(struct {
		Domain  string  `json:"domain"`
		Message Message `json:"message"`
	}{"linkis/cashout-id/v1", message})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return "0x" + hex.EncodeToString(sum[:]), nil
}

// ValidateMessage validates a cashout request before its deterministic ID is
// assigned. It is exported so every state boundary (Coordinator, journal, and
// ABCI) applies the same validation rules.
func ValidateMessage(message Message) error {
	_, err := CanonicalMessage(message)
	return err
}

// CanonicalMessage normalizes all hex-encoded cashout fields to lowercase and
// verifies any supplied cashout_id against the normalized EIP-712 message.
func CanonicalMessage(message Message) (Message, error) {
	message = normalizeMessageHex(message)
	if err := validateMessage(message, false); err != nil {
		return Message{}, err
	}
	if message.CashoutID != "" {
		if !bytesLength(message.CashoutID, 32) {
			return Message{}, errors.New("invalid cashout ID")
		}
		expected, err := rawCashoutID(func() Message { value := message; value.CashoutID = ""; return value }())
		if err != nil || expected != message.CashoutID {
			return Message{}, errors.New("cashout ID mismatch")
		}
	}
	return message, nil
}

func cloneRecord(r Record) Record {
	r.Signatures = append([]Signature(nil), r.Signatures...)
	for i := range r.Signatures {
		r.Signatures[i].Value = append([]byte(nil), r.Signatures[i].Value...)
	}
	r.Voters = r.Voters[:0]
	for _, signature := range r.Signatures {
		r.Voters = append(r.Voters, signature.Signer)
	}
	return r
}

type Signature struct {
	Signer string
	Value  []byte
}

func Digest(m Message) ([]byte, error) {
	var err error
	m, err = CanonicalMessage(m)
	if err != nil {
		return nil, err
	}
	raw, err := canonicaljson.Marshal(struct {
		Domain  string  `json:"domain"`
		Message Message `json:"message"`
	}{"linkis/cashout/v1", m})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	return sum[:], nil
}

// Verify checks an attestation against signers that carry no stake record,
// which is the equal-weight case of VerifyWeighted.
func Verify(m Message, sigs []Signature, active map[string]ed25519.PublicKey, now time.Time) error {
	ids := make([]string, 0, len(active))
	for id := range active {
		ids = append(ids, id)
	}
	weights, err := quorum.EqualWeights(ids)
	if err != nil {
		return err
	}
	return VerifyWeighted(m, sigs, active, weights, now)
}

// VerifyWeighted checks an attestation and requires its signers to carry a
// strict two-thirds majority of the staked weight in weights.
func VerifyWeighted(m Message, sigs []Signature, active map[string]ed25519.PublicKey, weights *quorum.WeightSet, now time.Time) error {
	if weights == nil {
		return errors.New("cashout attestation weight set required")
	}
	canonical, err := CanonicalMessage(m)
	if err != nil {
		return err
	}
	if canonical.CashoutID == "" {
		return errors.New("invalid cashout ID")
	}
	m = canonical
	if !now.Before(m.Expiry) {
		return errors.New("attestation expired")
	}
	digest, err := Digest(m)
	if err != nil {
		return err
	}
	sigs = append([]Signature(nil), sigs...)
	sort.Slice(sigs, func(i, j int) bool { return sigs[i].Signer < sigs[j].Signer })
	signers := make([]string, 0, len(sigs))
	last := ""
	for _, sig := range sigs {
		if sig.Signer == last {
			return errors.New("duplicate signer")
		}
		last = sig.Signer
		key, ok := active[sig.Signer]
		if !ok || len(key) != ed25519.PublicKeySize || len(sig.Value) != ed25519.SignatureSize || !ed25519.Verify(key, digest, sig.Value) {
			return errors.New("inactive signer or bad signature")
		}
		signers = append(signers, sig.Signer)
	}
	if !weights.Reached(signers) {
		return errors.New("signature threshold not reached")
	}
	return nil
}

func validateMessage(message Message, requireID bool) error {
	amount, ok := new(big.Int).SetString(message.Amount, 10)
	if message.ProtocolVersion != "1" || message.SourceNetworkID == 0 || message.SourceL1Height <= 0 || !bytesLength(message.SourceAppHash, 32) || !nonZeroBytes(message.Recipient, 20) || !ok || amount.Sign() <= 0 || amount.BitLen() > 256 || message.Nonce == 0 || message.DestinationChainID == 0 || !nonZeroBytes(message.DestinationContract, 20) || message.Expiry.IsZero() {
		return errors.New("invalid cashout message")
	}
	if requireID {
		if !bytesLength(message.CashoutID, 32) {
			return errors.New("invalid cashout ID")
		}
		expected, err := CashoutID(message)
		if err != nil || expected != message.CashoutID {
			return errors.New("cashout ID mismatch")
		}
	}
	return nil
}

func bytesLength(value string, size int) bool {
	if !strings.HasPrefix(value, "0x") || len(value) != 2+size*2 {
		return false
	}
	raw, err := hex.DecodeString(value[2:])
	return err == nil && len(raw) == size
}

func nonZeroBytes(value string, size int) bool {
	if !bytesLength(value, size) {
		return false
	}
	for _, character := range value[2:] {
		if character != '0' {
			return true
		}
	}
	return false
}

func normalizeMessageHex(message Message) Message {
	message.SourceAppHash = strings.ToLower(message.SourceAppHash)
	message.CashoutID = strings.ToLower(message.CashoutID)
	message.Recipient = strings.ToLower(message.Recipient)
	message.DestinationContract = strings.ToLower(message.DestinationContract)
	return message
}
