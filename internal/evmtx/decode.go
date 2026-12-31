package evmtx

import (
	"encoding/hex"
	"errors"
	"math"
	"math/big"
	"strings"

	"github.com/P-HOW/linkis/internal/attestation"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	secpECDSA "github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
)

const maxSignedTransactionBytes = 128 << 10

// SignedTransaction is the security-relevant projection of a decoded EIP-155,
// EIP-2930, or EIP-1559 transaction. Dynamic fee fields are intentionally not
// exposed because protocol authorization depends only on signer, destination,
// chain, value, and calldata.
type SignedTransaction struct {
	Type    uint8
	ChainID uint64
	Nonce   uint64
	Hash    string
	From    string
	To      string
	Value   *big.Int
	Data    []byte
}

// LegacyFeeFields are the replacement-relevant fee fields of one fully
// validated signed EIP-155 legacy transaction. They are exposed separately so
// protocol authorization continues to use SignedTransaction's deliberately
// small surface.
type LegacyFeeFields struct {
	GasPrice uint64
	GasLimit uint64
}

// DecodeLegacyFeeFields first performs full signature/chain decoding, then
// returns the canonical uint64 gas price and limit. Typed transactions are
// rejected: Linkis terminal nonce cancellation replaces only the legacy
// transactions produced by SignLegacy.
func DecodeLegacyFeeFields(encoded string) (LegacyFeeFields, error) {
	transaction, err := DecodeSignedTransaction(encoded)
	if err != nil {
		return LegacyFeeFields{}, err
	}
	if transaction.Type != 0 {
		return LegacyFeeFields{}, errors.New("terminal nonce replacement requires a legacy transaction")
	}
	raw, err := hex.DecodeString(encoded[2:])
	if err != nil || len(raw) == 0 {
		return LegacyFeeFields{}, errors.New("invalid raw EVM transaction encoding")
	}
	root, rest, err := decodeRLP(raw)
	if err != nil || len(rest) != 0 || !root.list || len(root.children) != 9 {
		return LegacyFeeFields{}, errors.New("invalid signed legacy EVM transaction RLP")
	}
	gasPrice, err := rlpUint64(root.children[1])
	if err != nil {
		return LegacyFeeFields{}, errors.New("invalid legacy transaction gas price")
	}
	gasLimit, err := rlpUint64(root.children[2])
	if err != nil || gasLimit == 0 {
		return LegacyFeeFields{}, errors.New("invalid legacy transaction gas limit")
	}
	return LegacyFeeFields{GasPrice: gasPrice, GasLimit: gasLimit}, nil
}

// DecodeSignedTransaction performs local decoding and signature recovery
// before a caller is allowed to broadcast externally supplied raw bytes.
func DecodeSignedTransaction(encoded string) (SignedTransaction, error) {
	if !strings.HasPrefix(encoded, "0x") || len(encoded) <= 2 || len(encoded) > 2+maxSignedTransactionBytes*2 || len(encoded)%2 != 0 {
		return SignedTransaction{}, errors.New("invalid raw EVM transaction encoding")
	}
	raw, err := hex.DecodeString(encoded[2:])
	if err != nil || len(raw) == 0 {
		return SignedTransaction{}, errors.New("invalid raw EVM transaction encoding")
	}
	transactionType := uint8(0)
	payload := raw
	if raw[0] == 1 || raw[0] == 2 {
		transactionType, payload = raw[0], raw[1:]
	} else if raw[0] < 0xc0 {
		return SignedTransaction{}, errors.New("unsupported typed EVM transaction")
	}
	root, rest, err := decodeRLP(payload)
	if err != nil || len(rest) != 0 || !root.list {
		return SignedTransaction{}, errors.New("invalid signed EVM transaction RLP")
	}
	var chainID, nonce, recovery uint64
	var toItem, valueItem, dataItem rlpItem
	var unsigned []byte
	var rItem, sItem rlpItem
	switch transactionType {
	case 0:
		if len(root.children) != 9 {
			return SignedTransaction{}, errors.New("legacy transaction must contain nine fields")
		}
		for _, index := range []int{0, 1, 2} {
			if _, err := rlpUint64(root.children[index]); err != nil {
				return SignedTransaction{}, err
			}
		}
		nonce, _ = rlpUint64(root.children[0])
		valueItem, toItem, dataItem = root.children[4], root.children[3], root.children[5]
		v, err := rlpUint64(root.children[6])
		if err != nil || v < 35 {
			return SignedTransaction{}, errors.New("legacy transaction must use EIP-155 replay protection")
		}
		chainID, recovery = (v-35)/2, (v-35)%2
		if chainID == 0 || recovery > 1 {
			return SignedTransaction{}, errors.New("invalid EIP-155 signature metadata")
		}
		unsigned = rlpList(root.children[0].encoded, root.children[1].encoded, root.children[2].encoded, toItem.encoded, valueItem.encoded, dataItem.encoded, rlpUint(chainID), rlpBytes(nil), rlpBytes(nil))
		rItem, sItem = root.children[7], root.children[8]
	case 1:
		if len(root.children) != 11 || !root.children[7].list {
			return SignedTransaction{}, errors.New("invalid EIP-2930 transaction")
		}
		chainID, err = rlpUint64(root.children[0])
		if err != nil || chainID == 0 {
			return SignedTransaction{}, errors.New("invalid EIP-2930 chain ID")
		}
		for _, index := range []int{1, 2, 3} {
			if _, err := rlpUint64(root.children[index]); err != nil {
				return SignedTransaction{}, err
			}
		}
		nonce, _ = rlpUint64(root.children[1])
		toItem, valueItem, dataItem = root.children[4], root.children[5], root.children[6]
		recovery, err = rlpUint64(root.children[8])
		if err != nil || recovery > 1 {
			return SignedTransaction{}, errors.New("invalid EIP-2930 recovery ID")
		}
		unsigned = append([]byte{1}, encodedRLPList(root.children[:8])...)
		rItem, sItem = root.children[9], root.children[10]
	case 2:
		if len(root.children) != 12 || !root.children[8].list {
			return SignedTransaction{}, errors.New("invalid EIP-1559 transaction")
		}
		chainID, err = rlpUint64(root.children[0])
		if err != nil || chainID == 0 {
			return SignedTransaction{}, errors.New("invalid EIP-1559 chain ID")
		}
		for _, index := range []int{1, 2, 3, 4} {
			if _, err := rlpUint64(root.children[index]); err != nil {
				return SignedTransaction{}, err
			}
		}
		nonce, _ = rlpUint64(root.children[1])
		toItem, valueItem, dataItem = root.children[5], root.children[6], root.children[7]
		recovery, err = rlpUint64(root.children[9])
		if err != nil || recovery > 1 {
			return SignedTransaction{}, errors.New("invalid EIP-1559 recovery ID")
		}
		unsigned = append([]byte{2}, encodedRLPList(root.children[:9])...)
		rItem, sItem = root.children[10], root.children[11]
	}
	if toItem.list || len(toItem.payload) != 20 {
		return SignedTransaction{}, errors.New("contract creation or invalid transaction destination is not supported")
	}
	value, err := rlpUint256(valueItem)
	if err != nil || dataItem.list {
		return SignedTransaction{}, errors.New("invalid transaction value or calldata")
	}
	from, err := recoverSignedAddress(unsigned, recovery, rItem, sItem)
	if err != nil {
		return SignedTransaction{}, err
	}
	return SignedTransaction{
		Type: transactionType, ChainID: chainID, Nonce: nonce, Hash: "0x" + hex.EncodeToString(keccak(raw)), From: strings.ToLower(from),
		To: "0x" + hex.EncodeToString(toItem.payload), Value: value, Data: append([]byte(nil), dataItem.payload...),
	}, nil
}

type rlpItem struct {
	encoded  []byte
	payload  []byte
	list     bool
	children []rlpItem
}

func decodeRLP(raw []byte) (rlpItem, []byte, error) {
	if len(raw) == 0 {
		return rlpItem{}, nil, errors.New("truncated RLP")
	}
	prefix := raw[0]
	if prefix <= 0x7f {
		return rlpItem{encoded: raw[:1], payload: raw[:1]}, raw[1:], nil
	}
	if prefix <= 0xb7 {
		length := int(prefix - 0x80)
		if len(raw) < 1+length || (length == 1 && raw[1] < 0x80) {
			return rlpItem{}, nil, errors.New("non-canonical or truncated RLP string")
		}
		return rlpItem{encoded: raw[:1+length], payload: raw[1 : 1+length]}, raw[1+length:], nil
	}
	if prefix <= 0xbf {
		length, offset, err := decodeRLPLength(raw, int(prefix-0xb7))
		if err != nil || length <= 55 || len(raw) < offset+length {
			return rlpItem{}, nil, errors.New("invalid long RLP string")
		}
		return rlpItem{encoded: raw[:offset+length], payload: raw[offset : offset+length]}, raw[offset+length:], nil
	}
	var length, offset int
	if prefix <= 0xf7 {
		length, offset = int(prefix-0xc0), 1
	} else {
		var err error
		length, offset, err = decodeRLPLength(raw, int(prefix-0xf7))
		if err != nil || length <= 55 {
			return rlpItem{}, nil, errors.New("invalid long RLP list")
		}
	}
	if len(raw) < offset+length {
		return rlpItem{}, nil, errors.New("truncated RLP list")
	}
	payload := raw[offset : offset+length]
	remaining := payload
	children := []rlpItem{}
	for len(remaining) > 0 {
		child, rest, err := decodeRLP(remaining)
		if err != nil || len(rest) >= len(remaining) {
			return rlpItem{}, nil, errors.New("invalid RLP list child")
		}
		children = append(children, child)
		remaining = rest
	}
	return rlpItem{encoded: raw[:offset+length], payload: payload, list: true, children: children}, raw[offset+length:], nil
}

func decodeRLPLength(raw []byte, lengthBytes int) (int, int, error) {
	if lengthBytes <= 0 || lengthBytes > 8 || len(raw) < 1+lengthBytes || raw[1] == 0 {
		return 0, 0, errors.New("invalid RLP length")
	}
	value := uint64(0)
	for _, current := range raw[1 : 1+lengthBytes] {
		value = value<<8 | uint64(current)
	}
	if value > math.MaxInt {
		return 0, 0, errors.New("RLP length exceeds platform limit")
	}
	return int(value), 1 + lengthBytes, nil
}

func rlpUint64(item rlpItem) (uint64, error) {
	if item.list || len(item.payload) > 8 || (len(item.payload) > 0 && item.payload[0] == 0) {
		return 0, errors.New("invalid canonical RLP uint64")
	}
	value := uint64(0)
	for _, current := range item.payload {
		value = value<<8 | uint64(current)
	}
	return value, nil
}

func rlpUint256(item rlpItem) (*big.Int, error) {
	if item.list || len(item.payload) > 32 || (len(item.payload) > 0 && item.payload[0] == 0) {
		return nil, errors.New("invalid canonical RLP uint256")
	}
	return new(big.Int).SetBytes(item.payload), nil
}

func encodedRLPList(items []rlpItem) []byte {
	encoded := make([][]byte, len(items))
	for index := range items {
		encoded[index] = items[index].encoded
	}
	return rlpList(encoded...)
}

func recoverSignedAddress(unsigned []byte, recovery uint64, rItem, sItem rlpItem) (string, error) {
	if recovery > 1 || rItem.list || sItem.list || len(rItem.payload) == 0 || len(sItem.payload) == 0 || len(rItem.payload) > 32 || len(sItem.payload) > 32 || rItem.payload[0] == 0 || sItem.payload[0] == 0 {
		return "", errors.New("invalid EVM transaction signature")
	}
	var r, s secp256k1.ModNScalar
	if r.SetByteSlice(rItem.payload) || s.SetByteSlice(sItem.payload) || r.IsZero() || s.IsZero() {
		return "", errors.New("invalid EVM transaction signature scalar")
	}
	compact := make([]byte, 65)
	compact[0] = byte(27 + recovery)
	copy(compact[33-len(rItem.payload):33], rItem.payload)
	copy(compact[65-len(sItem.payload):], sItem.payload)
	public, _, err := secpECDSA.RecoverCompact(compact, keccak(unsigned))
	if err != nil {
		return "", errors.New("recover EVM transaction signer: " + err.Error())
	}
	return attestation.Address(public), nil
}
