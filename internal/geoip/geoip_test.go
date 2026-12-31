package geoip

import (
	"bytes"
	"encoding/binary"
	"math"
	"net/netip"
	"sort"
	"testing"
)

// writeDB makes a database file of the given networks, written from the format's
// description so that it does not share the reader's idea of it.
type writeDB struct {
	bits  int
	tree  [][2]int // a child: -1 nothing, >= 0 a node, < -1 the value at -(x+2)
	data  bytes.Buffer
	cache map[string]int // where a text sits, to point at it the next time
}

func (w *writeDB) control(out *bytes.Buffer, kind, size int) {
	first, extra := size, []byte(nil)
	switch {
	case size >= 285:
		first, extra = 30, binary.BigEndian.AppendUint16(nil, uint16(size-285))
	case size >= 29:
		first, extra = 29, []byte{byte(size - 29)}
	}
	if kind < 8 {
		out.WriteByte(byte(kind<<5 | first))
	} else {
		out.Write([]byte{byte(first), byte(kind - 7)})
	}
	out.Write(extra)
}

func (w *writeDB) value(out *bytes.Buffer, value any, share bool) {
	switch value := value.(type) {
	case string:
		if at, known := w.cache[value]; known && share {
			if at < 2048 {
				out.Write([]byte{byte(1<<5 | at>>8), byte(at)})
			} else {
				at -= 2048
				out.Write([]byte{byte(1<<5 | 1<<3 | at>>16), byte(at >> 8), byte(at)})
			}
			return
		}
		if share {
			w.cache[value] = out.Len()
		}
		w.control(out, 2, len(value))
		out.WriteString(value)
	case float64:
		w.control(out, 3, 8)
		out.Write(binary.BigEndian.AppendUint64(nil, math.Float64bits(value)))
	case int:
		raw := bytes.TrimLeft(binary.BigEndian.AppendUint32(nil, uint32(value)), "\x00")
		w.control(out, 6, len(raw))
		out.Write(raw)
	case []any:
		w.control(out, 11, len(value))
		for _, one := range value {
			w.value(out, one, share)
		}
	case map[string]any:
		w.control(out, 7, len(value))
		keys := make([]string, 0, len(value))
		for key := range value {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			w.value(out, key, share)
			w.value(out, value[key], share)
		}
	}
}

func (w *writeDB) put(network string, value any) {
	prefix := netip.MustParsePrefix(network)
	bits, length := prefix.Addr().As16(), prefix.Bits()
	if prefix.Addr().Is4() {
		four := prefix.Addr().As4()
		bits = [16]byte{}
		copy(bits[12:], four[:])
		length += 96
	}
	at := w.data.Len()
	w.value(&w.data, value, true)
	node := 0
	for i := range length {
		side := bits[i/8] >> (7 - i%8) & 1
		if i == length-1 {
			w.tree[node][side] = -(at + 2)
			return
		}
		if w.tree[node][side] < 0 {
			w.tree = append(w.tree, [2]int{-1, -1})
			w.tree[node][side] = len(w.tree) - 1
		}
		node = w.tree[node][side]
	}
}

func (w *writeDB) file() []byte {
	var out bytes.Buffer
	number := func(child int) uint32 {
		switch {
		case child == -1:
			return uint32(len(w.tree))
		case child < 0:
			return uint32(-(child + 2) + len(w.tree) + 16)
		}
		return uint32(child)
	}
	for _, node := range w.tree {
		l, r := number(node[0]), number(node[1])
		switch w.bits {
		case 24:
			out.Write([]byte{byte(l >> 16), byte(l >> 8), byte(l), byte(r >> 16), byte(r >> 8), byte(r)})
		case 28:
			out.Write([]byte{byte(l >> 16), byte(l >> 8), byte(l), byte(l>>24<<4 | r>>24), byte(r >> 16), byte(r >> 8), byte(r)})
		case 32:
			out.Write(binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, l), r))
		}
	}
	out.Write(make([]byte, 16))
	out.Write(w.data.Bytes())
	out.WriteString("\xab\xcd\xefMaxMind.com")
	w.value(&out, map[string]any{"node_count": len(w.tree), "record_size": w.bits, "ip_version": 6, "build_epoch": 1796000000, "database_type": "Test-City"}, false)
	return out.Bytes()
}

func cityRecord(city, region, country, code string, lat, lon float64) map[string]any {
	names := func(text string) map[string]any { return map[string]any{"names": map[string]any{"en": text}} }
	land := names(country)
	land["iso_code"] = code
	return map[string]any{"city": names(city), "country": land, "subdivisions": []any{names(region)},
		"location": map[string]any{"latitude": lat, "longitude": lon}}
}

func TestFindReadsADatabaseOfEachWidth(t *testing.T) {
	for _, bits := range []int{24, 28, 32} {
		w := &writeDB{bits: bits, tree: [][2]int{{-1, -1}}, cache: map[string]int{}}
		w.put("203.0.113.0/24", cityRecord("Abu Dhabi (Al Reem Island)", "Abu Dhabi", "United Arab Emirates", "AE", 24.4992, 54.4043))
		// Enough data that pointers of the second size are needed.
		w.put("198.51.100.0/25", cityRecord(string(bytes.Repeat([]byte("x"), 300))+string(bytes.Repeat([]byte("y"), 3000)), "R", "Far", "FF", 1, 1))
		w.put("198.51.100.128/25", cityRecord("Perth", "Western Australia", "Australia", "AU", -31.95, 115.86))
		w.put("2001:db8:7::/48", cityRecord("Perth", "Western Australia", "Australia", "AU", -31.95, 115.86))
		w.put("192.0.2.0/24", cityRecord("", "", "", "", 0, 0))
		raw := w.file()
		db, err := read(bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			t.Fatal(err)
		}
		if db.Name != "Test-City" || db.Built != 1796000000 {
			t.Fatalf("read %q of %d", db.Name, db.Built)
		}
		abuDhabi := Place{City: "Abu Dhabi (Al Reem Island)", Region: "Abu Dhabi", Country: "United Arab Emirates", Code: "AE", Lat: 24.4992, Lon: 54.4043}
		perth := Place{City: "Perth", Region: "Western Australia", Country: "Australia", Code: "AU", Lat: -31.95, Lon: 115.86}
		for address, want := range map[string]Place{
			"203.0.113.9": abuDhabi, "::ffff:203.0.113.9": abuDhabi, "198.51.100.200": perth, "2001:db8:7::1": perth,
			"203.0.114.1": {}, "192.0.2.4": {}, "10.0.0.1": {}, "2001:db8:8::1": {},
		} {
			got, found, err := db.Find(netip.MustParseAddr(address))
			if err != nil || got != want || found != (want != Place{}) {
				t.Fatalf("%d bits: %s is %+v %v %v, want %+v", bits, address, got, found, err, want)
			}
		}
	}
}

// A damaged file gives an error, never a crash or an endless read.
func TestReadingADamagedDatabaseFails(t *testing.T) {
	w := &writeDB{bits: 24, tree: [][2]int{{-1, -1}}, cache: map[string]int{}}
	w.put("203.0.113.0/24", cityRecord("Perth", "Western Australia", "Australia", "AU", -31.95, 115.86))
	whole := w.file()
	if _, err := read(bytes.NewReader([]byte("no database")), 11); err == nil {
		t.Fatal("read a file that is no database")
	}
	for at := range whole {
		for _, to := range []byte{0x00, 0x20, 0xff} {
			raw := bytes.Clone(whole)
			raw[at] = to
			if db, err := read(bytes.NewReader(raw), int64(len(raw))); err == nil {
				_, _, _ = db.Find(netip.MustParseAddr("203.0.113.9"))
			}
		}
	}
}

func BenchmarkFind(b *testing.B) {
	w := &writeDB{bits: 24, tree: [][2]int{{-1, -1}}, cache: map[string]int{}}
	w.put("203.0.113.0/24", cityRecord("Perth", "Western Australia", "Australia", "AU", -31.95, 115.86))
	raw := w.file()
	db, err := read(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		b.Fatal(err)
	}
	address := netip.MustParseAddr("203.0.113.9")
	for b.Loop() {
		if _, found, err := db.Find(address); !found || err != nil {
			b.Fatal(found, err)
		}
	}
}
