package chain

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/P-HOW/linkis/internal/l1store"
	tokencount "github.com/P-HOW/linkis/internal/tokens"
)

// What the seats judge a challenge by.
//
// A challenged request's texts are somebody's conversation. They are never part
// of a transaction, a block or this chain's state, and no node writes them to
// its disk. Whoever has them -- the client, or the provider whose answer went
// missing -- seals them to each seat, so that whatever they pass through on the
// way sees nothing. A seat checks them against the hashes the chain has, passes
// them to any seat that has not voted yet, counts, votes, and forgets them once
// the challenge is decided.

const (
	// maxTextBytes is far more than any terms charge for, and counting that
	// much takes a seat about a second and 100 MB.
	maxTextBytes  = 2 << 20
	maxHeldBytes  = 32 << 20
	maxTextUpload = 12 << 20 // both, in base64 and sealed
	// textsKeptFor is how long a result shown after all is kept for its client.
	textsKeptFor = time.Hour
	// textsAgainAfter is how many duty slots a seat waits before it sends a
	// vote or a text again that has not landed.
	textsAgainAfter = 3
	saltLength      = 64
)

// InputHash is what a client signs of an input: the hash of its text, or since
// ChallengeTerms.Receipts that of a salt of 64 hex digits, a new line and the
// text. Without a salt anybody could try out short questions until one fits.
func InputHash(salt, input string) (Hash, error) {
	if salt == "" {
		return HashBytes([]byte(input)), nil
	}
	if len(salt) != saltLength || strings.Trim(salt, "0123456789abcdef") != "" {
		return ZeroHash, fmt.Errorf("a salt is %d hex digits in lower case", saltLength)
	}
	return HashBytes([]byte(salt + "\n" + input)), nil
}

// AnswerText is the text of a chat completion, which is all of a result that its
// tokens are counted in. Names are matched exactly and the last of two alike
// counts, as in a browser: what is counted is what the client is shown.
func AnswerText(result []byte) (string, bool) {
	var top map[string]json.RawMessage
	var choices []json.RawMessage
	var choice, message map[string]json.RawMessage
	if json.Unmarshal(result, &top) != nil || json.Unmarshal(top["choices"], &choices) != nil || len(choices) == 0 ||
		json.Unmarshal(choices[0], &choice) != nil || json.Unmarshal(choice["message"], &message) != nil || message == nil {
		return "", false
	}
	raw, said := message["content"]
	if !said {
		return "", true
	}
	var content string // which null leaves empty
	return content, json.Unmarshal(raw, &content) == nil
}

// CountTokens counts a chat request's tokens the way providers and seats both
// do: those of the text its client signed and of the text it gets.
func CountTokens(input string, result []byte) (TokenUsage, bool) {
	said, ok := AnswerText(result)
	return TokenUsage{InputTokens: tokencount.Count(input), OutputTokens: tokencount.Count(said)}, ok
}

// ServiceTexts is what one challenged request is judged by.
type ServiceTexts struct {
	Request Hash   `json:"request"`
	Salt    string `json:"salt,omitempty"`
	Input   string `json:"input,omitempty"`
	Result  []byte `json:"result"`
}

// fits checks texts against what the chain has the hashes of.
func (t ServiceTexts) fits(job Job, ground string) error {
	if len(t.Input) > maxTextBytes || len(t.Result) > maxTextBytes {
		return fmt.Errorf("a text is judged up to %d bytes", maxTextBytes)
	}
	if HashBytes(t.Result) != job.ResultHash {
		return errors.New("this is not the result the provider reported")
	}
	if ground == GroundDelivery {
		return nil
	}
	digest, err := InputHash(t.Salt, t.Input)
	if err != nil {
		return err
	}
	if digest != job.InputHash || uint64(len(t.Input)) != job.InputBytes {
		return errors.New("this is not the input the request was signed for")
	}
	return nil
}

type heldText struct {
	texts   ServiceTexts
	counted *TokenUsage
	judged  uint64
	// passed is when it was last sent to the seats that have not voted.
	passed  uint64
	decided time.Time
}

type heldTexts struct {
	mu    sync.Mutex
	items map[Hash]*heldText
	bytes int
	key   *ecdh.PrivateKey
	// counting is held while tokens are counted, so that a seat never counts
	// two texts at once.
	counting sync.Mutex
}

// ownKey is the key other nodes seal texts to. It lives as long as the process.
func (h *heldTexts) ownKey() (*ecdh.PrivateKey, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.key == nil {
		key, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		h.key = key
	}
	return h.key, nil
}

func (h *heldTexts) drop(id Hash) {
	if item, held := h.items[id]; held {
		h.bytes -= len(item.texts.Input) + len(item.texts.Result)
		delete(h.items, id)
	}
}

// takeTexts keeps the texts of an open challenge, once they are what the chain
// has the hashes of.
func (n *Node) takeTexts(texts ServiceTexts) error {
	view, err := n.store.ViewAt(0)
	if err != nil {
		return err
	}
	c, found, err := committedRecord[Challenge](view, challengeKey(texts.Request))
	if err != nil {
		return err
	}
	if !found || c.Status != ChallengeOpen {
		return fmt.Errorf("no challenge to request %s is open here", texts.Request)
	}
	job, _, err := committedRecord[Job](view, jobKey(texts.Request))
	if err != nil {
		return err
	}
	if err := texts.fits(job, c.Ground); err != nil {
		return err
	}
	if c.Ground == GroundDelivery {
		texts.Salt, texts.Input = "", "" // nobody asked for it
	}
	size := len(texts.Input) + len(texts.Result)
	n.texts.mu.Lock()
	defer n.texts.mu.Unlock()
	if _, held := n.texts.items[texts.Request]; held {
		return nil
	}
	if n.texts.bytes+size > maxHeldBytes {
		return errors.New("this node has as many texts in hand as it takes; try again shortly")
	}
	if n.texts.items == nil {
		n.texts.items = map[Hash]*heldText{}
	}
	n.texts.items[texts.Request] = &heldText{texts: texts}
	n.texts.bytes += size
	n.log.Info("took the texts of a challenged request", "request", texts.Request.Short(), "ground", c.Ground)
	return nil
}

// tendTexts does what is due for the texts this node has: vote on them if it is
// a seat, pass them to the seats, and drop them once the challenge is over.
func (n *Node) tendTexts(slot uint64) {
	n.texts.mu.Lock()
	items := make(map[Hash]*heldText, len(n.texts.items))
	for id, item := range n.texts.items {
		items[id] = item
	}
	n.texts.mu.Unlock()
	if len(items) == 0 {
		return
	}
	view, err := n.store.ViewAt(0)
	if err != nil {
		return
	}
	set, err := n.state.SeatSet()
	if err != nil {
		return
	}
	for id, item := range items {
		c, found, err := committedRecord[Challenge](view, challengeKey(id))
		if err != nil {
			n.log.Warn("reading a challenge", "request", id.Short(), "error", err.Error())
			continue
		}
		if !found || c.Status != ChallengeOpen {
			n.texts.mu.Lock()
			if item.decided.IsZero() {
				item.decided = time.Now()
			}
			if !c.shown() || time.Since(item.decided) > textsKeptFor {
				n.texts.drop(id)
			}
			n.texts.mu.Unlock()
			continue
		}
		n.judgeText(view, set, slot, c, item)
		n.passText(view, set, slot, item)
	}
}

func (n *Node) judgeText(view *l1store.CommittedView, set *SeatSet, slot uint64, c Challenge, item *heldText) {
	if n.config.Key == nil || !set.Has(n.config.Seat) {
		return
	}
	if hasJudged(view, c.Request, n.config.Seat) {
		return
	}
	n.texts.mu.Lock()
	due := item.judged == 0 || slot >= item.judged+textsAgainAfter
	if due {
		item.judged = max(slot, 1)
	}
	counted := item.counted
	n.texts.mu.Unlock()
	if !due {
		return
	}
	if counted == nil {
		n.texts.counting.Lock()
		used, _ := CountTokens(item.texts.Input, item.texts.Result)
		n.texts.counting.Unlock()
		if c.Ground == GroundDelivery {
			used.InputTokens = c.Reported.InputTokens // which is not in dispute
		}
		counted = &used
		n.texts.mu.Lock()
		item.counted = counted
		n.texts.mu.Unlock()
	}
	digest, err := n.sendOwn(&JudgeChallenge{Request: c.Request, Counted: *counted})
	if err != nil {
		n.log.Warn("sending a judgement", "request", c.Request.Short(), "error", err.Error())
		return
	}
	n.log.Info("judged a challenge", "request", c.Request.Short(), "ground", c.Ground, "reported_input", c.Reported.InputTokens,
		"reported_output", c.Reported.OutputTokens, "counted_input", counted.InputTokens, "counted_output", counted.OutputTokens, "tx", digest.Short())
}

func hasJudged(view *l1store.CommittedView, request Hash, seat SeatID) bool {
	voted, err := view.Get([]byte(challengeVotePrefix + request.String() + "/" + string(seat)))
	return err == nil && len(voted) != 0
}

// passText sends texts to every seat that has not voted on them yet: whoever
// had them may only have reached some, and a seat that was restarted has
// forgotten them.
func (n *Node) passText(view *l1store.CommittedView, set *SeatSet, slot uint64, item *heldText) {
	n.texts.mu.Lock()
	due := item.passed == 0 || slot >= item.passed+textsAgainAfter
	if due {
		item.passed = max(slot, 1)
	}
	n.texts.mu.Unlock()
	if !due {
		return
	}
	for _, seat := range set.Seats() {
		if seat.ID() == n.config.Seat || seat.Endpoint == "" || hasJudged(view, item.texts.Request, seat.ID()) {
			continue
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := n.sealTo(ctx, seat.Seat, item.texts); err != nil {
				n.log.Info("a seat did not take the texts of a challenge yet", "seat", seat.ID().Short(), "request", item.texts.Request.Short(), "error", err.Error())
			}
		}()
	}
}

// ---- Sealing. Nodes talk to each other in the clear, which is fine for what
// the chain publishes anyway and not for this.

// TextKey is a seat's key for texts, signed with its consensus key.
type TextKey struct {
	Seat      SeatID `json:"seat"`
	Key       []byte `json:"key"`
	Signature Sig    `json:"signature"`
}

// SealedTexts are texts only the seat they name can read.
type SealedTexts struct {
	Seat SeatID `json:"seat,omitempty"`
	Key  []byte `json:"key"`
	Box  []byte `json:"box"`
}

func textKeyMessage(chainID string, key []byte) []byte {
	return []byte(fmt.Sprintf("linkis challenge text key\n%s\n%x", chainID, key))
}

// boxFor is the cipher for one message from a fresh key to another: its key is
// used once, so its nonce can be zero.
func boxFor(shared, from, to []byte) (cipher.AEAD, error) {
	digest := sha256.New()
	for _, part := range [][]byte{[]byte("linkis challenge texts v1"), shared, from, to} {
		digest.Write(part)
	}
	block, err := aes.NewCipher(digest.Sum(nil))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// seal encrypts a message to an X25519 key.
func seal(plain, key []byte) (SealedTexts, error) {
	to, err := ecdh.X25519().NewPublicKey(key)
	if err != nil {
		return SealedTexts{}, err
	}
	once, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return SealedTexts{}, err
	}
	shared, err := once.ECDH(to)
	if err != nil {
		return SealedTexts{}, err
	}
	box, err := boxFor(shared, once.PublicKey().Bytes(), key)
	if err != nil {
		return SealedTexts{}, err
	}
	return SealedTexts{Key: once.PublicKey().Bytes(), Box: box.Seal(nil, make([]byte, box.NonceSize()), plain, nil)}, nil
}

// SealTexts seals texts to one seat of a chain, once its key is seen to be the
// seat's own.
func SealTexts(chainID string, key TextKey, texts ServiceTexts) (SealedTexts, error) {
	public, err := Seat{PubKey: string(key.Seat)}.VerifyKey()
	if err != nil {
		return SealedTexts{}, err
	}
	if !ed25519.Verify(public, textKeyMessage(chainID, key.Key), key.Signature) {
		return SealedTexts{}, errors.New("this key is not signed by the seat")
	}
	plain, err := json.Marshal(texts)
	if err != nil {
		return SealedTexts{}, err
	}
	sealed, err := seal(plain, key.Key)
	sealed.Seat = key.Seat
	return sealed, err
}

// call sends one request to another node and reads its answer.
func (n *Node) call(ctx context.Context, method, address string, body []byte, limit int64) ([]byte, int, error) {
	request, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Linkis-Relayed", "1")
	response, err := n.client.Do(request)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(response.Body, limit))
	return raw, response.StatusCode, err
}

func seatAddress(seat Seat) string {
	if strings.HasPrefix(seat.Endpoint, "http://") || strings.HasPrefix(seat.Endpoint, "https://") {
		return strings.TrimRight(seat.Endpoint, "/")
	}
	return "http://" + strings.TrimRight(seat.Endpoint, "/")
}

func (n *Node) keyOf(ctx context.Context, seat Seat) (TextKey, error) {
	var key TextKey
	raw, code, err := n.call(ctx, http.MethodGet, seatAddress(seat)+"/challenge/key", nil, 4096)
	if err == nil && code != http.StatusOK {
		err = fmt.Errorf("it answered %d", code)
	}
	if err == nil {
		err = json.Unmarshal(raw, &key)
	}
	if err == nil && key.Seat != seat.ID() {
		err = errors.New("another seat answers at its address")
	}
	return key, err
}

func (n *Node) sealTo(ctx context.Context, seat Seat, texts ServiceTexts) error {
	key, err := n.keyOf(ctx, seat)
	if err != nil {
		return err
	}
	sealed, err := SealTexts(n.config.Genesis.Params.ChainID, key, texts)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(sealed)
	if err != nil {
		return err
	}
	said, code, err := n.call(ctx, http.MethodPost, seatAddress(seat)+"/challenge/sealed", raw, 512)
	if err == nil && code >= 300 {
		err = fmt.Errorf("it answered %d: %s", code, strings.TrimSpace(string(said)))
	}
	return err
}

func (n *Node) openSealed(sealed SealedTexts) (ServiceTexts, error) {
	var texts ServiceTexts
	key, err := n.texts.ownKey()
	if err != nil {
		return texts, err
	}
	from, err := ecdh.X25519().NewPublicKey(sealed.Key)
	if err != nil {
		return texts, err
	}
	shared, err := key.ECDH(from)
	if err != nil {
		return texts, err
	}
	box, err := boxFor(shared, sealed.Key, key.PublicKey().Bytes())
	if err != nil {
		return texts, err
	}
	plain, err := box.Open(nil, make([]byte, box.NonceSize()), sealed.Box, nil)
	if err != nil {
		return texts, errors.New("this was not sealed to this node")
	}
	return texts, json.Unmarshal(plain, &texts)
}

// ---- The doors.

func (n *Node) challengeRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /challenges", n.handleChallenges)
	mux.HandleFunc("GET /challenge/key", n.handleTextKey)
	mux.HandleFunc("GET /challenge/keys", n.handleTextKeys)
	mux.HandleFunc("POST /challenge/sealed", n.handleSealed)
	mux.HandleFunc("POST /challenge/answer", n.handleAnswer)
}

func (n *Node) ownTextKey() (TextKey, error) {
	key, err := n.texts.ownKey()
	if err != nil {
		return TextKey{}, err
	}
	public := key.PublicKey().Bytes()
	return TextKey{Seat: n.config.Seat, Key: public, Signature: ed25519.Sign(n.config.Key, textKeyMessage(n.config.Genesis.Params.ChainID, public))}, nil
}

func (n *Node) handleTextKey(w http.ResponseWriter, _ *http.Request) {
	if n.config.Key == nil {
		writeError(w, http.StatusNotFound, errors.New("this node holds no seat"))
		return
	}
	key, err := n.ownTextKey()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, key)
}

// handleTextKeys asks every seat for its key, for whoever can only reach this
// node. Each is signed by its seat, so this node cannot put in one of its own.
func (n *Node) handleTextKeys(w http.ResponseWriter, r *http.Request) {
	if !n.anyOpenChallenge(w) {
		return
	}
	set, err := n.state.SeatSet()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	seats := set.Seats()
	found := make([]*TextKey, len(seats))
	var asked sync.WaitGroup
	for index, seat := range seats {
		asked.Add(1)
		go func() {
			defer asked.Done()
			key, err := TextKey{}, error(nil)
			if seat.ID() == n.config.Seat && n.config.Key != nil {
				key, err = n.ownTextKey()
			} else {
				key, err = n.keyOf(ctx, seat.Seat)
			}
			if err == nil {
				found[index] = &key
			}
		}()
	}
	asked.Wait()
	keys := []TextKey{}
	for _, key := range found {
		if key != nil {
			keys = append(keys, *key)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": keys})
}

// anyOpenChallenge turns a caller away unread when nobody is waiting for texts.
func (n *Node) anyOpenChallenge(w http.ResponseWriter) bool {
	open, err := n.store.Entries([]byte(openChallengePrefix), 0)
	if err == nil && len(open) == 0 {
		err = errors.New("no challenge is open here")
	}
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return false
	}
	return true
}

// handleSealed takes texts sealed to this seat, and hands those for another on
// to it.
func (n *Node) handleSealed(w http.ResponseWriter, r *http.Request) {
	if !n.anyOpenChallenge(w) {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxTextUpload))
	var sealed SealedTexts
	if err == nil {
		err = json.Unmarshal(raw, &sealed)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if sealed.Seat != "" && sealed.Seat != n.config.Seat {
		set, err := n.state.SeatSet()
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		seat, known := set.Seat(sealed.Seat)
		if !known || seat.Endpoint == "" || r.Header.Get("X-Linkis-Relayed") != "" {
			writeError(w, http.StatusNotFound, errors.New("no seat like that can be reached from here"))
			return
		}
		n.passOn(w, r, seat.Seat, "/challenge/sealed", raw)
		return
	}
	texts, err := n.openSealed(sealed)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := n.takeTexts(texts); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	go n.tendTexts(uint64(time.Now().UnixMilli()) / dutySlotMillis)
	writeJSON(w, http.StatusAccepted, map[string]any{"taken": texts.Request})
}

func (n *Node) passOn(w http.ResponseWriter, r *http.Request, seat Seat, path string, body []byte) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	said, code, err := n.call(ctx, http.MethodPost, seatAddress(seat)+path, body, maxTextUpload)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(said)
}

// AnswerRequest is a client asking for a result that was shown to the seats and
// not to it, sealed to a key of its own.
type AnswerRequest struct {
	Request   Hash   `json:"request"`
	Key       []byte `json:"key"`
	Signature Sig    `json:"signature"`
}

// SignBytes is what the client signs, as it signs its transactions.
func (a AnswerRequest) SignBytes(chainID string) []byte {
	return []byte(fmt.Sprintf("linkis challenged answer\n%s\n%s\n%x", chainID, a.Request, a.Key))
}

// handleAnswer hands a result shown after a challenge to its client, and to
// nobody else. A node that does not have it asks the seats.
func (n *Node) handleAnswer(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	var ask AnswerRequest
	if err == nil {
		err = json.Unmarshal(raw, &ask)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	view, err := n.store.ViewAt(0)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	c, found, err := committedRecord[Challenge](view, challengeKey(ask.Request))
	if err != nil || !found || !c.shown() {
		writeError(w, http.StatusNotFound, fmt.Errorf("no answer to request %s was shown to the seats", ask.Request))
		return
	}
	if err := Signer(evmScheme+c.Client).Verify(ask.SignBytes(n.config.Genesis.Params.ChainID), ask.Signature); err != nil {
		writeError(w, http.StatusForbidden, fmt.Errorf("only the client that asked can have the answer: %w", err))
		return
	}
	n.texts.mu.Lock()
	item := n.texts.items[ask.Request]
	n.texts.mu.Unlock()
	if item != nil {
		sealed, err := seal(item.texts.Result, ask.Key)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, sealed)
		return
	}
	set, err := n.state.SeatSet()
	if err == nil && r.Header.Get("X-Linkis-Relayed") == "" {
		for _, seat := range set.Seats() {
			if seat.ID() == n.config.Seat || seat.Endpoint == "" {
				continue
			}
			ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			said, code, err := n.call(ctx, http.MethodPost, seatAddress(seat.Seat)+"/challenge/answer", raw, maxTextUpload)
			cancel()
			if err == nil && code == http.StatusOK {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(said)
				return
			}
		}
	}
	writeError(w, http.StatusNotFound, errors.New("the seats no longer have the answer"))
}

// handleChallenges lists challenges, newest first: a provider's, a client's, or
// all, and with open=1 only those not decided yet.
func (n *Node) handleChallenges(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	provider, client := query.Get("provider"), strings.ToLower(query.Get("client"))
	entries, err := n.store.Entries([]byte(challengePrefix), 0)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	listed := []Challenge{}
	for _, entry := range entries {
		var c Challenge
		if err := json.Unmarshal(entry.Value, &c); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if provider != "" && c.Provider != provider || client != "" && c.Client != client || query.Get("open") != "" && c.Status != ChallengeOpen {
			continue
		}
		listed = append(listed, c)
	}
	sort.SliceStable(listed, func(i, j int) bool { return listed[i].OpenedAt > listed[j].OpenedAt })
	writeJSON(w, http.StatusOK, map[string]any{"challenges": listed[:min(len(listed), 200)]})
}
