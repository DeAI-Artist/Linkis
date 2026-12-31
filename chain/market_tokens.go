package chain

import (
	"errors"
	"fmt"
)

// What a request costs, by its tokens.
//
// A question of ten words and a book to be summarised are not the same work,
// so a request is charged for the tokens it had to read and to write, as an API
// charges for them:
//
//	cost = base + input tokens * input price + output tokens * output price
//
// What a cost does is what it did when every question cost the same: it moves
// the client back in line, comes out of its day, and is what its provider earns.
//
// A token is one of o200k_base, OpenAI's published table, in the text the client
// signed and in the text it got. Both sides have both texts, so whoever doubts a
// count can make it again; see internal/tokens. What a model thinks without
// showing it is seen by neither side, and is in the base.
//
// The provider reports the count with the result, since the length of an answer
// is not known before. Until then a request takes what one of its model usually
// costs, and when the count is in that is put right: the client's place in line,
// its day, and what the provider earns. This is the virtual token counter of
// Sheng et al., "Fairness in Serving Large Language Models" (OSDI 2024), on
// weighted fair queueing. The most a client can be ahead by guessing low is
// maxOpenRequests answers.
//
// A provider cannot take what it likes by counting high. A text has no more
// tokens than bytes, and the client signs the bytes of its input; a term says how
// many tokens of each kind are counted at most; and all that a client's requests
// earn in a day stays within its bandwidth, as before.

// TokenTerms is what the tokens of a request cost. Costs are in the unit of
// ServiceTerm.Cost, prices for a million tokens.
type TokenTerms struct {
	// Base is what every request costs, for the work around it and for what
	// its model thinks without showing it.
	Base   uint64 `json:"base"`
	Input  uint64 `json:"input"`
	Output uint64 `json:"output"`
	// MaxInput and MaxOutput are the most tokens of a request that count.
	MaxInput  uint64 `json:"max_input"`
	MaxOutput uint64 `json:"max_output"`
	// Required leaves a provider that reports no count without pay. The client
	// is charged what is usual either way.
	Required bool `json:"required,omitempty"`
}

// TokenUsage is a provider's count of one request.
type TokenUsage struct {
	InputTokens  uint64 `json:"input_tokens"`
	OutputTokens uint64 `json:"output_tokens"`
}

const (
	perMillion = uint64(1_000_000)
	// maxTokens and maxTokenPrice keep a cost within what a turn in line can
	// hold; see turnScale.
	maxTokens     = uint64(10_000_000)
	maxTokenPrice = uint64(10_000_000_000)
	maxCost       = uint64(1_000_000_000)
)

func (u TokenUsage) validate() error {
	if u.InputTokens > maxTokens || u.OutputTokens > maxTokens {
		return fmt.Errorf("a request has at most %d tokens each way", maxTokens)
	}
	return nil
}

func (t TokenTerms) validate() error {
	switch {
	case t.Input > maxTokenPrice || t.Output > maxTokenPrice:
		return fmt.Errorf("a million tokens cost at most %d", maxTokenPrice)
	case t.MaxInput == 0 || t.MaxInput > maxTokens || t.MaxOutput == 0 || t.MaxOutput > maxTokens:
		return fmt.Errorf("between 1 and %d tokens have to count each way", maxTokens)
	case t.Base == 0:
		return errors.New("a request has to cost something before its tokens")
	case t.Base > maxCost || t.price(TokenUsage{t.MaxInput, t.MaxOutput}) > maxCost:
		return fmt.Errorf("one request can cost at most %d", maxCost)
	}
	return nil
}

// price is what a request with so many tokens costs, rounded up.
func (t TokenTerms) price(used TokenUsage) uint64 {
	sum := min(used.InputTokens, t.MaxInput)*t.Input + min(used.OutputTokens, t.MaxOutput)*t.Output
	return t.Base + (sum+perMillion-1)/perMillion
}

// expected is what a request is taken to cost before it is answered: what is
// usual, or its input alone if that is more. Four bytes are about a token.
func (t ServiceTerm) expected(inputBytes uint64) uint64 {
	if t.Tokens == nil {
		return t.Cost
	}
	return max(t.Cost, t.Tokens.price(TokenUsage{InputTokens: inputBytes / 4}))
}

// point is the unit people are told: what a chat request without a model of its
// own usually costs. Rules can count finer than that, by giving chat a higher
// cost and everything else in proportion.
func (r ServiceRules) point() uint64 {
	term, known := r.term(ServiceChat)
	if !known {
		return 1
	}
	return term.Cost
}

// points is a cost in points.
func (r ServiceRules) points(cost uint64) float64 { return float64(cost) / float64(r.point()) }

// turns is how far a cost moves a client back in line. It is counted in points,
// so that a finer unit changes nobody's place.
func (r ServiceRules) turns(cost, units uint64) uint64 {
	return max(1, cost*turnScale/(units*r.point()))
}

// chargeTokens charges a finished request for its tokens in place of what it was
// expected to cost, and says what of that its provider earns. The client's
// account is as the request left it.
func (m *market) chargeTokens(job *Job, terms TokenTerms, used *TokenUsage) (uint64, error) {
	account, _, err := getRecord[Allowance](m.state, allowancePrefix+job.Client)
	if err != nil {
		return 0, err
	}
	cost := job.Taken
	if used != nil {
		counted := *used
		if job.InputBytes != 0 {
			counted.InputTokens = min(counted.InputTokens, job.InputBytes)
		}
		job.Usage, cost = &counted, terms.price(counted)
	}
	today := account.Day == job.Day
	earned := uint64(0)
	if job.Cost != 0 && (used != nil || !terms.Required) {
		// What is left of the client's bandwidth for the day pays for it. Of a
		// day that is over only what was set aside is known to be left.
		room := job.Cost
		if today {
			limit := job.Units * m.rules.DailyCostPerUnit
			room += limit - min(limit, account.Spent[job.Service])
		}
		earned = min(cost, room)
	}
	if today {
		if account.Spent == nil {
			account.Spent = map[string]uint64{}
		}
		account.Spent[job.Service] += earned
		account.Spent[job.Service] -= min(account.Spent[job.Service], job.Cost)
		account.Taken += cost
		account.Taken -= min(account.Taken, job.Taken)
	}
	account.Turn += m.rules.turns(cost, job.Units+job.Pledged)
	account.Turn -= min(account.Turn, job.Turn-job.Start)
	job.Cost, job.Taken = earned, cost
	return earned, putRecord(m.state, allowancePrefix+job.Client, account)
}
