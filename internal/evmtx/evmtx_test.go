package evmtx

import (
	"bytes"
	"encoding/hex"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/P-HOW/linkis/internal/attestation"
	"github.com/P-HOW/linkis/internal/cashout"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	secpECDSA "github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
)

func message() cashout.Message {
	return cashout.Message{ProtocolVersion: "1", SourceNetworkID: 666, SourceL1Height: 42, SourceAppHash: "0x" + strings.Repeat("11", 32), CashoutID: "0x" + strings.Repeat("22", 32), Recipient: "0x" + strings.Repeat("33", 20), Amount: "100", Nonce: 7, DestinationChainID: 31337, DestinationContract: "0x" + strings.Repeat("44", 20), Expiry: time.Unix(2_000_000_000, 0).UTC()}
}

func rootMessage() attestation.RewardRootMessage {
	return attestation.RewardRootMessage{ProtocolVersion: "1", SourceNetworkID: 666, EpochID: 9, EpochStart: 100, EpochEnd: 200, BatchID: "0x" + strings.Repeat("55", 32), Root: "0x" + strings.Repeat("66", 32), Nonce: 9, DestinationChainID: 31337, DestinationContract: "0x" + strings.Repeat("44", 20), Expiry: time.Unix(2_000_000_000, 0).UTC()}
}

func fourSignatures() [][]byte {
	signatures := make([][]byte, 4)
	for i := range signatures {
		signatures[i] = bytes.Repeat([]byte{byte(i + 1)}, 65)
		signatures[i][64] = 27
	}
	return signatures
}

func TestProtocolCalldataAndLegacySigning(t *testing.T) {
	signatures := fourSignatures()
	root, err := PublishRoot(rootMessage(), signatures)
	if err != nil || hex.EncodeToString(root[:4]) != "f76a9b17" || len(root) != 4+12*32+32+4*32+4*128 {
		t.Fatalf("root=%x err=%v", root, err)
	}
	if "0x"+hex.EncodeToString(keccak(root)) != "0xa07fec954b162c76f04a9285d082e282b0fc91f34f104d0d63f71eb63eb1eac1" {
		t.Fatalf("reward-root calldata differs from ethers ABI golden vector: %x", keccak(root))
	}
	call, err := ExecuteCashout(message(), signatures)
	if err != nil || len(call) != 4+12*32+32+4*32+4*128 {
		t.Fatalf("call length=%d err=%v", len(call), err)
	}
	if hex.EncodeToString(call[:4]) != "1f06008c" || "0x"+hex.EncodeToString(keccak(call)) != "0xfcaacc77e9b67ce94f4aba3259665bb9755ada11f650636638ee1cfa60f23c53" {
		t.Fatalf("cashout calldata differs from ethers ABI golden vector: %x", keccak(call))
	}
	private := bytes.Repeat([]byte{7}, 32)
	raw, hash, err := SignLegacy(LegacyTransaction{Nonce: 1, GasPrice: 1_000_000_000, GasLimit: 500000, ChainID: 31337, To: message().DestinationContract, Data: call}, private)
	if err != nil || len(raw) == 0 || len(hash) != 66 || !bytes.HasPrefix(raw, []byte{0xf9}) {
		t.Fatalf("raw=%x hash=%s err=%v", raw, hash, err)
	}
	if address, err := Address(private); err != nil || len(address) != 42 {
		t.Fatalf("address=%s err=%v", address, err)
	}
	decoded, err := DecodeSignedTransaction("0x" + hex.EncodeToString(raw))
	if err != nil || decoded.ChainID != 31337 || decoded.Hash != hash || decoded.To != message().DestinationContract || !bytes.Equal(decoded.Data, call) || decoded.Value.Sign() != 0 {
		t.Fatalf("decoded=%+v err=%v", decoded, err)
	}
	wantFrom, _ := Address(private)
	if decoded.From != wantFrom {
		t.Fatalf("from=%s want=%s", decoded.From, wantFrom)
	}
}

func TestDecodeSignedDynamicFeeTransaction(t *testing.T) {
	private := bytes.Repeat([]byte{9}, 32)
	to := message().DestinationContract
	toRaw, _ := hex.DecodeString(strings.TrimPrefix(to, "0x"))
	data := []byte{1, 2, 3}
	unsignedFields := [][]byte{rlpUint(31337), rlpUint(1), rlpUint(2), rlpUint(3), rlpUint(100000), rlpBytes(toRaw), rlpBytes(nil), rlpBytes(data), rlpList()}
	unsigned := append([]byte{2}, rlpList(unsignedFields...)...)
	compact := secpECDSA.SignCompact(secp256k1.PrivKeyFromBytes(private), keccak(unsigned), false)
	signedFields := append(append([][]byte(nil), unsignedFields...), rlpUint(uint64(compact[0]-27)), rlpBytes(trimZeroes(compact[1:33])), rlpBytes(trimZeroes(compact[33:65])))
	raw := append([]byte{2}, rlpList(signedFields...)...)
	decoded, err := DecodeSignedTransaction("0x" + hex.EncodeToString(raw))
	wantFrom, _ := Address(private)
	if err != nil || decoded.Type != 2 || decoded.ChainID != 31337 || decoded.From != wantFrom || decoded.To != to || !bytes.Equal(decoded.Data, data) {
		t.Fatalf("decoded=%+v err=%v", decoded, err)
	}
}

func TestDecodeSignedTransactionRejectsMalformedAndUnprotected(t *testing.T) {
	for _, value := range []string{"", "0x", "0xzz", "0x03c0", "0xc0", "0xc9018080808080808080"} {
		if _, err := DecodeSignedTransaction(value); err == nil {
			t.Fatalf("accepted raw transaction %q", value)
		}
	}
}

func TestProtocolCalldataValidation(t *testing.T) {
	// Three signatures are accepted, because three seats can hold more than
	// two thirds of the stake and the verifier -- not this encoder -- is what
	// weighs them. An empty set is refused: there is nothing in it to weigh.
	if _, err := PublishRoot(rootMessage(), fourSignatures()[:3]); err != nil {
		t.Fatalf("three reward-root signatures rejected: %v", err)
	}
	if _, err := PublishRoot(rootMessage(), nil); err == nil {
		t.Fatal("accepted a reward root with no signatures")
	}
	badRoot := rootMessage()
	badRoot.Root = "0x1"
	if _, err := PublishRoot(badRoot, fourSignatures()); err == nil {
		t.Fatal("accepted malformed reward root")
	}
	badRoot = rootMessage()
	badRoot.Nonce = 0
	if _, err := PublishRoot(badRoot, fourSignatures()); err == nil {
		t.Fatal("accepted zero reward-root nonce")
	}
	badSignatures := fourSignatures()
	badSignatures[0] = badSignatures[0][:64]
	if _, err := PublishRoot(rootMessage(), badSignatures); err == nil {
		t.Fatal("accepted malformed reward-root signature")
	}
	if _, err := ExecuteCashout(message(), fourSignatures()[:3]); err != nil {
		t.Fatalf("three cashout signatures rejected: %v", err)
	}
	if _, err := ExecuteCashout(message(), nil); err == nil {
		t.Fatal("accepted a cashout with no signatures")
	}
	bad := message()
	bad.Amount = "0"
	if _, err := ExecuteCashout(bad, [][]byte{make([]byte, 65), make([]byte, 65), make([]byte, 65), make([]byte, 65)}); err == nil {
		t.Fatal("accepted zero amount")
	}
	if _, _, err := SignLegacy(LegacyTransaction{}, nil); err == nil {
		t.Fatal("accepted transaction")
	}
}

func TestStaticABICallEncoding(t *testing.T) {
	address := "0x" + strings.Repeat("11", 20)
	claim, err := AddressUint256("claim(address,uint256)", address, big.NewInt(10))
	if err != nil || hex.EncodeToString(claim[:4]) != "aad3ec96" || len(claim) != 68 {
		t.Fatalf("claim=%x err=%v", claim, err)
	}
	approve, err := AddressUint256("approve(address,uint256)", address, big.NewInt(10))
	if err != nil || hex.EncodeToString(approve[:4]) != "095ea7b3" {
		t.Fatalf("approve=%x err=%v", approve, err)
	}
	stake, err := Uint256Pair("stake(uint256,uint256)", big.NewInt(10), big.NewInt(604800))
	if err != nil || len(stake) != 68 {
		t.Fatalf("stake=%x err=%v", stake, err)
	}
	balance, err := AddressArgument("balanceOf(address)", address)
	if err != nil || hex.EncodeToString(balance[:4]) != "70a08231" || len(balance) != 36 {
		t.Fatalf("balance=%x err=%v", balance, err)
	}
	if _, err := AddressUint256("bad signature", address, big.NewInt(1)); err == nil {
		t.Fatal("accepted malformed ABI signature")
	}
	if _, err := Uint256Pair("stake(uint256,uint256)", big.NewInt(-1), big.NewInt(1)); err == nil {
		t.Fatal("accepted negative ABI argument")
	}
}

func TestBandwidthReservationCallEncoding(t *testing.T) {
	address := "0x" + strings.Repeat("11", 20)
	var id [32]byte
	id[0], id[31] = 1, 2
	encoded, err := Bytes32AddressUint256("reserve(bytes32,address,uint256)", id, address, big.NewInt(17))
	if err != nil || len(encoded) != 100 || !bytes.Equal(encoded[4:36], id[:]) || encoded[67] != 0x11 || encoded[99] != 17 {
		t.Fatalf("encoded=%x err=%v", encoded, err)
	}
	release, err := Bytes32Argument("release(bytes32)", id)
	if err != nil || len(release) != 36 || !bytes.Equal(release[4:], id[:]) {
		t.Fatalf("release=%x err=%v", release, err)
	}
	if _, err := Bytes32AddressUint256("bad signature", id, address, big.NewInt(1)); err == nil {
		t.Fatal("bad reservation signature accepted")
	}
	if _, err := Bytes32Argument("bad signature", id); err == nil {
		t.Fatal("bad release signature accepted")
	}
}

func TestProviderRegistrationCallEncoding(t *testing.T) {
	var id, metadata [32]byte
	id[0], metadata[31] = 1, 2
	operator := "0x" + strings.Repeat("11", 20)
	reward := "0x" + strings.Repeat("22", 20)
	encoded, err := Bytes32AddressAddressBytes32("register(bytes32,address,address,bytes32)", id, operator, reward, metadata)
	if err != nil || len(encoded) != 132 || !bytes.Equal(encoded[4:36], id[:]) || !bytes.Equal(encoded[48:68], bytes.Repeat([]byte{0x11}, 20)) || !bytes.Equal(encoded[80:100], bytes.Repeat([]byte{0x22}, 20)) || !bytes.Equal(encoded[100:], metadata[:]) {
		t.Fatalf("encoded=%x err=%v", encoded, err)
	}
	for _, input := range []struct {
		id       [32]byte
		operator string
		reward   string
		sig      string
	}{
		{operator: operator, reward: reward, sig: "register(bytes32,address,address,bytes32)"},
		{id: id, operator: "0x0", reward: reward, sig: "register(bytes32,address,address,bytes32)"},
		{id: id, operator: operator, reward: "0x" + strings.Repeat("0", 40), sig: "register(bytes32,address,address,bytes32)"},
		{id: id, operator: operator, reward: reward, sig: "bad signature"},
	} {
		if _, err := Bytes32AddressAddressBytes32(input.sig, input.id, input.operator, input.reward, metadata); err == nil {
			t.Fatal("invalid provider registration ABI accepted")
		}
	}
}

func BenchmarkExecuteCashoutCalldata(b *testing.B) {
	signatures := fourSignatures()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := ExecuteCashout(message(), signatures); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPublishRewardRootCalldata(b *testing.B) {
	message, signatures := rootMessage(), fourSignatures()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := PublishRoot(message, signatures); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeSignedTransaction(b *testing.B) {
	private := bytes.Repeat([]byte{7}, 32)
	raw, _, _ := SignLegacy(LegacyTransaction{Nonce: 1, GasPrice: 1, GasLimit: 500000, ChainID: 31337, To: message().DestinationContract, Data: []byte{1, 2, 3}}, private)
	encoded := "0x" + hex.EncodeToString(raw)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := DecodeSignedTransaction(encoded); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBandwidthReservationCalldata(b *testing.B) {
	var id [32]byte
	address := "0x" + strings.Repeat("11", 20)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := Bytes32AddressUint256("reserve(bytes32,address,uint256)", id, address, big.NewInt(1)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkProviderRegistrationCalldata(b *testing.B) {
	var id, metadata [32]byte
	id[0], metadata[0] = 1, 2
	operator := "0x" + strings.Repeat("11", 20)
	reward := "0x" + strings.Repeat("22", 20)
	b.ReportAllocs()
	for range b.N {
		if _, err := Bytes32AddressAddressBytes32("register(bytes32,address,address,bytes32)", id, operator, reward, metadata); err != nil {
			b.Fatal(err)
		}
	}
}

func TestPublishEpochMatchesEthers(t *testing.T) {
	signature := append(bytes.Repeat([]byte{0x77}, 64), 27)
	totals, _ := hex.DecodeString("616c706861000000000000000000000000000000000000000000000000000000" +
		"0000000000000000000000000000000000000000000000000000000000000060" +
		"00000000000000000000000000000000000000000000000000000000000000c0" +
		"0000000000000000000000000000000000000000000000000000000000000002" +
		"6368617400000000000000000000000000000000000000000000000000000000" +
		"696d616765000000000000000000000000000000000000000000000000000000" +
		"0000000000000000000000000000000000000000000000000000000000000002" +
		"00000000000000000000000000000000000000000000000000000000000000c8" +
		"0000000000000000000000000000000000000000000000000000000000000064")
	claims := []EpochClaim{
		{Kind: 1, Recipient: "0x" + strings.Repeat("22", 20), Facts: totals},
		{Kind: 2, Recipient: "0x" + strings.Repeat("33", 20), Facts: []byte{0xab, 0xcd, 0xef}},
		{Kind: 2, Recipient: "0x" + strings.Repeat("44", 20)},
	}
	call, err := PublishEpoch(rootMessage(), [][]byte{signature, signature}, totals, claims)
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(keccak(call)); got != "414d7951d6e7156e8c59625065c82e1e8100c474f51aeec9687cba016b29614a" {
		t.Fatalf("publish calldata differs from ethers: %s", got)
	}
	if _, err := PublishEpoch(rootMessage(), [][]byte{signature}, nil, claims); err == nil {
		t.Fatal("an epoch without totals was encoded")
	}
	if _, err := PublishEpoch(rootMessage(), [][]byte{signature}, totals, nil); err == nil {
		t.Fatal("an epoch without claims was encoded")
	}
	if _, err := PublishEpoch(rootMessage(), [][]byte{signature}, totals, []EpochClaim{{Kind: 1, Recipient: "0x" + strings.Repeat("00", 20)}}); err == nil {
		t.Fatal("a reward for nobody was encoded")
	}
}

func TestProviderDescriptionMatchesEthers(t *testing.T) {
	word := func(text string) (out [32]byte) { copy(out[:], text); return out }
	var key, metadata [32]byte
	copy(key[:], bytes.Repeat([]byte{0x33}, 32))
	copy(metadata[:], bytes.Repeat([]byte{0x44}, 32))
	reward, services := "0x"+strings.Repeat("22", 20), [][32]byte{word("chat"), word("image")}
	bond := new(big.Int).Mul(big.NewInt(5000), big.NewInt(1e18))
	for want, bond := range map[string]*big.Int{
		"9c4f9cd28b0c2ed1f2e8d09cd236aada088132dc31ee60ece5d7efb0c2afdc51": bond,
		"90c5984c10c19b6708a8be60cdf95bfbc7c471d8aede60865654f1448403e227": nil,
	} {
		call, err := DescribeProvider(word("catgpt"), reward, key, metadata, services, bond)
		if err != nil {
			t.Fatal(err)
		}
		if got := hex.EncodeToString(keccak(call)); got != want {
			t.Fatalf("bond %v: calldata differs from ethers: %s", bond, got)
		}
	}
	if _, err := DescribeProvider(word("catgpt"), reward, key, metadata, nil, bond); err == nil {
		t.Fatal("a provider of no service was encoded")
	}
	if _, err := DescribeProvider(word("catgpt"), reward, key, metadata, services, new(big.Int)); err == nil {
		t.Fatal("a provider without a bond was encoded")
	}
}
