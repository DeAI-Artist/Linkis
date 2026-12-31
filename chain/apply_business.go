package chain

import (
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/P-HOW/linkis/internal/attestation"
	"github.com/P-HOW/linkis/internal/cashout"
)

// authorize resolves what the signer of a transaction is allowed to do.
//
// A signer's rights come from the actor registry, except that a seat may act
// as a coordinator. That exception is what makes the chain self-sufficient:
// the voting set is chosen by stake, so letting it administer the registry
// needs no outside authority and no key that someone has to keep.
//
// A failure here is the transaction's, not the block's. A signer can lose its
// role between a transaction being gossiped and being included, and a block
// that became invalid for that reason would be a denial of service against
// whoever was proposing.
func authorize(state *State, body TxBody, signer Signer, seats *SeatSet) error {
	restricted, limited := body.(authorized)
	role, known, err := roleOf(state, signer, seats)
	if err != nil {
		return err
	}
	if !known {
		return fmt.Errorf("signer %s holds no role on this chain", signer.Short())
	}
	if !limited {
		return nil
	}
	for _, allowed := range restricted.Roles() {
		if role == allowed {
			return nil
		}
	}
	return fmt.Errorf("a %s may not send %s", role, body.Kind())
}

// roleOf reports a signer's role.
func roleOf(state *State, signer Signer, seats *SeatSet) (Role, bool, error) {
	actor, found, err := getRecord[Actor](state, actorPrefix+string(signer))
	if err != nil {
		return "", false, err
	}
	if found && actor.Active {
		return actor.Role, true, nil
	}
	if seats != nil {
		if seat := seatOfSigner(signer); seat != "" && seats.Has(seat) {
			return RoleCoordinator, true, nil
		}
	}
	if found {
		return "", false, fmt.Errorf("actor %s is not active", actor.ID)
	}
	return "", false, nil
}

// seatOfSigner maps an ed25519 signer onto the seat id it would be.
func seatOfSigner(signer Signer) SeatID {
	key, err := signer.ed25519Key()
	if err != nil {
		return ""
	}
	return Ed25519Signer(key).seatID()
}

// seatID reinterprets an ed25519 signer as a seat identity. Both are the same
// key written two ways, and this is the single place that conversion happens.
func (s Signer) seatID() SeatID {
	key, err := s.ed25519Key()
	if err != nil {
		return ""
	}
	return Seat{PubKey: "0x" + hexString(key)}.Normalized().ID()
}

func hexString(raw []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, len(raw)*2)
	for _, b := range raw {
		out = append(out, digits[b>>4], digits[b&0x0f])
	}
	return string(out)
}

// applyBusinessTx dispatches a business transaction. Each handler checks
// everything first and writes afterwards, so a failure leaves no trace.
func applyBusinessTx(state *State, env txEnv, body TxBody) (error, bool) {
	switch payload := body.(type) {
	case *SetActor:
		return putRecord(state, actorPrefix+string(payload.Signer), payload.Record()), true

	case *SetService:
		return putRecord(state, servicePrefix+payload.ID, payload.Record()), true

	case *SetProvider:
		return applySetProvider(state, *payload), true

	case *SetWorker:
		return applySetWorker(state, *payload), true

	case *Heartbeat:
		return applyHeartbeat(state, *payload), true

	case *OpenSession:
		return applyOpenSession(state, *payload), true

	case *CloseSession:
		return applyCloseSession(state, *payload), true

	case *SubmitRequest:
		return applySubmitRequest(state, *payload), true

	case *ReserveExecution:
		return applyReserveExecution(state, *payload), true

	case *ResolveExecution:
		return applyResolveExecution(state, *payload), true

	case *CancelRequest:
		return applyCancelRequest(state, *payload), true

	case *SubmitRating:
		return applySubmitRating(state, *payload), true

	case *CommitCloseout:
		return applyCommitCloseout(state, *payload), true

	case *SettleRewards:
		return applySettleRewards(state, *payload), true

	case *RequestCashout:
		return applyRequestCashout(state, env, *payload), true

	case *SignCashout:
		return applySignCashout(state, env, *payload), true

	case *RequestRootPublication:
		return applyRequestRootPublication(state, env, *payload), true

	case *SignRootPublication:
		return applySignRootPublication(state, env, *payload), true

	case *SetProtocolConfig:
		return applySetProtocolConfig(state, *payload), true

	case *PublishBenchmark:
		return applyPublishBenchmark(state, *payload), true
	}
	return nil, false
}

func applySetProvider(state *State, body SetProvider) error {
	for _, id := range body.ServiceIDs {
		service, found, err := getRecord[Service](state, servicePrefix+id)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("service %s is not registered", id)
		}
		if !service.Active {
			return fmt.Errorf("service %s is not active", id)
		}
	}
	record, err := body.Record()
	if err != nil {
		return err
	}
	return putRecord(state, providerPrefix+body.ID, record)
}

func applySetWorker(state *State, body SetWorker) error {
	for _, id := range body.ProviderIDs {
		provider, found, err := getRecord[Provider](state, providerPrefix+id)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("provider %s is not registered", id)
		}
		if !provider.Active {
			return fmt.Errorf("provider %s is not active", id)
		}
	}
	return putRecord(state, workerPrefix+body.ID, body.Record())
}

func applyHeartbeat(state *State, body Heartbeat) error {
	switch body.Subject {
	case "PROVIDER":
		if _, found, err := getRecord[Provider](state, providerPrefix+body.ID); err != nil {
			return err
		} else if !found {
			return fmt.Errorf("provider %s is not registered", body.ID)
		}
	case "WORKER":
		if _, found, err := getRecord[Worker](state, workerPrefix+body.ID); err != nil {
			return err
		} else if !found {
			return fmt.Errorf("worker %s is not registered", body.ID)
		}
	}
	return putRecord(state, heartbeatPrefix+body.Subject+"/"+body.ID, body.Record())
}

func applyOpenSession(state *State, body OpenSession) error {
	if _, found, err := getRecord[Session](state, sessionPrefix+body.ID); err != nil {
		return err
	} else if found {
		return fmt.Errorf("session %s already exists", body.ID)
	}
	return putRecord(state, sessionPrefix+body.ID, Session{
		ID: body.ID, AccountID: body.AccountID, CreatedAt: body.CreatedAt,
	})
}

func applyCloseSession(state *State, body CloseSession) error {
	session, found, err := getRecord[Session](state, sessionPrefix+body.ID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("session %s does not exist", body.ID)
	}
	if session.Closed {
		return fmt.Errorf("session %s is already closed", body.ID)
	}
	session.Closed = true
	if err := putRecord(state, sessionPrefix+body.ID, session); err != nil {
		return err
	}
	return state.scheduleExpiry(expireSession, body.ID)
}

func applySubmitRequest(state *State, body SubmitRequest) error {
	if _, found, err := getRecord[Request](state, requestPrefix+body.ID); err != nil {
		return err
	} else if found {
		return fmt.Errorf("request %s already exists", body.ID)
	}
	session, found, err := getRecord[Session](state, sessionPrefix+body.SessionID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("session %s does not exist", body.SessionID)
	}
	if session.Closed {
		return fmt.Errorf("session %s is closed", body.SessionID)
	}
	if session.AccountID != body.AccountID {
		return fmt.Errorf("session %s belongs to another account", body.SessionID)
	}
	service, found, err := getRecord[Service](state, servicePrefix+body.ServiceID)
	if err != nil {
		return err
	}
	if !found || !service.Active {
		return fmt.Errorf("service %s is not available", body.ServiceID)
	}
	if body.PreferredProvider != "" {
		if _, found, err := getRecord[Provider](state, providerPrefix+body.PreferredProvider); err != nil {
			return err
		} else if !found {
			return fmt.Errorf("preferred provider %s is not registered", body.PreferredProvider)
		}
	}
	return putRecord(state, requestPrefix+body.ID, body.Record())
}

func applyReserveExecution(state *State, body ReserveExecution) error {
	request, found, err := getRecord[Request](state, requestPrefix+body.RequestID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("request %s does not exist", body.RequestID)
	}
	replaced := ""
	switch request.Status {
	case RequestOpen:
	case RequestReserved:
		replaced = request.ExecutionID
		// A retry is allowed, but it has to be a later attempt than the one it
		// replaces, so two coordinators cannot take turns reserving the same
		// request forever.
		previous, found, err := getRecord[Execution](state, executionPrefix+request.ExecutionID)
		if err != nil {
			return err
		}
		if found && body.Attempt <= previous.Attempt {
			return fmt.Errorf("request %s is already on attempt %d", body.RequestID, previous.Attempt)
		}
	default:
		return fmt.Errorf("request %s is %s and cannot be reserved", body.RequestID, request.Status)
	}
	if _, found, err := getRecord[Execution](state, executionPrefix+body.ExecutionID); err != nil {
		return err
	} else if found {
		return fmt.Errorf("execution %s already exists", body.ExecutionID)
	}
	provider, found, err := getRecord[Provider](state, providerPrefix+body.ProviderID)
	if err != nil {
		return err
	}
	if !found || !provider.Active {
		return fmt.Errorf("provider %s is not available", body.ProviderID)
	}
	worker, found, err := getRecord[Worker](state, workerPrefix+body.WorkerID)
	if err != nil {
		return err
	}
	if !found || !worker.Active {
		return fmt.Errorf("worker %s is not available", body.WorkerID)
	}
	belongs := false
	for _, id := range worker.ProviderIDs {
		if id == body.ProviderID {
			belongs = true
		}
	}
	if !belongs {
		return fmt.Errorf("worker %s does not belong to provider %s", body.WorkerID, body.ProviderID)
	}
	serves := false
	for _, id := range provider.ServiceIDs {
		if id == request.ServiceID {
			serves = true
		}
	}
	if !serves {
		return fmt.Errorf("provider %s does not serve service %s", body.ProviderID, request.ServiceID)
	}
	if err := putRecord(state, executionPrefix+body.ExecutionID, Execution{
		ID: body.ExecutionID, RequestID: body.RequestID, ProviderID: body.ProviderID,
		WorkerID: body.WorkerID, Routing: body.Routing, Attempt: body.Attempt,
		LeaseUntil: body.LeaseUntil, Status: ExecutionReserved,
	}); err != nil {
		return err
	}
	request.Status = RequestReserved
	request.ExecutionID = body.ExecutionID
	if err := putRecord(state, requestPrefix+body.RequestID, request); err != nil {
		return err
	}
	if replaced != "" {
		// The attempt this one replaces is finished with.
		return state.scheduleExpiry(expireExecution, replaced)
	}
	return nil
}

func applyResolveExecution(state *State, body ResolveExecution) error {
	execution, found, err := getRecord[Execution](state, executionPrefix+body.ExecutionID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("execution %s does not exist", body.ExecutionID)
	}
	if execution.RequestID != body.RequestID {
		return fmt.Errorf("execution %s belongs to request %s, not %s",
			body.ExecutionID, execution.RequestID, body.RequestID)
	}
	switch body.Status {
	case ExecutionAccepted, ExecutionRejected:
		if execution.Status != ExecutionReserved {
			return fmt.Errorf("execution %s is %s and cannot be %s",
				body.ExecutionID, execution.Status, body.Status)
		}
	case ExecutionCompleted:
		if execution.Status != ExecutionAccepted {
			return fmt.Errorf("execution %s is %s and must be accepted before it completes",
				body.ExecutionID, execution.Status)
		}
	}
	request, found, err := getRecord[Request](state, requestPrefix+body.RequestID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("request %s does not exist", body.RequestID)
	}

	execution.Status = body.Status
	execution.OccurredAt = body.OccurredAt
	execution.ReasonHash = body.ReasonHash
	execution.OutputHash = body.OutputHash
	execution.ResultHash = body.ResultHash
	execution.InputTokens = body.InputTokens
	execution.OutputTokens = body.OutputTokens
	execution.FinishReason = body.FinishReason
	execution.ReceiptPublicKey = body.ReceiptPublicKey
	execution.ReceiptSignature = body.ReceiptSignature
	if err := putRecord(state, executionPrefix+body.ExecutionID, execution); err != nil {
		return err
	}
	switch body.Status {
	case ExecutionAccepted:
		request.Status = RequestAccepted
	case ExecutionRejected:
		// The request goes back to being unassigned so it can be reserved
		// elsewhere. A rejection is not a failure of the request.
		request.Status = RequestOpen
		request.ExecutionID = ""
	case ExecutionCompleted:
		request.Status = RequestCompleted
	}
	if err := putRecord(state, requestPrefix+body.RequestID, request); err != nil {
		return err
	}
	if body.Status == ExecutionRejected {
		// A rejected attempt is finished with; the request goes on without it.
		return state.scheduleExpiry(expireExecution, body.ExecutionID)
	}
	return nil
}

func applyCancelRequest(state *State, body CancelRequest) error {
	request, found, err := getRecord[Request](state, requestPrefix+body.RequestID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("request %s does not exist", body.RequestID)
	}
	switch request.Status {
	case RequestOpen, RequestReserved, RequestAccepted:
	default:
		return fmt.Errorf("request %s is %s and cannot be cancelled", body.RequestID, request.Status)
	}
	request.Status = RequestCancelled
	request.ReasonHash = body.ReasonHash
	return putRecord(state, requestPrefix+body.RequestID, request)
}

func applySubmitRating(state *State, body SubmitRating) error {
	request, found, err := getRecord[Request](state, requestPrefix+body.RequestID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("request %s does not exist", body.RequestID)
	}
	if request.Status != RequestCompleted && request.Status != RequestClosed {
		return fmt.Errorf("request %s is %s and cannot be rated yet", body.RequestID, request.Status)
	}
	if _, found, err := getRecord[Rating](state, ratingPrefix+body.RequestID); err != nil {
		return err
	} else if found {
		return fmt.Errorf("request %s has already been rated", body.RequestID)
	}
	return putRecord(state, ratingPrefix+body.RequestID, Rating{
		RequestID: body.RequestID, AccountID: request.AccountID,
		Rating: body.Rating, RatedAt: body.RatedAt,
	})
}

func applyCommitCloseout(state *State, body CommitCloseout) error {
	request, found, err := getRecord[Request](state, requestPrefix+body.RequestID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("request %s does not exist", body.RequestID)
	}
	switch request.Status {
	case RequestCompleted, RequestCancelled:
	default:
		return fmt.Errorf("request %s is %s and has not finished", body.RequestID, request.Status)
	}
	if request.ServiceID != body.ServiceID {
		return fmt.Errorf("request %s is for service %s, not %s",
			body.RequestID, request.ServiceID, body.ServiceID)
	}
	if _, found, err := getRecord[Closeout](state, closeoutPrefix+body.RequestID); err != nil {
		return err
	} else if found {
		return fmt.Errorf("request %s has already been closed out", body.RequestID)
	}
	if err := putRecord(state, closeoutPrefix+body.RequestID, body.Record()); err != nil {
		return err
	}
	request.Status = RequestClosed
	if err := putRecord(state, requestPrefix+body.RequestID, request); err != nil {
		return err
	}
	// Its execution, rating and closeout go with it.
	return state.scheduleExpiry(expireRequest, body.RequestID)
}

func applySettleRewards(state *State, body SettleRewards) error {
	if _, found, err := getRecord[RewardEpoch](state, rewardKey(body.Epoch)); err != nil {
		return err
	} else if found {
		return fmt.Errorf("reward epoch %d is already settled", body.Epoch)
	}
	if body.Epoch > 1 {
		// Epochs settle in order with no gaps, so a payout root always has a
		// predecessor to be checked against.
		if _, found, err := getRecord[RewardEpoch](state, rewardKey(body.Epoch-1)); err != nil {
			return err
		} else if !found {
			return fmt.Errorf("reward epoch %d cannot settle before %d", body.Epoch, body.Epoch-1)
		}
	}
	return putRecord(state, rewardKey(body.Epoch), RewardEpoch{
		Epoch: body.Epoch, Root: body.Root, EntriesHash: body.EntriesHash, SettledAt: body.SettledAt,
	})
}

func rewardKey(epoch uint64) string { return fmt.Sprintf("%s%020d", rewardPrefix, epoch) }

// applyRequestCashout records a payment for the set to attest to, and fixes
// the digest the attestation will cover.
//
// The digest is computed here from the record's own fields and from the block
// doing the recording, never taken from the requester. A requester who could
// choose the digest could put a cashout on this chain's books and have two
// thirds of its voting power sign something else entirely -- a different
// amount, a different recipient, a different contract -- and the paying
// contract would accept it, because all the paying contract checks is that
// enough stake signed the digest it was handed.
func applyRequestCashout(state *State, env txEnv, body RequestCashout) error {
	if _, found, err := getRecord[Cashout](state, cashoutPrefix+body.ID); err != nil {
		return err
	} else if found {
		return fmt.Errorf("cashout %s already exists", body.ID)
	}
	record, err := body.Record()
	if err != nil {
		return err
	}
	record.SourceL1Height = env.height
	record.SourceAppHash = env.parent
	record.MessageID = HashBytes([]byte(record.ID))
	digest, err := cashoutDigest(record)
	if err != nil {
		return err
	}
	record.MessageHash = digest
	if err := putRecord(state, cashoutPrefix+body.ID, record); err != nil {
		return err
	}
	// Past its expiry the paying contract refuses it, and it refuses a
	// cashout id it has paid, so the record is only history after that.
	return state.scheduleExpiryFrom(expireCashout, body.ID, record.Expiry)
}

// cashoutDigest is the EIP-712 digest the paying contract will check, built
// with the repository's own attestation encoder so the two cannot drift.
func cashoutDigest(record Cashout) (Hash, error) {
	digest, err := attestation.CashoutDigest(cashout.Message{
		ProtocolVersion:     record.ProtocolVersion,
		SourceNetworkID:     record.SourceNetworkID,
		SourceL1Height:      int64(record.SourceL1Height),
		SourceAppHash:       record.SourceAppHash.String(),
		CashoutID:           record.MessageID.String(),
		Recipient:           record.Recipient,
		Amount:              record.Amount,
		Nonce:               record.Nonce,
		DestinationChainID:  record.DestinationChainID,
		DestinationContract: record.DestinationContract,
		Expiry:              time.UnixMilli(record.Expiry).UTC(),
	})
	if err != nil {
		return ZeroHash, fmt.Errorf("cashout digest: %w", err)
	}
	var out Hash
	copy(out[:], digest)
	return out, nil
}

func applySignCashout(state *State, env txEnv, body SignCashout) error {
	record, found, err := getRecord[Cashout](state, cashoutPrefix+body.CashoutID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("cashout %s does not exist", body.CashoutID)
	}
	if env.time > record.Expiry {
		return fmt.Errorf("cashout %s expired at %d", body.CashoutID, record.Expiry)
	}
	if env.seats == nil {
		return errors.New("the voting set is unknown")
	}
	seat, inSet := env.seats.Seat(body.Seat)
	if !inSet {
		return fmt.Errorf("seat %s holds no voting power, so its signature carries none", body.Seat.Short())
	}
	for _, existing := range record.Signatures {
		if existing.Seat == body.Seat {
			return fmt.Errorf("seat %s has already signed cashout %s", body.Seat.Short(), body.CashoutID)
		}
	}
	// The signature must come from the asset-layer address whose stake gives
	// this seat its weight. That ties withdrawal authority to the same stake
	// that confers voting power, rather than to a separate key set -- which
	// is also the only thing the paying contract can check for itself.
	recovered, err := RecoverEVMAddress(record.MessageHash[:], body.Signature)
	if err != nil {
		return fmt.Errorf("cashout signature: %w", err)
	}
	if recovered != seat.L2Address {
		return fmt.Errorf("cashout signature recovers to %s, not seat %s's stake account %s",
			recovered, body.Seat.Short(), seat.L2Address)
	}
	record.Signatures = append(record.Signatures, CashoutSignature{
		Seat: body.Seat, Address: recovered, Signature: body.Signature, Power: seat.Power,
	})
	// Ordered by signing address, because that is the order the paying
	// contract requires in order to tell two signatures apart. Storing them
	// any other way would leave the relayer to re-derive an order the chain
	// already knows.
	sort.Slice(record.Signatures, func(i, j int) bool {
		return record.Signatures[i].Address < record.Signatures[j].Address
	})

	var gathered uint64
	for _, signature := range record.Signatures {
		// Power is recounted against the current set, so a signature from a
		// seat that has since unstaked stops counting towards the threshold.
		if current := env.seats.Power(signature.Seat); current > 0 {
			gathered += min64(signature.Power, current)
		}
	}
	record.StakeTotal = env.stakeTotal
	record.Claimable = claimable(env, gathered)
	return putRecord(state, cashoutPrefix+body.CashoutID, record)
}

// claimable decides whether the gathered power is enough for the paying
// contract to act on, which is a stricter question than whether it decides
// here.
//
// This chain divides by the voting set's power. The contract divides by all
// the stake it holds, because a seat list is exactly what this architecture
// refuses to keep on the asset layer -- so stake sitting in an account with no
// seat raises the contract's bar above this chain's. Both have to be cleared
// before a cashout is called claimable, so the chain never attests a payment
// that would revert, and the shortfall is visible in state rather than in a
// failed transaction.
//
// A contract too old to state its total leaves the question unanswerable, and
// an unanswerable threshold is not a cleared one: nothing becomes claimable.
// That is the safe direction -- the alternative is attesting payments against
// a denominator nobody read.
func claimable(env txEnv, gathered uint64) bool {
	if !env.seats.Reached(gathered) {
		return false
	}
	if !env.stakeTotalKnown || env.stakeTotal == 0 {
		return false
	}
	// The same expression the contract evaluates, over the same units.
	return gathered >= env.stakeTotal*2/3+1
}

func min64(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}

func applySetProtocolConfig(state *State, body SetProtocolConfig) error {
	current, found, err := getRecord[ProtocolConfig](state, configKey)
	if err != nil {
		return err
	}
	if found && body.Version <= current.Version {
		return fmt.Errorf("configuration is already at version %d", current.Version)
	}
	return putRecord(state, configKey, ProtocolConfig{
		Version: body.Version, ConfigHash: body.ConfigHash, UpdatedAt: body.UpdatedAt,
	})
}

func applyPublishBenchmark(state *State, body PublishBenchmark) error {
	if _, found, err := getRecord[Benchmark](state, benchmarkPrefix+body.ID); err != nil {
		return err
	} else if found {
		return fmt.Errorf("benchmark %s has already been published", body.ID)
	}
	return putRecord(state, benchmarkPrefix+body.ID, body.Record())
}
