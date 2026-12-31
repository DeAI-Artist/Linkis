package chain

import (
	"errors"
	"fmt"
	"math/big"
	"math/bits"

	"github.com/P-HOW/linkis/internal/attestation"
	"github.com/P-HOW/linkis/internal/canonicaljson"
)

// Challenges to a provider's token count.
//
// A provider says how many tokens a request took and is paid by them. Both
// texts are pinned by hashes on this chain -- the client signed the input's,
// the provider the result's -- so whoever holds them can count again, and
// everybody gets the same number. Its client may challenge a request once,
// within a day, on one of three grounds:
//
//   - count: the texts have fewer tokens than were reported. The client shows
//     them to the seats, which count for themselves and vote.
//   - receipt: what the provider signed when it handed the answer over is not
//     what it told this chain. Both are signed, so the chain sees for itself.
//   - delivery: the client never got the result this chain has the hash of.
//     The provider has a day to show it to the seats.
//
// The texts never come near this chain. The seats have them from the client or
// the provider, keep them in memory until they have voted, and only the vote is
// recorded: see challenge_texts.go.
//
// A provider proven wrong loses the pay for that request and part of its bond,
// more each time and in the end all of it; the client gets back what the
// request cost and a tenth of what is taken. A client proven wrong loses its
// deposit. Neither share goes to the other side in full: a provider that
// challenged itself could otherwise move its bond out without waiting. Where
// nobody is proven wrong nobody pays.

const (
	// KindChallengeService disputes a completed request.
	KindChallengeService TxKind = "CHALLENGE_SERVICE"
	// KindJudgeChallenge is one seat's count of a challenged request.
	KindJudgeChallenge TxKind = "JUDGE_CHALLENGE"
	// KindSignPenalty adds one seat's signature to what a challenge costs.
	KindSignPenalty TxKind = "SIGN_PENALTY"

	challengePrefix     = "challenges/"
	openChallengePrefix = "openchallenges/"
	// challengerPrefix holds the one challenge a client has open.
	challengerPrefix    = "challengers/"
	challengeVotePrefix = "votes/challenge/"
	penaltyPrefix       = "penalties/"

	timerChallenge = "challenge"

	// maxOpenChallenges bounds what the seats have in hand at once.
	maxOpenChallenges = 128
	// maxDeposit is StakeVault.MAX_FORFEIT, and maxChallengeReward
	// ProviderRegistry.MAX_REWARD_BPS in percent.
	maxDeposit         = "10000000000000000000"
	maxChallengeReward = uint64(10)
	// penaltyCarriedWithin is how long a penalty is worth carrying to the
	// asset layer: past it any bond or stake it could reach is gone.
	penaltyCarriedWithin = int64(10 * 24 * 3600 * 1000)
)

// What a challenge says is wrong.
const (
	GroundCount    = "count"
	GroundReceipt  = "receipt"
	GroundDelivery = "delivery"
)

// Where a challenge has got to.
const (
	ChallengeOpen = "OPEN"
	// ChallengeUpheld: the provider reported what was not so.
	ChallengeUpheld = "UPHELD"
	// ChallengeCorrected: the count was a little too high. It is put right and
	// costs nobody anything.
	ChallengeCorrected = "CORRECTED"
	// ChallengeRejected: the count was right.
	ChallengeRejected = "REJECTED"
	// ChallengeDelivered: the provider has shown the result, and the count was
	// right.
	ChallengeDelivered = "DELIVERED"
	// ChallengeUndelivered: it has not.
	ChallengeUndelivered = "UNDELIVERED"
	// ChallengeUndecided: the seats came to no judgement in time.
	ChallengeUndecided = "UNDECIDED"
)

// ChallengeTerms are the rules for challenges. Without them there are none.
type ChallengeTerms struct {
	// WindowMillis is how long after a request is completed its client may
	// challenge it.
	WindowMillis int64 `json:"window_millis"`
	// JudgeMillis is how long the seats have to count.
	JudgeMillis int64 `json:"judge_millis"`
	// DeliverMillis is how long a provider has to show a result its client
	// says it never got.
	DeliverMillis int64 `json:"deliver_millis"`
	// Deposit is what a client loses if it is wrong, in wei out of its stake.
	Deposit string `json:"deposit"`
	// TolerancePercent and ToleranceTokens, whichever is more, is how far a
	// count may be out before it is more than a mistake.
	TolerancePercent uint64 `json:"tolerance_percent"`
	ToleranceTokens  uint64 `json:"tolerance_tokens"`
	// Fines is what a provider loses each time it is proven wrong, in wei.
	// After the last it loses its whole bond and its place.
	Fines []string `json:"fines"`
	// RewardPercent of what is taken goes to the client that was right.
	RewardPercent uint64 `json:"reward_percent"`
	// Receipts says that every provider signs what it hands over, keeps it for
	// the window, and takes an input whose hash is salted. Until then only a
	// count can be challenged, and a client that salts is refused.
	Receipts bool `json:"receipts,omitempty"`
}

func (t ChallengeTerms) validate() error {
	const minute, day = int64(60_000), dayMillis
	if t.WindowMillis < minute || t.JudgeMillis < minute || t.DeliverMillis < minute {
		return errors.New("each step of a challenge takes at least a minute")
	}
	// A bond can be gone seven days after its provider says it leaves, and by
	// then the seats must have judged, signed and carried.
	if t.WindowMillis > day*2 || t.JudgeMillis > day || t.DeliverMillis > day*2 {
		return errors.New("a challenge must be over while the provider's bond is still there")
	}
	most, _ := new(big.Int).SetString(maxDeposit, 10)
	if deposit, err := positiveAmount(t.Deposit); err != nil || deposit.Cmp(most) > 0 {
		return fmt.Errorf("the deposit must be a positive amount of wei, at most %s", maxDeposit)
	}
	if t.TolerancePercent > 100 || t.ToleranceTokens > 10_000 {
		return errors.New("a count cannot be out by more than all of it, or by more than 10000 tokens")
	}
	if len(t.Fines) > 8 {
		return errors.New("a provider is put out after at most eight fines")
	}
	for _, fine := range t.Fines {
		if _, err := positiveAmount(fine); err != nil {
			return fmt.Errorf("fine %q is not a positive amount of wei", fine)
		}
	}
	if t.RewardPercent > maxChallengeReward {
		return fmt.Errorf("a client is given at most %d percent of a fine", maxChallengeReward)
	}
	return nil
}

func positiveAmount(value string) (*big.Int, error) {
	amount, ok := new(big.Int).SetString(value, 10)
	if !ok || amount.Sign() <= 0 || amount.BitLen() > 256 || amount.String() != value {
		return nil, fmt.Errorf("%q is not a positive amount", value)
	}
	return amount, nil
}

// tooMany says whether a reported count is more than a mistake over the real one.
func (t ChallengeTerms) tooMany(reported, real uint64) bool {
	return reported > real+max(t.ToleranceTokens, real*t.TolerancePercent/100)
}

// ServiceReceipt is what a provider signs, with its service key, when it hands
// a result to its client: the same that it then tells this chain.
type ServiceReceipt struct {
	Request    Hash        `json:"request"`
	ResultHash Hash        `json:"result_hash"`
	Usage      *TokenUsage `json:"usage,omitempty"`
	Signature  Sig         `json:"signature"`
}

// SignBytes is the message the signature covers. It has no signer and no nonce,
// so it can never pass for a transaction.
func (r ServiceReceipt) SignBytes(chainID string) ([]byte, error) {
	return canonicaljson.Marshal(struct {
		ChainID    string      `json:"chain_id"`
		Kind       string      `json:"kind"`
		Request    Hash        `json:"request"`
		ResultHash Hash        `json:"result_hash"`
		Usage      *TokenUsage `json:"usage"`
	}{chainID, "SERVICE_RECEIPT", r.Request, r.ResultHash, r.Usage})
}

func (r ServiceReceipt) validate() error {
	if r.Request.IsZero() || r.ResultHash.IsZero() || len(r.Signature) == 0 {
		return errors.New("a receipt names its request and result and is signed")
	}
	if r.Usage != nil {
		return r.Usage.validate()
	}
	return nil
}

// ChallengeService is signed by the client that asked for the work.
type ChallengeService struct {
	Request Hash   `json:"request"`
	Ground  string `json:"ground"`
	// Receipt is what the provider signed, for a challenge on that ground.
	Receipt *ServiceReceipt `json:"receipt,omitempty"`
}

func (ChallengeService) Kind() TxKind { return KindChallengeService }
func (c ChallengeService) Validate() error {
	if c.Request.IsZero() {
		return errors.New("a challenge needs the request it is about")
	}
	switch c.Ground {
	case GroundCount, GroundDelivery:
		if c.Receipt != nil {
			return errors.New("only a challenge over a receipt carries one")
		}
		return nil
	case GroundReceipt:
		if c.Receipt == nil {
			return errors.New("a challenge over a receipt carries it")
		}
		return c.Receipt.validate()
	}
	return fmt.Errorf("%q is not something to challenge a request for", c.Ground)
}

// JudgeChallenge is what one seat counted. The challenge is decided in the
// block in which seats holding a quorum have counted the very same.
type JudgeChallenge struct {
	Request Hash       `json:"request"`
	Counted TokenUsage `json:"counted"`
}

func (JudgeChallenge) Kind() TxKind  { return KindJudgeChallenge }
func (JudgeChallenge) Roles() []Role { return []Role{RoleCoordinator} }
func (j JudgeChallenge) Validate() error {
	if j.Request.IsZero() {
		return errors.New("a judgement needs the request it is about")
	}
	return j.Counted.validate()
}

// Challenge is a dispute over one request. It is kept as long as the request.
type Challenge struct {
	Request      Hash   `json:"request"`
	Client       string `json:"client"`
	Provider     string `json:"provider"`
	Registration uint64 `json:"registration"`
	Ground       string `json:"ground"`
	Status       string `json:"status"`
	Deposit      string `json:"deposit"`
	// Reported is what the provider said and Counted what the seats found.
	Reported TokenUsage  `json:"reported"`
	Counted  *TokenUsage `json:"counted,omitempty"`
	// Due is when it is over whatever the seats say, in service time.
	Due int64 `json:"due"`
	// OpenedAt and DecidedAt are block times.
	OpenedAt  int64 `json:"opened_at"`
	DecidedAt int64 `json:"decided_at"`
}

// shown says whether the seats were shown a result its client never got. The
// client is given it then, whatever they made of the count.
func (c Challenge) shown() bool { return c.Ground == GroundDelivery && c.Counted != nil }

func challengeKey(request Hash) string { return challengePrefix + request.String() }

// challengeable says whether a client may challenge a request now.
func (r ServiceRules) challengeable(job Job, found bool, client string, body ChallengeService, chainID string, now int64) error {
	id, terms := body.Request.Short(), r.Challenges
	term, _ := r.termFor(job.Service, job.Model)
	switch {
	case terms == nil:
		return errors.New("requests cannot be challenged on this chain yet")
	case !found:
		return fmt.Errorf("there is no request %s", id)
	case job.Client != client:
		return fmt.Errorf("request %s was made by %s", id, job.Client)
	case job.Status != JobCompleted:
		return fmt.Errorf("request %s is %s; only completed work can be challenged", id, job.Status)
	case job.ServiceKey == "":
		return fmt.Errorf("request %s was given out before requests could be challenged", id)
	case job.Usage == nil || job.Units == 0 || term.Tokens == nil:
		return fmt.Errorf("request %s was not charged for its tokens", id)
	case now > job.FinishedAt+terms.WindowMillis:
		return fmt.Errorf("request %s was completed too long ago to be challenged", id)
	}
	if body.Ground != GroundCount && !terms.Receipts {
		// A provider from before cannot show what it handed over.
		return errors.New("providers do not sign receipts on this chain yet")
	}
	switch body.Ground {
	case GroundReceipt:
		return body.Receipt.contradicts(job, *term.Tokens, chainID)
	case GroundCount:
		// The length pins where the input begins behind its salt.
		if job.InputBytes == 0 {
			return fmt.Errorf("request %s was signed without the length of its input, so its tokens cannot be counted again", id)
		}
	}
	return nil
}

// contradicts checks that a receipt is the provider's and that it told this
// chain something else.
func (r ServiceReceipt) contradicts(job Job, terms TokenTerms, chainID string) error {
	if r.Request != job.ID {
		return errors.New("the receipt is for another request")
	}
	message, err := r.SignBytes(chainID)
	if err != nil {
		return err
	}
	if err := Signer(ed25519Scheme+job.ServiceKey).Verify(message, r.Signature); err != nil {
		return fmt.Errorf("the receipt is not provider %s's: %w", job.Provider, err)
	}
	if r.ResultHash != job.ResultHash {
		return nil
	}
	if r.Usage != nil && terms.price(*job.Usage) > terms.price(job.held(*r.Usage)) {
		return nil
	}
	return errors.New("the receipt says what the provider told this chain")
}

// held keeps a count of tokens to what the client signed of its input.
func (j Job) held(used TokenUsage) TokenUsage {
	if j.InputBytes != 0 {
		used.InputTokens = min(used.InputTokens, j.InputBytes)
	}
	return used
}

func (m *market) challenge(from Signer, body ChallengeService) error {
	client, err := clientOf(from)
	if err != nil {
		return err
	}
	job, found, err := getRecord[Job](m.state, jobKey(body.Request))
	if err != nil {
		return err
	}
	if err := m.rules.challengeable(job, found, client, body, m.chainID, m.now); err != nil {
		return err
	}
	if _, already, err := getRecord[Challenge](m.state, challengeKey(job.ID)); err != nil {
		return err
	} else if already {
		return fmt.Errorf("request %s has been challenged", job.ID.Short())
	}
	if open, busy, err := getRecord[Hash](m.state, challengerPrefix+client); err != nil {
		return err
	} else if busy {
		return fmt.Errorf("%s is challenging request %s; that has to be decided first", client, open.Short())
	}
	// A unit of bandwidth is ten LINKIS, the most a deposit can be.
	units, err := m.bandwidth(client)
	if err != nil {
		return err
	}
	if units == 0 {
		return fmt.Errorf("%s has nothing staked to put behind a challenge", client)
	}
	terms := *m.rules.Challenges
	c := Challenge{
		Request: job.ID, Client: client, Provider: job.Provider, Registration: job.Registration,
		Ground: body.Ground, Status: ChallengeOpen, Deposit: terms.Deposit, Reported: *job.Usage, OpenedAt: m.now,
	}
	if body.Ground == GroundReceipt {
		return m.uphold(&c, &job, terms)
	}
	if len(m.state.store.WorkingEntries([]byte(openChallengePrefix))) >= maxOpenChallenges {
		return errors.New("the seats have as many challenges in hand as they take; try again later")
	}
	c.Due = m.clock.Clock + terms.JudgeMillis
	if body.Ground == GroundDelivery {
		c.Due = m.clock.Clock + terms.DeliverMillis
	}
	for _, key := range []string{challengerPrefix + client, openChallengePrefix + job.ID.String()} {
		if err := putRecord(m.state, key, job.ID); err != nil {
			return err
		}
	}
	if err := m.arm(c.Due, timerChallenge, job.ID.String()); err != nil {
		return err
	}
	return putRecord(m.state, challengeKey(job.ID), c)
}

// challenged reads an open challenge and the request it is about.
func (m *market) challenged(id string) (Challenge, Job, error) {
	c, found, err := getRecord[Challenge](m.state, challengePrefix+id)
	if err != nil {
		return c, Job{}, err
	}
	if !found || c.Status != ChallengeOpen {
		return c, Job{}, fmt.Errorf("no challenge to request %s is open", id)
	}
	job, found, err := getRecord[Job](m.state, jobPrefix+id)
	if err == nil && (!found || job.Usage == nil) {
		err = fmt.Errorf("the challenge to %s is about a request this chain does not have", id)
	}
	return c, job, err
}

func (m *market) judge(from Signer, body JudgeChallenge) error {
	c, job, err := m.challenged(body.Request.String())
	if err != nil {
		return err
	}
	won, err := seatVote(m.state, m.seats, from, challengeVotePrefix+body.Request.String()+"/", body.Counted)
	if err != nil || !won {
		return err
	}
	c.Counted = &body.Counted
	term, _ := m.rules.termFor(job.Service, job.Model)
	if m.rules.Challenges == nil || term.Tokens == nil {
		// The rules have changed since it was opened.
		return m.decide(&c, ChallengeUndecided)
	}
	terms := *m.rules.Challenges
	tooDear := term.Tokens.price(c.Reported) > term.Tokens.price(*c.Counted)
	switch {
	case tooDear && (terms.tooMany(c.Reported.InputTokens, c.Counted.InputTokens) ||
		terms.tooMany(c.Reported.OutputTokens, c.Counted.OutputTokens)):
		return m.uphold(&c, &job, terms)
	case tooDear:
		job.Usage = c.Counted
		if err := m.recharge(&job, term.Tokens.price(*c.Counted)); err != nil {
			return err
		}
		return m.decide(&c, ChallengeCorrected)
	case c.Ground == GroundDelivery:
		return m.decide(&c, ChallengeDelivered)
	}
	if err := m.decide(&c, ChallengeRejected); err != nil {
		return err
	}
	return m.owe(Penalty{Request: c.Request, Kind: PenaltyDeposit, Account: c.Client, Amount: c.Deposit, DestinationContract: m.vault})
}

// uphold is a provider proven to have told this chain what was not so.
func (m *market) uphold(c *Challenge, job *Job, terms ChallengeTerms) error {
	if c.Counted != nil {
		job.Usage = c.Counted
	}
	if err := m.recharge(job, 0); err != nil {
		return err
	}
	fine, all := new(big.Int), true
	times := uint64(1)
	operator := m.operators[c.Provider]
	here := operator != nil && !operator.Leaving && operator.Registration == c.Registration
	if here {
		operator.Lies++
		times = operator.Lies
	}
	if times <= uint64(len(terms.Fines)) {
		fine, all = mustAmount(terms.Fines[times-1]), false
	} else {
		// More than any bond: the contract takes what there is.
		fine.Sub(fine.Lsh(big.NewInt(1), 256), big.NewInt(1))
	}
	if here {
		// Its bond counts for that much less at once, whenever the asset layer
		// gets to it. What the registry then says takes its place.
		if bond, ok := new(big.Int).SetString(operator.Bond, 10); ok {
			if bond.Sub(bond, fine); bond.Sign() < 0 {
				bond.SetInt64(0)
			}
			operator.Bond = bond.String()
		}
		m.touch(operator)
		if all {
			operator.Expelled, operator.Online = true, false
			if err := m.giveUpJobs(operator); err != nil {
				return err
			}
		}
	}
	if err := m.decide(c, ChallengeUpheld); err != nil {
		return err
	}
	return m.owe(Penalty{Request: c.Request, Kind: PenaltyBond, Provider: c.Provider, Registration: c.Registration,
		Account: c.Client, RewardPercent: terms.RewardPercent, Amount: fine.String(), DestinationContract: m.schedule.Registry})
}

// mustAmount reads an amount the rules were checked for.
func mustAmount(value string) *big.Int {
	amount, err := positiveAmount(value)
	if err != nil {
		return big.NewInt(1)
	}
	return amount
}

// challengeDue ends a challenge the seats have not decided.
func (m *market) challengeDue(id string) error {
	c, found, err := getRecord[Challenge](m.state, challengePrefix+id)
	if err != nil || !found || c.Status != ChallengeOpen || c.Due > m.clock.Clock {
		return err
	}
	if c.Ground != GroundDelivery || m.rules.Challenges == nil {
		return m.decide(&c, ChallengeUndecided)
	}
	// The provider was asked for the result and has not shown it. It may have
	// had no power for a day, so this costs it what going missing costs and no
	// tokens.
	job, found, err := getRecord[Job](m.state, jobPrefix+id)
	if err != nil {
		return err
	}
	if found {
		if err := m.recharge(&job, 0); err != nil {
			return err
		}
	}
	if err := m.decide(&c, ChallengeUndelivered); err != nil {
		return err
	}
	operator := m.operators[c.Provider]
	if operator == nil || operator.Leaving || operator.Expelled || operator.Registration != c.Registration {
		return nil
	}
	m.strike(operator)
	return m.giveUpJobs(operator)
}

// decide closes a challenge.
func (m *market) decide(c *Challenge, status string) error {
	id := c.Request.String()
	c.Status, c.DecidedAt = status, m.now
	keys := []string{challengerPrefix + c.Client, openChallengePrefix + id, timerKey(c.Due, timerChallenge, id)}
	for _, entry := range m.state.store.WorkingEntries([]byte(challengeVotePrefix + id + "/")) {
		keys = append(keys, string(entry.Key))
	}
	if c.Ground != GroundReceipt { // that one was never open
		for _, key := range keys {
			if err := m.remove(key); err != nil {
				return err
			}
		}
	}
	if err := putRecord(m.state, challengePrefix+id, c); err != nil {
		return err
	}
	return m.state.scheduleExpiry(expireChallenge, id)
}

// recharge lowers what a completed request cost to so much, in its client's day
// and in what its provider has earned with it. Both are only put right while
// they are still open: a day that is over has no effect any more, and an epoch
// that has been published is paid.
func (m *market) recharge(job *Job, to uint64) error {
	if job.Taken > to || job.Cost > to {
		account, _, err := getRecord[Allowance](m.state, allowancePrefix+job.Client)
		if err != nil {
			return err
		}
		if account.Day == job.Day {
			account.Taken -= min(account.Taken, job.Taken-min(job.Taken, to))
			if spent := account.Spent[job.Service]; spent != 0 {
				account.Spent[job.Service] = spent - min(spent, job.Cost-min(job.Cost, to))
			}
			if to == 0 {
				account.uncount(job)
			}
			if err := putRecord(m.state, allowancePrefix+job.Client, account); err != nil {
				return err
			}
		}
	}
	if job.Credits != 0 && job.Cost > to {
		kept := mulDiv(job.Credits, to, job.Cost)
		if job.FinishedAt >= m.clock.EpochStart {
			if err := m.takeBack(*job, job.Credits-kept); err != nil {
				return err
			}
		}
		job.Credits = kept
	}
	job.Cost, job.Taken = min(job.Cost, to), min(job.Taken, to)
	return putRecord(m.state, jobKey(job.ID), job)
}

// mulDiv is a*b/c without overflow, for b at most c.
func mulDiv(a, b, c uint64) uint64 {
	high, low := bits.Mul64(a, b)
	quotient, _ := bits.Div64(high, low, c)
	return quotient
}

// takeBack removes credits from the open epoch: the provider's, and in
// proportion the seats' shares of them. What the same work would have earned at
// full trust stays, so that its reward goes to the next epoch and to nobody in
// this one.
func (m *market) takeBack(job Job, credits uint64) error {
	key := workTallyKey(job.Provider, job.Registration)
	if _, loaded := m.tallies[key]; !loaded {
		// One that is not there must not be made: it would be nobody's claim.
		if _, found, err := getRecord[providerTally](m.state, key); err != nil || !found {
			return err
		}
	}
	tally, err := m.tallyOf(job.Provider, job.Registration)
	if err != nil {
		return err
	}
	credits = min(credits, tally.Credits[job.Service])
	if credits == 0 {
		return nil
	}
	total := uint64(0)
	for _, one := range m.tallies {
		total += one.Credits[job.Service]
	}
	for _, entry := range m.state.store.WorkingEntries([]byte(workTallyPrefix)) {
		if _, loaded := m.tallies[string(entry.Key)]; loaded {
			continue
		}
		one, _, err := getRecord[providerTally](m.state, string(entry.Key))
		if err != nil {
			return err
		}
		total += one.Credits[job.Service]
	}
	tally.Credits[job.Service] -= credits
	// The seats have not had their share of this block's work yet. A service
	// left with none keeps its place in every tally: the reward contract looks
	// each one that a seat claims for up in the totals.
	shared := total - min(total, m.credits[job.Service])
	if credits > shared {
		m.credits[job.Service] -= credits - shared
		credits = shared
	}
	if shared == 0 {
		return nil
	}
	left := new(big.Int).SetUint64(shared - credits)
	for _, entry := range m.state.store.WorkingEntries([]byte(seatTallyPrefix)) {
		key := string(entry.Key)
		seat, _, err := getRecord[seatTally](m.state, key)
		if err != nil {
			return err
		}
		held, err := decimalOrZero(seat.Shares[job.Service])
		if err != nil {
			return fmt.Errorf("decoding %s: %w", key, err)
		}
		if held.Sign() == 0 {
			continue
		}
		seat.Shares[job.Service] = held.Mul(held, left).Quo(held, new(big.Int).SetUint64(shared)).String()
		if err := putRecord(m.state, key, seat); err != nil {
			return err
		}
	}
	return nil
}

// ---- What a challenge costs, on its way to the asset layer.

const (
	// PenaltyBond is taken from a provider's bond by ProviderRegistry.penalize.
	PenaltyBond = "bond"
	// PenaltyDeposit is taken from a client's stake by StakeVault.forfeit.
	PenaltyDeposit = "deposit"
)

// Penalty is what the loser of a challenge pays. Like a freeze it is signed by
// every seat and carried across by whichever has the turn.
type Penalty struct {
	Request Hash   `json:"request"`
	Kind    string `json:"kind"`
	// Provider and Registration are whose bond is taken from.
	Provider     string `json:"provider,omitempty"`
	Registration uint64 `json:"registration,omitempty"`
	// Account is the client: it is given RewardPercent of a bond, and pays a
	// deposit.
	Account             string             `json:"account"`
	RewardPercent       uint64             `json:"reward_percent,omitempty"`
	Amount              string             `json:"amount"`
	DestinationChainID  uint64             `json:"destination_chain_id"`
	DestinationContract string             `json:"destination_contract"`
	SourceL1Height      uint64             `json:"source_l1_height"`
	Expiry              int64              `json:"expiry"`
	MessageHash         Hash               `json:"message_hash"`
	Signatures          []CashoutSignature `json:"signatures"`
	StakeTotal          uint64             `json:"stake_total"`
	Claimable           bool               `json:"claimable"`
}

// PenaltyKey is where what a challenge to a request costs lives in state.
func PenaltyKey(request Hash) string { return penaltyPrefix + request.String() }

// Message is a taking from a bond as the asset layer's encoder takes it.
func (p Penalty) Message() (attestation.Penalty, error) {
	amount, err := positiveAmount(p.Amount)
	return attestation.Penalty{
		Provider: bytes32Text(p.Provider), Registration: p.Registration, Amount: amount, Claimant: p.Account,
		RewardBps: uint16(p.RewardPercent * 100), Evidence: [32]byte(p.Request),
	}, err
}

func (p Penalty) digest() ([]byte, error) {
	message, err := p.Message()
	if err != nil {
		return nil, err
	}
	if p.Kind == PenaltyBond {
		return attestation.PenaltyDigest(p.DestinationChainID, p.DestinationContract, message)
	}
	return attestation.ForfeitDigest(p.DestinationChainID, p.DestinationContract, p.Account, message.Amount, message.Evidence)
}

func (m *market) owe(penalty Penalty) error {
	contract, err := normalizeEVMAddress(penalty.DestinationContract)
	if err != nil {
		return err
	}
	penalty.DestinationContract, penalty.DestinationChainID = contract, m.schedule.DestinationChainID
	penalty.SourceL1Height, penalty.Expiry = m.at, m.now+penaltyCarriedWithin
	digest, err := penalty.digest()
	if err != nil {
		return fmt.Errorf("penalty digest: %w", err)
	}
	copy(penalty.MessageHash[:], digest)
	if err := putRecord(m.state, PenaltyKey(penalty.Request), penalty); err != nil {
		return err
	}
	return m.state.scheduleExpiry(expirePenalty, penalty.Request.String())
}

// SignPenalty is one seat's signature over a penalty's digest, by the stake
// account the seat draws its power from.
type SignPenalty struct {
	Request   Hash   `json:"request"`
	Seat      SeatID `json:"seat"`
	Signature Sig    `json:"signature"`
}

func (SignPenalty) Kind() TxKind  { return KindSignPenalty }
func (SignPenalty) Roles() []Role { return []Role{RoleCoordinator} }
func (s SignPenalty) Validate() error {
	if s.Request.IsZero() {
		return errors.New("a penalty is known by the request it is for")
	}
	if _, err := (Seat{PubKey: string(s.Seat)}).VerifyKey(); err != nil {
		return fmt.Errorf("penalty signer seat: %w", err)
	}
	if len(s.Signature) != EVMSignatureSize {
		return fmt.Errorf("penalty signature must be %d bytes, got %d", EVMSignatureSize, len(s.Signature))
	}
	return nil
}

func applySignPenalty(state *State, env txEnv, body SignPenalty) error {
	record, found, err := getRecord[Penalty](state, PenaltyKey(body.Request))
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("no penalty is owed for request %s", body.Request.Short())
	}
	if env.time > record.Expiry {
		return fmt.Errorf("the penalty for request %s expired at %d", body.Request.Short(), record.Expiry)
	}
	signatures, gathered, err := addStakeSignature(env, record.MessageHash, record.Signatures, body.Seat, body.Signature)
	if err != nil {
		return err
	}
	record.Signatures = signatures
	record.StakeTotal = env.stakeTotal
	record.Claimable = claimable(env, gathered)
	return putRecord(state, PenaltyKey(body.Request), record)
}
