package chain

import (
	"bytes"
	"encoding/hex"
	"slices"
	"strings"
	"testing"

	"github.com/P-HOW/linkis/internal/attestation"
	"github.com/P-HOW/linkis/internal/evmtx"
)

const testVerifier = "0xc44fc4f405227ab1d8a8e724f23c83714abdb247"

// TestSeatsDigestIsTheContracts pins the digest and the call to values ethers
// computed from the contract's own EIP-712 definition and ABI, so the layer
// one cannot drift from AttestationVerifier without this failing.
func TestSeatsDigestIsTheContracts(t *testing.T) {
	accounts := []string{
		"0x0b011ebac5197b61e94456fb31eeead5fe72030c", "0x2a801f0f1f84d873dc1afc23d514729a580d9209",
		"0x7b5534b48a21072878656aed8c6682a0e08f00df", "0xf7dd7da895bc0514bf8cf9662d712488fa799e90",
	}
	digest, err := attestation.SeatsDigest(1_449_000, testVerifier, 1_765_260_000_000, accounts)
	if err != nil {
		t.Fatal(err)
	}
	if got := "0x" + hex.EncodeToString(digest); got != "0x4549ac55e5249925fee7142575b35a59a3554422d6de988ba01ff833cbdfd6f4" {
		t.Fatalf("seat-set digest %s is not the contract's", got)
	}
	if _, err := attestation.SeatsDigest(1_449_000, testVerifier, 1, []string{accounts[1], accounts[0]}); err == nil {
		t.Fatal("an unsorted set was given a digest")
	}

	signature := append(bytes.Repeat([]byte{0x11}, 64), 0x1b)
	data, err := evmtx.PublishSeats(7, accounts[:2], [][]byte{signature, signature})
	if err != nil {
		t.Fatal(err)
	}
	want := "0x465781bc" +
		"0000000000000000000000000000000000000000000000000000000000000007" +
		"0000000000000000000000000000000000000000000000000000000000000060" +
		"00000000000000000000000000000000000000000000000000000000000000c0" +
		"0000000000000000000000000000000000000000000000000000000000000002" +
		"0000000000000000000000000b011ebac5197b61e94456fb31eeead5fe72030c" +
		"0000000000000000000000002a801f0f1f84d873dc1afc23d514729a580d9209" +
		"0000000000000000000000000000000000000000000000000000000000000002" +
		"0000000000000000000000000000000000000000000000000000000000000040" +
		"00000000000000000000000000000000000000000000000000000000000000c0" +
		"0000000000000000000000000000000000000000000000000000000000000041" +
		strings.Repeat("11", 64) + "1b" + strings.Repeat("00", 31) +
		"0000000000000000000000000000000000000000000000000000000000000041" +
		strings.Repeat("11", 64) + "1b" + strings.Repeat("00", 31)
	if got := "0x" + hex.EncodeToString(data); got != want {
		t.Fatalf("publishSeats call is not the ABI encoding:\n got %s\nwant %s", got, want)
	}
}

// TestSeatSetIsPublishedByStake: the request must name exactly the current
// set, is numbered by its block's time, is signed by the seats' stake keys,
// and becomes claimable on two thirds of the stake.
func TestSeatSetIsPublishedByStake(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	c := newBusinessSet(t, founders...)
	mustOK(t, c.send(), "genesis block")

	var accounts []string
	for _, founder := range founders {
		accounts = append(accounts, strings.ToLower(founder.address))
	}
	slices.Sort(accounts)
	request := &RequestSeats{DestinationChainID: 1_449_000, DestinationContract: testVerifier, Accounts: accounts}

	wrong := *request
	wrong.Accounts = accounts[:3]
	if results := c.send(founders[0].submits(&wrong)); results[0] {
		t.Fatal("a set that is not the current one was put up for publication")
	}
	mustOK(t, c.send(founders[0].submits(request)), "requesting the seat set")
	if results := c.send(founders[1].submits(request)); results[0] {
		t.Fatal("the same set was put up for publication twice")
	}
	record, found, err := latestSeats(c.state.store.WorkingEntries([]byte(seatsContractPrefix(1_449_000, testVerifier))))
	if err != nil || !found {
		t.Fatalf("seat set not recorded: %v", err)
	}
	if !slices.Equal(record.Accounts, accounts) || record.Epoch == 0 {
		t.Fatalf("recorded epoch %d with %v", record.Epoch, record.Accounts)
	}
	expected, err := attestation.SeatsDigest(1_449_000, testVerifier, record.Epoch, accounts)
	if err != nil || !bytes.Equal(expected, record.MessageHash[:]) {
		t.Fatalf("recorded digest %s is not the contract's (%v)", record.MessageHash.Short(), err)
	}

	sign := func(by holder) TxBody {
		signature, err := SignEVMDigest(record.MessageHash[:], by.evmKey)
		if err != nil {
			t.Fatalf("signing: %v", err)
		}
		return &SignSeats{DestinationChainID: 1_449_000, DestinationContract: testVerifier, Epoch: record.Epoch,
			Seat: by.seat("").ID(), Signature: signature}
	}
	mustOK(t, c.send(founders[0].submits(sign(founders[0]))), "first signature")
	mustOK(t, c.send(founders[1].submits(sign(founders[1]))), "second signature")
	if record, _, _ = latestSeats(c.state.store.WorkingEntries([]byte(seatsContractPrefix(1_449_000, testVerifier)))); record.Claimable {
		t.Fatal("55 of 90 power made a seat set publishable")
	}
	mustOK(t, c.send(founders[2].submits(sign(founders[2]))), "third signature")
	record, _, _ = latestSeats(c.state.store.WorkingEntries([]byte(seatsContractPrefix(1_449_000, testVerifier))))
	if !record.Claimable || len(record.Signatures) != 3 {
		t.Fatalf("75 of 90 power: claimable=%v with %d signatures", record.Claimable, len(record.Signatures))
	}

	requestTx, err := NewTx(testChainID, founders[0].signer(), 99, request, SignWithEd25519(founders[0].priv))
	if err != nil {
		t.Fatal(err)
	}
	keys := requestedAttestations(&Block{Header: Header{Time: int64(record.Epoch)}, Txs: []Tx{requestTx}})
	if len(keys) != 1 || keys[0] != SeatsKey(1_449_000, testVerifier, record.Epoch) {
		t.Fatalf("a seat-set request is not something the seats are asked to sign: %v", keys)
	}
}
