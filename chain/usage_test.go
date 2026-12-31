package chain

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func usageLines(t *testing.T, dir, day string) []Usage {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "usage-"+day+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var out []Usage
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var one Usage
		if json.Unmarshal([]byte(line), &one) == nil {
			out = append(out, one)
		}
	}
	return out
}

func requestBy(t *testing.T, client holder, nonce uint64, text string) (Tx, Hash) {
	t.Helper()
	item := client.pays(RequestService{Service: ServiceChat, InputHash: HashBytes([]byte(text))})
	tx, err := NewTx(testChainID, item.signer, nonce, item.body, item.sign)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := tx.TxHash()
	if err != nil {
		t.Fatal(err)
	}
	return tx, digest
}

func TestANodeWritesDownWhoAskedOnceABlockTookItIn(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "usage")
	log, err := openUsageLog(dir, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 25, 23, 59, 59, 0, time.UTC)
	log.now = func() time.Time { return now }
	client := newHolder(t)
	ask := func(nonce uint64, text string) (Tx, Hash) {
		t.Helper()
		return requestBy(t, client, nonce, text)
	}
	taken, takenHash := ask(0, "taken")
	refused, refusedHash := ask(1, "refused")
	elsewhere, _ := ask(2, "asked of another node")
	log.note(taken, takenHash, "203.0.113.7")
	log.note(refused, refusedHash, "203.0.113.7")
	// A crash has cut the day's last line short.
	path := filepath.Join(dir, "usage-2026-12-25.jsonl")
	if err := os.WriteFile(path, []byte(`{"at":"2026-`), 0o600); err != nil {
		t.Fatal(err)
	}
	now = now.Add(5 * time.Second) // the block comes on the next day
	log.decided(41, []Tx{taken, refused, elsewhere}, func(tx Hash) bool { return tx != refusedHash })
	log.decided(42, []Tx{taken}, func(Hash) bool { return true })
	log.close()
	got := usageLines(t, dir, "2026-12-25")
	want := Usage{At: time.Date(2026, 12, 25, 23, 59, 59, 0, time.UTC), IP: "203.0.113.7", Address: client.address, Service: ServiceChat, Tx: takenHash, Height: 41}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("wrote %+v, want only %+v", got, want)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the records can be read by others: %v %v", info.Mode(), err)
	}
}

func TestUsageForgetsWhatNoBlockTakesIn(t *testing.T) {
	log, err := openUsageLog(t.TempDir(), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer log.close()
	now := time.Now()
	log.now = func() time.Time { return now }
	for i := range usagePending {
		log.pending[HashBytes([]byte{byte(i), byte(i >> 8)})] = Usage{At: now}
	}
	tx, digest := requestBy(t, newHolder(t), 0, "x")
	log.note(tx, digest, "203.0.113.7")
	if _, held := log.pending[digest]; held || len(log.pending) != usagePending {
		t.Fatal("the node remembers more senders than it said it would")
	}
	now = now.Add(usageWait + time.Second)
	log.note(tx, digest, "203.0.113.7")
	if _, held := log.pending[digest]; !held || len(log.pending) != 1 {
		t.Fatalf("%d senders held after the old ones ran out, want the new one", len(log.pending))
	}
}

// What a browser posts is noted with its address; what another node passes on
// is that node's to note.
func TestOnlyTheNodeThatWasAskedNotesTheCaller(t *testing.T) {
	node := relayNode(t, "http://127.0.0.1:9")
	usage, err := openUsageLog(t.TempDir(), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer usage.close()
	node.usage, node.config.Proxies = usage, []netip.Addr{netip.MustParseAddr("13.63.108.98")}
	height := int64(0)
	post := func(text, relayed string) Hash {
		t.Helper()
		client := newHolder(t)
		height++
		if err := node.store.StageHeight(height); err != nil {
			t.Fatal(err)
		}
		if err := putRecord(node.state, marketClockKey, marketClock{}); err != nil {
			t.Fatal(err)
		}
		if err := node.state.SetStake(stakeOf(client.address, 1, 9_841_756)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := node.store.Commit(); err != nil {
			t.Fatal(err)
		}
		tx, digest := requestBy(t, client, 0, text)
		raw, _ := json.Marshal(tx)
		request := httptest.NewRequest(http.MethodPost, "/tx", bytes.NewReader(raw))
		request.RemoteAddr = "13.63.108.98:4000"
		request.Header.Set("X-Real-IP", "203.0.113.7")
		request.Header.Set("X-Linkis-Relayed", relayed)
		recorder := httptest.NewRecorder()
		node.routes().ServeHTTP(recorder, request)
		if recorder.Code != http.StatusAccepted {
			t.Fatalf("%d: %s", recorder.Code, recorder.Body)
		}
		return digest
	}
	asked, passedOn := post("asked here", ""), post("passed on", "1")
	if len(usage.pending) != 1 || usage.pending[asked].IP != "203.0.113.7" {
		t.Fatalf("noted %v (asked here %s, passed on %s)", usage.pending, asked.Short(), passedOn.Short())
	}
}

func TestCallerIPBelievesOnlyTheProxiesItIsGiven(t *testing.T) {
	proxies := []netip.Addr{netip.MustParseAddr("13.63.108.98")}
	for _, one := range []struct{ remote, header, want string }{
		{"13.63.108.98:5000", "203.0.113.7", "203.0.113.7"},
		{"13.63.108.98:5000", "2001:db8::7", "2001:db8::7"},
		{"13.63.108.98:5000", "", ""},
		{"[::ffff:13.63.108.98]:5000", "203.0.113.7", "203.0.113.7"},
		{"198.51.100.9:5000", "203.0.113.7", "198.51.100.9"},
	} {
		request := httptest.NewRequest(http.MethodPost, "/tx", nil)
		request.RemoteAddr = one.remote
		request.Header.Set("X-Real-IP", one.header)
		got, err := CallerIP(request, proxies)
		if (err != nil) != (one.want == "") || err == nil && got.String() != one.want {
			t.Fatalf("%s saying %q: %v %v, want %q", one.remote, one.header, got, err, one.want)
		}
	}
}
