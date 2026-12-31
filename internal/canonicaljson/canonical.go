package canonicaljson

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	maxCanonicalJSONBytes       = 1 << 20
	maxCanonicalJSONDepth       = 128
	maxCanonicalJSONValues      = 65_536
	maxCanonicalJSONNumberBytes = 256
)

// Marshal produces a deterministic JSON representation with lexicographically
// sorted object keys and without insignificant whitespace.
func Marshal(value any) ([]byte, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return Canonicalize(raw)
}

func Canonicalize(raw []byte) ([]byte, error) {
	if len(raw) > maxCanonicalJSONBytes {
		return nil, errors.New("canonical JSON exceeds the maximum input size")
	}
	if !utf8.Valid(raw) {
		return nil, errors.New("canonical JSON must be valid UTF-8")
	}
	if err := rejectLoneSurrogates(raw); err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	value, err := decodeUniqueValue(decoder)
	if err != nil {
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("canonical JSON requires exactly one value")
	}
	var out bytes.Buffer
	if err := encode(&out, value); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// decodeUniqueValue rejects duplicate object member names before their values
// can be collapsed into a Go map. RFC 8785 relies on I-JSON input; silently
// choosing one of two duplicate values would make signatures parser-dependent.
func decodeUniqueValue(decoder *json.Decoder) (any, error) {
	values := 0
	return decodeUniqueValueAt(decoder, 0, &values)
}

func decodeUniqueValueAt(decoder *json.Decoder, depth int, values *int) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	*values++
	if *values > maxCanonicalJSONValues {
		return nil, errors.New("canonical JSON exceeds the maximum value count")
	}
	delimiter, composite := token.(json.Delim)
	if !composite {
		return token, nil
	}
	if depth >= maxCanonicalJSONDepth {
		return nil, errors.New("canonical JSON exceeds the maximum nesting depth")
	}
	switch delimiter {
	case '{':
		object := make(map[string]any)
		for decoder.More() {
			nameToken, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			name, ok := nameToken.(string)
			if !ok {
				return nil, errors.New("canonical JSON object member name must be a string")
			}
			if _, duplicate := object[name]; duplicate {
				return nil, errors.New("canonical JSON object contains a duplicate member name")
			}
			value, err := decodeUniqueValueAt(decoder, depth+1, values)
			if err != nil {
				return nil, err
			}
			object[name] = value
		}
		closing, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		if closeDelimiter, ok := closing.(json.Delim); !ok || closeDelimiter != '}' {
			return nil, errors.New("canonical JSON object was not closed")
		}
		return object, nil
	case '[':
		array := make([]any, 0)
		for decoder.More() {
			value, err := decodeUniqueValueAt(decoder, depth+1, values)
			if err != nil {
				return nil, err
			}
			array = append(array, value)
		}
		closing, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		if closeDelimiter, ok := closing.(json.Delim); !ok || closeDelimiter != ']' {
			return nil, errors.New("canonical JSON array was not closed")
		}
		return array, nil
	default:
		return nil, errors.New("unexpected canonical JSON delimiter")
	}
}

// encoding/json replaces isolated UTF-16 surrogate escapes with U+FFFD.
// Replacement is unsafe for a signing format because it changes the input
// without an error, so validate escape pairing on the original bytes first.
func rejectLoneSurrogates(raw []byte) error {
	for index := 0; index < len(raw); index++ {
		if raw[index] != '"' {
			continue
		}
		for index++; index < len(raw); index++ {
			switch raw[index] {
			case '"':
				goto nextString
			case '\\':
				if index+1 >= len(raw) {
					return nil // the JSON decoder reports the truncated escape
				}
				index++
				if raw[index] != 'u' || index+4 >= len(raw) {
					continue
				}
				unit, ok := hexUnit(raw[index+1 : index+5])
				if !ok {
					continue // the JSON decoder reports malformed hex
				}
				index += 4
				if unit >= 0xdc00 && unit <= 0xdfff {
					return errors.New("canonical JSON contains an isolated low surrogate")
				}
				if unit >= 0xd800 && unit <= 0xdbff {
					if index+6 >= len(raw) || raw[index+1] != '\\' || raw[index+2] != 'u' {
						return errors.New("canonical JSON contains an isolated high surrogate")
					}
					low, valid := hexUnit(raw[index+3 : index+7])
					if !valid || low < 0xdc00 || low > 0xdfff {
						return errors.New("canonical JSON contains an isolated high surrogate")
					}
					index += 6
				}
			}
		}
	nextString:
	}
	return nil
}

func hexUnit(raw []byte) (uint16, bool) {
	if len(raw) != 4 {
		return 0, false
	}
	var value uint16
	for _, char := range raw {
		value <<= 4
		switch {
		case char >= '0' && char <= '9':
			value |= uint16(char - '0')
		case char >= 'a' && char <= 'f':
			value |= uint16(char-'a') + 10
		case char >= 'A' && char <= 'F':
			value |= uint16(char-'A') + 10
		default:
			return 0, false
		}
	}
	return value, true
}

func encode(out *bytes.Buffer, value any) error {
	switch x := value.(type) {
	case nil:
		out.WriteString("null")
	case bool:
		if x {
			out.WriteString("true")
		} else {
			out.WriteString("false")
		}
	case string:
		writeString(out, x)
	case json.Number:
		number, err := canonicalNumber(x.String())
		if err != nil {
			return err
		}
		out.WriteString(number)
	case []any:
		out.WriteByte('[')
		for i, child := range x {
			if i > 0 {
				out.WriteByte(',')
			}
			if err := encode(out, child); err != nil {
				return err
			}
		}
		out.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for key := range x {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(i, j int) bool { return lessUTF16(keys[i], keys[j]) })
		out.WriteByte('{')
		for i, key := range keys {
			if i > 0 {
				out.WriteByte(',')
			}
			writeString(out, key)
			out.WriteByte(':')
			if err := encode(out, x[key]); err != nil {
				return err
			}
		}
		out.WriteByte('}')
	default:
		return errors.New("unsupported canonical JSON value")
	}
	return nil
}

func canonicalNumber(raw string) (string, error) {
	if len(raw) > maxCanonicalJSONNumberBytes {
		return "", errors.New("canonical JSON number exceeds the maximum length")
	}
	if !bytes.ContainsAny([]byte(raw), ".eE") {
		if raw == "-0" {
			return "0", nil
		}
		return raw, nil
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return "", err
	}
	if value == 0 {
		return "0", nil
	}
	formatted := strconv.FormatFloat(value, 'g', -1, 64)
	if index := bytes.IndexByte([]byte(formatted), 'e'); index >= 0 {
		mantissa, exponent := formatted[:index], formatted[index+1:]
		sign := "+"
		if len(exponent) > 0 && (exponent[0] == '+' || exponent[0] == '-') {
			if exponent[0] == '-' {
				sign = "-"
			}
			exponent = exponent[1:]
		}
		for len(exponent) > 1 && exponent[0] == '0' {
			exponent = exponent[1:]
		}
		exponentValue, _ := strconv.Atoi(sign + exponent)
		// ECMAScript (and RFC 8785) uses plain notation for [1e-6, 1e21).
		// Go's %g switches at a different boundary, so expand that interval.
		if exponentValue >= -6 && exponentValue < 21 {
			formatted = expandDecimal(mantissa, exponentValue)
		} else {
			formatted = mantissa + "e" + sign + exponent
		}
	}
	return formatted, nil
}

func expandDecimal(mantissa string, exponent int) string {
	negative := strings.HasPrefix(mantissa, "-")
	mantissa = strings.TrimPrefix(mantissa, "-")
	digits := strings.ReplaceAll(mantissa, ".", "")
	decimal := strings.IndexByte(mantissa, '.')
	if decimal < 0 {
		decimal = len(mantissa)
	}
	position := decimal + exponent
	var value string
	switch {
	case position <= 0:
		value = "0." + strings.Repeat("0", -position) + digits
	case position >= len(digits):
		value = digits + strings.Repeat("0", position-len(digits))
	default:
		value = digits[:position] + "." + digits[position:]
	}
	if negative {
		return "-" + value
	}
	return value
}

// RFC 8785 orders object properties by their UTF-16 code units, matching
// ECMAScript JSON.stringify rather than Go's UTF-8 byte ordering.
func lessUTF16(left, right string) bool {
	a, b := utf16.Encode([]rune(left)), utf16.Encode([]rune(right))
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) < len(b)
}

// writeString emits the JSON escapes required by RFC 8785 without Go's
// additional HTML escaping, which would otherwise change signed bytes.
func writeString(out *bytes.Buffer, value string) {
	out.WriteByte('"')
	for _, char := range value {
		switch char {
		case '"', '\\':
			out.WriteByte('\\')
			out.WriteRune(char)
		case '\b':
			out.WriteString(`\b`)
		case '\t':
			out.WriteString(`\t`)
		case '\n':
			out.WriteString(`\n`)
		case '\f':
			out.WriteString(`\f`)
		case '\r':
			out.WriteString(`\r`)
		default:
			if char < 0x20 {
				out.WriteString(`\u00`)
				const hexDigits = "0123456789abcdef"
				out.WriteByte(hexDigits[byte(char)>>4])
				out.WriteByte(hexDigits[byte(char)&0x0f])
			} else {
				out.WriteRune(char)
			}
		}
	}
	out.WriteByte('"')
}
