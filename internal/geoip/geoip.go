// Package geoip finds the city a network address is used from, in a database
// file on this machine: nobody else is told whose address is being looked up.
//
// It reads the MaxMind DB format, version 2, which DB-IP's free "IP to City
// Lite" comes in. Of a file of 125 MB a lookup reads a few hundred bytes, so
// the file stays on disk.
package geoip

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"os"
	"strings"
)

// Place is where an address is used, as well as the database knows: the city
// of the network's customers, not a street and not a person.
type Place struct {
	City    string  `json:"city"`
	Region  string  `json:"region,omitempty"`
	Country string  `json:"country"`
	Code    string  `json:"code"`
	Lat     float64 `json:"lat"`
	Lon     float64 `json:"lon"`
}

// DB is an open database. It is safe for concurrent use.
type DB struct {
	file io.ReaderAt
	// Name is what the database calls itself, Built when it was made, in
	// Unix seconds.
	Name  string
	Built uint64

	nodes, recordBits, version uint64
	data                       int64 // where the data section starts
	size                       int64
}

var metadataMark = []byte("\xab\xcd\xefMaxMind.com")

// Open opens a database file. It is never closed: it lasts as long as the
// process does.
func Open(path string) (*DB, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	db, err := read(file, info.Size())
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return db, nil
}

func read(file io.ReaderAt, size int64) (*DB, error) {
	// The metadata is a map at the end, after a mark, in the last 128 KiB.
	tail := make([]byte, min(size, 128<<10))
	if _, err := file.ReadAt(tail, size-int64(len(tail))); err != nil && err != io.EOF {
		return nil, err
	}
	at := bytes.LastIndex(tail, metadataMark)
	if at < 0 {
		return nil, errors.New("not a MaxMind DB file")
	}
	start := size - int64(len(tail)) + int64(at+len(metadataMark))
	db := &DB{file: file, size: size, data: start}
	value, _, err := db.decode(start, 0)
	if err != nil {
		return nil, fmt.Errorf("reading its description: %w", err)
	}
	about, _ := value.(map[string]any)
	db.nodes, _ = about["node_count"].(uint64)
	db.recordBits, _ = about["record_size"].(uint64)
	db.version, _ = about["ip_version"].(uint64)
	db.Built, _ = about["build_epoch"].(uint64)
	db.Name, _ = about["database_type"].(string)
	if db.nodes == 0 || (db.recordBits != 24 && db.recordBits != 28 && db.recordBits != 32) || (db.version != 4 && db.version != 6) {
		return nil, fmt.Errorf("a database of %d nodes, %d bits, for IPv%d is not one this program reads", db.nodes, db.recordBits, db.version)
	}
	db.data = int64(db.nodes*db.recordBits/4) + 16
	if db.data >= size {
		return nil, errors.New("the file is cut short")
	}
	return db, nil
}

// Find looks an address up. It is false for one the database does not place,
// a private one for example.
func (db *DB) Find(address netip.Addr) (Place, bool, error) {
	address = address.Unmap()
	var bits []byte
	if address.Is4() {
		four := address.As4()
		bits = four[:]
		if db.version == 6 { // IPv4 sits under ::/96
			bits = append(make([]byte, 12), bits...)
		}
	} else {
		if db.version == 4 {
			return Place{}, false, nil
		}
		six := address.As16()
		bits = six[:]
	}
	node := uint64(0)
	for i := 0; i < len(bits)*8 && node < db.nodes; i++ {
		var err error
		if node, err = db.child(node, bits[i/8]>>(7-i%8)&1); err != nil {
			return Place{}, false, err
		}
	}
	if node <= db.nodes {
		return Place{}, false, nil
	}
	value, _, err := db.decode(db.data+int64(node-db.nodes-16), 0)
	if err != nil {
		return Place{}, false, err
	}
	place := placeOf(value)
	return place, place.Code != "" && (place.Lat != 0 || place.Lon != 0), nil
}

func (db *DB) child(node uint64, side byte) (uint64, error) {
	width := int64(db.recordBits / 4)
	raw := make([]byte, 8)
	if _, err := db.file.ReadAt(raw[:width], int64(node)*width); err != nil {
		return 0, err
	}
	switch db.recordBits {
	case 24:
		raw = raw[int(side)*3:]
		return uint64(raw[0])<<16 | uint64(raw[1])<<8 | uint64(raw[2]), nil
	case 28:
		if side == 0 {
			return uint64(raw[3]>>4)<<24 | uint64(raw[0])<<16 | uint64(raw[1])<<8 | uint64(raw[2]), nil
		}
		return uint64(raw[3]&15)<<24 | uint64(raw[4])<<16 | uint64(raw[5])<<8 | uint64(raw[6]), nil
	default:
		return uint64(binary.BigEndian.Uint32(raw[int(side)*4:])), nil
	}
}

func placeOf(value any) Place {
	record, _ := value.(map[string]any)
	name := func(of any) string {
		entry, _ := of.(map[string]any)
		names, _ := entry["names"].(map[string]any)
		text, _ := names["en"].(string)
		return strings.TrimSpace(text)
	}
	place := Place{City: name(record["city"]), Country: name(record["country"])}
	country, _ := record["country"].(map[string]any)
	place.Code, _ = country["iso_code"].(string)
	if regions, _ := record["subdivisions"].([]any); len(regions) > 0 {
		place.Region = name(regions[0])
	}
	location, _ := record["location"].(map[string]any)
	place.Lat, _ = location["latitude"].(float64)
	place.Lon, _ = location["longitude"].(float64)
	if !(math.Abs(place.Lat) <= 90 && math.Abs(place.Lon) <= 180) {
		place.Lat, place.Lon = 0, 0
	}
	return place
}

// decode reads the value at an offset of the file, and where the next one
// starts. Numbers come back as uint64, int64 or float64.
func (db *DB) decode(at int64, depth int) (any, int64, error) {
	if depth > 32 {
		return nil, 0, errors.New("nested too deep")
	}
	take := func(n int) ([]byte, error) {
		if n < 0 || at < 0 || at+int64(n) > db.size {
			return nil, io.ErrUnexpectedEOF
		}
		raw := make([]byte, n)
		_, err := db.file.ReadAt(raw, at)
		if err == io.EOF {
			err = nil
		}
		at += int64(n)
		return raw, err
	}
	number := func(n int) (uint64, error) {
		raw, err := take(n)
		sum := uint64(0)
		for _, b := range raw {
			sum = sum<<8 | uint64(b)
		}
		return sum, err
	}
	control, err := number(1)
	if err != nil {
		return nil, 0, err
	}
	kind := control >> 5
	if kind == 1 { // a pointer into the data section
		class := int(control >> 3 & 3)
		rest, err := number(class + 1)
		if err != nil {
			return nil, 0, err
		}
		if class < 3 {
			rest |= (control & 7) << (8 * (class + 1))
		}
		rest += [4]uint64{0, 2048, 526336, 0}[class]
		value, _, err := db.decode(db.data+int64(rest), depth+1)
		return value, at, err
	}
	if kind == 0 {
		more, err := number(1)
		if err != nil {
			return nil, 0, err
		}
		kind = 7 + more
	}
	size := int(control & 31)
	if size >= 29 {
		extra, err := number(size - 28)
		if err != nil {
			return nil, 0, err
		}
		size = int(extra) + [3]int{29, 285, 65821}[size-29]
	}
	switch kind {
	case 2: // text
		raw, err := take(size)
		return string(raw), at, err
	case 3: // double
		bits, err := number(8)
		return math.Float64frombits(bits), at, err
	case 4, 10: // bytes, and numbers of 128 bits, which no place needs
		raw, err := take(size)
		return raw, at, err
	case 5, 6, 9: // unsigned numbers
		sum, err := number(size)
		return sum, at, err
	case 7: // map
		out := make(map[string]any, min(size, 64))
		for range size {
			key, next, err := db.decode(at, depth+1)
			if err != nil {
				return nil, 0, err
			}
			value, after, err := db.decode(next, depth+1)
			if err != nil {
				return nil, 0, err
			}
			text, _ := key.(string)
			out[text], at = value, after
		}
		return out, at, nil
	case 8: // signed number
		sum, err := number(size)
		return int64(int32(uint32(sum))), at, err
	case 11: // list
		out := make([]any, 0, min(size, 64))
		for range size {
			value, after, err := db.decode(at, depth+1)
			if err != nil {
				return nil, 0, err
			}
			out, at = append(out, value), after
		}
		return out, at, nil
	case 14:
		return size != 0, at, nil
	case 15: // float
		bits, err := number(4)
		return float64(math.Float32frombits(uint32(bits))), at, err
	}
	return nil, 0, fmt.Errorf("a value of unknown kind %d", kind)
}
