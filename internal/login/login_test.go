package login

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

// issuer signs ID tokens the way Google does.
type issuer struct {
	key     *rsa.PrivateKey
	kid     string
	fetches int
	server  *httptest.Server
}

func newIssuer(t *testing.T) *issuer {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	i := &issuer{key: key, kid: "one"}
	i.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		i.fetches++
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": i.kid,
			"n": base64.RawURLEncoding.EncodeToString(i.key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(i.key.E)).Bytes()),
		}}})
	}))
	t.Cleanup(i.server.Close)
	return i
}

func (i *issuer) signs(t *testing.T, change func(head, body map[string]any)) func(sub, nonce string) string {
	return func(sub, nonce string) string {
		head := map[string]any{"alg": "RS256", "kid": i.kid}
		body := map[string]any{"iss": "test", "sub": sub, "aud": "site", "nonce": nonce, "exp": time.Now().Add(time.Hour).Unix()}
		if change != nil {
			change(head, body)
		}
		var parts []string
		for _, part := range []any{head, body} {
			raw, _ := json.Marshal(part)
			parts = append(parts, base64.RawURLEncoding.EncodeToString(raw))
		}
		digest := sha256.Sum256([]byte(strings.Join(parts, ".")))
		signature, err := rsa.SignPKCS1v15(rand.Reader, i.key, crypto.SHA256, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(parts, ".") + "." + base64.RawURLEncoding.EncodeToString(signature)
	}
}

func nodes(t *testing.T, i *issuer, count, need int) ([]*Service, Public) {
	t.Helper()
	shares, public, err := Deal(count, need)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	providers := filepath.Join(dir, "providers.json")
	raw, _ := json.Marshal(map[string]Provider{
		"test":   {Clients: []string{"site", "other site"}, Issuers: []string{"test"}, Keys: i.server.URL},
		"google": {Clients: []string{"google client"}},
	})
	if err := os.WriteFile(providers, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var services []*Service
	for _, share := range shares {
		path := filepath.Join(dir, "share")
		raw, _ := json.Marshal(share)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		service, err := NewService(path, providers)
		if err != nil {
			t.Fatal(err)
		}
		services = append(services, service)
	}
	return services, public
}

func asks(t *testing.T, service *Service, token string, browser *secp256k1.JacobianPoint) (int, Part, string) {
	t.Helper()
	raw, _ := json.Marshal(map[string]string{"token": token, "key": pointHex(browser)})
	answer := httptest.NewRecorder()
	service.ServeHTTP(answer, httptest.NewRequest(http.MethodPost, "/login", bytes.NewReader(raw)))
	var part Part
	_ = json.Unmarshal(answer.Body.Bytes(), &part)
	return answer.Code, part, answer.Body.String()
}

// opens is the browser's side: it decrypts a part and checks its proof.
func opens(t *testing.T, public Public, part Part, account string, secret *secp256k1.ModNScalar) (*secp256k1.JacobianPoint, bool) {
	t.Helper()
	point := func(text string) *secp256k1.JacobianPoint {
		parsed, err := parsePoint(text)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	scalar := func(text string) *secp256k1.ModNScalar {
		parsed, err := parseScalar(text)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	sum := func(k *secp256k1.ModNScalar, p *secp256k1.JacobianPoint, l *secp256k1.ModNScalar, q *secp256k1.JacobianPoint) *secp256k1.JacobianPoint {
		var one, other, out secp256k1.JacobianPoint
		secp256k1.ScalarMultNonConst(k, p, &one)
		secp256k1.ScalarMultNonConst(l, q, &other)
		secp256k1.AddNonConst(&one, &other, &out)
		return &out
	}
	var one, less, minus secp256k1.ModNScalar
	one.SetInt(1)
	less.NegateVal(secret)
	opened := sum(&one, point(part.C2), &less, point(part.C1))
	challenge, answer := scalar(part.C), scalar(part.Z)
	minus.NegateVal(challenge)
	key, hashed := point(public.Keys[part.Node-1]), accountPoint(account)
	digest := keccak([]byte(domain+"proof|"), pointBytes(key), pointBytes(hashed), pointBytes(opened),
		pointBytes(sum(answer, base(), &minus, key)), pointBytes(sum(answer, hashed, &minus, opened)))
	var want secp256k1.ModNScalar
	want.SetBytes(&digest)
	return opened, want.Equals(challenge)
}

func combine(parts map[int]*secp256k1.JacobianPoint) string {
	var total secp256k1.JacobianPoint
	for at, part := range parts {
		var weight secp256k1.ModNScalar
		weight.SetInt(1)
		for other := range parts {
			if other == at {
				continue
			}
			var over, x secp256k1.ModNScalar
			over.SetInt(uint32(at)).Negate()
			x.SetInt(uint32(other))
			over.Add(&x).InverseNonConst()
			weight.Mul(&x).Mul(&over)
		}
		var scaled, sum secp256k1.JacobianPoint
		secp256k1.ScalarMultNonConst(&weight, part, &scaled)
		secp256k1.AddNonConst(&total, &scaled, &sum)
		total = sum
	}
	return pointHex(&total)
}

func TestAnAccountAlwaysOpensTheSameWallet(t *testing.T) {
	i := newIssuer(t)
	services, public := nodes(t, i, 4, 3)
	seen := map[string]string{}
	for _, account := range []string{"alice", "bob", "alice"} {
		secret, _ := randomScalar()
		browser, _ := times(secret, base())
		token := i.signs(t, nil)(account, nonceOf(pointBytes(browser)))
		parts := map[int]*secp256k1.JacobianPoint{}
		for _, service := range services {
			code, part, said := asks(t, service, token, browser)
			if code != http.StatusOK {
				t.Fatal(said)
			}
			opened, good := opens(t, public, part, "test|"+account, secret)
			if !good {
				t.Fatalf("node %d's proof is wrong", part.Node)
			}
			// One that answers with something else is found out.
			forged := part
			forged.C2 = part.C1
			if _, good := opens(t, public, forged, "test|"+account, secret); good {
				t.Fatal("a wrong part passed")
			}
			if _, good := opens(t, public, part, "test|mallory", secret); good {
				t.Fatal("a part for another account passed")
			}
			parts[part.Node] = opened
		}
		// Any three do, and two do not.
		for without := 1; without <= 4; without++ {
			three := map[int]*secp256k1.JacobianPoint{}
			for node, part := range parts {
				if node != without {
					three[node] = part
				}
			}
			key := combine(three)
			if before, known := seen[account]; known && before != key {
				t.Fatalf("%s without node %d got another wallet", account, without)
			}
			seen[account] = key
			delete(three, without%4+1)
			if combine(three) == key {
				t.Fatal("two parts are enough")
			}
		}
	}
	if seen["alice"] == seen["bob"] {
		t.Fatal("two accounts share a wallet")
	}
}

func TestOnlyAGoodSignInIsAnswered(t *testing.T) {
	i, stranger := newIssuer(t), newIssuer(t)
	services, _ := nodes(t, i, 1, 1)
	service := services[0]
	secret, _ := randomScalar()
	browser, _ := times(secret, base())
	nonce := nonceOf(pointBytes(browser))
	set := func(where, field string, value any) func(head, body map[string]any) {
		return func(head, body map[string]any) {
			if where == "head" {
				head[field] = value
			} else {
				body[field] = value
			}
		}
	}
	for name, token := range map[string]string{
		"another site's":        i.signs(t, set("body", "aud", "elsewhere"))("alice", nonce),
		"google's client":       i.signs(t, set("body", "aud", "google client"))("alice", nonce),
		"an old one":            i.signs(t, set("body", "exp", time.Now().Add(-time.Minute).Unix()))("alice", nonce),
		"one without an expiry": i.signs(t, set("body", "exp", 0))("alice", nonce),
		"another browser's":     i.signs(t, nil)("alice", nonceOf([]byte("x"))),
		"one without a nonce":   i.signs(t, nil)("alice", ""),
		"nobody's":              i.signs(t, nil)("", nonce),
		"an unknown issuer's":   i.signs(t, set("body", "iss", "them"))("alice", nonce),
		"a stranger's":          stranger.signs(t, nil)("alice", nonce),
		"google's name on it":   i.signs(t, set("body", "iss", "accounts.google.com"))("alice", nonce),
		"unsigned":              i.signs(t, set("head", "alg", "none"))("alice", nonce),
		"an unknown key's":      i.signs(t, set("head", "kid", "two"))("alice", nonce),
		"no token":              "x",
	} {
		if name == "google's name on it" {
			// Without asking Google, whose keys this one is not signed with.
			service.keys[known["google"].Keys] = &keySet{at: time.Now(), keys: map[string]*rsa.PublicKey{"one": &stranger.key.PublicKey}}
		}
		if code, _, said := asks(t, service, token, browser); code != http.StatusUnauthorized {
			t.Errorf("%s: %d %s", name, code, said)
		}
	}
	for name, token := range map[string]string{
		"a good one":          i.signs(t, nil)("alice", nonce),
		"one for two clients": i.signs(t, set("body", "aud", []string{"x", "other site"}))("alice", nonce),
	} {
		if code, _, said := asks(t, service, token, browser); code != http.StatusOK {
			t.Errorf("%s: %d %s", name, code, said)
		}
	}
	if i.fetches > 1 {
		t.Errorf("the keys were fetched %d times", i.fetches)
	}
	// The issuer changes its keys, and later is away.
	i.kid = "two"
	service.now = func() time.Time { return time.Now().Add(keysAgain) }
	if code, _, said := asks(t, service, i.signs(t, nil)("alice", nonce), browser); code != http.StatusOK {
		t.Errorf("after a change of keys: %d %s", code, said)
	}
	i.server.Close()
	service.now = func() time.Time { return time.Now().Add(50*time.Minute + keysLast/4) }
	if code, _, said := asks(t, service, i.signs(t, set("body", "exp", time.Now().Add(3*time.Hour).Unix()))("alice", nonce), browser); code != http.StatusOK {
		t.Errorf("while the issuer is away: %d %s", code, said)
	}
}

// BenchmarkPart is what one node does for one sign-in once it trusts it.
func BenchmarkPart(b *testing.B) {
	shares, _, err := Deal(4, 3)
	if err != nil {
		b.Fatal(err)
	}
	raw, err := json.Marshal(shares[0])
	if err != nil {
		b.Fatal(err)
	}
	node, err := newHolder(raw)
	if err != nil {
		b.Fatal(err)
	}
	browser := accountPoint("browser")
	for b.Loop() {
		if _, err := node.part("account", browser); err != nil {
			b.Fatal(err)
		}
	}
}
