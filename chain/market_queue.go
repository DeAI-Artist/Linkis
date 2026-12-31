package chain

import (
	"encoding/json"
	"fmt"
	"strings"
)

// The line for service.
//
// A client with any bandwidth may ask as often as it likes. While a provider
// has room its request goes there in the next block. When every provider is
// busy it waits in line, and bandwidth decides the order.
//
// The order is that of weighted fair queueing. Each request takes a turn,
//
//	turn = start + cost / bandwidth
//	cost = what its tokens come to (see market_tokens.go), or its service's
//	       cost times what its model counts as (see ModelTerm)
//	start = the later of the line's own turn and the client's last one
//
// and the lowest turn goes next. The line's turn is the latest start among
// the requests that have left it. What follows from that:
//
//   - Of clients that have not asked lately, the one with more bandwidth goes
//     first.
//   - A client that has just asked starts from its last turn and not from the
//     line's, so it falls behind the others: it cools down. How far is one over
//     its bandwidth, so with enough more than theirs it is still ahead.
//   - While the line is kept busy each client gets work in proportion to its
//     bandwidth, and none waits for ever. Splitting a stake over many wallets
//     gains nothing: their turns add up to the same.
//   - Asking while nobody else does costs nothing later. The line's turn moves
//     along with the one client's, and a last turn is forgotten altogether
//     cooldownMillis after it was taken.
//
// Requests are put in line by the block's transactions and taken out at its
// end, so those of one block are ordered by their turns and not by where the
// proposer put them.
//
// The day's allowance is what it was, but it no longer limits asking. It
// limits what a client's requests can earn a provider: past it they are served
// and pay nothing. Otherwise a provider could ask itself without end from one
// small stake and take the whole of a day's reward.

const (
	queuePrefix  = "queue/"
	queueHeadKey = "market/queue"

	timerWait = "wait"

	// JobQueued is a request in line.
	JobQueued = "QUEUED"

	// turnScale is how far one point of cost puts back a client with one unit
	// of bandwidth. There are at most 1e8 units, and a turn is at least one.
	turnScale = uint64(100_000_000)
	// maxWaiting bounds the line. When it is full the last in it makes way for
	// a request with an earlier turn.
	maxWaiting = 512
	// maxOpenRequests is how many requests one client may have waiting and
	// being answered.
	maxOpenRequests = uint64(5)
	// waitMillis is how long a request stays in line.
	waitMillis = int64(10 * 60 * 1000)
	// cooldownMillis is how long a client's last turn is held against it.
	cooldownMillis = int64(10 * 60 * 1000)
)

// queueHead is the line as a whole.
type queueHead struct {
	Turn    uint64 `json:"turn"`
	Waiting uint64 `json:"waiting"`
}

// queued is what the line itself says of a request, so that one nobody can
// take now is passed over without reading it.
type queued struct {
	Service string `json:"service"`
	Model   string `json:"model"`
	// At is the block that put it in line, which is never the one it is drawn
	// in. Zero is one that need not wait.
	At uint64 `json:"at,omitempty"`
}

func queueKey(job Job) string {
	return fmt.Sprintf("%s%020d/%020d/%s", queuePrefix, job.Turn, job.RequestedAt, job.ID)
}

// queues says whether requests wait in line, or are refused as they used to be
// when no provider has room.
func (s MarketSchedule) queues(at int64) bool { return at >= s.QueueFrom }

// offered says whether any provider still to be tried serves this at all,
// busy or not.
func (m *market) offered(job Job) bool {
	for _, name := range m.names {
		operator := m.operators[name]
		if operator.Status(m.rules, m.clock.Clock) == "SERVING" && operator.offers(m.rules, job.Service, job.Model) && !contains(job.Tried, name) {
			return true
		}
	}
	return false
}

// takeTurn puts a client's request in line.
func (m *market) takeTurn(id Hash, client string, units uint64, term ServiceTerm, body RequestService) error {
	account, _, err := getRecord[Allowance](m.state, allowancePrefix+client)
	if err != nil {
		return err
	}
	if account.Open >= maxOpenRequests {
		return tooManyOpen(client, account.Open)
	}
	job := Job{
		ID: id, Client: client, Service: body.Service, Model: body.Model, InputHash: body.InputHash,
		RequestedAt: m.now, Tried: []string{}, InputBytes: body.InputBytes,
	}
	// What providers earn is decided by the client's LINKIS alone.
	extra, err := m.pledged(client, units)
	if err != nil {
		return err
	}
	term.Cost = term.expected(body.InputBytes)
	if term.Tokens != nil {
		job.Units, job.Pledged = units, extra
	}
	if !m.offered(job) {
		return fmt.Errorf("no provider can take a %s request now", body.Service)
	}
	if day := m.now / dayMillis; account.Day != day {
		account.Day, account.Used, account.Spent, account.Taken, account.Counted = day, 0, nil, 0, nil
	}
	if m.rules.daily() {
		if err := m.rules.withinDay(client, units+extra, account.Taken, body); err != nil {
			return err
		}
		account.Taken += term.Cost
		job.Taken = term.Cost
	}
	if err := m.rules.withinQuota(client, units, account.Counted, body); err != nil {
		return err
	}
	job.Day = account.Day
	own, priced := m.rules.model(job.Service, job.Model)
	if own.Quota != nil {
		if account.Counted == nil {
			account.Counted = map[string]uint64{}
		}
		account.Counted[own.Quota.ID]++
		job.Quota = own.Quota.ID
	}
	job.Times = own.Times
	if job.Model == "" || priced || !m.schedule.drawsLater(m.now) {
		job.Cost = account.count(term, units*m.rules.DailyCostPerUnit, m.schedule.judges(m.now))
	}
	job.Start = m.queue.Turn
	if account.Turn > job.Start && (account.Open > 0 || m.clock.Clock-account.AskedAt < cooldownMillis) {
		job.Start = account.Turn
	}
	job.Turn = job.Start + m.rules.turns(term.Cost, units+extra)
	if m.queue.Waiting >= maxWaiting {
		if err := m.makeWay(job); err != nil {
			return err
		}
	}
	account.Turn, account.AskedAt = job.Turn, m.clock.Clock
	account.Open++
	if err := putRecord(m.state, allowancePrefix+client, account); err != nil {
		return err
	}
	return m.wait(&job)
}

// count says what of a request is rewarded: all of it while the client is
// within the limit its bandwidth gives it for the day, nothing past it. Each
// service has the whole limit to itself.
func (a *Allowance) count(term ServiceTerm, limit uint64, byService bool) uint64 {
	if !byService {
		if a.Used+term.Cost > limit {
			return 0
		}
		a.Used += term.Cost
		return term.Cost
	}
	if a.Spent[term.ID]+term.Cost > limit {
		return 0
	}
	if a.Spent == nil {
		a.Spent = map[string]uint64{}
	}
	a.Spent[term.ID] += term.Cost
	return term.Cost
}

// uncount takes a request of the account's day out of its quota.
func (a *Allowance) uncount(job *Job) {
	if used := a.Counted[job.Quota]; job.Quota != "" && used != 0 {
		a.Counted[job.Quota] = used - 1
	}
	job.Quota = ""
}

func tooManyOpen(client string, open uint64) error {
	return fmt.Errorf("%s has %d requests waiting or being answered; one of them has to finish first", client, open)
}

// makeWay drops the last in a full line for a request that comes before it.
// It is never one of the same client's: each of those has a later turn than
// the one before.
func (m *market) makeWay(job Job) error {
	line := m.state.store.WorkingEntries([]byte(queuePrefix))
	last := string(line[len(line)-1].Key)
	if last <= queueKey(job) {
		return fmt.Errorf("%d requests are waiting, all of them ahead of this one", len(line))
	}
	dropped, err := m.inLine(last)
	if err != nil {
		return err
	}
	return m.leaveUnserved(&dropped)
}

// inLine reads the request at a place in line.
func (m *market) inLine(key string) (Job, error) {
	job, found, err := getRecord[Job](m.state, jobPrefix+key[strings.LastIndexByte(key, '/')+1:])
	if err == nil && !found {
		err = fmt.Errorf("%s names a job this chain does not have", key)
	}
	return job, err
}

// wait puts a request at its turn in line. One its provider handed back keeps
// the turn it had.
func (m *market) wait(job *Job) error {
	job.Status, job.Provider, job.Registration = JobQueued, "", 0
	job.Deadline = m.clock.Clock + waitMillis
	m.queue.Waiting++
	place := queued{Service: job.Service, Model: job.Model}
	if m.schedule.drawsLater(m.now) {
		place.At = m.at
	}
	if err := putRecord(m.state, queueKey(*job), place); err != nil {
		return err
	}
	if err := m.arm(job.Deadline, timerWait, job.ID.String()); err != nil {
		return err
	}
	return putRecord(m.state, jobKey(job.ID), job)
}

func (m *market) leaveLine(job *Job) error {
	m.queue.Waiting--
	if err := m.remove(queueKey(*job)); err != nil {
		return err
	}
	return m.remove(timerKey(job.Deadline, timerWait, job.ID.String()))
}

// leaveUnserved fails a request that nobody had room for in time.
func (m *market) leaveUnserved(job *Job) error {
	if err := m.leaveLine(job); err != nil {
		return err
	}
	return m.fail(job)
}

// waitDue ends a wait that has gone on too long.
func (m *market) waitDue(id string) error {
	job, found, err := getRecord[Job](m.state, jobPrefix+id)
	if err != nil || !found || job.Status != JobQueued || job.Deadline > m.clock.Clock {
		return err
	}
	return m.leaveUnserved(&job)
}

// dispatch gives whatever room providers have at the end of a block to the
// line, first turn first. A request that none of those with room can take is
// passed over, and holds up nobody behind it, and so is one that came in this
// very block; see pick.
func (m *market) dispatch() error {
	if m.queue.Waiting == 0 || !m.room("", "") {
		return nil
	}
	for _, entry := range m.state.store.WorkingEntries([]byte(queuePrefix)) {
		var what queued
		if err := json.Unmarshal(entry.Value, &what); err != nil {
			return fmt.Errorf("decoding %s: %w", entry.Key, err)
		}
		term, known := m.rules.termFor(what.Service, what.Model)
		if !known || what.At == m.at || !m.room(what.Service, what.Model) {
			continue
		}
		job, err := m.inLine(string(entry.Key))
		if err != nil {
			return err
		}
		operator := m.pick(job)
		if operator == nil {
			continue
		}
		if err := m.leaveLine(&job); err != nil {
			return err
		}
		m.queue.Turn = max(m.queue.Turn, job.Start)
		if err := m.assign(&job, operator, term); err != nil {
			return err
		}
		if !m.room("", "") {
			return nil
		}
	}
	return nil
}

// undrawn says whether the block at a height put a request in line, for the
// next one to draw. A quiet chain does not wait with that one.
func undrawn(state *State, height uint64) (bool, error) {
	head, _, err := getRecord[queueHead](state, queueHeadKey)
	if err != nil || head.Waiting == 0 {
		return false, err
	}
	for _, entry := range state.store.WorkingEntries([]byte(queuePrefix)) {
		var what queued
		if err := json.Unmarshal(entry.Value, &what); err != nil {
			return false, fmt.Errorf("decoding %s: %w", entry.Key, err)
		}
		if what.At == height {
			return true, nil
		}
	}
	return false, nil
}

// room says whether any provider could take one more request: of this service
// and model, or of whatever it offers if service is empty.
func (m *market) room(service, model string) bool {
	for _, operator := range m.operators {
		if operator.Status(m.rules, m.clock.Clock) == "SERVING" && operator.InFlight < operator.Profile.Capacity &&
			(service == "" || operator.offers(m.rules, service, model)) {
			return true
		}
	}
	return false
}

// closeAccount closes a request in its client's account. One that failed
// through no fault of the client's gives back what it took, its turn too
// unless the client has taken another since. A request from before there was a
// line has no turn, and its account is written only when it was before.
func (m *market) closeAccount(job *Job, giveBack bool) error {
	if job.Turn == 0 && !giveBack {
		return nil
	}
	account, found, err := getRecord[Allowance](m.state, allowancePrefix+job.Client)
	if err != nil || !found || job.Turn == 0 && account.Day != job.Day {
		return err
	}
	if giveBack && account.Day == job.Day {
		account.Used -= min(account.Used, job.Cost)
		if spent := account.Spent[job.Service]; spent != 0 {
			account.Spent[job.Service] = spent - min(spent, job.Cost)
		}
	}
	if job.Status == JobFailed && account.Day == job.Day {
		account.Taken -= min(account.Taken, job.Taken)
		account.uncount(job)
	}
	if job.Turn != 0 {
		account.Open -= min(account.Open, 1)
		if giveBack && account.Turn == job.Turn {
			account.Turn = job.Start
		}
	}
	return putRecord(m.state, allowancePrefix+job.Client, account)
}
