package chain

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/P-HOW/linkis/internal/l1store"
)

// rolelessBacklog is how many transactions a key with no standing here -- no
// seat, no active role -- may have waiting. The only things such a key can do
// are claim a seat or report an equivocation, and neither comes in bursts.
const rolelessBacklog = 4

// admission decides whether a transaction from outside may take a slot in the
// pool. Transactions carry no fee, so the pool is all that stands between a
// key that costs nothing to make and the block space the seats need for their
// own signatures. A transaction is refused if it could only sit there: its
// nonce spent or further ahead than its signer may queue, or it comes from a
// key with no standing and is not one of the two kinds such a key may send.
func admission(tx Tx, body TxBody, committed uint64, standing bool, waiting, perSigner int) error {
	if tx.Nonce < committed {
		return fmt.Errorf("nonce %d is spent: %s is at %d", tx.Nonce, tx.From.Short(), committed)
	}
	if tx.Nonce >= committed+uint64(perSigner) {
		return fmt.Errorf("nonce %d is more than %d past %s's next nonce %d", tx.Nonce, perSigner, tx.From.Short(), committed)
	}
	if standing {
		return nil
	}
	switch body.(type) {
	case *RegisterSeat, *ReportEquivocation:
	default:
		return fmt.Errorf("%s holds no seat or role on this chain, so it may only claim a seat or report an equivocation", tx.From.Short())
	}
	if waiting >= rolelessBacklog {
		return fmt.Errorf("%w: %s has no standing here and already has %d transactions waiting", ErrSignerBacklog, tx.From.Short(), waiting)
	}
	return nil
}

// admit applies admission against committed state: what has been decided, not
// what a staged proposal might still change.
func (n *Node) admit(tx Tx) error {
	body, err := tx.Check(n.config.Genesis.Params.ChainID)
	if err != nil {
		return err
	}
	view, err := n.store.ViewAt(0)
	if err != nil {
		return err
	}
	committed := uint64(0)
	raw, err := view.Get([]byte(noncePrefix + string(tx.From)))
	if err != nil {
		return err
	}
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &committed); err != nil {
			return fmt.Errorf("decoding %s's nonce: %w", tx.From.Short(), err)
		}
	}
	standing := false
	n.mu.RLock()
	seats := n.parents
	n.mu.RUnlock()
	if seats == nil {
		// Not caught up enough to know the voting set: do not turn a seat
		// away on that account.
		standing = true
	} else if seat := seatOfSigner(tx.From); seat != "" && seats.Has(seat) {
		standing = true
	}
	if !standing {
		raw, err := view.Get([]byte(actorPrefix + string(tx.From)))
		if err != nil {
			return err
		}
		if len(raw) != 0 {
			var actor Actor
			if err := json.Unmarshal(raw, &actor); err != nil {
				return fmt.Errorf("decoding actor %s: %w", tx.From.Short(), err)
			}
			standing = actor.Active
		}
	}
	known, err := marketStanding(view, n.config.Genesis.market(), tx, body)
	if err != nil {
		return err
	}
	if challenge, ok := body.(*ChallengeService); ok {
		if err := couldChallenge(view, n.config.Genesis.Params.ChainID, tx.From, *challenge); err != nil {
			return err
		}
	}
	return admission(tx, body, committed, standing || known, n.mempool.Waiting(tx.From), n.mempool.PerSigner())
}

// marketStanding decides who may put a market transaction in the pool: the
// service key of a provider with a bond, for what a provider sends, and a
// wallet with bandwidth, for what a client sends. Both have LINKIS locked on
// the asset layer, so neither costs nothing to make. It also turns away what
// could only fail, before it takes up block space.
func marketStanding(view *l1store.CommittedView, schedule *MarketSchedule, tx Tx, body TxBody) (bool, error) {
	if schedule == nil {
		schedule = &MarketSchedule{} // no market here; what follows says so
	}
	provider := ""
	holder := func(id Hash) error {
		job, found, err := committedRecord[Job](view, jobKey(id))
		if err != nil {
			return err
		}
		if !found || job.Status != JobAssigned {
			return fmt.Errorf("request %s is not waiting to be completed", id.Short())
		}
		provider = job.Provider
		return nil
	}
	switch payload := body.(type) {
	case *PublishProfile:
		provider = payload.Provider
	case *ProviderHeartbeat:
		provider = payload.Provider
	case *SignOff:
		provider = payload.Provider
	case *CompleteService:
		if err := holder(payload.Request); err != nil {
			return false, err
		}
	case *DeclineService:
		if err := holder(payload.Request); err != nil {
			return false, err
		}
	case *RequestService, *ReviewService, *ChallengeService:
		client, err := clientOf(tx.From)
		if err != nil {
			return false, err
		}
		standing, err := clientStanding(view, *schedule, client, time.Now().UnixMilli())
		if err != nil {
			return false, err
		}
		if standing.Units == 0 {
			return false, fmt.Errorf("%s has no bandwidth: it has staked nothing this chain has seen", client)
		}
		if err := couldApply(view, client, standing, body); err != nil {
			return false, err
		}
	case *VoteRules:
	default:
		return false, nil
	}
	if _, open, err := committedRecord[marketClock](view, marketClockKey); err != nil {
		return false, err
	} else if !open {
		return false, fmt.Errorf("%s: the service market is not open yet", body.Kind())
	}
	if provider == "" {
		_, vote := body.(*VoteRules)
		return !vote, nil
	}
	operator, found, err := committedRecord[Operator](view, operatorPrefix+provider)
	if err != nil {
		return false, err
	}
	if !found || operator.Leaving {
		return false, fmt.Errorf("provider %s has no bond on the asset layer that this chain has seen", provider)
	}
	if tx.From != Signer(ed25519Scheme+operator.ServiceKey) {
		return false, fmt.Errorf("%s is not the service key of provider %s", tx.From.Short(), provider)
	}
	return true, nil
}

// couldApply turns away what a client can already know will fail, with the
// reason. A block records only that a transaction failed.
func couldApply(view *l1store.CommittedView, client string, standing ClientStanding, body TxBody) error {
	switch payload := body.(type) {
	case *RequestService:
		rules, open, err := committedRecord[ServiceRules](view, marketRulesKey)
		if err != nil || !open {
			return err
		}
		term, known := rules.termFor(payload.Service, payload.Model)
		if !known {
			return fmt.Errorf("%s is not a registered service", payload.Service)
		}
		if standing.SuspendedUntil != 0 {
			return suspendedError(client, standing.SuspendedUntil)
		}
		if err := rules.openTo(client, standing.Units, *payload); err != nil {
			return err
		}
		if standing.Line != nil {
			if standing.Line.Open >= standing.Line.MaxOpen {
				return tooManyOpen(client, standing.Line.Open)
			}
			if err := rules.withinQuota(client, standing.Units, standing.counted, *payload); err != nil {
				return err
			}
			if standing.Today != nil {
				return rules.withinDay(client, standing.Units+standing.Pledged, standing.taken, *payload)
			}
			return nil
		}
		if term.Cost > standing.Left {
			return fmt.Errorf("%s has %d of its %d points left today, and %s costs %d",
				client, standing.Left, standing.Limit, payload.Service, term.Cost)
		}
	case *ReviewService:
		job, found, err := committedRecord[Job](view, jobKey(payload.Request))
		if err != nil {
			return err
		}
		return reviewable(job, found, client, payload.Request)
	}
	return nil
}

// couldChallenge does the same for a challenge.
func couldChallenge(view *l1store.CommittedView, chainID string, from Signer, body ChallengeService) error {
	client, err := clientOf(from)
	if err != nil {
		return err
	}
	rules, _, err := committedRecord[ServiceRules](view, marketRulesKey)
	if err != nil {
		return err
	}
	job, found, err := committedRecord[Job](view, jobKey(body.Request))
	if err != nil {
		return err
	}
	if err := rules.challengeable(job, found, client, body, chainID, time.Now().UnixMilli()); err != nil {
		return err
	}
	if _, already, err := committedRecord[Challenge](view, challengeKey(body.Request)); err != nil {
		return err
	} else if already {
		return fmt.Errorf("request %s has been challenged", body.Request.Short())
	}
	if open, busy, err := committedRecord[Hash](view, challengerPrefix+client); err != nil {
		return err
	} else if busy {
		return fmt.Errorf("%s is challenging request %s; that has to be decided first", client, open.Short())
	}
	return nil
}

// committedRecord reads a typed record from what has been decided.
func committedRecord[T any](view *l1store.CommittedView, key string) (T, bool, error) {
	var value T
	raw, err := view.Get([]byte(key))
	if err != nil || len(raw) == 0 {
		return value, false, err
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return value, false, fmt.Errorf("decoding %s: %w", key, err)
	}
	return value, true, nil
}

// committedNonces reads nonces from what has been decided.
type committedNonces struct {
	view *l1store.CommittedView
}

func (c committedNonces) Nonce(signer Signer) (uint64, error) {
	raw, err := c.view.Get([]byte(noncePrefix + string(signer)))
	if err != nil || len(raw) == 0 {
		return 0, err
	}
	var nonce uint64
	if err := json.Unmarshal(raw, &nonce); err != nil {
		return 0, fmt.Errorf("decoding %s's nonce: %w", signer.Short(), err)
	}
	return nonce, nil
}

// prunePool drops what can never apply, judged against committed state.
//
// It runs on the engine's thread, between a block being staged and its round
// ending. Judged against the working tree, every transaction in the staged
// block looked already applied and was dropped; when the round then failed --
// as rounds do under load -- those transactions were gone from this pool, every
// later one from the same signers sat behind the gap until it too was
// dropped, and their senders, told each was accepted, waited for good. The
// stress run of 2026-12-09 lost a whole shard's traffic this way.
func (n *Node) prunePool() {
	view, err := n.store.ViewAt(0)
	if err == nil {
		err = n.mempool.Prune(committedNonces{view: view})
	}
	if err != nil {
		n.log.Warn("pruning the mempool", "error", err.Error())
	}
}

// readyInPool says whether a proposal could take anything from the pool now.
func (n *Node) readyInPool() (bool, error) {
	view, err := n.store.ViewAt(0)
	if err != nil {
		return false, err
	}
	return n.mempool.Ready(committedNonces{view: view})
}
