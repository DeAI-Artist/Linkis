package chain

import (
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/P-HOW/linkis/chain/l2"
)

const linkis = "000000000000000000"

func challengeTerms() *ChallengeTerms {
	return &ChallengeTerms{WindowMillis: dayMillis, JudgeMillis: hourMillis, DeliverMillis: dayMillis, Deposit: "1" + linkis,
		TolerancePercent: 1, ToleranceTokens: 16, Fines: []string{"100" + linkis, "500" + linkis}, RewardPercent: 10, Receipts: true}
}

func newChallengeChain(t *testing.T, units map[string]uint64) (lineChain, holder) {
	return newTokenChain(t, units, func(rules *ServiceRules) { rules.Challenges = challengeTerms() })
}

func (c lineChain) challengeTo(id Hash) Challenge {
	c.t.Helper()
	challenge, found, err := getRecord[Challenge](c.state, challengeKey(id))
	if err != nil || !found {
		c.t.Fatalf("challenge to %s: found=%v err=%v", id.Short(), found, err)
	}
	return challenge
}

func (c lineChain) penaltyFor(id Hash) (Penalty, bool) {
	c.t.Helper()
	penalty, found, err := getRecord[Penalty](c.state, PenaltyKey(id))
	if err != nil {
		c.t.Fatal(err)
	}
	return penalty, found
}

// nothingOpen checks that a decided challenge leaves nothing behind but itself.
func (c lineChain) nothingOpen() {
	c.t.Helper()
	for _, prefix := range []string{openChallengePrefix, challengerPrefix, challengeVotePrefix} {
		if left := c.state.store.WorkingEntries([]byte(prefix)); len(left) != 0 {
			c.t.Fatalf("%d records are left under %s", len(left), prefix)
		}
	}
	for _, entry := range c.state.store.WorkingEntries([]byte(timerPrefix)) {
		if strings.Contains(string(entry.Key), "/"+timerChallenge+"/") {
			c.t.Fatalf("a timer is left: %s", entry.Key)
		}
	}
}

func overCount(id Hash) *ChallengeService { return &ChallengeService{Request: id, Ground: GroundCount} }

func TestAProviderThatReportsTooManyTokensPaysForIt(t *testing.T) {
	client := newHolder(t)
	c, seat := newChallengeChain(t, map[string]uint64{client.address: 10})
	honest := c.counts(c.sends(client, "", 1000), &TokenUsage{100, 200})
	day, earned := c.account(client), c.earned()

	for time, want := range []struct {
		fine, bond string
		expelled   bool
	}{{"100" + linkis, "4900" + linkis, false}, {"500" + linkis, "4500" + linkis, false}, {"", "0", true}} {
		if time != 0 {
			// It tops its bond up again, as the registry then says.
			record := c.record("alpha", c.alpha, enoughBond, testProfile("alpha", 1), ServiceChat)
			record.Registration, c.reg = 1, c.reg-1
			c.must(1000, []l2.ProviderRecord{record})
		}
		job := c.counts(c.sends(client, "", 1000), &TokenUsage{100, 2000})
		if job.ServiceKey != "0x"+hexOf(c.alpha.pub) || job.Credits == 0 {
			t.Fatalf("a request that can be challenged is %+v", job)
		}
		c.must(1000, nil, client.pays(overCount(job.ID)))
		if got := c.challengeTo(job.ID); got.Status != ChallengeOpen || got.Reported != *job.Usage {
			t.Fatalf("an open challenge is %+v", got)
		}
		c.must(1000, nil, seat.submits(&JudgeChallenge{Request: job.ID, Counted: TokenUsage{100, 200}}))
		if got := c.challengeTo(job.ID); got.Status != ChallengeUpheld || got.Counted.OutputTokens != 200 || got.DecidedAt != c.time {
			t.Fatalf("the challenge is %+v", got)
		}
		c.nothingOpen()
		// The client has back what it cost, and the provider earned nothing.
		if after := c.account(client); after.Taken != day.Taken || after.Spent[ServiceChat] != day.Spent[ServiceChat] {
			t.Fatalf("the client's day is %+v, was %+v", after, day)
		}
		if got := c.jobByID(job.ID); got.Cost != 0 || got.Taken != 0 || got.Credits != 0 || got.Usage.OutputTokens != 200 {
			t.Fatalf("the request is now %+v", got)
		}
		tally, _, _ := getRecord[providerTally](c.state, workTallyKey("alpha", 1))
		if tally.Credits[ServiceChat] != earned {
			t.Fatalf("the provider still earns %d, not %d", tally.Credits[ServiceChat], earned)
		}
		operator := c.operator("alpha")
		if operator.Lies != uint64(time+1) || operator.Bond != want.bond || operator.Expelled != want.expelled {
			t.Fatalf("after %d lies the provider is %+v", time+1, operator)
		}
		if status := c.status("alpha"); status == "SERVING" {
			t.Fatalf("with its bond short the provider is %s", status)
		}
		penalty, found := c.penaltyFor(job.ID)
		if !found || penalty.Kind != PenaltyBond || penalty.Provider != "alpha" || penalty.Registration != 1 ||
			penalty.Account != client.address || penalty.RewardPercent != 10 || penalty.DestinationContract != testRegistry {
			t.Fatalf("the penalty is %+v", penalty)
		}
		if want.fine == "" {
			want.fine = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1)).String()
		}
		if penalty.Amount != want.fine {
			t.Fatalf("lie %d costs %s", time+1, penalty.Amount)
		}
		c.refused(1000, "a second challenge to one request", client.pays(overCount(job.ID)))
	}
	if job := c.jobByID(honest.ID); job.Cost == 0 || job.Credits == 0 {
		t.Fatalf("an honest request was touched: %+v", job)
	}
}

func TestAPenaltyIsSignedByTheSeats(t *testing.T) {
	client := newHolder(t)
	c, seat := newChallengeChain(t, map[string]uint64{client.address: 1})
	job := c.counts(c.sends(client, "", 1000), &TokenUsage{900, 900})
	c.must(1000, nil, client.pays(overCount(job.ID)))
	c.must(1000, nil, seat.submits(&JudgeChallenge{Request: job.ID, Counted: TokenUsage{90, 90}}))
	penalty, _ := c.penaltyFor(job.ID)
	if penalty.Claimable {
		t.Fatal("nobody has signed it yet")
	}
	raw, _ := json.Marshal(penalty)
	item, err := decodeAttestable(PenaltyKey(job.ID), raw)
	if err != nil || item.digest != penalty.MessageHash {
		t.Fatalf("a seat would sign %+v, %v", item, err)
	}
	signature, err := SignEVMDigest(penalty.MessageHash[:], seat.evmKey)
	if err != nil {
		t.Fatal(err)
	}
	c.refused(1000, "another's signature", seat.submits(&SignPenalty{Request: job.ID, Seat: seat.seat("").ID(), Signature: make([]byte, EVMSignatureSize)}))
	head, err := c.state.Anchor()
	if err != nil {
		t.Fatal(err)
	}
	anchor := stillAnchor(head)
	anchor.StakeTotal, anchor.StakeTotalKnown = 30, true
	c.anchor = &anchor
	c.must(1000, nil, seat.submits(item.body(seat.seat("").ID(), signature)))
	if penalty, _ = c.penaltyFor(job.ID); !penalty.Claimable || len(penalty.Signatures) != 1 {
		t.Fatalf("a signed penalty is %+v", penalty)
	}
	// The registry's say, whatever it is, takes the place of the reckoning.
	record := c.record("alpha", c.alpha, "4900"+linkis, testProfile("alpha", 1), ServiceChat)
	record.Registration = 1
	c.must(1000, []l2.ProviderRecord{record})
	if got := c.operator("alpha"); got.Bond != "4900"+linkis || got.Lies != 1 {
		t.Fatalf("the provider is %+v", got)
	}
	// All of it goes with the request, thirty days on.
	c.must(DefaultRetention.Milliseconds()+dayMillis, nil)
	c.must(1000, nil)
	if _, found := c.penaltyFor(job.ID); found {
		t.Fatal("the penalty is kept for ever")
	}
	if _, found, _ := getRecord[Challenge](c.state, challengeKey(job.ID)); found {
		t.Fatal("the challenge is kept for ever")
	}
}

func TestAClientThatIsWrongLosesItsDeposit(t *testing.T) {
	client, other := newHolder(t), newHolder(t)
	c, seat := newChallengeChain(t, map[string]uint64{client.address: 1, other.address: 1})
	for name, counted := range map[string]TokenUsage{"right": {100, 200}, "too low": {130, 900}} {
		job := c.counts(c.sends(client, "", 1000), &TokenUsage{100, 200})
		before := c.account(client)
		c.must(1000, nil, client.pays(overCount(job.ID)))
		c.must(1000, nil, seat.submits(&JudgeChallenge{Request: job.ID, Counted: counted}))
		if got := c.challengeTo(job.ID); got.Status != ChallengeRejected {
			t.Fatalf("a count that was %s: %+v", name, got)
		}
		penalty, found := c.penaltyFor(job.ID)
		if !found || penalty.Kind != PenaltyDeposit || penalty.Account != client.address || penalty.Amount != "1"+linkis || penalty.DestinationContract != c.genesis.Params.StakeContract {
			t.Fatalf("the client pays %+v", penalty)
		}
		if after := c.account(client); after.Taken != before.Taken || c.jobByID(job.ID).Cost != job.Cost {
			t.Fatal("a challenge that was lost changed the price")
		}
		if operator := c.operator("alpha"); operator.Lies != 0 || operator.Bond != enoughBond {
			t.Fatalf("the provider paid too: %+v", operator)
		}
		c.nothingOpen()
	}
}

// A count a little too high is put right, and nobody loses anything by it.
func TestASmallErrorIsPutRight(t *testing.T) {
	client := newHolder(t)
	c, seat := newChallengeChain(t, map[string]uint64{client.address: 10})
	job := c.counts(c.sends(client, "", 100_000), &TokenUsage{100, 10_100})
	before, earned := c.account(client), c.earned()
	c.must(1000, nil, client.pays(overCount(job.ID)))
	c.must(1000, nil, seat.submits(&JudgeChallenge{Request: job.ID, Counted: TokenUsage{100, 10_000}}))
	if got := c.challengeTo(job.ID); got.Status != ChallengeCorrected {
		t.Fatalf("one percent too many is %+v", got)
	}
	after, now := c.account(client), c.jobByID(job.ID)
	if job.Cost != 200+40+20_200 || now.Cost != 200+40+20_000 || before.Taken-after.Taken != 200 || now.Usage.OutputTokens != 10_000 {
		t.Fatalf("it cost %d and now %d", job.Cost, now.Cost)
	}
	tally, _, _ := getRecord[providerTally](c.state, workTallyKey("alpha", 1))
	if tally.Credits[ServiceChat] != earned*now.Cost/job.Cost || now.Credits != tally.Credits[ServiceChat] {
		t.Fatalf("the provider earns %d of %d", tally.Credits[ServiceChat], earned)
	}
	if _, found := c.penaltyFor(job.ID); found || c.operator("alpha").Lies != 0 {
		t.Fatal("a small error costs something")
	}
	terms := challengeTerms()
	for _, one := range []struct {
		said, real uint64
		lie        bool
	}{{16, 0, false}, {17, 0, true}, {116, 100, false}, {117, 100, true}, {10_100, 10_000, false}, {10_101, 10_000, true}} {
		if terms.tooMany(one.said, one.real) != one.lie {
			t.Errorf("%d for %d: %v", one.said, one.real, !one.lie)
		}
	}
}

func TestWhoMayChallengeWhat(t *testing.T) {
	client, other, poor := newHolder(t), newHolder(t), newHolder(t)
	c, seat := newChallengeChain(t, map[string]uint64{client.address: 10, other.address: 1})
	open := c.sends(client, "", 1000)
	c.refused(1000, "a challenge to work still under way", client.pays(overCount(open)))
	job := c.counts(open, &TokenUsage{100, 200})
	c.refused(1000, "a challenge by another client", other.pays(overCount(job.ID)))
	c.refused(1000, "a challenge by nobody's client", poor.pays(overCount(job.ID)))
	c.refused(1000, "a challenge by a seat", seat.submits(overCount(job.ID)))
	c.refused(1000, "a judgement without a challenge", seat.submits(&JudgeChallenge{Request: job.ID, Counted: TokenUsage{1, 1}}))
	picture := c.counts(c.sends(client, "echo-1-image", 1000), nil)
	c.refused(1000, "a challenge to a picture", client.pays(overCount(picture.ID)))
	short := c.counts(c.sends(client, "", 0), &TokenUsage{100, 200})
	c.refused(1000, "a count without the length of the input", client.pays(overCount(short.ID)))

	second := c.counts(c.sends(client, "", 1000), &TokenUsage{100, 200})
	c.must(1000, nil, client.pays(overCount(job.ID)))
	c.refused(1000, "two challenges at once", client.pays(overCount(second.ID)))
	c.refused(1000, "a judgement by the provider", c.alpha.submits(&JudgeChallenge{Request: job.ID, Counted: TokenUsage{1, 1}}))
	c.refused(1000, "a judgement by the client", client.pays(&JudgeChallenge{Request: job.ID, Counted: TokenUsage{1, 1}}))

	// The seats say nothing for an hour: it is over, and costs nobody anything.
	alive := map[string]holder{"alpha": c.alpha}
	c.beats(hourMillis-60_000, alive)
	if got := c.challengeTo(job.ID); got.Status != ChallengeOpen {
		t.Fatalf("the seats have an hour: %+v", got)
	}
	c.beats(120_000, alive)
	if got := c.challengeTo(job.ID); got.Status != ChallengeUndecided {
		t.Fatalf("an hour on it is %+v", got)
	}
	c.nothingOpen()
	if _, found := c.penaltyFor(job.ID); found || c.jobByID(job.ID).Cost != job.Cost {
		t.Fatal("an undecided challenge costs something")
	}
	c.refused(dayMillis, "a challenge a day later", client.pays(overCount(second.ID)))
}

func TestAQuorumOfSeatsJudges(t *testing.T) {
	client, alpha := newHolder(t), newHolder(t)
	seats := []holder{newHolder(t), newHolder(t), newHolder(t)} // 30, 25 and 20
	c := lineChain{newMarketChain(t, seats...).clients(map[string]uint64{client.address: 1}), alpha}
	c.joinWith("alpha", alpha, testProfile("alpha", 1), ServiceChat)
	rules := tokenRules()
	rules.Challenges = challengeTerms()
	for _, seat := range seats {
		c.must(1000, nil, seat.submits(&VoteRules{Rules: rules}))
		if held, _, _ := getRecord[ServiceRules](c.state, marketRulesKey); held.Challenges != nil {
			break
		}
	}
	job := c.counts(c.sends(client, "", 1000), &TokenUsage{100, 900})
	c.must(1000, nil, client.pays(overCount(job.ID)))
	c.must(1000, nil, seats[0].submits(&JudgeChallenge{Request: job.ID, Counted: TokenUsage{100, 900}}))
	c.must(1000, nil, seats[1].submits(&JudgeChallenge{Request: job.ID, Counted: TokenUsage{100, 90}}))
	if got := c.challengeTo(job.ID); got.Status != ChallengeOpen {
		t.Fatalf("two seats that disagree decided: %+v", got)
	}
	// One of them comes round; that is two thirds.
	c.must(1000, nil, seats[0].submits(&JudgeChallenge{Request: job.ID, Counted: TokenUsage{100, 90}}))
	if got := c.challengeTo(job.ID); got.Status != ChallengeUpheld {
		t.Fatalf("55 of 75 is %+v", got)
	}
	c.nothingOpen()
	// What the seats have of the work goes down with what the provider has.
	for _, entry := range c.state.store.WorkingEntries([]byte(seatTallyPrefix)) {
		var tally seatTally
		if err := json.Unmarshal(entry.Value, &tally); err != nil || tally.Shares[ServiceChat] != "0" {
			t.Fatalf("a seat still has %+v, %v", tally, err)
		}
	}
	// And a day with nothing left in it closes like any other.
	clock, _, _ := getRecord[marketClock](c.state, marketClockKey)
	c.must(clock.EpochEnd-c.time, nil)
	epoch, found, err := getRecord[EpochRecord](c.state, epochKey(clock.Epoch))
	if err != nil || !found || epoch.Credits[ServiceChat] != 0 {
		t.Fatalf("the epoch is %+v found=%v err=%v", epoch, found, err)
	}
}

// signReceipt is what provider alpha hands over with a result.
func (c lineChain) signReceipt(id, result Hash, used *TokenUsage, by holder) *ServiceReceipt {
	c.t.Helper()
	receipt := &ServiceReceipt{Request: id, ResultHash: result, Usage: used}
	message, err := receipt.SignBytes(testChainID)
	if err != nil {
		c.t.Fatal(err)
	}
	receipt.Signature = ed25519.Sign(by.priv, message)
	return receipt
}

func TestAReceiptThatSaysOtherwiseIsProofEnough(t *testing.T) {
	client := newHolder(t)
	c, _ := newChallengeChain(t, map[string]uint64{client.address: 10})
	over := func(receipt *ServiceReceipt) txItem {
		return client.pays(&ChallengeService{Request: receipt.Request, Ground: GroundReceipt, Receipt: receipt})
	}
	job := c.counts(c.sends(client, "", 100), &TokenUsage{100, 900})
	c.refused(1000, "a receipt that says the same", over(c.signReceipt(job.ID, job.ResultHash, &TokenUsage{100, 900}, c.alpha)))
	c.refused(1000, "a receipt for more", over(c.signReceipt(job.ID, job.ResultHash, &TokenUsage{100, 901}, c.alpha)))
	c.refused(1000, "a count held to the length of the input", over(c.signReceipt(job.ID, job.ResultHash, &TokenUsage{5000, 900}, c.alpha)))
	c.refused(1000, "a receipt nobody signed for", over(c.signReceipt(job.ID, job.ResultHash, &TokenUsage{100, 90}, client)))
	c.refused(1000, "a receipt for another request", client.pays(&ChallengeService{Request: job.ID, Ground: GroundReceipt,
		Receipt: c.signReceipt(HashBytes([]byte("other")), job.ResultHash, &TokenUsage{100, 90}, c.alpha)}))
	if _, found, _ := getRecord[Challenge](c.state, challengeKey(job.ID)); found || c.operator("alpha").Lies != 0 {
		t.Fatal("a receipt that proves nothing left something behind")
	}
	c.must(1000, nil, over(c.signReceipt(job.ID, job.ResultHash, &TokenUsage{100, 90}, c.alpha)))
	if got := c.challengeTo(job.ID); got.Status != ChallengeUpheld || got.Counted != nil {
		t.Fatalf("a receipt for fewer tokens is %+v", got)
	}
	c.nothingOpen()
	if penalty, found := c.penaltyFor(job.ID); !found || penalty.Amount != "100"+linkis {
		t.Fatalf("it costs %+v", penalty)
	}

	// The same for another result than was handed over.
	record := c.record("alpha", c.alpha, enoughBond, testProfile("alpha", 1), ServiceChat)
	record.Registration = 1
	c.must(1000, []l2.ProviderRecord{record})
	job = c.counts(c.sends(client, "", 100), &TokenUsage{100, 900})
	c.must(1000, nil, over(c.signReceipt(job.ID, HashBytes([]byte("another")), &TokenUsage{100, 900}, c.alpha)))
	if got := c.operator("alpha"); got.Lies != 2 {
		t.Fatalf("another result is %+v", got)
	}
}

func TestAResultThatNeverArrived(t *testing.T) {
	client := newHolder(t)
	c, seat := newChallengeChain(t, map[string]uint64{client.address: 10})
	missing := func(id Hash) txItem {
		return client.pays(&ChallengeService{Request: id, Ground: GroundDelivery})
	}
	// Shown after all, and the count right: nobody loses anything.
	job := c.counts(c.sends(client, "", 100), &TokenUsage{100, 900})
	c.must(1000, nil, missing(job.ID))
	c.must(1000, nil, seat.submits(&JudgeChallenge{Request: job.ID, Counted: TokenUsage{100, 900}}))
	if got := c.challengeTo(job.ID); got.Status != ChallengeDelivered {
		t.Fatalf("a result that was shown is %+v", got)
	}
	if _, found := c.penaltyFor(job.ID); found || c.jobByID(job.ID).Cost != job.Cost {
		t.Fatal("asking for a result costs something")
	}
	// Shown, and shorter than reported.
	job = c.counts(c.sends(client, "", 100), &TokenUsage{100, 900})
	c.must(1000, nil, missing(job.ID))
	c.must(1000, nil, seat.submits(&JudgeChallenge{Request: job.ID, Counted: TokenUsage{100, 9}}))
	if got := c.challengeTo(job.ID); got.Status != ChallengeUpheld {
		t.Fatalf("a result shown to be shorter is %+v", got)
	}
	record := c.record("alpha", c.alpha, enoughBond, testProfile("alpha", 1), ServiceChat)
	record.Registration = 1
	c.must(1000, []l2.ProviderRecord{record})

	// Never shown: no pay and a strike, and not a token.
	job = c.counts(c.sends(client, "", 100), &TokenUsage{100, 900})
	c.must(1000, nil, missing(job.ID))
	alive := map[string]holder{"alpha": c.alpha}
	c.beats(dayMillis-60_000, alive)
	if got := c.challengeTo(job.ID); got.Status != ChallengeOpen {
		t.Fatalf("a provider has a day: %+v", got)
	}
	c.beats(120_000, alive)
	if got := c.challengeTo(job.ID); got.Status != ChallengeUndelivered {
		t.Fatalf("a day on it is %+v", got)
	}
	c.nothingOpen()
	if _, found := c.penaltyFor(job.ID); found {
		t.Fatal("a provider without power for a day loses tokens")
	}
	if operator := c.operator("alpha"); operator.Strikes == 0 || operator.Lies != 1 || operator.Bond != enoughBond {
		t.Fatalf("the provider is %+v", operator)
	}
	if got := c.jobByID(job.ID); got.Credits != 0 || got.Cost != 0 {
		t.Fatalf("the request is %+v", got)
	}
}

// Nothing of this exists until the seats vote for it, and until then no record
// looks different, so nodes can be updated one at a time.
func TestChallengesWaitForAVote(t *testing.T) {
	client := newHolder(t)
	c, seat := newTokenChain(t, map[string]uint64{client.address: 10}, nil)
	before := c.counts(c.sends(client, "", 100), &TokenUsage{100, 900})
	raw, _ := c.state.get(jobKey(before.ID))
	if strings.Contains(string(raw), "service_key") || strings.Contains(string(raw), "credits") {
		t.Fatalf("a request already looks different: %s", raw)
	}
	c.refused(1000, "a challenge before there are any", client.pays(overCount(before.ID)))
	rules := tokenRules()
	rules.Challenges = challengeTerms()
	rules.Challenges.Receipts = false
	c.must(1000, nil, seat.submits(&VoteRules{Rules: rules}))
	c.refused(1000, "a challenge to a request from before", client.pays(overCount(before.ID)))
	job := c.counts(c.sends(client, "", 100), &TokenUsage{100, 900})
	c.refused(1000, "a missing result before providers keep them", client.pays(&ChallengeService{Request: job.ID, Ground: GroundDelivery}))
	c.must(1000, nil, client.pays(overCount(job.ID)))
	// The rules go while it is open: it ends without a loser.
	c.must(1000, nil, seat.submits(&VoteRules{Rules: tokenRules()}))
	c.must(1000, nil, seat.submits(&JudgeChallenge{Request: job.ID, Counted: TokenUsage{1, 1}}))
	if got := c.challengeTo(job.ID); got.Status != ChallengeUndecided {
		t.Fatalf("without rules it is %+v", got)
	}
	if _, found := c.penaltyFor(job.ID); found {
		t.Fatal("somebody pays under rules that are gone")
	}
}

func TestChallengeTermsAreBounded(t *testing.T) {
	if err := challengeTerms().validate(); err != nil {
		t.Fatal(err)
	}
	for name, broken := range map[string]func(*ChallengeTerms){
		"no window":        func(c *ChallengeTerms) { c.WindowMillis = 0 },
		"a week's window":  func(c *ChallengeTerms) { c.WindowMillis = 7 * dayMillis },
		"no deposit":       func(c *ChallengeTerms) { c.Deposit = "0" },
		"too much deposit": func(c *ChallengeTerms) { c.Deposit = "11" + linkis },
		"a fine of words":  func(c *ChallengeTerms) { c.Fines = []string{"all"} },
		"too much reward":  func(c *ChallengeTerms) { c.RewardPercent = 11 },
	} {
		terms := challengeTerms()
		broken(terms)
		if terms.validate() == nil {
			t.Errorf("terms with %s are accepted", name)
		}
	}
}

func TestSaltedInputs(t *testing.T) {
	salt := strings.Repeat("ab", 32)
	plain, _ := InputHash("", "hello")
	salted, err := InputHash(salt, "hello")
	if err != nil || plain != HashBytes([]byte("hello")) || salted != HashBytes([]byte(salt+"\nhello")) {
		t.Fatalf("%s %s %v", plain, salted, err)
	}
	for _, wrong := range []string{"ab", strings.Repeat("AB", 32), strings.Repeat("zz", 32)} {
		if _, err := InputHash(wrong, "hello"); err == nil {
			t.Errorf("salt %q is accepted", wrong)
		}
	}
	// What was signed for cannot be shown with the salt as part of the text.
	job := Job{InputHash: salted, InputBytes: 5, ResultHash: HashBytes([]byte("r"))}
	if err := (ServiceTexts{Salt: salt, Input: "hello", Result: []byte("r")}).fits(job, GroundCount); err != nil {
		t.Fatal(err)
	}
	if (ServiceTexts{Input: salt + "\nhello", Result: []byte("r")}).fits(job, GroundCount) == nil {
		t.Fatal("the salt passes for text")
	}
}

// Only what a browser shows is counted, whatever else a result holds.
func TestWhatIsCounted(t *testing.T) {
	answer := func(inner string) []byte { return []byte(fmt.Sprintf(`{"choices":[{"message":{%s}}]}`, inner)) }
	for _, one := range []struct {
		result []byte
		want   uint64
		ok     bool
	}{
		{answer(`"content":"hello world"`), 2, true},
		{answer(`"content":"hello world","Content":"one two three four five"`), 2, true},
		{answer(`"Content":"one two three four five"`), 0, true},
		{answer(`"content":null`), 0, true},
		{answer(`"content":[1]`), 0, false},
		{[]byte(`{"choices":[{"message":null}]}`), 0, false},
		{[]byte("not json"), 0, false},
	} {
		used, ok := CountTokens("hello", one.result)
		if used.InputTokens != 1 || used.OutputTokens != one.want || ok != one.ok {
			t.Errorf("%s: %+v %v", one.result, used, ok)
		}
	}
}
