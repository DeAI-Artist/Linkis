package main

import (
	"crypto/ed25519"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPeerListNormalizesAddresses(t *testing.T) {
	var peers peerList
	if err := peers.Set("1.2.3.4:26700, http://5.6.7.8:26700 ,,https://nine.example:443"); err != nil {
		t.Fatalf("parsing peers: %v", err)
	}
	want := []string{"http://1.2.3.4:26700", "http://5.6.7.8:26700", "https://nine.example:443"}
	if len(peers) != len(want) {
		t.Fatalf("parsed %d peers (%v), want %d", len(peers), peers, len(want))
	}
	for index, address := range want {
		if peers[index] != address {
			t.Fatalf("peer %d is %q, want %q", index, peers[index], address)
		}
	}
}

// TestConsensusKeyAcceptsEitherLengthAndNothingElse covers the one place a
// node reads key material. A seed and a full private key are both legitimate
// on disk; anything else has to be refused here rather than produce a node
// that signs with a key nobody meant.
func TestConsensusKeyAcceptsEitherLengthAndNothingElse(t *testing.T) {
	home := t.TempDir()
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generating a key: %v", err)
	}
	full := filepath.Join(home, "full.key")
	if err := writeSecret(full, []byte("0x"+hex.EncodeToString(private)+"\n")); err != nil {
		t.Fatalf("writing the key: %v", err)
	}
	loaded, err := loadConsensusKey(full)
	if err != nil {
		t.Fatalf("loading a full key: %v", err)
	}
	if !loaded.Public().(ed25519.PublicKey).Equal(public) {
		t.Fatal("a full private key loaded as a different key")
	}

	seedPath := filepath.Join(home, "seed.key")
	if err := writeSecret(seedPath, []byte(hex.EncodeToString(private.Seed()))); err != nil {
		t.Fatalf("writing the seed: %v", err)
	}
	fromSeed, err := loadConsensusKey(seedPath)
	if err != nil {
		t.Fatalf("loading a seed: %v", err)
	}
	if !fromSeed.Public().(ed25519.PublicKey).Equal(public) {
		t.Fatal("a seed produced a different key than the private key it came from")
	}

	for name, content := range map[string]string{
		"not hex":   "zzzz\n",
		"too short": hex.EncodeToString([]byte("short")) + "\n",
		"empty":     "\n",
	} {
		path := filepath.Join(home, "bad-"+strings.ReplaceAll(name, " ", "-"))
		if err := writeSecret(path, []byte(content)); err != nil {
			t.Fatalf("writing %s: %v", name, err)
		}
		if _, err := loadConsensusKey(path); err == nil {
			t.Fatalf("%s was accepted as a consensus key", name)
		}
	}
}

// TestKeyFilesAreNotReadableByOthers matters because a consensus key is also
// the authority to vote: a key another account can read is a key that can
// double-sign on this node's behalf.
func TestKeyFilesAreNotReadableByOthers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "node.key")
	if err := writeSecret(path, []byte("0x00\n")); err != nil {
		t.Fatalf("writing a secret: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("key file mode is %o, want 600", mode)
	}
}

func TestSeatSpecParsesEveryFieldAndRejectsUnknownOnes(t *testing.T) {
	public, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generating a key: %v", err)
	}
	key := "0x" + hex.EncodeToString(public)

	var seats seatSpec
	spec := "key=" + key +
		",stake=0xF7DD7DA895BC0514BF8CF9662D712488FA799E90" +
		",endpoint=10.0.0.1:26700,moniker=first"
	if err := seats.Set(spec); err != nil {
		t.Fatalf("parsing a seat: %v", err)
	}
	if len(seats) != 1 {
		t.Fatalf("parsed %d seats, want 1", len(seats))
	}
	seat := seats[0]
	if seat.PubKey != key {
		t.Fatalf("seat key is %q, want %q", seat.PubKey, key)
	}
	// The address is lower-cased on the way in, so two spellings of one
	// account cannot become two seats.
	if seat.L2Address != "0xf7dd7da895bc0514bf8cf9662d712488fa799e90" {
		t.Fatalf("seat address is %q, want it lower-cased", seat.L2Address)
	}
	if seat.Endpoint != "10.0.0.1:26700" || seat.Moniker != "first" {
		t.Fatalf("seat endpoint/moniker came out as %q/%q", seat.Endpoint, seat.Moniker)
	}

	for name, bad := range map[string]string{
		"unknown field": "key=" + key + ",stake=0xf7dd7da895bc0514bf8cf9662d712488fa799e90,colour=red",
		"missing value": "key",
		"no key":        "stake=0xf7dd7da895bc0514bf8cf9662d712488fa799e90",
		"short key":     "key=0x00,stake=0xf7dd7da895bc0514bf8cf9662d712488fa799e90",
		"no stake":      "key=" + key,
		"bad stake":     "key=" + key + ",stake=0xnothex",
		"zero address":  "key=" + key + ",stake=0x0000000000000000000000000000000000000000",
	} {
		var refused seatSpec
		if err := refused.Set(bad); err == nil {
			t.Fatalf("%s was accepted as a seat", name)
		}
	}
}

func BenchmarkSeatSpecParse(b *testing.B) {
	public, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		b.Fatalf("generating a key: %v", err)
	}
	spec := "key=0x" + hex.EncodeToString(public) +
		",stake=0xf7dd7da895bc0514bf8cf9662d712488fa799e90,endpoint=10.0.0.1:26700,moniker=bench"
	for index := 0; index < b.N; index++ {
		var seats seatSpec
		if err := seats.Set(spec); err != nil {
			b.Fatalf("parsing a seat: %v", err)
		}
	}
}
