package login

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// Provider is one kind of account that can sign in.
type Provider struct {
	// Clients are the client IDs whose sign-ins are taken: the sites'.
	Clients []string `json:"clients"`
	// Issuers and Keys are who signs its tokens and where the keys for that
	// are. They are known for Google and Apple.
	Issuers []string `json:"issuers,omitempty"`
	Keys    string   `json:"keys,omitempty"`
}

var known = map[string]Provider{
	"google": {Issuers: []string{"https://accounts.google.com", "accounts.google.com"}, Keys: "https://www.googleapis.com/oauth2/v3/certs"},
	"apple":  {Issuers: []string{"https://appleid.apple.com"}, Keys: "https://appleid.apple.com/auth/keys"},
}

// Service is one node.
type Service struct {
	holder *holder
	// providers is read again for every request, so that a new site needs no
	// restart.
	providers string
	client    *http.Client
	now       func() time.Time

	mu   sync.Mutex
	keys map[string]*keySet
}

type keySet struct {
	at   time.Time
	keys map[string]*rsa.PublicKey
}

// NewService opens a node's share and the file that names the providers.
func NewService(sharePath, providersPath string) (*Service, error) {
	raw, err := os.ReadFile(sharePath)
	if err != nil {
		return nil, err
	}
	holder, err := newHolder(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", sharePath, err)
	}
	s := &Service{holder: holder, providers: providersPath, client: &http.Client{Timeout: 10 * time.Second}, now: time.Now, keys: map[string]*keySet{}}
	_, err = s.open()
	return s, err
}

func (s *Service) open() (map[string]Provider, error) {
	raw, err := os.ReadFile(s.providers)
	if err != nil {
		return nil, err
	}
	var providers map[string]Provider
	if err := json.Unmarshal(raw, &providers); err != nil {
		return nil, fmt.Errorf("%s: %w", s.providers, err)
	}
	for name, provider := range providers {
		if usual, ok := known[name]; ok {
			provider.Issuers, provider.Keys = usual.Issuers, usual.Keys
		}
		if name == "" || strings.Contains(name, "|") || len(provider.Issuers) == 0 || provider.Keys == "" {
			return nil, fmt.Errorf("%s: %q is not a provider", s.providers, name)
		}
		providers[name] = provider
	}
	return providers, nil
}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("Access-Control-Allow-Origin", "*")
	header.Set("Access-Control-Allow-Headers", "content-type")
	header.Set("Cache-Control", "no-store")
	answer := func(code int, payload any) {
		header.Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(payload)
	}
	fail := func(code int, err error) { answer(code, map[string]string{"error": err.Error()}) }
	switch r.Method {
	case http.MethodOptions:
		return
	case http.MethodGet:
		providers, err := s.open()
		if err != nil {
			slog.Error("login providers", "error", err)
			fail(http.StatusInternalServerError, errors.New("this node is not set up"))
			return
		}
		clients := map[string][]string{}
		for name, provider := range providers {
			clients[name] = provider.Clients
		}
		answer(http.StatusOK, map[string]any{"node": s.holder.node, "key": "0x" + hex.EncodeToString(s.holder.key), "clients": clients})
		return
	case http.MethodPost:
	default:
		fail(http.StatusMethodNotAllowed, errors.New("GET or POST"))
		return
	}
	var ask struct {
		// Token is the ID token of the sign-in, and Key the point, compressed,
		// to encrypt the answer to. The token's nonce is Key's hash.
		Token string `json:"token"`
		Key   string `json:"key"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&ask); err != nil {
		fail(http.StatusBadRequest, err)
		return
	}
	browser, err := parsePoint(ask.Key)
	if err != nil {
		fail(http.StatusBadRequest, errors.New("key is not a compressed public key"))
		return
	}
	account, err := s.account(r.Context(), ask.Token, nonceOf(pointBytes(browser)))
	if err != nil {
		fail(http.StatusUnauthorized, err)
		return
	}
	part, err := s.holder.part(account, browser)
	if err != nil {
		slog.Error("login", "error", err)
		fail(http.StatusInternalServerError, errors.New("this node could not answer"))
		return
	}
	answer(http.StatusOK, part)
}

// nonceOf ties a sign-in to the browser it was made in: a token that someone
// else gets hold of is answered with what only that browser can read.
func nonceOf(browser []byte) string {
	digest := keccak([]byte(domain+"nonce|"), browser)
	return "0x" + hex.EncodeToString(digest[:])
}

type claims struct {
	Issuer   string          `json:"iss"`
	Subject  string          `json:"sub"`
	Audience json.RawMessage `json:"aud"`
	Expires  int64           `json:"exp"`
	Nonce    string          `json:"nonce"`
}

// account is whose sign-in a token is, or why it is not good.
func (s *Service) account(ctx context.Context, token, nonce string) (string, error) {
	providers, err := s.open()
	if err != nil {
		return "", errors.New("this node is not set up")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errors.New("that is not an ID token")
	}
	var head struct {
		Algorithm string `json:"alg"`
		Key       string `json:"kid"`
	}
	var said claims
	if decodePart(parts[0], &head) != nil || decodePart(parts[1], &said) != nil {
		return "", errors.New("that is not an ID token")
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || head.Algorithm != "RS256" {
		return "", errors.New("the ID token is not signed with RS256")
	}
	for name, provider := range providers {
		if !slices.Contains(provider.Issuers, said.Issuer) {
			continue
		}
		key, err := s.key(ctx, provider.Keys, head.Key)
		if err != nil {
			return "", err
		}
		digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		switch {
		case rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], signature) != nil:
			return "", errors.New("the ID token's signature is wrong")
		case !slices.ContainsFunc(audiences(said.Audience), func(client string) bool { return slices.Contains(provider.Clients, client) }):
			return "", errors.New("the ID token is for another site")
		case s.now().Unix() >= said.Expires+30:
			return "", errors.New("the ID token has expired; sign in again")
		case said.Nonce != nonce:
			return "", errors.New("the ID token is for another browser")
		case said.Subject == "":
			return "", errors.New("the ID token names no account")
		}
		return name + "|" + said.Subject, nil
	}
	return "", errors.New("nobody who may sign in with this service issued the ID token")
}

func decodePart(text string, into any) error {
	raw, err := base64.RawURLEncoding.DecodeString(text)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, into)
}

func audiences(raw json.RawMessage) []string {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return []string{one}
	}
	var many []string
	_ = json.Unmarshal(raw, &many)
	return many
}

const (
	keysLast = time.Hour
	// keysAgain is how soon the keys are fetched again for one not among them.
	keysAgain = 30 * time.Second
)

// key is a provider's signing key. The old ones stay good when no new ones can
// be fetched.
func (s *Service) key(ctx context.Context, address, id string) (*rsa.PublicKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	held := s.keys[address]
	if held != nil {
		key, age := held.keys[id], s.now().Sub(held.at)
		if key != nil && age < keysLast {
			return key, nil
		}
		if key == nil && age < keysAgain {
			return nil, errors.New("the ID token is signed with an unknown key")
		}
	}
	fresh, err := s.fetchKeys(ctx, address)
	switch {
	case err == nil:
		held = &keySet{at: s.now(), keys: fresh}
		s.keys[address] = held
	case held == nil:
		slog.Error("login keys", "address", address, "error", err)
		return nil, errors.New("the keys that sign ID tokens cannot be fetched now")
	}
	if key := held.keys[id]; key != nil {
		return key, nil
	}
	return nil, errors.New("the ID token is signed with an unknown key")
}

func (s *Service) fetchKeys(ctx context.Context, address string) (map[string]*rsa.PublicKey, error) {
	// Not the request's own context: the next one wants the keys too.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	response, err := s.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	var set struct {
		Keys []struct {
			Type     string `json:"kty"`
			ID       string `json:"kid"`
			Modulus  string `json:"n"`
			Exponent string `json:"e"`
		} `json:"keys"`
	}
	if response.StatusCode != http.StatusOK {
		return nil, errors.New(response.Status)
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&set); err != nil {
		return nil, err
	}
	keys := map[string]*rsa.PublicKey{}
	for _, key := range set.Keys {
		modulus, badN := base64.RawURLEncoding.DecodeString(key.Modulus)
		exponent, badE := base64.RawURLEncoding.DecodeString(key.Exponent)
		if key.Type != "RSA" || badN != nil || badE != nil || len(modulus) < 256 || len(exponent) > 4 {
			continue
		}
		keys[key.ID] = &rsa.PublicKey{N: new(big.Int).SetBytes(modulus), E: int(new(big.Int).SetBytes(exponent).Int64())}
	}
	if len(keys) == 0 {
		return nil, errors.New("no RSA keys there")
	}
	return keys, nil
}
