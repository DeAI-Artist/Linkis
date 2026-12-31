// Package login turns a Google or Apple account into one wallet, always the
// same one, without any single machine being able to open it.
//
// The secret behind every such wallet is split between several nodes, and any
// Need of them together give an account its key. Each checks the account's
// sign-in for itself and answers with its part of the key, encrypted to the
// browser that asked and with a proof that it is the right part. Only that
// browser puts the parts together. No node, and nothing in between, ever sees
// a key or enough to make one, and a wrong part is noticed instead of leading
// to another address.
//
// With s the secret, s_i the share of node i, V_i = s_i*G its public key and
// P the point an account hashes to, the account's key is a hash of s*P, which
// follows from any Need of the s_i*P.
package login

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"golang.org/x/crypto/sha3"
)

// domain goes before everything hashed here. Changing it changes every
// account's address.
const domain = "linkis-login/v1|"

// Share is one node's part of the secret.
type Share struct {
	Node  int    `json:"node"`
	Share string `json:"share"`
}

// Public is what a browser has to know to check the nodes' answers.
type Public struct {
	Need int      `json:"need"`
	Keys []string `json:"keys"`
}

// Deal makes a new secret and splits it. The secret itself is not kept.
func Deal(nodes, need int) ([]Share, Public, error) {
	if need < 1 || nodes < need || nodes > 100 {
		return nil, Public{}, errors.New("want 1 <= need <= nodes <= 100")
	}
	terms := make([]secp256k1.ModNScalar, need)
	for at := range terms {
		term, err := randomScalar()
		if err != nil {
			return nil, Public{}, err
		}
		terms[at] = *term
	}
	shares, public := []Share{}, Public{Need: need}
	for node := 1; node <= nodes; node++ {
		var x, share secp256k1.ModNScalar
		x.SetInt(uint32(node))
		for at := need - 1; at >= 0; at-- {
			share.Mul(&x).Add(&terms[at])
		}
		raw := share.Bytes()
		var key secp256k1.JacobianPoint
		secp256k1.ScalarBaseMultNonConst(&share, &key)
		shares = append(shares, Share{Node: node, Share: "0x" + hex.EncodeToString(raw[:])})
		public.Keys = append(public.Keys, pointHex(&key))
	}
	return shares, public, nil
}

func randomScalar() (*secp256k1.ModNScalar, error) {
	for {
		var raw [32]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return nil, err
		}
		var scalar secp256k1.ModNScalar
		if overflow := scalar.SetBytes(&raw); overflow == 0 && !scalar.IsZero() {
			return &scalar, nil
		}
	}
}

func keccak(parts ...[]byte) [32]byte {
	hash := sha3.NewLegacyKeccak256()
	for _, part := range parts {
		_, _ = hash.Write(part)
	}
	return [32]byte(hash.Sum(nil))
}

// accountPoint is the point an account hashes to: the first of its hashes that
// is the x of a point, with the even y.
func accountPoint(account string) *secp256k1.JacobianPoint {
	for count := 0; ; count++ {
		x := keccak([]byte(domain + "point|" + account + "|" + strconv.Itoa(count)))
		if key, err := secp256k1.ParsePubKey(append([]byte{2}, x[:]...)); err == nil {
			var point secp256k1.JacobianPoint
			key.AsJacobian(&point)
			return &point
		}
	}
}

func pointBytes(point *secp256k1.JacobianPoint) []byte {
	point.ToAffine()
	return secp256k1.NewPublicKey(&point.X, &point.Y).SerializeCompressed()
}

func pointHex(point *secp256k1.JacobianPoint) string {
	return "0x" + hex.EncodeToString(pointBytes(point))
}

func scalarHex(scalar *secp256k1.ModNScalar) string {
	raw := scalar.Bytes()
	return "0x" + hex.EncodeToString(raw[:])
}

func parsePoint(text string) (*secp256k1.JacobianPoint, error) {
	raw, err := hex.DecodeString(strings.TrimPrefix(text, "0x"))
	if err != nil {
		return nil, err
	}
	key, err := secp256k1.ParsePubKey(raw)
	if err != nil {
		return nil, err
	}
	var point secp256k1.JacobianPoint
	key.AsJacobian(&point)
	return &point, nil
}

func parseScalar(text string) (*secp256k1.ModNScalar, error) {
	raw, err := hex.DecodeString(strings.TrimPrefix(text, "0x"))
	if err != nil || len(raw) != 32 {
		return nil, errors.New("not 32 bytes in hex")
	}
	var scalar secp256k1.ModNScalar
	if scalar.SetByteSlice(raw) || scalar.IsZero() {
		return nil, errors.New("not a scalar of the curve")
	}
	return &scalar, nil
}

// times multiplies a point by a secret. The library's multiplication takes
// longer for some scalars than for others, so it only ever gets random ones.
func times(secret *secp256k1.ModNScalar, point *secp256k1.JacobianPoint) (*secp256k1.JacobianPoint, error) {
	mask, err := randomScalar()
	if err != nil {
		return nil, err
	}
	var rest secp256k1.ModNScalar
	rest.NegateVal(mask).Add(secret)
	var one, other, sum secp256k1.JacobianPoint
	secp256k1.ScalarMultNonConst(mask, point, &one)
	secp256k1.ScalarMultNonConst(&rest, point, &other)
	secp256k1.AddNonConst(&one, &other, &sum)
	return &sum, nil
}

func base() *secp256k1.JacobianPoint {
	var one secp256k1.ModNScalar
	one.SetInt(1)
	var point secp256k1.JacobianPoint
	secp256k1.ScalarBaseMultNonConst(&one, &point)
	return &point
}

// Part is a node's answer: its part of the account's key as an ElGamal
// ciphertext to the key the browser asked with, and a proof (Chaum-Pedersen)
// that the part and the node's public key come from one share.
type Part struct {
	Node int    `json:"node"`
	C1   string `json:"c1"`
	C2   string `json:"c2"`
	C    string `json:"c"`
	Z    string `json:"z"`
}

// holder answers with one share.
type holder struct {
	node  int
	share secp256k1.ModNScalar
	key   []byte
}

func newHolder(raw []byte) (*holder, error) {
	var share Share
	if err := json.Unmarshal(raw, &share); err != nil {
		return nil, err
	}
	scalar, err := parseScalar(share.Share)
	if err != nil {
		return nil, fmt.Errorf("the share is %w", err)
	}
	key, err := times(scalar, base())
	if err != nil {
		return nil, err
	}
	return &holder{node: share.Node, share: *scalar, key: pointBytes(key)}, nil
}

func (h *holder) part(account string, browser *secp256k1.JacobianPoint) (Part, error) {
	point := accountPoint(account)
	part, err := times(&h.share, point)
	if err != nil {
		return Part{}, err
	}
	mask, err := randomScalar()
	if err != nil {
		return Part{}, err
	}
	first, err := times(mask, base())
	if err != nil {
		return Part{}, err
	}
	shared, err := times(mask, browser)
	if err != nil {
		return Part{}, err
	}
	var second secp256k1.JacobianPoint
	secp256k1.AddNonConst(part, shared, &second)

	once, err := randomScalar()
	if err != nil {
		return Part{}, err
	}
	onBase, err := times(once, base())
	if err != nil {
		return Part{}, err
	}
	onPoint, err := times(once, point)
	if err != nil {
		return Part{}, err
	}
	digest := keccak([]byte(domain+"proof|"), h.key, pointBytes(point), pointBytes(part), pointBytes(onBase), pointBytes(onPoint))
	var challenge, answer secp256k1.ModNScalar
	challenge.SetBytes(&digest)
	answer.Mul2(&challenge, &h.share).Add(once)
	return Part{
		Node: h.node, C1: pointHex(first), C2: pointHex(&second), C: scalarHex(&challenge), Z: scalarHex(&answer),
	}, nil
}
