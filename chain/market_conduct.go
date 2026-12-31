package chain

import (
	"fmt"
	"time"
)

// Refused content.
//
// A provider reviews what it is asked before it answers, and says on the chain
// when it refused a request for its content: DECLINE_SERVICE with blocked set.
// Such a request fails there and then, so that it is not shown to one provider
// after another, and its client is not given back what it cost.
//
// A client with blockedLimit of them within blockedWindow is refused service by
// every seat until blockedPause has passed, and what it has waiting in line is
// dropped. Its stake is not touched. The chain only knows wallets; a provider
// holds the network addresses it sees to the same rule itself.
//
// A provider can say this only of a request the chain gave it, which it cannot
// choose, and gains nothing by it. Every report is on record.

const (
	conductPrefix = "conduct/"

	blockedLimit  = 3
	blockedWindow = int64(24 * 60 * 60 * 1000)
	blockedPause  = int64(3 * 24 * 60 * 60 * 1000)
)

// conduct is what is held against a client, in block time. A client with
// nothing against it has no record.
type conduct struct {
	Blocked        []int64 `json:"blocked,omitempty"`
	SuspendedUntil int64   `json:"suspended_until,omitempty"`
}

// recent drops the refusals too old to count.
func (c conduct) recent(now int64) []int64 {
	kept := []int64{}
	for _, at := range c.Blocked {
		if at > now-blockedWindow {
			kept = append(kept, at)
		}
	}
	return kept
}

// judges says whether refused content is counted yet.
func (s MarketSchedule) judges(at int64) bool { return at >= s.ConductFrom }

func suspendedError(client string, until int64) error {
	return fmt.Errorf("%s is suspended until %s: content review refused %d of its requests within 24 hours",
		client, time.UnixMilli(until).UTC().Format("2006-01-02 15:04 UTC"), blockedLimit)
}

// inGoodStanding refuses a client that is suspended.
func (m *market) inGoodStanding(client string) error {
	held, _, err := getRecord[conduct](m.state, conductPrefix+client)
	if err == nil && held.SuspendedUntil > m.now {
		err = suspendedError(client, held.SuspendedUntil)
	}
	return err
}

// refuseContent ends a request whose content its provider refused.
func (m *market) refuseContent(job *Job, operator *Operator) error {
	if err := m.release(job, operator); err != nil {
		return err
	}
	job.Tried = append(job.Tried, operator.ID)
	job.Declined++
	job.Blocked = true
	if err := m.fail(job); err != nil {
		return err
	}
	held, _, err := getRecord[conduct](m.state, conductPrefix+job.Client)
	if err != nil || held.SuspendedUntil > m.now {
		return err
	}
	held = conduct{Blocked: append(held.recent(m.now), m.now)}
	if len(held.Blocked) >= blockedLimit {
		held = conduct{SuspendedUntil: m.now + blockedPause}
		if err := m.dropWaiting(job.Client); err != nil {
			return err
		}
	}
	return putRecord(m.state, conductPrefix+job.Client, held)
}

// dropWaiting takes all of a client's requests out of the line.
func (m *market) dropWaiting(client string) error {
	if m.queue.Waiting == 0 {
		return nil
	}
	for _, entry := range m.state.store.WorkingEntries([]byte(queuePrefix)) {
		job, err := m.inLine(string(entry.Key))
		if err != nil {
			return err
		}
		if job.Client != client {
			continue
		}
		if err := m.leaveUnserved(&job); err != nil {
			return err
		}
	}
	return nil
}
