package chain

import (
	"reflect"
	"testing"
)

func TestACheckedSignatureVouchesOnlyForTheExactBytes(t *testing.T) {
	h := newHolder(t)
	tx, err := NewTx(testChainID, h.signer(), 3, &Heartbeat{Subject: "WORKER", ID: "w", At: 9, Capacity: 1}, SignWithEd25519(h.priv))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Check(testChainID); err != nil {
		t.Fatalf("a good transaction: %v", err)
	}
	if _, err := tx.Check(testChainID); err != nil {
		t.Fatalf("the same transaction checked again: %v", err)
	}
	if _, err := tx.Check("another-chain"); err == nil {
		t.Fatal("a transaction checked for one chain passed for another")
	}
	resigned := tx
	resigned.Signature = append(Sig(nil), tx.Signature...)
	resigned.Signature[0] ^= 1
	if _, err := resigned.Check(testChainID); err == nil {
		t.Fatal("a corrupted signature passed after the good one was checked")
	}
	if _, err := resigned.Check(testChainID); err == nil {
		t.Fatal("a corrupted signature passed the second time it was checked")
	}
	other, err := NewTx(testChainID, h.signer(), 3, &Heartbeat{Subject: "WORKER", ID: "w", At: 10, Capacity: 1}, SignWithEd25519(h.priv))
	if err != nil {
		t.Fatal(err)
	}
	swapped := tx
	swapped.Body = other.Body
	if _, err := swapped.Check(testChainID); err == nil {
		t.Fatal("a body swapped under a checked signature passed")
	}
	renumbered := tx
	renumbered.Nonce = 4
	if _, err := renumbered.Check(testChainID); err == nil {
		t.Fatal("a nonce changed under a checked signature passed")
	}
}

// TestAKeptTransactionHashIsTheCanonicalOne: a hash kept under the raw fields
// is the hash of the canonical encoding, for the transaction it was computed
// for and for no other.
func TestAKeptTransactionHashIsTheCanonicalOne(t *testing.T) {
	h := newHolder(t)
	tx, err := NewTx(testChainID, h.signer(), 5, &Heartbeat{Subject: "WORKER", ID: "w", At: 11, Capacity: 1}, SignWithEd25519(h.priv))
	if err != nil {
		t.Fatal(err)
	}
	other, err := NewTx(testChainID, h.signer(), 5, &Heartbeat{Subject: "WORKER", ID: "w", At: 12, Capacity: 1}, SignWithEd25519(h.priv))
	if err != nil {
		t.Fatal(err)
	}
	variants := map[string]Tx{"the transaction": tx, "the same, asked again": tx}
	renumbered := tx
	renumbered.Nonce = 6
	variants["another nonce"] = renumbered
	reworded := tx
	reworded.Body = other.Body
	variants["another body"] = reworded
	resigned := tx
	resigned.Signature = other.Signature
	variants["another signature"] = resigned
	rekinded := tx
	rekinded.Kind = KindRegisterSeat
	variants["another kind"] = rekinded
	stranger := newHolder(t)
	reassigned := tx
	reassigned.From = stranger.signer()
	variants["another signer"] = reassigned
	spaced := tx
	spaced.Body = append(append([]byte(" "), tx.Body...), ' ')
	variants["the same body, spaced"] = spaced
	seen := map[Hash]string{}
	for name, variant := range variants {
		for pass := 0; pass < 2; pass++ {
			got, err := variant.TxHash()
			if err != nil {
				t.Fatal(err)
			}
			want, err := HashOf(variant)
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Fatalf("%s, pass %d: kept hash %s, canonical %s", name, pass, got.Short(), want.Short())
			}
			if pass == 0 {
				if earlier, dup := seen[got]; dup && !(name == "the same, asked again" || earlier == "the same, asked again" ||
					name == "the same body, spaced" || earlier == "the same body, spaced" || name == "the transaction" || earlier == "the transaction") {
					t.Fatalf("%s and %s share a hash", name, earlier)
				}
				seen[got] = name
			}
		}
	}
	// The digest must cover every field a transaction has. A field added to
	// Tx without being added to digest would let two transactions share a
	// kept hash.
	if fields := reflect.TypeOf(Tx{}).NumField(); fields != 5 {
		t.Fatalf("Tx has %d fields; Tx.digest covers 5: add the new one to it", fields)
	}
}
