package chain

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"testing"
)

// This file is the join between the two chains, written down in a form the
// other one can check.
//
// The Go tests next door establish that this chain attests a cashout against
// stake. They cannot establish that the asset layer's contract accepts what
// this chain produces, because there is no EVM here -- and "both sides agree"
// asserted only on one side is the failure this architecture exists to
// prevent. So this test emits the exact message and signature set the chain
// arrives at, and contracts/test/l1-cashout.ts feeds it to the real
// RewardVault on an EVM. The seat keys and stakes are fixed on both sides, so
// the two halves describe one arrangement rather than two similar ones.

// vectorSeats are the fixed asset-layer keys the vector uses, with the units
// each one stakes. contracts/test/l1-cashout.ts holds the same table; if
// either side changes it, the digests stop matching and both tests fail.
var vectorSeats = []struct {
	key   string
	units uint64
}{
	{"0x00000000000000000000000000000000000000000000000000000000000000a1", 30},
	{"0x00000000000000000000000000000000000000000000000000000000000000a2", 25},
	{"0x00000000000000000000000000000000000000000000000000000000000000a3", 20},
	{"0x00000000000000000000000000000000000000000000000000000000000000a4", 15},
}

const (
	vectorCashoutID = "01K0VECTOR000000000000001"
	vectorAccountID = "01K0VECTORACCOUNT0000001"
	vectorRecipient = "0x1111111111111111111111111111111111111111"
	vectorAmount    = "1000000000000000000"
	vectorNonce     = 7
	vectorNetworkID = 666
	vectorExpiry    = 2_000_000_000_000 // milliseconds; the contract gets seconds
)

// fixedHolder builds a holder whose asset-layer key is the given constant and
// whose consensus key is derived from it, so the whole arrangement -- seats,
// addresses, voting power and the proposer schedule -- is reproducible.
func fixedHolder(t testing.TB, key string) holder {
	t.Helper()
	raw, err := decodeHexKey(key)
	if err != nil {
		t.Fatalf("vector key: %v", err)
	}
	seed := sha256.Sum256(append([]byte("linkis cashout vector consensus key"), raw...))
	priv := ed25519.NewKeyFromSeed(seed[:])
	address, err := EVMAddressOf(raw)
	if err != nil {
		t.Fatalf("vector address: %v", err)
	}
	return holder{pub: priv.Public().(ed25519.PublicKey), priv: priv, evmKey: raw, address: address}
}

func decodeHexKey(value string) ([]byte, error) {
	if len(value) != 66 || value[:2] != "0x" {
		return nil, fmt.Errorf("key must be 0x and 64 hex characters, got %d characters", len(value))
	}
	raw := make([]byte, 32)
	for index := 0; index < 32; index++ {
		byteValue, err := strconv.ParseUint(value[2+index*2:4+index*2], 16, 8)
		if err != nil {
			return nil, err
		}
		raw[index] = byte(byteValue)
	}
	return raw, nil
}

// cashoutVector is what the Solidity side reads.
type cashoutVector struct {
	// Domain is the EIP-712 domain the signatures are over. The Solidity test
	// supplies these, because the verifying contract's address is not known
	// until it is deployed.
	ChainID             uint64 `json:"chain_id"`
	DestinationContract string `json:"destination_contract"`

	// Cashout is the message, in the field order the contract's struct uses.
	ProtocolVersion uint64 `json:"protocol_version"`
	SourceNetworkID uint64 `json:"source_network_id"`
	SourceL1Height  uint64 `json:"source_l1_height"`
	SourceAppHash   string `json:"source_app_hash"`
	CashoutID       string `json:"cashout_id"`
	Recipient       string `json:"recipient"`
	Amount          string `json:"amount"`
	Nonce           uint64 `json:"nonce"`
	ExpirySeconds   int64  `json:"expiry_seconds"`
	Digest          string `json:"digest"`

	// Seats is the voting set, in the order the chain stores signatures: by
	// signing address, which is the order the contract requires.
	Seats []vectorSeat `json:"seats"`
	// Signatures are in the same order as Seats.
	Signatures []string `json:"signatures"`
	// StakeTotal is the denominator both sides divide by.
	StakeTotal uint64 `json:"stake_total"`
	Quorum     uint64 `json:"quorum"`
	Gathered   uint64 `json:"gathered"`
	Claimable  bool   `json:"claimable"`
}

type vectorSeat struct {
	Address string `json:"address"`
	Units   uint64 `json:"units"`
}

// TestCashoutVectorIsWhatTheContractWillCheck runs the chain's own state
// machine to a claimable cashout and writes the result where the Solidity test
// can read it.
//
// It is a test in its own right: it asserts the digest is derived from the
// record, that the set clears both thresholds, and that the signatures come
// out in the order the contract insists on. Writing the file is what lets the
// other half of the claim be checked on an EVM rather than asserted here.
func TestCashoutVectorIsWhatTheContractWillCheck(t *testing.T) {
	destination := os.Getenv("LINKIS_CASHOUT_VECTOR_CONTRACT")
	if destination == "" {
		destination = "0x249c5973c21c3d38ca1d03bac9349bec8edac777"
	}
	chainID := uint64(1_449_000)
	if raw := os.Getenv("LINKIS_CASHOUT_VECTOR_CHAIN_ID"); raw != "" {
		parsed, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			t.Fatalf("LINKIS_CASHOUT_VECTOR_CHAIN_ID: %v", err)
		}
		chainID = parsed
	}

	founders := make([]holder, 0, len(vectorSeats))
	for _, seat := range vectorSeats {
		founders = append(founders, fixedHolder(t, seat.key))
	}
	chain := newBusinessSet(t, founders...)
	set, err := chain.genesis.SeatSet()
	if err != nil {
		t.Fatalf("voting set: %v", err)
	}
	// testGenesis stakes 30, 25, 20 and 15 in founder order, which is the
	// table above. Asserting it keeps the two sides' idea of the stake from
	// drifting apart silently.
	for position, seat := range vectorSeats {
		if got := set.Power(founders[position].seat("").ID()); got != seat.units {
			t.Fatalf("seat %d holds %d units, and the vector says %d", position, got, seat.units)
		}
	}
	if set.Total() != 90 || set.Quorum() != 61 {
		t.Fatalf("set holds %d power with a quorum of %d, want 90 and 61", set.Total(), set.Quorum())
	}
	mustOK(t, chain.send(), "genesis block")

	request := &RequestCashout{
		ID: vectorCashoutID, AccountID: vectorAccountID,
		Recipient: vectorRecipient, Amount: vectorAmount, Nonce: vectorNonce,
		ProtocolVersion: "1", SourceNetworkID: vectorNetworkID,
		DestinationChainID: chainID, DestinationContract: destination,
		Expiry: vectorExpiry,
	}
	mustOK(t, chain.send(founders[0].submits(request)), "requesting the vector cashout")

	record, found, err := getRecord[Cashout](chain.state, cashoutPrefix+request.ID)
	if err != nil || !found {
		t.Fatalf("vector cashout not recorded (found=%v err=%v)", found, err)
	}
	derived, err := cashoutDigest(record)
	if err != nil {
		t.Fatalf("recomputing the digest: %v", err)
	}
	if record.MessageHash != derived {
		t.Fatalf("recorded digest %s is not the derived one %s", record.MessageHash.Short(), derived.Short())
	}

	// Three seats carry 30+25+20 = 75, past both the voting set's 61 and the
	// contract's 61 over the same 90 units. The fourth is left out on purpose:
	// a set of three signatures that a contract counting to four would refuse
	// is the whole point of the change this vector proves.
	for _, founder := range founders[:3] {
		signature, err := SignEVMDigest(record.MessageHash[:], founder.evmKey)
		if err != nil {
			t.Fatalf("signing the vector cashout: %v", err)
		}
		mustOK(t, chain.send(founder.submits(&SignCashout{
			CashoutID: request.ID, Seat: founder.seat("").ID(), Signature: signature,
		})), "signing the vector cashout")
	}
	record, _, err = getRecord[Cashout](chain.state, cashoutPrefix+request.ID)
	if err != nil {
		t.Fatalf("reading the vector cashout: %v", err)
	}
	if !record.Claimable {
		t.Fatalf("the vector cashout is not claimable: %d signatures against a staked total of %d",
			len(record.Signatures), record.StakeTotal)
	}
	if len(record.Signatures) != 3 {
		t.Fatalf("the vector carries %d signatures, want 3", len(record.Signatures))
	}

	vector := cashoutVector{
		ChainID: chainID, DestinationContract: record.DestinationContract,
		ProtocolVersion: 1, SourceNetworkID: vectorNetworkID,
		SourceL1Height: record.SourceL1Height,
		SourceAppHash:  record.SourceAppHash.String(),
		CashoutID:      record.MessageID.String(),
		Recipient:      record.Recipient, Amount: record.Amount, Nonce: record.Nonce,
		ExpirySeconds: record.Expiry / 1000,
		Digest:        record.MessageHash.String(),
		StakeTotal:    record.StakeTotal, Quorum: set.Quorum(), Claimable: record.Claimable,
	}
	for _, signature := range record.Signatures {
		if previous := len(vector.Signatures); previous > 0 &&
			vector.Seats[previous-1].Address >= signature.Address {
			t.Fatalf("the vector's signatures are not strictly ordered by address: %s then %s",
				vector.Seats[previous-1].Address, signature.Address)
		}
		vector.Gathered += signature.Power
		vector.Seats = append(vector.Seats, vectorSeat{Address: signature.Address, Units: signature.Power})
		vector.Signatures = append(vector.Signatures, "0x"+hexOf(signature.Signature))
	}
	if vector.Gathered != 75 {
		t.Fatalf("the vector gathers %d power, want 75", vector.Gathered)
	}
	// Both thresholds, written out, because the Solidity side checks the
	// second one and this side checks the first.
	if vector.Gathered < vector.Quorum || vector.Gathered < vector.StakeTotal*2/3+1 {
		t.Fatalf("the vector gathers %d, under the set's %d or the contract's %d",
			vector.Gathered, vector.Quorum, vector.StakeTotal*2/3+1)
	}

	out := os.Getenv("LINKIS_CASHOUT_VECTOR_OUT")
	if out == "" {
		return
	}
	encoded, err := json.MarshalIndent(vector, "", "  ")
	if err != nil {
		t.Fatalf("encoding the vector: %v", err)
	}
	if err := os.WriteFile(out, append(encoded, '\n'), 0o600); err != nil {
		t.Fatalf("writing the vector to %s: %v", out, err)
	}
}
