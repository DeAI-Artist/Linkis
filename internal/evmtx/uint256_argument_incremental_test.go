package evmtx

import (
	"bytes"
	"math/big"
	"testing"
)

func TestUint256ArgumentEncodesBoundariesAndRejectsInvalidInputs(t *testing.T) {
	maximum := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	for _, test := range []struct {
		name  string
		value *big.Int
		last  byte
	}{
		{name: "zero", value: new(big.Int)},
		{name: "maximum", value: maximum, last: 0xff},
	} {
		t.Run(test.name, func(t *testing.T) {
			encoded, err := Uint256Argument("setLimit(uint256)", test.value)
			if err != nil {
				t.Fatal(err)
			}
			if len(encoded) != 4+32 || !bytes.Equal(encoded[:4], selector("setLimit(uint256)")) || encoded[len(encoded)-1] != test.last {
				t.Fatalf("unexpected ABI encoding %x", encoded)
			}
			if test.value.Sign() == 0 && !allZero(encoded[4:]) {
				t.Fatalf("zero uint256 was not zero padded: %x", encoded)
			}
			if test.value.Sign() > 0 && !bytes.Equal(encoded[4:], bytes.Repeat([]byte{0xff}, 32)) {
				t.Fatalf("maximum uint256 changed: %x", encoded)
			}
		})
	}

	overflow := new(big.Int).Lsh(big.NewInt(1), 256)
	for _, test := range []struct {
		name      string
		signature string
		value     *big.Int
	}{
		{name: "nil", signature: "setLimit(uint256)"},
		{name: "negative", signature: "setLimit(uint256)", value: big.NewInt(-1)},
		{name: "overflow", signature: "setLimit(uint256)", value: overflow},
		{name: "invalid signature", signature: "set limit", value: big.NewInt(1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			if encoded, err := Uint256Argument(test.signature, test.value); err == nil || encoded != nil {
				t.Fatalf("invalid uint256 call encoded=%x err=%v", encoded, err)
			}
		})
	}
}
