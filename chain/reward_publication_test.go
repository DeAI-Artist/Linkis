package chain

import (
	"bytes"
	"testing"
	"time"

	"github.com/P-HOW/linkis/internal/attestation"
)

// TestRewardRootIsPublishedByStake: a settled root becomes a publication whose
// digest is the contract's own, and the seats' stake signatures make it
// claimable exactly as they do a cashout.
func TestRewardRootIsPublishedByStake(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	c := newBusinessSet(t, founders...)
	mustOK(t, c.send(), "genesis block")

	root := someHash(t)
	mustOK(t, c.send(founders[0].submits(&SettleRewards{Epoch: 1, Root: root, EntriesHash: someHash(t),
		SettledAt: c.genesis.Time + 1})), "settling epoch 1")

	request := &RequestRootPublication{
		Epoch: 1, EpochID: 3, EpochStart: 1796515200, EpochEnd: 1796601600, BatchID: someHash(t), Nonce: 3,
		ProtocolVersion: "1", SourceNetworkID: 666, DestinationChainID: 1_449_000,
		DestinationContract: "0xCe4779397f98CCB9943eC782fE68f33e1b90f10e",
		Expiry:              time.Now().Add(time.Hour).UnixMilli(),
	}
	// An epoch that has not settled cannot be published.
	early := *request
	early.Epoch = 2
	if results := c.send(founders[0].submits(&early)); results[0] {
		t.Fatal("an unsettled epoch was put up for publication")
	}
	mustOK(t, c.send(founders[0].submits(request)), "requesting publication")
	if results := c.send(founders[0].submits(request)); results[0] {
		t.Fatal("one epoch was put up for publication twice")
	}

	record, found, err := getRecord[RootPublication](c.state, PublicationKey(1))
	if err != nil || !found {
		t.Fatalf("publication not recorded: %v", err)
	}
	if record.Root != root || record.DestinationContract != "0xce4779397f98ccb9943ec782fe68f33e1b90f10e" {
		t.Fatalf("publication carries root %s to %s", record.Root.Short(), record.DestinationContract)
	}
	expected, err := attestation.RewardRootDigest(record.Message())
	if err != nil || !bytes.Equal(expected, record.MessageHash[:]) {
		t.Fatalf("recorded digest %s is not the contract's (%v)", record.MessageHash.Short(), err)
	}

	sign := func(by holder) TxBody {
		signature, err := SignEVMDigest(record.MessageHash[:], by.evmKey)
		if err != nil {
			t.Fatalf("signing: %v", err)
		}
		return &SignRootPublication{Epoch: 1, Seat: by.seat("").ID(), Signature: signature}
	}
	mustOK(t, c.send(founders[0].submits(sign(founders[0]))), "first signature")
	mustOK(t, c.send(founders[1].submits(sign(founders[1]))), "second signature")
	if record, _, _ = getRecord[RootPublication](c.state, PublicationKey(1)); record.Claimable {
		t.Fatal("55 of 90 power made a root publishable")
	}
	// A seat signing with a key that is not its stake account counts for nothing.
	stranger := newHolder(t)
	forged, _ := SignEVMDigest(record.MessageHash[:], stranger.evmKey)
	if results := c.send(founders[2].submits(&SignRootPublication{Epoch: 1, Seat: founders[2].seat("").ID(),
		Signature: forged})); results[0] {
		t.Fatal("a signature from outside the seat's stake account was counted")
	}
	mustOK(t, c.send(founders[2].submits(sign(founders[2]))), "third signature")
	record, _, _ = getRecord[RootPublication](c.state, PublicationKey(1))
	if !record.Claimable || len(record.Signatures) != 3 {
		t.Fatalf("75 of 90 power: claimable=%v with %d signatures", record.Claimable, len(record.Signatures))
	}
	for index := 1; index < len(record.Signatures); index++ {
		if record.Signatures[index-1].Address >= record.Signatures[index].Address {
			t.Fatal("signatures are not in signing-address order")
		}
	}
	requestTx, err := NewTx(testChainID, founders[0].signer(), 99, request, SignWithEd25519(founders[0].priv))
	if err != nil {
		t.Fatalf("building: %v", err)
	}
	keys := requestedAttestations(&Block{Txs: []Tx{requestTx}})
	if len(keys) != 1 || keys[0] != PublicationKey(1) {
		t.Fatalf("a publication request is not something the seats are asked to sign: %v", keys)
	}
}
