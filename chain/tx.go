package chain

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/P-HOW/linkis/internal/canonicaljson"
)

// TxKind names a transaction. Each kind has exactly one Go type behind it with
// real fields and its own Validate method, rather than a shared bag of strings
// checked against a table of field names at runtime.
type TxKind string

const (
	// KindRegisterSeat claims or re-binds a seat in the voting set.
	KindRegisterSeat TxKind = "REGISTER_SEAT"
	// KindRemoveSeat gives a seat up.
	KindRemoveSeat TxKind = "REMOVE_SEAT"
)

// TxBody is the typed payload of a transaction. Validate checks everything
// that can be checked without state; the state machine checks the rest.
type TxBody interface {
	Kind() TxKind
	Validate() error
}

// Signer identifies who authorized a transaction, by key rather than by name.
//
// Naming the key means a signature can be checked with nothing but the
// transaction in hand — no registry lookup, no key-version bookkeeping, and no
// window in which a renamed or re-keyed actor makes old signatures ambiguous.
// Roles and permissions hang off the signer in state; identity does not.
type Signer string

const (
	ed25519Scheme = "ed25519:"
	evmScheme     = "evm:"
)

// Ed25519Signer builds a signer from an ed25519 public key.
func Ed25519Signer(pubkey ed25519.PublicKey) Signer {
	return Signer(ed25519Scheme + "0x" + hex.EncodeToString(pubkey))
}

// EVMSigner builds a signer from an EVM address.
func EVMSigner(address string) (Signer, error) {
	normalized, err := normalizeEVMAddress(address)
	if err != nil {
		return "", err
	}
	return Signer(evmScheme + normalized), nil
}

// Validate checks that the signer names a usable key.
func (s Signer) Validate() error {
	switch {
	case strings.HasPrefix(string(s), ed25519Scheme):
		_, err := s.ed25519Key()
		return err
	case strings.HasPrefix(string(s), evmScheme):
		_, err := normalizeEVMAddress(strings.TrimPrefix(string(s), evmScheme))
		return err
	default:
		return fmt.Errorf("signer %q must start with %q or %q", s, ed25519Scheme, evmScheme)
	}
}

// Short renders a signer for logs.
func (s Signer) Short() string {
	raw := string(s)
	if len(raw) > 22 {
		return raw[:22]
	}
	return raw
}

func (s Signer) ed25519Key() (ed25519.PublicKey, error) {
	trimmed := strings.TrimPrefix(string(s), ed25519Scheme)
	trimmed = strings.TrimPrefix(strings.TrimPrefix(trimmed, "0X"), "0x")
	if len(trimmed) != ed25519.PublicKeySize*2 {
		return nil, fmt.Errorf("ed25519 signer key must be %d hex characters, got %d",
			ed25519.PublicKeySize*2, len(trimmed))
	}
	raw, err := hex.DecodeString(strings.ToLower(trimmed))
	if err != nil {
		return nil, fmt.Errorf("ed25519 signer key is not hex: %w", err)
	}
	return ed25519.PublicKey(raw), nil
}

// Verify checks a signature over message against the signer's key.
//
// An EVM signer's message goes through EIP-191 framing, so an account holder
// can authorize a transaction with an ordinary wallet, and a signature
// produced here can never be replayed as an EVM transaction.
func (s Signer) Verify(message []byte, signature []byte) error {
	switch {
	case strings.HasPrefix(string(s), ed25519Scheme):
		key, err := s.ed25519Key()
		if err != nil {
			return err
		}
		if !ed25519.Verify(key, message, signature) {
			return fmt.Errorf("signature from %s does not verify", s.Short())
		}
		return nil
	case strings.HasPrefix(string(s), evmScheme):
		expected, err := normalizeEVMAddress(strings.TrimPrefix(string(s), evmScheme))
		if err != nil {
			return err
		}
		recovered, err := RecoverEVMAddress(PersonalDigest(message), signature)
		if err != nil {
			return err
		}
		if recovered != expected {
			return fmt.Errorf("signature recovers to %s, not %s", recovered, expected)
		}
		return nil
	default:
		return fmt.Errorf("signer %q uses an unknown scheme", s)
	}
}

// Tx is a transaction: who, what, and in what order.
//
// Nonce is per-signer and strictly increasing with no gaps, so a transaction
// cannot be replayed and two transactions from one signer cannot be reordered.
type Tx struct {
	Kind      TxKind          `json:"kind"`
	From      Signer          `json:"from"`
	Nonce     uint64          `json:"nonce"`
	Body      json.RawMessage `json:"body"`
	Signature Sig             `json:"signature"`
}

// txSignForm is the transaction without its signature.
type txSignForm struct {
	Body    json.RawMessage `json:"body"`
	ChainID string          `json:"chain_id"`
	From    Signer          `json:"from"`
	Kind    TxKind          `json:"kind"`
	Nonce   uint64          `json:"nonce"`
}

// SignBytes is the canonical message a signer signs. The body is canonicalized
// along with the envelope, so the same transaction submitted with different
// whitespace or key order produces the same signature and the same hash.
func (t Tx) SignBytes(chainID string) ([]byte, error) {
	return canonicaljson.Marshal(txSignForm{
		Body: t.Body, ChainID: chainID, From: t.From, Kind: t.Kind, Nonce: t.Nonce,
	})
}

// TxHash identifies a transaction.
//
// The hash is of the canonical encoding, which costs far more than hashing the
// raw fields; a transaction is hashed on arrival, on relay, on every execution
// and when its block commits. It is a fixed function of those raw fields, so
// one computed is kept under a digest of them (see txHashes).
func (t Tx) TxHash() (Hash, error) {
	key := t.rawKey()
	if digest, ok := txHashes.get(key); ok {
		return digest, nil
	}
	digest, err := HashOf(t)
	if err != nil {
		return Hash{}, err
	}
	txHashes.put(key, digest)
	return digest, nil
}

// NewTx builds and signs a transaction from a typed body.
func NewTx(chainID string, from Signer, nonce uint64, body TxBody, sign func([]byte) ([]byte, error)) (Tx, error) {
	if err := from.Validate(); err != nil {
		return Tx{}, err
	}
	if err := body.Validate(); err != nil {
		return Tx{}, err
	}
	encoded, err := canonicaljson.Marshal(body)
	if err != nil {
		return Tx{}, fmt.Errorf("encoding %s body: %w", body.Kind(), err)
	}
	tx := Tx{Kind: body.Kind(), From: from, Nonce: nonce, Body: encoded}
	message, err := tx.SignBytes(chainID)
	if err != nil {
		return Tx{}, err
	}
	signature, err := sign(message)
	if err != nil {
		return Tx{}, fmt.Errorf("signing %s: %w", body.Kind(), err)
	}
	tx.Signature = signature
	return tx, nil
}

// SignWithEd25519 adapts an ed25519 key to NewTx.
func SignWithEd25519(key ed25519.PrivateKey) func([]byte) ([]byte, error) {
	return func(message []byte) ([]byte, error) { return ed25519.Sign(key, message), nil }
}

// SignWithEVMKey adapts a secp256k1 key to NewTx, with EIP-191 framing.
func SignWithEVMKey(privateKey []byte) func([]byte) ([]byte, error) {
	return func(message []byte) ([]byte, error) {
		return SignEVMDigest(PersonalDigest(message), privateKey)
	}
}

// txBodies is the single place that knows which kinds exist. Adding a
// transaction means adding a type and one line here; there is no parallel
// table of field names, roles or key prefixes to keep in step.
var txBodies = map[TxKind]func() TxBody{
	KindRegisterSeat:           func() TxBody { return new(RegisterSeat) },
	KindRemoveSeat:             func() TxBody { return new(RemoveSeat) },
	KindReportEquivocation:     func() TxBody { return new(ReportEquivocation) },
	KindSetActor:               func() TxBody { return new(SetActor) },
	KindSetService:             func() TxBody { return new(SetService) },
	KindSetProvider:            func() TxBody { return new(SetProvider) },
	KindSetWorker:              func() TxBody { return new(SetWorker) },
	KindHeartbeat:              func() TxBody { return new(Heartbeat) },
	KindOpenSession:            func() TxBody { return new(OpenSession) },
	KindCloseSession:           func() TxBody { return new(CloseSession) },
	KindSubmitRequest:          func() TxBody { return new(SubmitRequest) },
	KindReserveExecution:       func() TxBody { return new(ReserveExecution) },
	KindResolveExecution:       func() TxBody { return new(ResolveExecution) },
	KindCancelRequest:          func() TxBody { return new(CancelRequest) },
	KindSubmitRating:           func() TxBody { return new(SubmitRating) },
	KindCommitCloseout:         func() TxBody { return new(CommitCloseout) },
	KindSettleRewards:          func() TxBody { return new(SettleRewards) },
	KindRequestCashout:         func() TxBody { return new(RequestCashout) },
	KindSignCashout:            func() TxBody { return new(SignCashout) },
	KindSetProtocolConfig:      func() TxBody { return new(SetProtocolConfig) },
	KindRequestRootPublication: func() TxBody { return new(RequestRootPublication) },
	KindSignRootPublication:    func() TxBody { return new(SignRootPublication) },
	KindRequestFreeze:          func() TxBody { return new(RequestFreeze) },
	KindSignFreeze:             func() TxBody { return new(SignFreeze) },
	KindRequestSeats:           func() TxBody { return new(RequestSeats) },
	KindSignSeats:              func() TxBody { return new(SignSeats) },
	KindPublishBenchmark:       func() TxBody { return new(PublishBenchmark) },
	KindPublishProfile:         func() TxBody { return new(PublishProfile) },
	KindProviderHeartbeat:      func() TxBody { return new(ProviderHeartbeat) },
	KindSignOff:                func() TxBody { return new(SignOff) },
	KindRequestService:         func() TxBody { return new(RequestService) },
	KindCompleteService:        func() TxBody { return new(CompleteService) },
	KindDeclineService:         func() TxBody { return new(DeclineService) },
	KindReviewService:          func() TxBody { return new(ReviewService) },
	KindVoteRules:              func() TxBody { return new(VoteRules) },
	KindSightStake:             func() TxBody { return new(SightStake) },
	KindSightProviders:         func() TxBody { return new(SightProviders) },
	KindSightPledges:           func() TxBody { return new(SightPledges) },
	KindSightEpochs:            func() TxBody { return new(SightEpochs) },
	KindChallengeService:       func() TxBody { return new(ChallengeService) },
	KindJudgeChallenge:         func() TxBody { return new(JudgeChallenge) },
	KindSignPenalty:            func() TxBody { return new(SignPenalty) },
}

// TxKinds lists every transaction this chain accepts.
func TxKinds() []TxKind {
	kinds := make([]TxKind, 0, len(txBodies))
	for kind := range txBodies {
		kinds = append(kinds, kind)
	}
	sort.Slice(kinds, func(i, j int) bool { return kinds[i] < kinds[j] })
	return kinds
}

// Decode reads the typed body and validates it.
func (t Tx) Decode() (TxBody, error) {
	construct, ok := txBodies[t.Kind]
	if !ok {
		return nil, fmt.Errorf("unknown transaction kind %q", t.Kind)
	}
	body := construct()
	decoder := json.NewDecoder(bytes.NewReader(t.Body))
	// An unknown field means the submitter believes something about this
	// transaction that this node does not. Refusing is the only safe reading:
	// accepting and ignoring it would apply a different transaction than the
	// one that was signed.
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(body); err != nil {
		return nil, fmt.Errorf("decoding %s body: %w", t.Kind, err)
	}
	if decoder.More() {
		return nil, fmt.Errorf("%s body carries trailing data", t.Kind)
	}
	if body.Kind() != t.Kind {
		return nil, fmt.Errorf("body of kind %s submitted as %s", body.Kind(), t.Kind)
	}
	if err := body.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", t.Kind, err)
	}
	return body, nil
}

// Check validates the envelope, the body and the signature, with no state.
func (t Tx) Check(chainID string) (TxBody, error) {
	if err := t.From.Validate(); err != nil {
		return nil, err
	}
	body, err := t.Decode()
	if err != nil {
		return nil, err
	}
	key := t.sigKey(chainID)
	if checkedSignatures.has(key) {
		return body, nil
	}
	message, err := t.SignBytes(chainID)
	if err != nil {
		return nil, err
	}
	if err := t.From.Verify(message, t.Signature); err != nil {
		return nil, err
	}
	checkedSignatures.add(key)
	return body, nil
}

// RegisterSeat claims a seat in the voting set, or re-binds an existing one.
//
// It is permissionless by design. Voting power comes from stake held on the
// asset layer, so admission is already governed by something costly; adding a
// second gate — a governance key, an operator step, an epoch boundary — would
// hand back the power that stake was supposed to carry, and is exactly what
// made the previous design unable to replace a lost key.
type RegisterSeat struct {
	// PubKey is the ed25519 consensus key, which is also the seat's identity.
	PubKey string `json:"pubkey"`
	// L2Address is the stake account this seat draws power from.
	L2Address string `json:"l2_address"`
	// Proof is a signature by L2Address over SeatBindingMessage. Without it a
	// seat could name any address and vote with a stranger's stake.
	Proof    Sig    `json:"proof"`
	Endpoint string `json:"endpoint"`
	Moniker  string `json:"moniker"`
}

func (RegisterSeat) Kind() TxKind { return KindRegisterSeat }

func (r RegisterSeat) Validate() error {
	if err := r.Seat().Validate(); err != nil {
		return err
	}
	if len(r.Proof) != EVMSignatureSize {
		return fmt.Errorf("stake binding proof must be %d bytes, got %d", EVMSignatureSize, len(r.Proof))
	}
	return nil
}

// Seat is the record this transaction installs.
func (r RegisterSeat) Seat() Seat {
	return Seat{PubKey: r.PubKey, L2Address: r.L2Address, Endpoint: r.Endpoint, Moniker: r.Moniker}.Normalized()
}

// VerifyBinding checks that the stake account consented to this seat.
func (r RegisterSeat) VerifyBinding(chainID string) error {
	seat := r.Seat()
	expected, err := normalizeEVMAddress(seat.L2Address)
	if err != nil {
		return err
	}
	message := SeatBindingMessage(chainID, seat.PubKey, expected)
	recovered, err := RecoverEVMAddress(PersonalDigest(message), r.Proof)
	if err != nil {
		return fmt.Errorf("stake binding proof: %w", err)
	}
	if recovered != expected {
		return fmt.Errorf("stake binding proof recovers to %s, not %s", recovered, expected)
	}
	return nil
}

// RemoveSeat gives up a seat. A seat can always leave: nothing it is doing is
// load-bearing once its power is out of the set.
type RemoveSeat struct {
	PubKey string `json:"pubkey"`
}

func (RemoveSeat) Kind() TxKind { return KindRemoveSeat }

func (r RemoveSeat) Validate() error {
	if _, err := (Seat{PubKey: r.PubKey}).VerifyKey(); err != nil {
		return err
	}
	return nil
}

// SeatID is the seat this transaction removes.
func (r RemoveSeat) SeatID() SeatID { return Seat{PubKey: r.PubKey}.Normalized().ID() }

var errNoTransactions = errors.New("no transactions")
