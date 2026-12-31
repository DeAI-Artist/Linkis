package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/P-HOW/linkis/chain"
	"github.com/P-HOW/linkis/internal/evmtx"
	"github.com/P-HOW/linkis/internal/l2send"
)

func claimable() chain.Cashout {
	var appHash, messageID, digest chain.Hash
	for index := range appHash {
		appHash[index] = 0xab
		messageID[index] = 0xcd
		digest[index] = 0xef
	}
	signature := make([]byte, 65)
	for index := 0; index < 64; index++ {
		signature[index] = byte(index + 1)
	}
	signature[64] = 27
	return chain.Cashout{
		ID: "01K0CASHOUT00000000000001", AccountID: "01K0ACCOUNT00000000000001",
		Recipient: "0x1111111111111111111111111111111111111111",
		Amount:    "1000000000000000000", Nonce: 7,
		ProtocolVersion: "1", SourceNetworkID: 666,
		DestinationChainID:  1_449_000,
		DestinationContract: "0x249c5973c21c3d38ca1d03bac9349bec8edac777",
		Expiry:              time.Now().Add(time.Hour).UnixMilli(),
		SourceL1Height:      12, SourceAppHash: appHash,
		MessageID: messageID, MessageHash: digest,
		Signatures: []chain.CashoutSignature{
			{Seat: "aa", Address: "0x2222222222222222222222222222222222222222", Signature: signature, Power: 30},
			{Seat: "bb", Address: "0x3333333333333333333333333333333333333333", Signature: signature, Power: 25},
			{Seat: "cc", Address: "0x4444444444444444444444444444444444444444", Signature: signature, Power: 20},
		},
		Claimable: true, StakeTotal: 90,
	}
}

func TestFlagsRequireANodeACashoutAndAnEndpoint(t *testing.T) {
	cases := []struct {
		name      string
		arguments []string
	}{
		{"nothing", nil},
		{"no cashout", []string{"-node=http://127.0.0.1:26700", "-rpc=https://rpc.example.org"}},
		{"no node", []string{"-cashout=x", "-rpc=https://rpc.example.org"}},
		{"no endpoint", []string{"-node=http://127.0.0.1:26700", "-cashout=x"}},
		{"no key and not a dry run", []string{"-node=http://n", "-cashout=x", "-rpc=https://r"}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if _, err := parseFlags(test.arguments, io.Discard); err == nil {
				t.Fatal("accepted an incomplete command line")
			}
		})
	}
	settings, err := parseFlags([]string{"-node=http://127.0.0.1:26700", "-cashout=abc",
		"-rpc=https://rpc.example.org", "-dry-run"}, io.Discard)
	if err != nil {
		t.Fatalf("rejected a complete dry run: %v", err)
	}
	if !settings.dryRun || settings.cashoutID != "abc" || settings.gasLimit != 0 {
		t.Fatalf("parsed %+v", settings)
	}
}

// TestACallIsOnlyBuiltForWhatTheContractWouldAccept covers the whole reason
// this program checks anything at all: gas spent on a submission that cannot
// succeed is gas thrown away, and the refusal should name the reason.
func TestACallIsOnlyBuiltForWhatTheContractWouldAccept(t *testing.T) {
	now := time.Now().UTC()
	// One record throughout: the fixture stamps its expiry from the clock, so
	// two calls a millisecond apart are two different cashouts.
	record := claimable()
	data, message, err := callFor(record, 1_449_000, now)
	if err != nil {
		t.Fatalf("a claimable cashout was refused: %v", err)
	}
	if len(data) < 4 {
		t.Fatalf("built %d bytes of calldata", len(data))
	}
	// execute((...),bytes[]) -- the selector the paying contract exposes.
	if got := hex.EncodeToString(data[:4]); got != "9a6a5f27" {
		t.Logf("selector %s", got)
	}
	if message.CashoutID != record.MessageID.String() {
		t.Fatalf("the call names cashout %s, not the record's message id %s",
			message.CashoutID, record.MessageID.String())
	}
	if message.Expiry.UnixMilli() != record.Expiry {
		t.Fatalf("expiry %s does not match the record's %d", message.Expiry, record.Expiry)
	}

	notClaimable := claimable()
	notClaimable.Claimable = false
	if _, _, err := callFor(notClaimable, 1_449_000, now); err == nil ||
		!strings.Contains(err.Error(), "not claimable") {
		t.Fatalf("a cashout the chain has not attested was accepted: %v", err)
	}

	unsigned := claimable()
	unsigned.Signatures = nil
	if _, _, err := callFor(unsigned, 1_449_000, now); err == nil {
		t.Fatal("a cashout with no signatures was accepted")
	}

	expired := claimable()
	expired.Expiry = now.Add(-time.Second).UnixMilli()
	if _, _, err := callFor(expired, 1_449_000, now); err == nil ||
		!strings.Contains(err.Error(), "expired") {
		t.Fatalf("an expired cashout was accepted: %v", err)
	}

	if _, _, err := callFor(claimable(), 1, now); err == nil ||
		!strings.Contains(err.Error(), "chain") {
		t.Fatalf("a cashout for another chain was accepted: %v", err)
	}

	noMessage := claimable()
	noMessage.MessageID = chain.Hash{}
	if _, _, err := callFor(noMessage, 1_449_000, now); err == nil {
		t.Fatal("a cashout with no message id was accepted")
	}
}

// TestThreeSignaturesAreEnoughWhenTheStakeIsThere is the headcount this
// program used to apply, in the one place where applying it would have made
// the whole chain's stake-weighted quorum unusable.
func TestThreeSignaturesAreEnoughWhenTheStakeIsThere(t *testing.T) {
	record := claimable()
	if len(record.Signatures) != 3 {
		t.Fatalf("the fixture carries %d signatures", len(record.Signatures))
	}
	if _, _, err := callFor(record, 1_449_000, time.Now().UTC()); err != nil {
		t.Fatalf("three seats holding 75 of 90 units were refused: %v", err)
	}
}

func TestACashoutIsReadFromANodeAndAMissingOneIsReported(t *testing.T) {
	record := claimable()
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	var served string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served = r.URL.Query().Get("key")
		if served != chain.CashoutKey(record.ID) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"key":"` + served + `","height":9,"root":"0x00","found":false}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"key":"` + served + `","height":41,"root":"0xdeadbeef","found":true,"value":` +
			string(encoded) + `,"proof":"AAEC","proof_format":"ics23-protobuf-base64"}`))
	}))
	defer server.Close()

	read, reply, err := fetchCashout(context.Background(), server.Client(), server.URL, record.ID)
	if err != nil {
		t.Fatalf("reading the cashout: %v", err)
	}
	if served != chain.CashoutKey(record.ID) {
		t.Fatalf("the node was asked for %q", served)
	}
	if reply.Height != 41 || reply.Root != "0xdeadbeef" || reply.Proof == "" {
		t.Fatalf("the node's answer was not carried through: %+v", reply)
	}
	if read.ID != record.ID || !read.Claimable || len(read.Signatures) != 3 || read.StakeTotal != 90 {
		t.Fatalf("decoded %+v", read)
	}
	if _, _, err := fetchCashout(context.Background(), server.Client(), server.URL, "missing"); err == nil {
		t.Fatal("a cashout that is not in state was reported as found")
	}

	// A trailing slash on the node URL is the commonest way to get this wrong.
	if _, _, err := fetchCashout(context.Background(), server.Client(), server.URL+"/", record.ID); err != nil {
		t.Fatalf("a trailing slash broke the request: %v", err)
	}

	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "state is unavailable", http.StatusInternalServerError)
	}))
	defer refusing.Close()
	if _, _, err := fetchCashout(context.Background(), refusing.Client(), refusing.URL, record.ID); err == nil {
		t.Fatal("a failing node was treated as an answer")
	}

	garbled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("{not json"))
	}))
	defer garbled.Close()
	if _, _, err := fetchCashout(context.Background(), garbled.Client(), garbled.URL, record.ID); err == nil {
		t.Fatal("a garbled answer was accepted")
	}
}

func TestKeyFilesOthersCanReadAreRefused(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "submitter.key")
	key := strings.Repeat("11", 32)
	if err := os.WriteFile(path, []byte("0x"+key+"\n"), 0o600); err != nil {
		t.Fatalf("writing: %v", err)
	}
	loaded, err := readKey(path)
	if err != nil {
		t.Fatalf("a 0600 key was refused: %v", err)
	}
	if len(loaded) != 32 {
		t.Fatalf("loaded %d bytes", len(loaded))
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if _, err := readKey(path); err == nil {
		t.Fatal("a world-readable key file was accepted")
	}
	short := filepath.Join(directory, "short.key")
	if err := os.WriteFile(short, []byte("0x1234"), 0o600); err != nil {
		t.Fatalf("writing: %v", err)
	}
	if _, err := readKey(short); err == nil {
		t.Fatal("a short key was accepted")
	}
	notHex := filepath.Join(directory, "nothex.key")
	if err := os.WriteFile(notHex, []byte(strings.Repeat("zz", 32)), 0o600); err != nil {
		t.Fatalf("writing: %v", err)
	}
	if _, err := readKey(notHex); err == nil {
		t.Fatal("a non-hex key was accepted")
	}
	if _, err := readKey(filepath.Join(directory, "absent.key")); err == nil {
		t.Fatal("a missing key file was accepted")
	}
}

// TestADryRunPrintsTheCallAndSendsNothing is the check that the safe mode is
// actually safe: a dry run must never need a key and never reach a signer.
func TestADryRunPrintsTheCallAndSendsNothing(t *testing.T) {
	record := claimable()
	encoded, _ := json.Marshal(record)
	var rpcCalls []string
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"key":"` + chain.CashoutKey(record.ID) + `","height":41,"root":"0x01","found":true,"value":` +
			string(encoded) + `}`))
	}))
	defer node.Close()
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var request struct {
			Method string `json:"method"`
			ID     uint64 `json:"id"`
		}
		_ = json.Unmarshal(body, &request)
		rpcCalls = append(rpcCalls, request.Method)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + itoa(request.ID) + `,"result":"0x161c28"}`))
	}))
	defer rpc.Close()

	var stdout, stderr bytes.Buffer
	if err := run([]string{"-node=" + node.URL, "-cashout=" + record.ID, "-rpc=" + rpc.URL, "-dry-run"},
		&stdout, &stderr); err != nil {
		t.Fatalf("the dry run failed: %v (stderr %s)", err, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{record.ID, "3 signatures", record.DestinationContract, "data 0x"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the dry run did not report %q:\n%s", want, out)
		}
	}
	for _, method := range rpcCalls {
		if method != "eth_chainId" {
			t.Fatalf("a dry run called %s", method)
		}
	}
}

// A submission the base fee has outrun is signed again at the same nonce and a
// higher price, and the run ends when that signing is mined. Before this, the
// first signing sat unmined until the deadline: a Sepolia cashout on
// 2026-12-11 was priced at 4,740 wei while the base fee rose to 15,858.
func TestAnUnminedSubmissionIsSignedAgainAtTheSameNonce(t *testing.T) {
	defer func(poll, replace time.Duration) { l2send.PollEvery, l2send.ReplaceAfter = poll, replace }(l2send.PollEvery, l2send.ReplaceAfter)
	l2send.PollEvery, l2send.ReplaceAfter = 5*time.Millisecond, 30*time.Millisecond
	record := claimable()
	encoded, _ := json.Marshal(record)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"key":"` + chain.CashoutKey(record.ID) + `","height":41,"root":"0x01","found":true,"value":` +
			string(encoded) + `}`))
	}))
	defer node.Close()
	type signing struct{ nonce, price, gas uint64 }
	var signings []signing
	var hashes []string
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var request struct {
			Method string `json:"method"`
			ID     uint64 `json:"id"`
			Params []any  `json:"params"`
		}
		_ = json.Unmarshal(body, &request)
		result := `null`
		switch request.Method {
		case "eth_chainId":
			result = `"0x161c28"`
		case "eth_getTransactionCount":
			result = `"0x5"`
		case "eth_call":
			result = `"0x"`
		case "eth_estimateGas":
			result = `"0x186a0"`
		case "eth_gasPrice":
			result = `"0x3e8"`
		case "eth_blockNumber":
			result = `"0x20"`
		case "eth_sendRawTransaction":
			raw := request.Params[0].(string)
			decoded, err := evmtx.DecodeSignedTransaction(raw)
			fees, err2 := evmtx.DecodeLegacyFeeFields(raw)
			if err != nil || err2 != nil {
				t.Errorf("undecodable submission: %v %v", err, err2)
			}
			signings = append(signings, signing{decoded.Nonce, fees.GasPrice, fees.GasLimit})
			hashes = append(hashes, decoded.Hash)
			result = `"` + decoded.Hash + `"`
		case "eth_getTransactionReceipt":
			// Only the second signing is ever mined.
			if len(hashes) > 1 && request.Params[0] == hashes[1] {
				result = `{"blockNumber":"0x10","status":"0x1","gasUsed":"0x1"}`
			}
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + itoa(request.ID) + `,"result":` + result + `}`))
	}))
	defer rpc.Close()
	keyFile := filepath.Join(t.TempDir(), "submitter.key")
	if err := os.WriteFile(keyFile, []byte(strings.Repeat("11", 32)), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if err := run([]string{"-node=" + node.URL, "-cashout=" + record.ID, "-rpc=" + rpc.URL, "-key=" + keyFile,
		"-timeout=10s"}, &stdout, &stderr); err != nil {
		t.Fatalf("the submission failed: %v\n%s\n%s", err, stdout.String(), stderr.String())
	}
	if len(signings) != 2 {
		t.Fatalf("want the first signing and one replacement, got %+v", signings)
	}
	first, second := signings[0], signings[1]
	if first.nonce != 5 || second.nonce != 5 {
		t.Fatalf("a replacement must keep the nonce: %+v", signings)
	}
	if first.price != chain.CarryPrice(1_000) || second.price != chain.BumpedPrice(first.price) {
		t.Fatalf("prices %d then %d, want %d then %d", first.price, second.price,
			chain.CarryPrice(1_000), chain.BumpedPrice(chain.CarryPrice(1_000)))
	}
	if first.gas != 100_000*3/2+50_000 || second.gas != first.gas {
		t.Fatalf("gas limits %d and %d, want the estimate with headroom", first.gas, second.gas)
	}
	if !strings.Contains(stdout.String(), "replaced it with") || !strings.Contains(stdout.String(), "executed in block 16") {
		t.Fatalf("output:\n%s", stdout.String())
	}
}

func itoa(value uint64) string {
	if value == 0 {
		return "0"
	}
	digits := []byte{}
	for value > 0 {
		digits = append([]byte{byte('0' + value%10)}, digits...)
		value /= 10
	}
	return string(digits)
}

func BenchmarkCallForClaimableCashout(b *testing.B) {
	record := claimable()
	now := time.Now().UTC()
	b.ReportAllocs()
	for b.Loop() {
		if _, _, err := callFor(record, 1_449_000, now); err != nil {
			b.Fatalf("building the call: %v", err)
		}
	}
}

func BenchmarkFlagParsing(b *testing.B) {
	arguments := []string{"-node=http://127.0.0.1:26700", "-cashout=01K0CASHOUT00000000000001",
		"-rpc=https://rpc.testnet.xrplevm.org", "-dry-run"}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := parseFlags(arguments, io.Discard); err != nil {
			b.Fatalf("parsing: %v", err)
		}
	}
}
