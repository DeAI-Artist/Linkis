package chain

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	tokencount "github.com/P-HOW/linkis/internal/tokens"
)

// textNodes are nodes over one test chain: a follower first, then its seats,
// which find each other at their endpoints.
func textNodes(t *testing.T, seats ...holder) (*marketChain, []*Node, []*httptest.Server) {
	t.Helper()
	c := newMarketChain(t, seats...)
	nodes, servers := make([]*Node, len(seats)+1), make([]*httptest.Server, len(seats)+1)
	for index := range nodes {
		servers[index] = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			nodes[index].routes().ServeHTTP(w, r)
		}))
		t.Cleanup(servers[index].Close)
		if index > 0 {
			c.genesis.Seats[index-1].Endpoint = servers[index].URL
		}
	}
	for index := range nodes {
		nodes[index] = &Node{config: NodeConfig{Genesis: c.genesis}, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
			state: c.state, store: c.state.Store(), mempool: NewMempool(testChainID, 0), client: http.DefaultClient, relay: newRelayer()}
		if index > 0 {
			nodes[index].config.Seat, nodes[index].config.Key = seats[index-1].seat("").ID(), seats[index-1].priv
		}
	}
	return c, nodes, servers
}

func postTo(t *testing.T, address string, body any) (int, string) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.Post(address, "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	said, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(said)
}

// shows seals texts to seats through a node, as a browser does, and returns what
// the last one says.
func shows(t *testing.T, node string, texts ServiceTexts, seats ...SeatID) (int, string) {
	t.Helper()
	response, err := http.Get(node + "/challenge/keys")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var held struct {
		Keys []TextKey `json:"keys"`
	}
	raw, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK || json.Unmarshal(raw, &held) != nil {
		return response.StatusCode, string(raw)
	}
	code, said := 0, ""
	for _, key := range held.Keys {
		if len(seats) != 0 && !slices.Contains(seats, key.Seat) {
			continue
		}
		sealed, err := SealTexts(testChainID, key, texts)
		if err != nil {
			t.Fatal(err)
		}
		if raw, _ := json.Marshal(sealed); bytes.Contains(raw, []byte("banana")) {
			t.Fatal("the texts can be read on the way")
		}
		code, said = postTo(t, node+"/challenge/sealed", sealed)
	}
	return code, said
}

// verdicts waits for every seat to have a judgement ready for its next block.
func verdicts(t *testing.T, nodes []*Node) []txItem {
	t.Helper()
	var out []txItem
	for _, node := range nodes {
		for waited := 0; node.mempool.Len() == 0; waited++ {
			if waited > 500 {
				t.Fatal("a seat has not judged")
			}
			time.Sleep(10 * time.Millisecond)
		}
		node.mempool.mu.Lock()
		for _, tx := range node.mempool.byHash {
			body, err := tx.Decode()
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, txItem{signer: tx.From, body: body, sign: SignWithEd25519(node.config.Key)})
		}
		node.mempool.mu.Unlock()
	}
	return out
}

func TestSeatsJudgeByTextsThatNeverTouchTheChain(t *testing.T) {
	const question = "What colour is a ripe banana? One word."
	seats := []holder{newHolder(t), newHolder(t)}
	m, nodes, servers := textNodes(t, seats...)
	client, alpha := newHolder(t), newHolder(t)
	c := lineChain{m.clients(map[string]uint64{client.address: 10}), alpha}
	c.joinWith("alpha", alpha, testProfile("alpha", 1), ServiceChat)
	rules := tokenRules()
	rules.Challenges = challengeTerms()
	c.must(1000, nil, seats[0].submits(&VoteRules{Rules: rules}), seats[1].submits(&VoteRules{Rules: rules}))

	salt := strings.Repeat("0f", 32)
	result := []byte(`{"choices":[{"message":{"content":"Yellow, as every secret banana is."}}]}`)
	real := TokenUsage{tokencount.Count(question), tokencount.Count("Yellow, as every secret banana is.")}
	digest, err := InputHash(salt, question)
	if err != nil {
		t.Fatal(err)
	}
	asked := func(said TokenUsage) Hash {
		c.must(1000, nil, client.pays(&RequestService{Service: ServiceChat, InputHash: digest, InputBytes: uint64(len(question))}))
		id := c.job(0).ID
		c.must(1000, nil, alpha.submits(&CompleteService{Request: id, ResultHash: HashBytes(result), Usage: &said}))
		return id
	}
	id := asked(TokenUsage{real.InputTokens, real.OutputTokens + 500})
	texts := ServiceTexts{Request: id, Salt: salt, Input: question, Result: result}
	if code, said := shows(t, servers[0].URL, texts); code != http.StatusConflict {
		t.Fatalf("texts for no challenge: %d %s", code, said)
	}
	c.must(1000, nil, client.pays(overCount(id)))
	for name, wrong := range map[string]ServiceTexts{
		"another result": {Request: id, Salt: salt, Input: question, Result: []byte(`{}`)},
		"another input":  {Request: id, Salt: salt, Input: question + " ", Result: result},
		"no salt":        {Request: id, Input: question, Result: result},
	} {
		if code, said := shows(t, servers[0].URL, wrong); code != http.StatusConflict {
			t.Fatalf("%s: %d %s", name, code, said)
		}
	}
	if code, said := shows(t, servers[0].URL, texts, nodes[1].config.Seat); code != http.StatusAccepted {
		t.Fatalf("the texts: %d %s", code, said)
	}
	// Only one seat was given them; it passes them on. The follower they went
	// through has nothing.
	if len(nodes[0].texts.items) != 0 {
		t.Fatal("a node in between keeps the texts")
	}
	c.must(1000, nil, verdicts(t, nodes[1:])...)
	if got := c.challengeTo(id); got.Status != ChallengeUpheld || *got.Counted != real {
		t.Fatalf("the seats found %+v, want %+v", got, real)
	}
	// Nothing anybody wrote is anywhere on the chain, and no node keeps it.
	for _, entry := range c.state.store.WorkingEntries(nil) {
		for _, secret := range []string{"banana", "Yellow", salt} {
			if bytes.Contains(entry.Value, []byte(secret)) {
				t.Fatalf("%q is in the chain's state under %s", secret, entry.Key)
			}
		}
	}
	for index, node := range nodes {
		node.tendTexts(1 << 40)
		node.texts.mu.Lock()
		if len(node.texts.items) != 0 || node.texts.bytes != 0 {
			t.Fatalf("node %d keeps %d texts of %d bytes", index, len(node.texts.items), node.texts.bytes)
		}
		node.texts.mu.Unlock()
	}
}

func TestAMissingAnswerIsShownToItsClientOnly(t *testing.T) {
	seats := []holder{newHolder(t)}
	m, nodes, servers := textNodes(t, seats...)
	client, other, alpha := newHolder(t), newHolder(t), newHolder(t)
	c := lineChain{m.clients(map[string]uint64{client.address: 10}), alpha}
	c.joinWith("alpha", alpha, testProfile("alpha", 1), ServiceChat)
	rules := tokenRules()
	rules.Challenges = challengeTerms()
	c.must(1000, nil, seats[0].submits(&VoteRules{Rules: rules}))
	result := []byte(`{"choices":[{"message":{"content":"Yellow"}}]}`)
	c.must(1000, nil, client.pays(&RequestService{Service: ServiceChat, InputHash: HashBytes([]byte("hi")), InputBytes: 2}))
	id := c.job(0).ID
	c.must(1000, nil, alpha.submits(&CompleteService{Request: id, ResultHash: HashBytes(result), Usage: &TokenUsage{1, 9}}))
	c.must(1000, nil, client.pays(&ChallengeService{Request: id, Ground: GroundDelivery}))
	if code, said := shows(t, servers[0].URL, ServiceTexts{Request: id, Result: result}); code != http.StatusAccepted {
		t.Fatalf("the provider shows it: %d %s", code, said)
	}
	c.must(1000, nil, verdicts(t, nodes[1:])...)
	// Counted a little too high, which is put right; the client gets it all the same.
	if got := c.challengeTo(id); got.Status != ChallengeCorrected || got.Counted.OutputTokens != 1 {
		t.Fatalf("it is %+v", got)
	}
	own, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, one := range []struct {
		by   holder
		code int
	}{{other, http.StatusForbidden}, {client, http.StatusOK}} {
		ask := AnswerRequest{Request: id, Key: own.PublicKey().Bytes()}
		if ask.Signature, err = SignWithEVMKey(one.by.evmKey)(ask.SignBytes(testChainID)); err != nil {
			t.Fatal(err)
		}
		code, said := postTo(t, servers[0].URL+"/challenge/answer", ask)
		if code != one.code {
			t.Fatalf("%d %s", code, said)
		}
		if code != http.StatusOK {
			continue
		}
		var sealed SealedTexts
		if err := json.Unmarshal([]byte(said), &sealed); err != nil {
			t.Fatal(err)
		}
		from, _ := ecdh.X25519().NewPublicKey(sealed.Key)
		shared, _ := own.ECDH(from)
		box, _ := boxFor(shared, sealed.Key, ask.Key)
		if plain, err := box.Open(nil, make([]byte, box.NonceSize()), sealed.Box, nil); err != nil || !bytes.Equal(plain, result) {
			t.Fatalf("the client reads %q, %v", plain, err)
		}
	}
}

// A seat only takes what was sealed to it, and only seals to a key the seat
// signed.
func TestTextsAreSealedToASeat(t *testing.T) {
	seats := []holder{newHolder(t), newHolder(t)}
	c, nodes, servers := textNodes(t, seats...)
	c.must(1000, nil)
	set, err := c.state.SeatSet()
	if err != nil {
		t.Fatal(err)
	}
	seat, _ := set.Seat(nodes[1].config.Seat)
	impostor := seat.Seat
	impostor.Endpoint = servers[2].URL
	if err := nodes[0].sealTo(t.Context(), impostor, ServiceTexts{}); err == nil || !strings.Contains(err.Error(), "another seat answers") {
		t.Fatalf("texts went to whoever answers at the address: %v", err)
	}
	// Nor to a key somebody on the way put in the place of the seat's.
	key, err := nodes[1].ownTextKey()
	if err != nil {
		t.Fatal(err)
	}
	theirs, _ := nodes[2].ownTextKey()
	key.Key = theirs.Key
	if _, err := SealTexts(testChainID, key, ServiceTexts{}); err == nil || !strings.Contains(err.Error(), "not signed by the seat") {
		t.Fatalf("texts were sealed to a key that is not the seat's: %v", err)
	}
	sealed := SealedTexts{Key: bytes.Repeat([]byte{9}, 32), Box: make([]byte, 40)}
	if _, err := nodes[1].openSealed(sealed); err == nil {
		t.Fatal("a box nobody sealed was opened")
	}
	if code, _ := postTo(t, servers[1].URL+"/challenge/sealed", sealed); code != http.StatusConflict {
		t.Fatalf("a box while no challenge is open: %d", code)
	}
}
