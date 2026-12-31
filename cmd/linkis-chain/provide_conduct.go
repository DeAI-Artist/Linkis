package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"time"
)

// What the chain holds against a wallet this provider holds against the
// network a question comes from, by the same rule: three refused by content
// review within a day, and nothing from there is answered for three days. The
// chain is never told about networks.

const (
	refusalsAllowed = 3
	refusalsWithin  = 24 * time.Hour
	refusedFor      = 3 * 24 * time.Hour
)

// errContent is an upstream's refusal of what it was asked, as opposed to its
// failing.
var errContent = errors.New("content review refused this request; it was not answered")

// networkSuspended answers a question from a network that is refused service.
type networkSuspended struct{ until time.Time }

func (n networkSuspended) Error() string {
	return fmt.Sprintf("this network is suspended until %s: content review refused %d of its questions within 24 hours",
		n.until.UTC().Format("2006-01-02 15:04 UTC"), refusalsAllowed)
}

// refusals is what is on record against one network.
type refusals struct {
	At    []time.Time `json:"at,omitempty"`
	Until time.Time   `json:"until,omitzero"`
}

// conductBook remembers refusals by network, in a file so that a restart does
// not wipe the slate.
type conductBook struct {
	path string
	now  func() time.Time

	mu       sync.Mutex
	networks map[string]*refusals
}

func openConductBook(path string) (*conductBook, error) {
	book := &conductBook{path: path, now: time.Now, networks: map[string]*refusals{}}
	if path == "" {
		return book, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return book, nil
	}
	if err != nil {
		return nil, err
	}
	return book, json.Unmarshal(raw, &book.networks)
}

// until is when a network may ask again, or zero if it may now.
func (b *conductBook) until(network string) time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	if held := b.networks[network]; held != nil && held.Until.After(b.now()) {
		return held.Until
	}
	return time.Time{}
}

// refuse puts one more refusal on record.
func (b *conductBook) refuse(network string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	for name, held := range b.networks {
		if !held.Until.After(now) && (len(held.At) == 0 || now.Sub(held.At[len(held.At)-1]) >= refusalsWithin) {
			delete(b.networks, name)
		}
	}
	held := b.networks[network]
	switch {
	case held == nil:
		held = &refusals{}
		b.networks[network] = held
	case held.Until.After(now):
		return nil
	}
	recent := []time.Time{now}
	for _, at := range held.At {
		if now.Sub(at) < refusalsWithin {
			recent = append(recent, at)
		}
	}
	*held = refusals{At: recent}
	if len(recent) >= refusalsAllowed {
		*held = refusals{Until: now.Add(refusedFor)}
	}
	if b.path == "" {
		return nil
	}
	raw, err := json.MarshalIndent(b.networks, "", " ")
	if err != nil {
		return err
	}
	return replaceFile(b.path, raw)
}

// refusedContent says whether an upstream's error answer is its content review
// speaking, in the shape OpenAI and those that imitate it use, or in the
// gateway's own.
func refusedContent(answer []byte) bool {
	type reason struct {
		Code any `json:"code"`
	}
	var said struct {
		Error, Detail json.RawMessage
	}
	if json.Unmarshal(answer, &said) != nil {
		return false
	}
	for _, raw := range []json.RawMessage{said.Error, said.Detail} {
		var why reason
		if len(raw) == 0 || json.Unmarshal(raw, &why) != nil {
			continue
		}
		if why.Code == "content_policy_violation" || why.Code == "content_filter" {
			return true
		}
	}
	return false
}
