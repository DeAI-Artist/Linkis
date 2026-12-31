package chain

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Usage is one piece of work somebody asked the network for, as the node they
// asked saw it: which wallet, from which network address, when, and the
// transaction that proves it.
//
// It is the node's own note, not part of the chain. A wallet's network
// address is personal, so no block carries it, no other node is told it, and
// no route serves it: whoever runs the node reads it from its disk. The
// `linkis-chain usage` service turns the notes into a map.
type Usage struct {
	At time.Time `json:"at"`
	// IP is empty when a reverse proxy did not say who was asking.
	IP      string `json:"ip"`
	Address string `json:"address"`
	Service string `json:"service"`
	Tx      Hash   `json:"tx"`
	// Height is the block that took the request in.
	Height uint64 `json:"height"`
}

const (
	// usageWait is how long a request may take to reach a block before the
	// node forgets who sent it.
	usageWait = 30 * time.Minute
	// usagePending bounds how many it remembers at once.
	usagePending = 16384
	// usageDayLimit bounds one day's file, about a million requests, so that
	// a flood cannot fill the disk the chain itself is on.
	usageDayLimit = 256 << 20
)

// usageLog remembers who sent each request until a block takes it in, and
// then writes it down. A nil usageLog does nothing.
type usageLog struct {
	dir string
	log *slog.Logger
	now func() time.Time

	mu      sync.Mutex
	pending map[Hash]Usage
	closed  bool

	// lines go to the disk on a goroutine of their own: deciding blocks
	// never waits for it, and goes on without it if it falls behind.
	lines chan Usage
	done  chan struct{}
}

func openUsageLog(dir string, log *slog.Logger) (*usageLog, error) {
	if dir == "" {
		return nil, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("usage records: %w", err)
	}
	u := &usageLog{dir: dir, log: log, now: time.Now, pending: map[Hash]Usage{}, lines: make(chan Usage, 4096), done: make(chan struct{})}
	go u.write()
	return u, nil
}

// note remembers who sent a request this node took in.
func (u *usageLog) note(tx Tx, digest Hash, from string) {
	if u == nil || tx.Kind != KindRequestService {
		return
	}
	address, err := clientOf(tx.From)
	if err != nil {
		return
	}
	var body RequestService
	if json.Unmarshal(tx.Body, &body) != nil {
		return
	}
	now := u.now().UTC().Truncate(time.Millisecond)
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.pending) >= usagePending {
		for hash, one := range u.pending {
			if now.Sub(one.At) > usageWait {
				delete(u.pending, hash)
			}
		}
		if len(u.pending) >= usagePending {
			return
		}
	}
	u.pending[digest] = Usage{At: now, IP: from, Address: address, Service: body.Service, Tx: digest}
}

// decided writes down the requests a block took in. ok says whether one was
// carried out: a request the chain refused is nobody's use of it.
func (u *usageLog) decided(height uint64, txs []Tx, ok func(Hash) bool) {
	if u == nil {
		return
	}
	for _, tx := range txs {
		if tx.Kind != KindRequestService {
			continue
		}
		digest, err := tx.TxHash()
		if err != nil {
			continue
		}
		u.mu.Lock()
		one, mine := u.pending[digest]
		delete(u.pending, digest)
		u.mu.Unlock()
		if mine && ok(digest) {
			one.Height = height
			u.hand(one)
		}
	}
}

func (u *usageLog) hand(one Usage) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return
	}
	select {
	case u.lines <- one:
	default:
		u.log.Warn("a usage record was dropped: the disk is too slow")
	}
}

func (u *usageLog) write() {
	defer close(u.done)
	for one := range u.lines {
		if err := u.append(one); err != nil {
			u.log.Warn("a usage record was not written", "error", err.Error())
		}
	}
}

// append adds one line to the file of the day, UTC. It ends a line a crash cut
// short, so that only that one is lost.
func (u *usageLog) append(one Usage) error {
	raw, err := json.Marshal(one)
	if err != nil {
		return err
	}
	path := filepath.Join(u.dir, "usage-"+one.At.Format(time.DateOnly)+".jsonl")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	if size >= usageDayLimit {
		return errors.New("the day's file is full")
	}
	line := append(raw, '\n')
	if last := make([]byte, 1); size > 0 {
		if _, err := file.ReadAt(last, size-1); err != nil {
			return err
		}
		if last[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	_, err = file.Write(line)
	return err
}

// close writes what is waiting.
func (u *usageLog) close() {
	if u == nil {
		return
	}
	u.mu.Lock()
	if !u.closed {
		u.closed = true
		close(u.lines)
	}
	u.mu.Unlock()
	<-u.done
}

// CallerIP is the network address a request came from. A reverse proxy named
// in proxies is believed about whom it speaks for; nobody else is.
func CallerIP(r *http.Request, proxies []netip.Addr) (netip.Addr, error) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, err
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, err
	}
	peer = peer.Unmap().WithZone("")
	for _, proxy := range proxies {
		if peer == proxy {
			if peer, err = netip.ParseAddr(r.Header.Get("X-Real-IP")); err != nil {
				return netip.Addr{}, errors.New("the proxy did not say who is asking")
			}
			return peer.Unmap().WithZone(""), nil
		}
	}
	return peer, nil
}
