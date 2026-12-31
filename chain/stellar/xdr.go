package stellar

import (
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
)

// Stellar writes everything in XDR: big-endian, in units of four bytes. This
// file holds the little of it that reading a contract's journal takes.

const (
	entryContractData = 6 // LedgerEntryType
	addressContract   = 1 // ScAddressType
	persistent        = 1 // ContractDataDurability

	valU64    = 5 // ScValType
	valI128   = 10
	valBytes  = 13
	valSymbol = 15
	valVec    = 16
	valMap    = 17

	contractVersion = 2 << 3 // what makes a contract's address begin with C
)

// ParseContract decodes a contract's address.
func ParseContract(address string) ([32]byte, error) {
	var id [32]byte
	raw, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(address)
	if err != nil || len(address) != 56 || len(raw) != 35 || raw[0] != contractVersion {
		return id, fmt.Errorf("%q is not the address of a Stellar contract", address)
	}
	if checksum(raw[:33]) != binary.LittleEndian.Uint16(raw[33:]) {
		return id, fmt.Errorf("%q is mistyped: its checksum is wrong", address)
	}
	copy(id[:], raw[1:33])
	return id, nil
}

// checksum is CRC16-XModem.
func checksum(data []byte) uint16 {
	crc := uint16(0)
	for _, one := range data {
		crc ^= uint16(one) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// entryKey is the ledger key of a journal entry: Key::Entry(number).
func entryKey(contract [32]byte, number uint64) []byte {
	out := binary.BigEndian.AppendUint32(nil, entryContractData)
	out = binary.BigEndian.AppendUint32(out, addressContract)
	out = append(out, contract[:]...)
	for _, part := range []uint32{valVec, 1, 2, valSymbol, uint32(len("Entry"))} {
		out = binary.BigEndian.AppendUint32(out, part)
	}
	out = append(out, "Entry\x00\x00\x00"...)
	out = binary.BigEndian.AppendUint32(out, valU64)
	out = binary.BigEndian.AppendUint64(out, number)
	return binary.BigEndian.AppendUint32(out, persistent)
}

// decoder reads XDR. After a mistake it only returns zeroes.
type decoder struct {
	left []byte
	err  error
}

func (d *decoder) take(count int) []byte {
	if d.err == nil && (count < 0 || count > len(d.left)) {
		d.err = errors.New("the entry ends early")
	}
	if d.err != nil {
		return make([]byte, min(max(count, 0), 64))
	}
	out := d.left[:count]
	d.left = d.left[count:]
	return out
}

func (d *decoder) word() uint32 { return binary.BigEndian.Uint32(d.take(4)) }

func (d *decoder) expect(what string, want uint32) {
	if got := d.word(); d.err == nil && got != want {
		d.err = fmt.Errorf("%s is %d, not %d", what, got, want)
	}
}

// text reads bytes of any length, which are filled up to four.
func (d *decoder) text() []byte {
	size := d.word()
	if size > 64 {
		d.err = errors.Join(d.err, errors.New("a name or address is too long"))
		return nil
	}
	out := d.take(int(size))
	for _, filler := range d.take(int(-size & 3)) {
		if filler != 0 && d.err == nil {
			d.err = errors.New("a name or address is filled up with something")
		}
	}
	return out
}

// decodeEntry reads {account: BytesN<20>, total: i128} out of the ledger entry
// that key names.
func decodeEntry(raw, key []byte) (account string, total string, err error) {
	d := &decoder{left: raw}
	d.expect("the kind of ledger entry", entryContractData)
	d.expect("the extension", 0)
	// The entry repeats its key: contract, key and durability.
	if name := d.take(len(key) - 4); d.err == nil && string(name) != string(key[4:]) {
		return "", "", errors.New("it is another entry than was asked for")
	}
	d.expect("the kind of value", valMap)
	d.expect("whether there is a value", 1)
	d.expect("the number of fields", 2)
	d.expect("the kind of the first name", valSymbol)
	if name := d.text(); d.err == nil && string(name) != "account" {
		return "", "", fmt.Errorf("the first field is %q", name)
	}
	d.expect("the kind of the account", valBytes)
	address := d.text()
	d.expect("the kind of the second name", valSymbol)
	if name := d.text(); d.err == nil && string(name) != "total" {
		return "", "", fmt.Errorf("the second field is %q", name)
	}
	d.expect("the kind of the total", valI128)
	amount := new(big.Int).SetBytes(d.take(16))
	if d.err != nil {
		return "", "", d.err
	}
	if len(address) != 20 || amount.Bit(127) == 1 || len(d.left) != 0 {
		return "", "", errors.New("it is not a journal entry")
	}
	return "0x" + hex.EncodeToString(address), amount.String(), nil
}
