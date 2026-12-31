package main

import (
	"crypto/ed25519"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/P-HOW/linkis/chain"
)

// aProvider is a registered provider, the chain it talks to and the arguments
// that serve it. The first node named is one that is gone.
func aProvider(t *testing.T, online bool, upstream string) (kinds chan string, args []string, stop string) {
	t.Helper()
	kinds = make(chan string, 64)
	held := chain.Operator{Online: online}
	node := http.NewServeMux()
	node.Handle("/", fakeNode(kinds, false))
	node.HandleFunc("GET /state", func(w http.ResponseWriter, r *http.Request) {
		found := strings.HasPrefix(r.URL.Query().Get("key"), "operators/")
		_ = json.NewEncoder(w).Encode(map[string]any{"found": found, "value": held})
	})
	node.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"chain_id":"test"}`) })
	server := httptest.NewServer(node)
	t.Cleanup(server.Close)

	dir := t.TempDir()
	key, profile := filepath.Join(dir, "service.key"), filepath.Join(dir, "profile.json")
	stop = filepath.Join(dir, "stop-request")
	if err := runKeygen([]string{"-out", key}); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"name": "alpha", "endpoint": "http://127.0.0.1:1/serve", "models": []string{"m"}, "capacity": 1})
	if err := os.WriteFile(profile, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	service, err := loadConsensusKey(key)
	if err != nil {
		t.Fatal(err)
	}
	described, err := readProfile(raw)
	if err != nil {
		t.Fatal(err)
	}
	if held.MetadataHash, err = chain.ProfileHash(described); err != nil {
		t.Fatal(err)
	}
	held.ServiceKey = strings.TrimPrefix(string(chain.Ed25519Signer(service.Public().(ed25519.PublicKey))), "ed25519:")
	return kinds, []string{"-id", "alpha", "-key", key, "-profile", profile, "-node", "http://127.0.0.1:1," + server.URL,
		"-listen", "127.0.0.1:0", "-upstream", "chat=" + upstream, "-stop-file", stop}, stop
}

func anUpstream(t *testing.T) string {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) }))
	t.Cleanup(server.Close)
	return server.URL
}

func ends(t *testing.T, ended <-chan error) error {
	t.Helper()
	select {
	case err := <-ended:
		return err
	case <-time.After(20 * time.Second):
		t.Fatal("it did not end")
		return nil
	}
}

func next(t *testing.T, kinds <-chan string) string {
	t.Helper()
	select {
	case kind := <-kinds:
		return kind
	case <-time.After(20 * time.Second):
		t.Fatal("nothing was sent")
		return ""
	}
}

// A stop file ends the daemon the way a signal does: it signs off first, and
// takes the file away so that the next start is not stopped by it.
func TestAStopFileSignsOffAndEnds(t *testing.T) {
	kinds, args, stop := aProvider(t, false, anUpstream(t))
	ended := make(chan error, 1)
	go func() { ended <- runProvide(args) }()
	for next(t, kinds) != string(chain.KindProviderHeartbeat) {
	}
	if err := os.WriteFile(stop, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for next(t, kinds) != string(chain.KindSignOff) {
	}
	if err := ends(t, ended); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stop); !os.IsNotExist(err) {
		t.Fatal("the stop file is still there")
	}
}

// Back from a power cut before the chain has noticed, with its upstream still
// starting: it signs off at once instead of running into a strike.
func TestBackFromAPowerCutItSignsOffFirst(t *testing.T) {
	kinds, args, stop := aProvider(t, true, "http://127.0.0.1:1")
	ended := make(chan error, 1)
	go func() { ended <- runProvide(args) }()
	if kind := next(t, kinds); kind != string(chain.KindSignOff) {
		t.Fatalf("it said %s first", kind)
	}
	if err := os.WriteFile(stop, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ends(t, ended); err != nil {
		t.Fatal(err)
	}
}

// Without its address, which a tunnel may not have brought up yet, a provider
// does not say it serves; and what the last run left unsaid it says here too.
func TestAProviderWithoutItsAddressDoesNotServe(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	for _, online := range []bool{false, true} {
		kinds, args, _ := aProvider(t, online, anUpstream(t))
		if err := runProvide(append(args, "-listen", taken.Addr().String())); err == nil {
			t.Fatal("it ran without its address")
		}
		close(kinds)
		var said []string
		for kind := range kinds {
			said = append(said, kind)
		}
		if got := strings.Join(said, " "); online && got != string(chain.KindSignOff) || !online && got != "" {
			t.Fatalf("online before: %v, it said %q", online, got)
		}
	}
}
