package chain

import (
	"errors"
	"fmt"
)

// The business transaction set.
//
// This is a deliberate collapse of the previous twenty-eight operations.
// Nine of those existed only to run a vote inside the state machine
// (observe/vote/finalize, three times over) and are gone: a committed block
// already carries two thirds of the voting power, so holding a second vote
// inside it counted the same agreement twice. Each Register/Update pair became
// one idempotent Set, because the two had identical fields and differed only
// in whether the record happened to exist. Accept, Reject and Complete became
// one ResolveExecution carrying a status, because they shared every field but
// the status. The generic append-an-event operation is gone: the block is a
// hash-linked, quorum-signed record, which is what an audit trail is.
const (
	KindSetActor          TxKind = "SET_ACTOR"
	KindSetService        TxKind = "SET_SERVICE"
	KindSetProvider       TxKind = "SET_PROVIDER"
	KindSetWorker         TxKind = "SET_WORKER"
	KindHeartbeat         TxKind = "HEARTBEAT"
	KindOpenSession       TxKind = "OPEN_SESSION"
	KindCloseSession      TxKind = "CLOSE_SESSION"
	KindSubmitRequest     TxKind = "SUBMIT_REQUEST"
	KindReserveExecution  TxKind = "RESERVE_EXECUTION"
	KindResolveExecution  TxKind = "RESOLVE_EXECUTION"
	KindCancelRequest     TxKind = "CANCEL_REQUEST"
	KindSubmitRating      TxKind = "SUBMIT_RATING"
	KindCommitCloseout    TxKind = "COMMIT_CLOSEOUT"
	KindSettleRewards     TxKind = "SETTLE_REWARDS"
	KindRequestCashout    TxKind = "REQUEST_CASHOUT"
	KindSignCashout       TxKind = "SIGN_CASHOUT"
	KindSetProtocolConfig TxKind = "SET_PROTOCOL_CONFIG"
	KindPublishBenchmark  TxKind = "PUBLISH_BENCHMARK"
)

// authorized is implemented by a body that only some roles may send. A body
// without it may be sent by any registered actor.
//
// Permissions live on the transaction type, next to the fields they protect,
// rather than in a table of role names kept somewhere else. A new transaction
// cannot be added with its permissions forgotten, because they are part of it.
type authorized interface {
	Roles() []Role
}

// SetActor registers or updates a key's role.
type SetActor struct {
	ID     string `json:"id"`
	Signer Signer `json:"signer"`
	Role   Role   `json:"role"`
	Active bool   `json:"active"`
}

func (SetActor) Kind() TxKind { return KindSetActor }
func (SetActor) Roles() []Role {
	return []Role{RoleCoordinator}
}

func (a SetActor) Validate() error {
	if err := identifier("actor id", a.ID); err != nil {
		return err
	}
	if err := a.Signer.Validate(); err != nil {
		return err
	}
	if !a.Role.Valid() {
		return fmt.Errorf("unknown role %q", a.Role)
	}
	return nil
}

// Record is the actor this transaction installs.
func (a SetActor) Record() Actor {
	return Actor{ID: a.ID, Signer: a.Signer, Role: a.Role, Active: a.Active}
}

// SetService registers or updates a kind of work the network offers.
type SetService struct {
	ID            string `json:"id"`
	SchemaVersion string `json:"schema_version"`
	SchemaHash    Hash   `json:"schema_hash"`
	Active        bool   `json:"active"`
}

func (SetService) Kind() TxKind  { return KindSetService }
func (SetService) Roles() []Role { return []Role{RoleCoordinator, RoleGateway} }

func (s SetService) Validate() error {
	if err := identifier("service id", s.ID); err != nil {
		return err
	}
	if err := identifier("schema version", s.SchemaVersion); err != nil {
		return err
	}
	if s.SchemaHash.IsZero() {
		return errors.New("service schema hash is required")
	}
	return nil
}

// Record is the service this transaction installs.
func (s SetService) Record() Service {
	return Service{ID: s.ID, SchemaVersion: s.SchemaVersion, SchemaHash: s.SchemaHash, Active: s.Active}
}

// SetProvider registers or updates an operator's offered capacity.
type SetProvider struct {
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

func (SetProvider) Kind() TxKind { return KindSetProvider }
func (SetProvider) Roles() []Role {
	return []Role{RoleCoordinator, RoleGateway, RoleProvider}
}

func (p SetProvider) Validate() error {
	if err := identifier("provider id", p.ID); err != nil {
		return err
	}
	if _, err := normalizeEVMAddress(p.Operator); err != nil {
		return fmt.Errorf("provider operator: %w", err)
	}
	if _, err := normalizeEVMAddress(p.RewardAddress); err != nil {
		return fmt.Errorf("provider reward address: %w", err)
	}
	if len(p.ServiceIDs) == 0 {
		return errors.New("a provider must offer at least one service")
	}
	if err := nameList("provider service ids", p.ServiceIDs, 64); err != nil {
		return err
	}
	if err := nameList("provider capabilities", p.Capabilities, 64); err != nil {
		return err
	}
	if err := nameList("provider model aliases", p.ModelAliases, 64); err != nil {
		return err
	}
	if err := shortText("provider region", p.Region, 64); err != nil {
		return err
	}
	if p.EndpointFingerprint.IsZero() {
		return errors.New("provider endpoint fingerprint is required")
	}
	if p.Capacity == 0 {
		return errors.New("a provider must offer some capacity")
	}
	if p.Concurrency == 0 || p.Concurrency > p.Capacity {
		return errors.New("provider concurrency must be between one and its capacity")
	}
	return p.Signer.Validate()
}

// Record is the provider this transaction installs.
func (p SetProvider) Record() (Provider, error) {
	operator, err := normalizeEVMAddress(p.Operator)
	if err != nil {
		return Provider{}, err
	}
	reward, err := normalizeEVMAddress(p.RewardAddress)
	if err != nil {
		return Provider{}, err
	}
	return Provider{
		ID: p.ID, Operator: operator, RewardAddress: reward,
		ServiceIDs: p.ServiceIDs, Capabilities: p.Capabilities, ModelAliases: p.ModelAliases,
		Region: p.Region, Capacity: p.Capacity, Concurrency: p.Concurrency,
		EndpointFingerprint: p.EndpointFingerprint, CostMetadataHash: p.CostMetadataHash,
		MetadataHash: p.MetadataHash, Signer: p.Signer, Active: p.Active,
	}, nil
}

// SetWorker registers or updates an execution slot.
type SetWorker struct {
	ID          string   `json:"id"`
	ProviderIDs []string `json:"provider_ids"`
	Signer      Signer   `json:"signer"`
	Capacity    uint64   `json:"capacity"`
	InFlight    uint64   `json:"in_flight"`
	Active      bool     `json:"active"`
}

func (SetWorker) Kind() TxKind { return KindSetWorker }
func (SetWorker) Roles() []Role {
	return []Role{RoleCoordinator, RoleGateway, RoleProvider, RoleWorker}
}

func (w SetWorker) Validate() error {
	if err := identifier("worker id", w.ID); err != nil {
		return err
	}
	if len(w.ProviderIDs) == 0 {
		return errors.New("a worker must belong to at least one provider")
	}
	if err := nameList("worker provider ids", w.ProviderIDs, 64); err != nil {
		return err
	}
	if w.Capacity == 0 {
		return errors.New("a worker must have some capacity")
	}
	if w.InFlight > w.Capacity {
		return errors.New("a worker cannot hold more work than its capacity")
	}
	return w.Signer.Validate()
}

// Record is the worker this transaction installs.
func (w SetWorker) Record() Worker {
	return Worker{ID: w.ID, ProviderIDs: w.ProviderIDs, Signer: w.Signer,
		Capacity: w.Capacity, InFlight: w.InFlight, Active: w.Active}
}

// Heartbeat reports that a provider or worker is still there.
type Heartbeat struct {
	Subject  string `json:"subject"`
	ID       string `json:"id"`
	At       int64  `json:"at"`
	Capacity uint64 `json:"capacity"`
	InFlight uint64 `json:"in_flight"`
}

func (Heartbeat) Kind() TxKind { return KindHeartbeat }
func (Heartbeat) Roles() []Role {
	return []Role{RoleCoordinator, RoleGateway, RoleProvider, RoleWorker}
}

func (h Heartbeat) Validate() error {
	switch h.Subject {
	case "PROVIDER", "WORKER":
	default:
		return fmt.Errorf("heartbeat subject must be PROVIDER or WORKER, got %q", h.Subject)
	}
	if err := identifier("heartbeat id", h.ID); err != nil {
		return err
	}
	return timestamp("heartbeat time", h.At)
}

// Record is the liveness entry this transaction installs.
func (h Heartbeat) Record() Liveness {
	return Liveness{Subject: h.Subject, ID: h.ID, At: h.At, Capacity: h.Capacity, InFlight: h.InFlight}
}

// OpenSession starts a session for an account.
type OpenSession struct {
	ID        string `json:"id"`
	AccountID string `json:"account_id"`
	CreatedAt int64  `json:"created_at"`
}

func (OpenSession) Kind() TxKind { return KindOpenSession }
func (OpenSession) Roles() []Role {
	return []Role{RoleCoordinator, RoleGateway, RoleAccount}
}

func (o OpenSession) Validate() error {
	if err := identifier("session id", o.ID); err != nil {
		return err
	}
	if err := identifier("account id", o.AccountID); err != nil {
		return err
	}
	return timestamp("session creation time", o.CreatedAt)
}

// CloseSession ends a session.
type CloseSession struct {
	ID string `json:"id"`
}

func (CloseSession) Kind() TxKind { return KindCloseSession }
func (CloseSession) Roles() []Role {
	return []Role{RoleCoordinator, RoleGateway, RoleAccount}
}

func (c CloseSession) Validate() error { return identifier("session id", c.ID) }

// SubmitRequest asks for work.
type SubmitRequest struct {
	ID                 string `json:"id"`
	AccountID          string `json:"account_id"`
	SessionID          string `json:"session_id"`
	ServiceID          string `json:"service_id"`
	IdempotencyKeyHash Hash   `json:"idempotency_key_hash"`
	PromptHash         Hash   `json:"prompt_hash"`
	ParametersHash     Hash   `json:"parameters_hash"`
	MetadataHash       Hash   `json:"metadata_hash"`
	SettlementMode     string `json:"settlement_mode"`
	Model              string `json:"model"`
	MaxTokens          uint64 `json:"max_tokens"`
	PreferredProvider  string `json:"preferred_provider"`
	SubmittedAt        int64  `json:"submitted_at"`
}

func (SubmitRequest) Kind() TxKind { return KindSubmitRequest }
func (SubmitRequest) Roles() []Role {
	return []Role{RoleCoordinator, RoleGateway, RoleAccount}
}

func (r SubmitRequest) Validate() error {
	if err := identifier("request id", r.ID); err != nil {
		return err
	}
	if err := identifier("account id", r.AccountID); err != nil {
		return err
	}
	if err := identifier("session id", r.SessionID); err != nil {
		return err
	}
	if err := identifier("service id", r.ServiceID); err != nil {
		return err
	}
	if err := optionalIdentifier("preferred provider", r.PreferredProvider); err != nil {
		return err
	}
	if r.IdempotencyKeyHash.IsZero() {
		return errors.New("request idempotency key hash is required")
	}
	if r.PromptHash.IsZero() {
		return errors.New("request prompt hash is required")
	}
	switch r.SettlementMode {
	case "", "PREPAID", "POSTPAID":
	default:
		return fmt.Errorf("settlement mode must be PREPAID or POSTPAID, got %q", r.SettlementMode)
	}
	if err := shortText("model", r.Model, 128); err != nil {
		return err
	}
	return timestamp("request submission time", r.SubmittedAt)
}

// Record is the request this transaction opens.
func (r SubmitRequest) Record() Request {
	mode := r.SettlementMode
	if mode == "" {
		mode = "POSTPAID"
	}
	return Request{
		ID: r.ID, AccountID: r.AccountID, SessionID: r.SessionID, ServiceID: r.ServiceID,
		IdempotencyKeyHash: r.IdempotencyKeyHash, PromptHash: r.PromptHash,
		ParametersHash: r.ParametersHash, MetadataHash: r.MetadataHash,
		SettlementMode: mode, Model: r.Model, MaxTokens: r.MaxTokens,
		PreferredProvider: r.PreferredProvider, Status: RequestOpen, SubmittedAt: r.SubmittedAt,
	}
}

// ReserveExecution assigns a request to a provider and worker.
type ReserveExecution struct {
	RequestID   string  `json:"request_id"`
	ExecutionID string  `json:"execution_id"`
	ProviderID  string  `json:"provider_id"`
	WorkerID    string  `json:"worker_id"`
	Routing     Routing `json:"routing"`
	Attempt     uint64  `json:"attempt"`
	LeaseUntil  int64   `json:"lease_until"`
}

func (ReserveExecution) Kind() TxKind { return KindReserveExecution }
func (ReserveExecution) Roles() []Role {
	return []Role{RoleCoordinator, RoleGateway}
}

func (r ReserveExecution) Validate() error {
	if err := identifier("request id", r.RequestID); err != nil {
		return err
	}
	if err := identifier("execution id", r.ExecutionID); err != nil {
		return err
	}
	if err := identifier("provider id", r.ProviderID); err != nil {
		return err
	}
	if err := identifier("worker id", r.WorkerID); err != nil {
		return err
	}
	if r.Routing.CandidateSetHash.IsZero() {
		return errors.New("a reservation must name the candidate set it was drawn from")
	}
	if r.Routing.Height == 0 {
		return errors.New("a reservation must name the height its candidate set was read at")
	}
	if r.Attempt == 0 {
		return errors.New("attempt numbering starts at one")
	}
	return timestamp("lease expiry", r.LeaseUntil)
}

// ResolveExecution reports what happened to a reservation.
//
// It replaces the separate accept, reject and complete operations, which
// carried the same fields and differed only in the status they wrote.
type ResolveExecution struct {
	RequestID        string          `json:"request_id"`
	ExecutionID      string          `json:"execution_id"`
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

func (ResolveExecution) Kind() TxKind { return KindResolveExecution }
func (ResolveExecution) Roles() []Role {
	return []Role{RoleCoordinator, RoleGateway, RoleWorker}
}

func (r ResolveExecution) Validate() error {
	if err := identifier("request id", r.RequestID); err != nil {
		return err
	}
	if err := identifier("execution id", r.ExecutionID); err != nil {
		return err
	}
	switch r.Status {
	case ExecutionAccepted, ExecutionRejected:
	case ExecutionCompleted:
		if r.OutputHash.IsZero() {
			return errors.New("a completed execution must carry an output hash")
		}
		if r.ResultHash.IsZero() {
			return errors.New("a completed execution must carry a result hash")
		}
		if err := shortText("finish reason", r.FinishReason, 64); err != nil {
			return err
		}
		if r.ReceiptPublicKey != "" && len(r.ReceiptSignature) == 0 {
			return errors.New("a receipt key with no signature proves nothing")
		}
	default:
		return fmt.Errorf("status must be ACCEPTED, REJECTED or COMPLETED, got %q", r.Status)
	}
	return timestamp("resolution time", r.OccurredAt)
}

// CancelRequest withdraws a request.
type CancelRequest struct {
	RequestID   string `json:"request_id"`
	ReasonHash  Hash   `json:"reason_hash"`
	CancelledAt int64  `json:"cancelled_at"`
}

func (CancelRequest) Kind() TxKind { return KindCancelRequest }
func (CancelRequest) Roles() []Role {
	return []Role{RoleCoordinator, RoleGateway, RoleAccount}
}

func (c CancelRequest) Validate() error {
	if err := identifier("request id", c.RequestID); err != nil {
		return err
	}
	return timestamp("cancellation time", c.CancelledAt)
}

// SubmitRating records an account's verdict.
type SubmitRating struct {
	RequestID string `json:"request_id"`
	Rating    uint64 `json:"rating"`
	RatedAt   int64  `json:"rated_at"`
}

func (SubmitRating) Kind() TxKind { return KindSubmitRating }
func (SubmitRating) Roles() []Role {
	return []Role{RoleCoordinator, RoleGateway, RoleAccount}
}

func (r SubmitRating) Validate() error {
	if err := identifier("request id", r.RequestID); err != nil {
		return err
	}
	if r.Rating < 1 || r.Rating > 5 {
		return errors.New("a rating runs from one to five")
	}
	return timestamp("rating time", r.RatedAt)
}

// CommitCloseout settles a finished request into its billable record.
type CommitCloseout struct {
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

func (CommitCloseout) Kind() TxKind { return KindCommitCloseout }
func (CommitCloseout) Roles() []Role {
	return []Role{RoleCoordinator, RoleGateway}
}

func (c CommitCloseout) Validate() error {
	if err := identifier("request id", c.RequestID); err != nil {
		return err
	}
	if err := identifier("service id", c.ServiceID); err != nil {
		return err
	}
	if err := optionalIdentifier("provider id", c.ProviderID); err != nil {
		return err
	}
	if err := optionalIdentifier("worker id", c.WorkerID); err != nil {
		return err
	}
	switch c.TerminalStatus {
	case "COMPLETED", "CANCELLED", "FAILED", "TIMEOUT":
	default:
		return fmt.Errorf("terminal status must be COMPLETED, CANCELLED, FAILED or TIMEOUT, got %q", c.TerminalStatus)
	}
	if c.RecordHash.IsZero() {
		return errors.New("a closeout must carry its record hash")
	}
	if c.Rating > 5 {
		return errors.New("a rating runs from one to five")
	}
	return timestamp("completion time", c.CompletedAt)
}

// Record is the closeout this transaction settles.
func (c CommitCloseout) Record() Closeout {
	return Closeout{
		RequestID: c.RequestID, ServiceID: c.ServiceID, ProviderID: c.ProviderID,
		WorkerID: c.WorkerID, TerminalStatus: c.TerminalStatus, CompletedAt: c.CompletedAt,
		EventChainHash: c.EventChainHash, RecordHash: c.RecordHash,
		InputTokens: c.InputTokens, OutputTokens: c.OutputTokens, Rating: c.Rating,
		WithinTimeout: c.WithinTimeout, AcceptedLate: c.AcceptedLate,
	}
}

// SettleRewards records a payout root as final.
type SettleRewards struct {
	Epoch       uint64 `json:"epoch"`
	Root        Hash   `json:"root"`
	EntriesHash Hash   `json:"entries_hash"`
	SettledAt   int64  `json:"settled_at"`
}

func (SettleRewards) Kind() TxKind  { return KindSettleRewards }
func (SettleRewards) Roles() []Role { return []Role{RoleCoordinator} }

func (s SettleRewards) Validate() error {
	if s.Epoch == 0 {
		return errors.New("reward epochs are numbered from one")
	}
	if s.Root.IsZero() {
		return errors.New("a reward epoch must carry its payout root")
	}
	return timestamp("settlement time", s.SettledAt)
}

// RequestCashout asks for a withdrawal to the asset layer.
type RequestCashout struct {
	ID                  string `json:"id"`
	AccountID           string `json:"account_id"`
	Recipient           string `json:"recipient"`
	Amount              string `json:"amount"`
	Nonce               uint64 `json:"nonce"`
	ProtocolVersion     string `json:"protocol_version"`
	SourceNetworkID     uint64 `json:"source_network_id"`
	DestinationChainID  uint64 `json:"destination_chain_id"`
	DestinationContract string `json:"destination_contract"`
	Expiry              int64  `json:"expiry"`
}

func (RequestCashout) Kind() TxKind { return KindRequestCashout }
func (RequestCashout) Roles() []Role {
	return []Role{RoleCoordinator, RoleGateway}
}

func (c RequestCashout) Validate() error {
	if err := identifier("cashout id", c.ID); err != nil {
		return err
	}
	if err := identifier("account id", c.AccountID); err != nil {
		return err
	}
	if _, err := normalizeEVMAddress(c.Recipient); err != nil {
		return fmt.Errorf("cashout recipient: %w", err)
	}
	if _, err := normalizeEVMAddress(c.DestinationContract); err != nil {
		return fmt.Errorf("cashout destination contract: %w", err)
	}
	amount, err := decimalAmount("cashout amount", c.Amount)
	if err != nil {
		return err
	}
	if amount.Sign() == 0 {
		return errors.New("a cashout must move something")
	}
	if c.DestinationChainID == 0 {
		return errors.New("a cashout must name the chain it pays out on")
	}
	if _, err := decimalAmount("cashout protocol version", c.ProtocolVersion); err != nil {
		return err
	}
	if c.SourceNetworkID == 0 {
		return errors.New("a cashout must name the network it comes from")
	}
	return timestamp("cashout expiry", c.Expiry)
}

// Record is the cashout this transaction opens.
func (c RequestCashout) Record() (Cashout, error) {
	recipient, err := normalizeEVMAddress(c.Recipient)
	if err != nil {
		return Cashout{}, err
	}
	contract, err := normalizeEVMAddress(c.DestinationContract)
	if err != nil {
		return Cashout{}, err
	}
	return Cashout{
		ID: c.ID, AccountID: c.AccountID, Recipient: recipient, Amount: c.Amount,
		Nonce: c.Nonce, ProtocolVersion: c.ProtocolVersion, SourceNetworkID: c.SourceNetworkID,
		DestinationChainID: c.DestinationChainID, DestinationContract: contract,
		Expiry: c.Expiry,
	}, nil
}

// SignCashout contributes one seat's asset-layer signature to a withdrawal.
//
// These are secp256k1 signatures over the withdrawal contract's own message,
// which consensus keys cannot produce. Collecting them is mechanical, not a
// second consensus: the decision was made when the cashout was committed.
type SignCashout struct {
	CashoutID string `json:"cashout_id"`
	// Seat is the consensus key whose stake-bound asset-layer address signed.
	Seat      SeatID `json:"seat"`
	Signature Sig    `json:"signature"`
}

func (SignCashout) Kind() TxKind  { return KindSignCashout }
func (SignCashout) Roles() []Role { return []Role{RoleCoordinator} }

func (s SignCashout) Validate() error {
	if err := identifier("cashout id", s.CashoutID); err != nil {
		return err
	}
	if _, err := (Seat{PubKey: string(s.Seat)}).VerifyKey(); err != nil {
		return fmt.Errorf("cashout signer seat: %w", err)
	}
	if len(s.Signature) != EVMSignatureSize {
		return fmt.Errorf("cashout signature must be %d bytes, got %d", EVMSignatureSize, len(s.Signature))
	}
	return nil
}

// SetProtocolConfig commits to an off-chain configuration.
type SetProtocolConfig struct {
	Version    uint64 `json:"version"`
	ConfigHash Hash   `json:"config_hash"`
	UpdatedAt  int64  `json:"updated_at"`
}

func (SetProtocolConfig) Kind() TxKind  { return KindSetProtocolConfig }
func (SetProtocolConfig) Roles() []Role { return []Role{RoleCoordinator} }

func (c SetProtocolConfig) Validate() error {
	if c.Version == 0 {
		return errors.New("configuration versions are numbered from one")
	}
	if c.ConfigHash.IsZero() {
		return errors.New("a configuration must carry its hash")
	}
	return timestamp("configuration time", c.UpdatedAt)
}

// PublishBenchmark records a measurement digest.
type PublishBenchmark struct {
	ID           string `json:"id"`
	Digest       Hash   `json:"digest"`
	StartedAt    int64  `json:"started_at"`
	CompletedAt  int64  `json:"completed_at"`
	SampleCount  uint64 `json:"sample_count"`
	ArtifactHash Hash   `json:"artifact_hash"`
}

func (PublishBenchmark) Kind() TxKind { return KindPublishBenchmark }
func (PublishBenchmark) Roles() []Role {
	return []Role{RoleCoordinator, RoleGateway, RoleIndexer}
}

func (b PublishBenchmark) Validate() error {
	if err := identifier("benchmark id", b.ID); err != nil {
		return err
	}
	if b.Digest.IsZero() {
		return errors.New("a benchmark must carry its digest")
	}
	if err := timestamp("benchmark start", b.StartedAt); err != nil {
		return err
	}
	if err := timestamp("benchmark completion", b.CompletedAt); err != nil {
		return err
	}
	if b.CompletedAt < b.StartedAt {
		return errors.New("a benchmark cannot finish before it starts")
	}
	if b.SampleCount == 0 {
		return errors.New("a benchmark must have sampled something")
	}
	return nil
}

// Record is the benchmark this transaction publishes.
func (b PublishBenchmark) Record() Benchmark {
	return Benchmark{ID: b.ID, Digest: b.Digest, StartedAt: b.StartedAt,
		CompletedAt: b.CompletedAt, SampleCount: b.SampleCount, ArtifactHash: b.ArtifactHash}
}
