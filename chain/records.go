package chain

import (
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"unicode"
)

// Record key prefixes. An identifier goes into the key, so identifiers are
// checked for separators before they get here: an id containing a slash could
// otherwise be written to look like a record of another kind.
const (
	actorPrefix     = "actors/"
	servicePrefix   = "services/"
	providerPrefix  = "providers/"
	workerPrefix    = "workers/"
	heartbeatPrefix = "heartbeats/"
	sessionPrefix   = "sessions/"
	requestPrefix   = "requests/"
	executionPrefix = "executions/"
	ratingPrefix    = "ratings/"
	closeoutPrefix  = "closeouts/"
	rewardPrefix    = "rewards/"
	cashoutPrefix   = "cashouts/"
	benchmarkPrefix = "benchmarks/"
	configKey       = "protocol_config"
)

// Role is what an actor is allowed to be. Permissions are attached to roles,
// and roles to signers, so a key is the only thing that ever has to be proved.
type Role string

const (
	RoleCoordinator Role = "COORDINATOR"
	RoleGateway     Role = "GATEWAY"
	RoleProvider    Role = "PROVIDER"
	RoleWorker      Role = "WORKER"
	RoleIndexer     Role = "INDEXER"
	RoleRelayer     Role = "RELAYER"
	RoleAccount     Role = "ACCOUNT"
)

var knownRoles = map[Role]struct{}{
	RoleCoordinator: {}, RoleGateway: {}, RoleProvider: {},
	RoleWorker: {}, RoleIndexer: {}, RoleRelayer: {}, RoleAccount: {},
}

// Valid reports whether the role is one the chain knows.
func (r Role) Valid() bool { _, ok := knownRoles[r]; return ok }

// Actor binds a key to a role.
type Actor struct {
	ID     string `json:"id"`
	Signer Signer `json:"signer"`
	Role   Role   `json:"role"`
	Active bool   `json:"active"`
}

// Service is a kind of work the network offers.
type Service struct {
	ID            string `json:"id"`
	SchemaVersion string `json:"schema_version"`
	SchemaHash    Hash   `json:"schema_hash"`
	Active        bool   `json:"active"`
}

// Provider is an operator offering capacity against one or more services.
type Provider struct {
	ID                  string   `json:"id"`
	Operator            string   `json:"operator"`
	RewardAddress       string   `json:"reward_address"`
	ServiceIDs          []string `json:"service_ids"`
	Capabilities        []string `json:"capabilities"`
	ModelAliases        []string `json:"model_aliases"`
	Region              string   `json:"region"`
	Capacity            uint64   `json:"capacity"`
	Concurrency         uint64   `json:"concurrency"`
	EndpointFingerprint Hash     `json:"endpoint_fingerprint"`
	CostMetadataHash    Hash     `json:"cost_metadata_hash"`
	MetadataHash        Hash     `json:"metadata_hash"`
	Signer              Signer   `json:"signer"`
	Active              bool     `json:"active"`
}

// Worker is one execution slot belonging to providers.
type Worker struct {
	ID          string   `json:"id"`
	ProviderIDs []string `json:"provider_ids"`
	Signer      Signer   `json:"signer"`
	Capacity    uint64   `json:"capacity"`
	InFlight    uint64   `json:"in_flight"`
	Active      bool     `json:"active"`
}

// Liveness is the last heartbeat from a provider or worker.
type Liveness struct {
	Subject  string `json:"subject"`
	ID       string `json:"id"`
	At       int64  `json:"at"`
	Capacity uint64 `json:"capacity"`
	InFlight uint64 `json:"in_flight"`
}

// Session groups an account's requests.
type Session struct {
	ID        string `json:"id"`
	AccountID string `json:"account_id"`
	CreatedAt int64  `json:"created_at"`
	Closed    bool   `json:"closed"`
}

// RequestStatus is where a request has got to.
type RequestStatus string

const (
	RequestOpen      RequestStatus = "OPEN"
	RequestReserved  RequestStatus = "RESERVED"
	RequestAccepted  RequestStatus = "ACCEPTED"
	RequestCompleted RequestStatus = "COMPLETED"
	RequestCancelled RequestStatus = "CANCELLED"
	RequestClosed    RequestStatus = "CLOSED"
)

// Request is one unit of work asked for.
type Request struct {
	ID                 string        `json:"id"`
	AccountID          string        `json:"account_id"`
	SessionID          string        `json:"session_id"`
	ServiceID          string        `json:"service_id"`
	IdempotencyKeyHash Hash          `json:"idempotency_key_hash"`
	PromptHash         Hash          `json:"prompt_hash"`
	ParametersHash     Hash          `json:"parameters_hash"`
	MetadataHash       Hash          `json:"metadata_hash"`
	SettlementMode     string        `json:"settlement_mode"`
	Model              string        `json:"model"`
	MaxTokens          uint64        `json:"max_tokens"`
	PreferredProvider  string        `json:"preferred_provider"`
	Status             RequestStatus `json:"status"`
	ExecutionID        string        `json:"execution_id"`
	SubmittedAt        int64         `json:"submitted_at"`
	ReasonHash         Hash          `json:"reason_hash"`
}

// ExecutionStatus is where one attempt at a request has got to.
type ExecutionStatus string

const (
	ExecutionReserved  ExecutionStatus = "RESERVED"
	ExecutionAccepted  ExecutionStatus = "ACCEPTED"
	ExecutionRejected  ExecutionStatus = "REJECTED"
	ExecutionCompleted ExecutionStatus = "COMPLETED"
)

// Routing records which candidate set a reservation was drawn from, and the
// chain position that set was read at, so a routing decision can be re-derived
// and argued about after the fact.
type Routing struct {
	CandidateSetHash Hash   `json:"candidate_set_hash"`
	Height           uint64 `json:"height"`
	BlockHash        Hash   `json:"block_hash"`
	StateRoot        Hash   `json:"state_root"`
	ConfigVersion    uint64 `json:"config_version"`
}

// Execution is one attempt to serve a request.
type Execution struct {
	ID               string          `json:"id"`
	RequestID        string          `json:"request_id"`
	ProviderID       string          `json:"provider_id"`
	WorkerID         string          `json:"worker_id"`
	Routing          Routing         `json:"routing"`
	Attempt          uint64          `json:"attempt"`
	LeaseUntil       int64           `json:"lease_until"`
	Status           ExecutionStatus `json:"status"`
	OccurredAt       int64           `json:"occurred_at"`
	ReasonHash       Hash            `json:"reason_hash"`
	OutputHash       Hash            `json:"output_hash"`
	ResultHash       Hash            `json:"result_hash"`
	InputTokens      uint64          `json:"input_tokens"`
	OutputTokens     uint64          `json:"output_tokens"`
	FinishReason     string          `json:"finish_reason"`
	ReceiptPublicKey string          `json:"receipt_public_key"`
	ReceiptSignature Sig             `json:"receipt_signature"`
}

// Rating is an account's verdict on a request.
type Rating struct {
	RequestID string `json:"request_id"`
	AccountID string `json:"account_id"`
	Rating    uint64 `json:"rating"`
	RatedAt   int64  `json:"rated_at"`
}

// Closeout is the settled, billable record of a finished request.
type Closeout struct {
	RequestID      string `json:"request_id"`
	ServiceID      string `json:"service_id"`
	ProviderID     string `json:"provider_id"`
	WorkerID       string `json:"worker_id"`
	TerminalStatus string `json:"terminal_status"`
	CompletedAt    int64  `json:"completed_at"`
	EventChainHash Hash   `json:"event_chain_hash"`
	RecordHash     Hash   `json:"record_hash"`
	InputTokens    uint64 `json:"input_tokens"`
	OutputTokens   uint64 `json:"output_tokens"`
	Rating         uint64 `json:"rating"`
	WithinTimeout  bool   `json:"within_timeout"`
	AcceptedLate   bool   `json:"accepted_late"`
}

// RewardEpoch is a settled payout root.
//
// There is no propose/vote/finalize here, and that is the point: the record
// exists only inside a committed block, and a committed block already carries
// two thirds of the voting power. Re-running a quorum inside the state machine
// would be counting the same agreement twice.
type RewardEpoch struct {
	Epoch       uint64 `json:"epoch"`
	Root        Hash   `json:"root"`
	EntriesHash Hash   `json:"entries_hash"`
	SettledAt   int64  `json:"settled_at"`
}

// Cashout is a withdrawal to the asset layer.
//
// The signatures are collected rather than voted on: the asset-layer contract
// needs secp256k1 signatures over its own message format, which consensus keys
// cannot produce. Reaching the threshold is therefore a separate, mechanical
// step, not a second consensus.
type Cashout struct {
	ID        string `json:"id"`
	AccountID string `json:"account_id"`
	Recipient string `json:"recipient"`
	Amount    string `json:"amount"`
	Nonce     uint64 `json:"nonce"`
	// ProtocolVersion and SourceNetworkID are what the paying contract
	// insists on; they are carried rather than assumed so one chain can pay
	// out through more than one vault.
	ProtocolVersion     string `json:"protocol_version"`
	SourceNetworkID     uint64 `json:"source_network_id"`
	DestinationChainID  uint64 `json:"destination_chain_id"`
	DestinationContract string `json:"destination_contract"`
	Expiry              int64  `json:"expiry"`
	// SourceL1Height and SourceAppHash say which block of this chain
	// authorized the payment. They are filled in by execution, not by the
	// requester, so the attestation cannot claim an authority it does not
	// have.
	SourceL1Height uint64 `json:"source_l1_height"`
	SourceAppHash  Hash   `json:"source_app_hash"`
	// MessageID is the cashout's identifier as the paying contract sees it:
	// its bytes32 is the hash of the identifier this chain uses, because a
	// ULID is not 32 bytes.
	MessageID Hash `json:"message_id"`
	// MessageHash is the EIP-712 digest of all of the above, computed here
	// rather than supplied. A requester who could choose it could have a
	// quorum sign a payment other than the one on record.
	MessageHash Hash `json:"message_hash"`
	// Signatures are kept ordered by signing address, which is the order the
	// paying contract requires, so what is stored is what gets submitted.
	Signatures []CashoutSignature `json:"signatures"`
	Claimable  bool               `json:"claimable"`
	// StakeTotal is the asset-layer contract's whole staked total at the
	// anchor of the block that last counted signatures. It is recorded because
	// it is the denominator the paying contract divides by, so a cashout that
	// is not claimable says by how much rather than only that it is not.
	StakeTotal uint64 `json:"stake_total"`
}

// CashoutSignature is one seat's consent to a payment, from the asset-layer
// account whose stake gives that seat its weight.
type CashoutSignature struct {
	Seat      SeatID `json:"seat"`
	Address   string `json:"address"`
	Signature Sig    `json:"signature"`
	Power     uint64 `json:"power"`
}

// Benchmark is a published measurement digest.
type Benchmark struct {
	ID           string `json:"id"`
	Digest       Hash   `json:"digest"`
	StartedAt    int64  `json:"started_at"`
	CompletedAt  int64  `json:"completed_at"`
	SampleCount  uint64 `json:"sample_count"`
	ArtifactHash Hash   `json:"artifact_hash"`
}

// ProtocolConfig is the off-chain configuration this chain commits to.
type ProtocolConfig struct {
	Version    uint64 `json:"version"`
	ConfigHash Hash   `json:"config_hash"`
	UpdatedAt  int64  `json:"updated_at"`
}

// getRecord reads a typed record, reporting whether it was there.
func getRecord[T any](state *State, key string) (T, bool, error) {
	var value T
	raw, err := state.get(key)
	if err != nil {
		return value, false, err
	}
	if len(raw) == 0 {
		return value, false, nil
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return value, false, fmt.Errorf("decoding %s: %w", key, err)
	}
	return value, true, nil
}

// putRecord writes a typed record in canonical form.
func putRecord(state *State, key string, value any) error { return state.put(key, value) }

// identifier checks a value that will become part of a state key.
//
// A separator or a control character in an id would let one record be written
// where another kind is read. Length is bounded because every id ends up in a
// Merkle key, and an unbounded key is an unbounded proof.
// CashoutKey is where a cashout lives in state. Tools outside this package
// that read a cashout through a node's /state take the key from here, so the
// layout has one author.
func CashoutKey(id string) string { return cashoutPrefix + id }

func identifier(field, value string) error {
	if value == "" {
		return fmt.Errorf("%s is required", field)
	}
	if len(value) > 128 {
		return fmt.Errorf("%s is longer than 128 characters", field)
	}
	if strings.ContainsAny(value, "/\\") {
		return fmt.Errorf("%s must not contain a path separator", field)
	}
	for _, symbol := range value {
		if !unicode.IsPrint(symbol) || unicode.IsSpace(symbol) {
			return fmt.Errorf("%s must be printable with no spaces", field)
		}
	}
	return nil
}

// optionalIdentifier allows an empty value.
func optionalIdentifier(field, value string) error {
	if value == "" {
		return nil
	}
	return identifier(field, value)
}

// shortText checks a free-text field that is not a key.
func shortText(field, value string, limit int) error {
	if len(value) > limit {
		return fmt.Errorf("%s is longer than %d characters", field, limit)
	}
	return nil
}

// nameList checks a list that goes into a record rather than a key.
func nameList(field string, values []string, limit int) error {
	if len(values) > limit {
		return fmt.Errorf("%s holds more than %d entries", field, limit)
	}
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if err := identifier(field+" entry", value); err != nil {
			return err
		}
		if _, clash := seen[value]; clash {
			return fmt.Errorf("%s lists %q twice", field, value)
		}
		seen[value] = struct{}{}
	}
	return nil
}

// timestamp checks a unix-millisecond field.
func timestamp(field string, value int64) error {
	if value <= 0 {
		return fmt.Errorf("%s is required", field)
	}
	return nil
}

// decimalAmount checks a non-negative integer amount given as a decimal string.
func decimalAmount(field, value string) (*big.Int, error) {
	amount, ok := new(big.Int).SetString(value, 10)
	if !ok || amount.Sign() < 0 {
		return nil, fmt.Errorf("%s must be a non-negative decimal amount", field)
	}
	return amount, nil
}
