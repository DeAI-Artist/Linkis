package chain

import (
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/P-HOW/linkis/internal/l1store"
)

// The market as a client sees it: who serves, how good they are, where a
// request has gone, and what an address is owed. Everything here is read from
// decided state and can be checked against /state, which proves it.

//go:embed market_page.html
var marketPage []byte

func (n *Node) marketRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /market", n.handleMarket)
	mux.HandleFunc("GET /providers", n.handleProviders)
	mux.HandleFunc("GET /client", n.handleClient)
	mux.HandleFunc("GET /job", n.handleJob)
	mux.HandleFunc("GET /jobs", n.handleJobs)
	mux.HandleFunc("GET /rewards", n.handleRewards)
	mux.HandleFunc("GET /claims", n.handleClaims)
	mux.HandleFunc("GET /epochs", n.handleEpochs)
	n.challengeRoutes(mux)
	mux.HandleFunc("GET /app", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(marketPage)
	})
}

// marketView is what the market's answers are computed from.
type marketView struct {
	view  *l1store.CommittedView
	rules ServiceRules
	clock marketClock
}

func (n *Node) openMarketView(w http.ResponseWriter) (marketView, bool) {
	view, err := n.store.ViewAt(0)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return marketView{}, false
	}
	clock, open, err := committedRecord[marketClock](view, marketClockKey)
	if err == nil && !open {
		writeError(w, http.StatusNotFound, fmt.Errorf("the service market is not open yet"))
		return marketView{}, false
	}
	rules := ServiceRules{}
	if err == nil {
		rules, _, err = committedRecord[ServiceRules](view, marketRulesKey)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return marketView{}, false
	}
	return marketView{view: view, rules: rules, clock: clock}, true
}

// ProviderListing is a provider as the API shows it.
type ProviderListing struct {
	Operator
	Status string `json:"status"`
	// Trust is what one completed request is worth to it, out of 100.
	Trust uint64 `json:"trust"`
	// Rating is out of 5, weighed by its reviewers' bandwidth; zero for none.
	Rating float64 `json:"rating"`
	// SuspendedForMillis is what is left of a suspension being sat out.
	SuspendedForMillis int64 `json:"suspended_for_millis"`
}

func (m marketView) listing(operator Operator) ProviderListing {
	return ProviderListing{Operator: operator, Status: operator.Status(m.rules, m.clock.Clock),
		Trust: operator.trust(m.rules), Rating: float64(operator.Rating()) / 1000,
		SuspendedForMillis: max(0, operator.SuspendedUntil-m.clock.Clock)}
}

func (n *Node) listings(m marketView) ([]ProviderListing, error) {
	entries, err := n.store.Entries([]byte(operatorPrefix), 0)
	if err != nil {
		return nil, err
	}
	out := make([]ProviderListing, 0, len(entries))
	for _, entry := range entries {
		var operator Operator
		if err := json.Unmarshal(entry.Value, &operator); err != nil {
			return nil, fmt.Errorf("decoding %s: %w", entry.Key, err)
		}
		out = append(out, m.listing(operator))
	}
	return out, nil
}

func (n *Node) handleMarket(w http.ResponseWriter, _ *http.Request) {
	market, ok := n.openMarketView(w)
	if !ok {
		return
	}
	listings, err := n.listings(market)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	serving := map[string]int{}
	for _, term := range market.rules.Services {
		serving[term.ID] = 0
		for _, listing := range listings {
			if listing.Status == "SERVING" && listing.offers(market.rules, term.ID, "") {
				serving[term.ID]++
			}
		}
	}
	// How many could be given a request for each model with terms of its own.
	models := map[string]int{}
	for _, model := range market.rules.Models {
		models[model.ID] = 0
		for _, listing := range listings {
			if listing.Status == "SERVING" && listing.offers(market.rules, model.Service, model.ID) {
				models[model.ID]++
			}
		}
	}
	line, err := n.line()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	waiting := map[string]int{}
	for _, term := range market.rules.Services {
		waiting[term.ID] = 0
	}
	for _, place := range line {
		waiting[place.Service]++
	}
	pledges := map[string]PledgeJournal{}
	if market.rules.Pledges != nil {
		for _, asset := range market.rules.Pledges.Assets {
			read, found, err := committedRecord[PledgeJournal](market.view, pledgeJournalPrefix+asset.ID)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err)
				return
			}
			if found && read.Contract == asset.Contract {
				pledges[asset.ID] = read
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pledges":  pledges,
		"chain_id": n.config.Genesis.Params.ChainID, "rules": market.rules, "clock": market.clock, "point": market.rules.point(),
		"serving": serving, "serving_models": models, "waiting": waiting, "schedule": n.config.Genesis.market(),
	})
}

// placeInLine is one request waiting.
type placeInLine struct {
	queued
	id string
}

// line reads the line for service, first turn first.
func (n *Node) line() ([]placeInLine, error) {
	entries, err := n.store.Entries([]byte(queuePrefix), 0)
	if err != nil {
		return nil, err
	}
	out := make([]placeInLine, len(entries))
	for index, entry := range entries {
		if err := json.Unmarshal(entry.Value, &out[index].queued); err != nil {
			return nil, fmt.Errorf("decoding %s: %w", entry.Key, err)
		}
		out[index].id = string(entry.Key[strings.LastIndexByte(string(entry.Key), '/')+1:])
	}
	return out, nil
}

// handleProviders lists providers, best rated first; ?service= narrows it.
func (n *Node) handleProviders(w http.ResponseWriter, r *http.Request) {
	market, ok := n.openMarketView(w)
	if !ok {
		return
	}
	listings, err := n.listings(market)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	kept := listings[:0]
	for _, listing := range listings {
		if service := r.URL.Query().Get("service"); service == "" || listing.offers(market.rules, service, "") {
			kept = append(kept, listing)
		}
	}
	sort.SliceStable(kept, func(i, j int) bool { return kept[i].Rating > kept[j].Rating })
	writeJSON(w, http.StatusOK, map[string]any{"providers": kept})
}

// ClientStanding is what a wallet may ask for now.
type ClientStanding struct {
	Address string `json:"address"`
	// Nonce is what the wallet signs its next transaction with, past any of
	// its own this node still has waiting.
	Nonce uint64 `json:"nonce"`
	// Units is the bandwidth the wallet's stake counts for on this chain.
	Units uint64 `json:"units"`
	// Pledged is how many units its stakes in other tokens add in line and to
	// its day, and Pledges what those are; see pledge.go.
	Pledged uint64    `json:"pledged"`
	Pledges []Pledged `json:"pledges,omitempty"`
	// Blocked is how many of its requests content review has refused within the
	// last 24 hours, and SuspendedUntil, in unix milliseconds, when a wallet
	// refused service for it may ask again. Zero means it may.
	Blocked        int   `json:"blocked"`
	SuspendedUntil int64 `json:"suspended_until"`
	// Line is where the wallet stands in line. A wallet with any units may ask
	// as often as it likes.
	Line *ClientLine `json:"line,omitempty"`
	// Today is the wallet's day, which closes only the models that say so; see
	// ModelTerm.Daily. It is absent while there are none.
	Today *DayInPoints `json:"today,omitempty"`
	// taken is Today.Used in the unit the rules count in.
	taken uint64
	// Quotas is what is left today of each ModelQuota in the rules.
	Quotas []QuotaToday `json:"quotas,omitempty"`
	// counted is what the wallet has used of them.
	counted map[string]uint64
	// Daily is what it may spend in a day, on a chain where that is limited.
	*DailyLimit
	// Settled is the stake read at the anchor, and Sighting the newer figure
	// the seats have reported ahead of it, if there is one.
	Settled  *StakeAccount  `json:"settled"`
	Sighting *StakeSighting `json:"sighting"`
}

// ClientLine is a wallet's place among those asking.
type ClientLine struct {
	// Open is how many of its requests are waiting or being answered, and
	// MaxOpen how many may be.
	Open    uint64 `json:"open"`
	MaxOpen uint64 `json:"max_open"`
	// CoolingMillis is how much longer its last request puts it behind others
	// who ask, should providers be busy. Zero means it has cooled down.
	CoolingMillis int64 `json:"cooling_millis"`
}

// DailyLimit is what a wallet's units buy in a day, what it has spent of that
// today and the rest. Day counts UTC days since 1970; a new one starts at
// ResetsAt, in unix milliseconds.
type DailyLimit struct {
	Limit    uint64 `json:"limit"`
	Used     uint64 `json:"used"`
	Left     uint64 `json:"left"`
	Day      int64  `json:"day"`
	ResetsAt int64  `json:"resets_at"`
}

// QuotaToday is how often a wallet may ask today for the models of a quota.
type QuotaToday struct {
	ID string `json:"id"`
	*DailyLimit
}

// DayInPoints is the same in points; see ServiceRules.point.
type DayInPoints struct {
	Limit    float64 `json:"limit"`
	Used     float64 `json:"used"`
	Left     float64 `json:"left"`
	Day      int64   `json:"day"`
	ResetsAt int64   `json:"resets_at"`
}

// clientStanding reads what a wallet may ask for from what has been decided.
func clientStanding(view *l1store.CommittedView, schedule MarketSchedule, client string, now int64) (ClientStanding, error) {
	out := ClientStanding{Address: client}
	account, settled, err := committedRecord[StakeAccount](view, stakePrefix+client)
	if err != nil {
		return out, err
	}
	sighting, sighted, err := committedRecord[StakeSighting](view, sightingPrefix+client)
	if err != nil {
		return out, err
	}
	head, _, err := committedRecord[AnchorHead](view, anchorKey)
	if err != nil {
		return out, err
	}
	rules, _, err := committedRecord[ServiceRules](view, marketRulesKey)
	if err != nil {
		return out, err
	}
	allowance, _, err := committedRecord[Allowance](view, allowancePrefix+client)
	if err != nil {
		return out, err
	}
	if settled {
		out.Settled = &account
	}
	if sighted && sighting.Block > head.Height {
		out.Sighting = &sighting
	}
	out.Units = clientUnits(account, settled, sighting, sighted, head.Height)
	if out.Pledges, out.Pledged, err = committedPledges(view, rules, client, out.Units); err != nil {
		return out, err
	}
	held, _, err := committedRecord[conduct](view, conductPrefix+client)
	if err != nil {
		return out, err
	}
	out.Blocked = len(held.recent(now))
	if held.SuspendedUntil > now {
		out.SuspendedUntil = held.SuspendedUntil
	}
	if schedule.queues(now) {
		clock, _, err := committedRecord[marketClock](view, marketClockKey)
		if err != nil {
			return out, err
		}
		line, _, err := committedRecord[queueHead](view, queueHeadKey)
		if err != nil {
			return out, err
		}
		out.Line = &ClientLine{Open: allowance.Open, MaxOpen: maxOpenRequests}
		if allowance.Turn > line.Turn {
			out.Line.CoolingMillis = max(0, allowance.AskedAt+cooldownMillis-clock.Clock)
		}
		if allowance.Day == now/dayMillis {
			out.counted = allowance.Counted
		}
		out.Quotas = rules.quotasToday(out.Units, allowance, now)
		if rules.daily() {
			day := dayOf((out.Units+out.Pledged)*rules.DailyCostPerUnit, allowance.Taken, allowance.Day, now)
			out.taken = day.Used
			out.Today = &DayInPoints{Limit: rules.points(day.Limit), Used: rules.points(day.Used), Left: rules.points(day.Left),
				Day: day.Day, ResetsAt: day.ResetsAt}
		}
		return out, nil
	}
	out.DailyLimit = dayOf(out.Units*rules.DailyCostPerUnit, allowance.Used, allowance.Day, now)
	return out, nil
}

// quotasToday lists each quota once, in the order of the models that have them.
func (r ServiceRules) quotasToday(units uint64, account Allowance, now int64) []QuotaToday {
	var out []QuotaToday
	for _, model := range r.Models {
		if quota := model.Quota; quota != nil && !slices.ContainsFunc(out, func(one QuotaToday) bool { return one.ID == quota.ID }) {
			out = append(out, QuotaToday{ID: quota.ID, DailyLimit: dayOf(units*quota.PerUnit, account.Counted[quota.ID], account.Day, now)})
		}
	}
	return out
}

// dayOf is what is left of today, when used was counted on the given day.
func dayOf(limit, used uint64, counted, now int64) *DailyLimit {
	day := now / dayMillis
	if counted != day {
		used = 0
	}
	return &DailyLimit{Limit: limit, Used: used, Left: limit - min(used, limit), Day: day, ResetsAt: (day + 1) * dayMillis}
}

func (n *Node) handleClient(w http.ResponseWriter, r *http.Request) {
	address, err := normalizeEVMAddress(r.URL.Query().Get("address"))
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("address: %w", err))
		return
	}
	market, ok := n.openMarketView(w)
	if !ok {
		return
	}
	standing, err := clientStanding(market.view, *n.config.Genesis.market(), address, time.Now().UnixMilli())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	signer := Signer(evmScheme + address)
	committed, err := committedNonces{market.view}.Nonce(signer)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	standing.Nonce = n.mempool.NextNonce(signer, committed)
	writeJSON(w, http.StatusOK, standing)
}

func (n *Node) handleJob(w http.ResponseWriter, r *http.Request) {
	id, err := ParseHash(r.URL.Query().Get("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("id: %w", err))
		return
	}
	market, ok := n.openMarketView(w)
	if !ok {
		return
	}
	job, found, err := committedRecord[Job](market.view, jobKey(id))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, fmt.Errorf("there is no request %s", id))
		return
	}
	answer := map[string]any{"job": job, "remaining_millis": max(0, job.Deadline-market.clock.Clock)}
	if job.Taken != 0 && job.Status != JobFailed {
		answer["points"] = market.rules.points(job.Taken)
	}
	if job.Status == JobQueued {
		line, err := n.line()
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		// Those before it that ask for the same service. It can be served
		// sooner than that if they ask for a model it does not.
		ahead := 0
		for _, place := range line {
			if place.id == job.ID.String() {
				break
			}
			if place.Service == job.Service {
				ahead++
			}
		}
		answer["ahead"] = ahead
	}
	if challenge, found, err := committedRecord[Challenge](market.view, challengeKey(id)); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	} else if found {
		answer["challenge"] = challenge
		if penalty, found, err := committedRecord[Penalty](market.view, PenaltyKey(id)); err == nil && found {
			answer["penalty"] = penalty
		}
	}
	if job.Provider != "" {
		operator, found, err := committedRecord[Operator](market.view, operatorPrefix+job.Provider)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if found && operator.Profile != nil {
			answer["endpoint"] = operator.Profile.Endpoint
		}
	}
	writeJSON(w, http.StatusOK, answer)
}

// handleJobs lists the requests a provider has to answer.
func (n *Node) handleJobs(w http.ResponseWriter, r *http.Request) {
	provider := r.URL.Query().Get("provider")
	if err := identifier("provider", provider); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	market, ok := n.openMarketView(w)
	if !ok {
		return
	}
	prefix := openJobPrefix + provider + "/"
	entries, err := n.store.Entries([]byte(prefix), 0)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	jobs := []Job{}
	for _, entry := range entries {
		job, found, err := committedRecord[Job](market.view, jobPrefix+strings.TrimPrefix(string(entry.Key), prefix))
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if found && job.Status == JobAssigned && job.Provider == provider {
			jobs = append(jobs, job)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": jobs, "clock": market.clock.Clock})
}

// EpochListing is a finished epoch and the vote on it. An epoch pays nothing
// until seats holding a quorum of the voting power, more than two thirds, have
// signed it; the asset layer checks the same signatures against the same power.
type EpochListing struct {
	EpochRecord
	Votes    []EpochVote `json:"votes"`
	Power    uint64      `json:"power"`
	Quorum   uint64      `json:"quorum"`
	Approved bool        `json:"approved"`
}

// EpochVote is one seat's signature on an epoch.
type EpochVote struct {
	Seat    SeatID `json:"seat"`
	Address string `json:"address"`
	Power   uint64 `json:"power"`
}

// handleEpochs lists finished epochs, newest first, and the open one.
func (n *Node) handleEpochs(w http.ResponseWriter, r *http.Request) {
	market, ok := n.openMarketView(w)
	if !ok {
		return
	}
	seats, err := n.state.SeatSet()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	epochs, first := []EpochListing{}, n.config.Genesis.market().FirstEpoch
	for epoch := market.clock.Epoch - 1; epoch >= first && len(epochs) < 60; epoch-- {
		record, found, err := committedRecord[EpochRecord](market.view, epochKey(epoch))
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if !found {
			break
		}
		publication, _, err := committedRecord[RootPublication](market.view, PublicationKey(epoch))
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		listing := EpochListing{EpochRecord: record, Votes: []EpochVote{}, Approved: publication.Claimable,
			Quorum: seats.Quorum()}
		if publication.StakeTotal != 0 {
			listing.Quorum = publication.StakeTotal*2/3 + 1
		}
		for _, signed := range publication.Signatures {
			listing.Votes = append(listing.Votes, EpochVote{Seat: signed.Seat, Address: signed.Address, Power: signed.Power})
			listing.Power += signed.Power
		}
		epochs = append(epochs, listing)
	}
	writeJSON(w, http.StatusOK, map[string]any{"open": market.clock, "epochs": epochs})
}

// handleClaims gives an epoch's leaves and, once the seats have approved it,
// the call that settles it. A seat sends that call within a minute or so;
// anybody may, and pays only the gas.
func (n *Node) handleClaims(w http.ResponseWriter, r *http.Request) {
	epoch, err := strconv.ParseUint(r.URL.Query().Get("epoch"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("epoch must be a number"))
		return
	}
	market, ok := n.openMarketView(w)
	if !ok {
		return
	}
	publication, found, err := committedRecord[RootPublication](market.view, PublicationKey(epoch))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	claims, err := epochClaims(n.store, epoch)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !found || len(claims) == 0 {
		writeError(w, http.StatusNotFound, fmt.Errorf("no such reward epoch"))
		return
	}
	answer := map[string]any{"epoch": epoch, "root": publication.Root, "approved": publication.Claimable,
		"contract": publication.DestinationContract, "chain_id": publication.DestinationChainID, "claims": claims}
	if publication.Claimable {
		call, err := publication.Call(claims)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		answer["calldata"] = "0x" + hex.EncodeToString(call)
	}
	writeJSON(w, http.StatusOK, answer)
}

// handleRewards names the accounts an address's rewards go to and what it has
// done in the open epoch. What the accounts hold is the asset layer's to say:
// RewardAccounts.accountsOf.
func (n *Node) handleRewards(w http.ResponseWriter, r *http.Request) {
	address, err := normalizeEVMAddress(r.URL.Query().Get("address"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	market, ok := n.openMarketView(w)
	if !ok {
		return
	}
	schedule := n.config.Genesis.market()
	word, err := addressWordOf(address)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	accounts := []RewardAccount{{Account: "0x" + hex.EncodeToString(word), Kind: ClaimCoordinator}}
	operators, err := n.store.Entries([]byte(operatorPrefix), 0)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	for _, entry := range operators {
		var operator Operator
		if err := json.Unmarshal(entry.Value, &operator); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if strings.EqualFold(operator.RewardAddress, address) {
			accounts = append(accounts, providerRewardAccount(operator.ID, operator.Registration))
		}
	}
	open := map[string]uint64{}
	work, err := n.store.Entries([]byte(workTallyPrefix), 0)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	for _, entry := range work {
		var tally providerTally
		if err := json.Unmarshal(entry.Value, &tally); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if strings.EqualFold(tally.Recipient, address) {
			for service, credits := range tally.Credits {
				open[service] += credits
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"address": address, "contract": schedule.RootManager, "chain_id": schedule.DestinationChainID,
		"accounts": accounts, "open_epoch": market.clock.Epoch, "open_credits": open,
	})
}
