package canonicaljson

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestCanonicalOrderingAndUnicode(t *testing.T) {
	got, err := Canonicalize([]byte(" {\"z\":null,\"a\":\"世界\",\"n\":1} \n"))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"a":"世界","n":1,"z":null}`
	if string(got) != want {
		t.Fatalf("got %s", got)
	}
}

func TestRejectsTrailingValue(t *testing.T) {
	if _, err := Canonicalize([]byte(`{} {}`)); err == nil {
		t.Fatal("expected error")
	}
	for _, raw := range []string{`{"a":1,"a":2}`, `{"outer":{"a":1,"a":2}}`} {
		if _, err := Canonicalize([]byte(raw)); err == nil {
			t.Fatalf("duplicate member accepted: %s", raw)
		}
	}
}

func TestCanonicalNumbers(t *testing.T) {
	got, err := Canonicalize([]byte(`[-0,1.0,1E+03,1e-03]`))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `[0,1,1000,0.001]` {
		t.Fatalf("got %s", got)
	}
}

func TestCanonicalScalarsAndErrors(t *testing.T) {
	cases := map[string]string{
		`true`:  `true`,
		`false`: `false`,
		`null`:  `null`,
		`"x"`:   `"x"`,
		`1`:     `1`,
	}
	for raw, want := range cases {
		got, err := Canonicalize([]byte(raw))
		if err != nil || string(got) != want {
			t.Fatalf("Canonicalize(%s) = %q, %v", raw, got, err)
		}
	}
	if _, err := Canonicalize([]byte(`{`)); err == nil {
		t.Fatal("expected malformed JSON error")
	}
	if _, err := Marshal(make(chan int)); err == nil {
		t.Fatal("expected marshal error")
	}

	var out bytes.Buffer
	if err := encode(&out, json.Number("not-a-number")); err == nil {
		t.Fatal("expected number error")
	}
	if err := encode(&out, struct{}{}); err == nil {
		t.Fatal("expected unsupported value error")
	}
}

func TestMarshalAndExponentNormalization(t *testing.T) {
	got, err := Marshal(map[string]any{"b": []any{false, nil}, "a": "x"})
	if err != nil || string(got) != `{"a":"x","b":[false,null]}` {
		t.Fatalf("Marshal = %q, %v", got, err)
	}
	for raw, want := range map[string]string{
		"-0":     "0",
		"0e10":   "0",
		"1e-7":   "1e-7",
		"1e+21":  "1e+21",
		"1e-007": "1e-7",
		"1e-6":   "0.000001",
		"1e20":   "100000000000000000000",
	} {
		got, err := canonicalNumber(raw)
		if err != nil || got != want {
			t.Fatalf("canonicalNumber(%q) = %q, %v", raw, got, err)
		}
	}
}

func TestRFC8785UnicodeOrderingEscapingAndInvalidUTF8(t *testing.T) {
	// U+1F600 sorts before U+FFFD by UTF-16 code units, but after it by UTF-8.
	raw := []byte("{\"\ufffd\":1,\"😀\":2,\"html\":\"<>&\\u2028\"}")
	got, err := Canonicalize(raw)
	if err != nil {
		t.Fatal(err)
	}
	if want := "{\"html\":\"<>&\u2028\",\"😀\":2,\"\ufffd\":1}"; string(got) != want {
		t.Fatalf("canonical unicode = %q want %q", got, want)
	}
	if _, err := Canonicalize([]byte{'"', 0xff, '"'}); err == nil {
		t.Fatal("invalid UTF-8 accepted")
	}
	if got, err := Canonicalize([]byte(`"\ud83d\ude00"`)); err != nil || string(got) != `"😀"` {
		t.Fatalf("valid surrogate pair = %q, %v", got, err)
	}
	for _, raw := range []string{`"\ud800"`, `"\ud800x"`, `"\ud800\u0041"`, `"\udc00"`} {
		if _, err := Canonicalize([]byte(raw)); err == nil {
			t.Fatalf("isolated surrogate accepted: %s", raw)
		}
	}
}

func TestCanonicalJSONResourceBoundaries(t *testing.T) {
	maximumDepth := strings.Repeat("[", maxCanonicalJSONDepth) + "0" + strings.Repeat("]", maxCanonicalJSONDepth)
	if _, err := Canonicalize([]byte(maximumDepth)); err != nil {
		t.Fatalf("maximum nesting depth rejected: %v", err)
	}
	tooDeep := "[" + maximumDepth + "]"
	if _, err := Canonicalize([]byte(tooDeep)); err == nil || !strings.Contains(err.Error(), "nesting depth") {
		t.Fatalf("over-depth input error=%v", err)
	}

	maximumNumber := strings.Repeat("1", maxCanonicalJSONNumberBytes)
	if got, err := Canonicalize([]byte(maximumNumber)); err != nil || string(got) != maximumNumber {
		t.Fatalf("maximum number = %q, %v", got, err)
	}
	if _, err := Canonicalize([]byte(maximumNumber + "1")); err == nil || !strings.Contains(err.Error(), "number") {
		t.Fatalf("over-length number error=%v", err)
	}

	// The enclosing array is itself one value, so these inputs exercise the
	// exact total-value boundary rather than only an approximate payload size.
	maximumValues := []byte("[" + strings.Repeat("0,", maxCanonicalJSONValues-2) + "0]")
	if _, err := Canonicalize(maximumValues); err != nil {
		t.Fatalf("maximum value count rejected: %v", err)
	}
	tooManyValues := []byte("[" + strings.Repeat("0,", maxCanonicalJSONValues-1) + "0]")
	if _, err := Canonicalize(tooManyValues); err == nil || !strings.Contains(err.Error(), "value count") {
		t.Fatalf("over-count input error=%v", err)
	}

	tooLarge := bytes.Repeat([]byte{' '}, maxCanonicalJSONBytes+1)
	if _, err := Canonicalize(tooLarge); err == nil || !strings.Contains(err.Error(), "input size") {
		t.Fatalf("oversized input error=%v", err)
	}
}

func FuzzCanonicalJSON(f *testing.F) {
	f.Add([]byte(`{"b":2,"a":1}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		first, err := Canonicalize(raw)
		if err != nil {
			return
		}
		second, err := Canonicalize(first)
		if err != nil || string(first) != string(second) {
			t.Fatalf("not idempotent: %q %q %v", first, second, err)
		}
	})
}

func BenchmarkCanonicalJSON(b *testing.B) {
	raw := []byte(`{"z":[3,2,1],"a":{"y":true,"x":"世界"},"n":1E+03}`)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := Canonicalize(raw); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCanonicalJSONResourceLimitRejection(b *testing.B) {
	inputs := map[string][]byte{
		"depth":  []byte(strings.Repeat("[", maxCanonicalJSONDepth+1) + "0" + strings.Repeat("]", maxCanonicalJSONDepth+1)),
		"number": []byte(strings.Repeat("1", maxCanonicalJSONNumberBytes+1)),
		"size":   bytes.Repeat([]byte{' '}, maxCanonicalJSONBytes+1),
		"values": []byte("[" + strings.Repeat("0,", maxCanonicalJSONValues-1) + "0]"),
	}
	for name, raw := range inputs {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for index := 0; index < b.N; index++ {
				if _, err := Canonicalize(raw); err == nil {
					b.Fatal("resource limit accepted")
				}
			}
		})
	}
}
