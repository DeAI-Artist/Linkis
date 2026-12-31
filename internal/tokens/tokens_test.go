package tokens

import (
	"math/rand"
	"strings"
	"testing"
	"time"
)

// The counts are what OpenAI's tiktoken 0.12.0 gives for o200k_base. Forty
// thousand more texts, in many scripts and at random, were compared with it
// when this was written, without a difference.
func TestCountIsTiktokens(t *testing.T) {
	for text, want := range map[string]uint64{
		"":              0,
		"Hello, world!": 4,
		"What colour is a ripe banana? One word.":             10,
		"彩虹是怎么形成的？用三句话说。":                                     12,
		"أهلاً وسهلاً بكم في أبوظبي":                          12,
		"I'M sure it's 1234567 times  better\n\n\n  - really": 15,
		"for i := range 10 {\n\t\tfmt.Println(i)\n\t}\n":      14,
		"👩‍👩‍👧‍👦 🎉":                                           13,
		"<|endoftext|>":                                       7,
		strings.Repeat("a", 5000):                             625,
		strings.Repeat(" ", 300) + "x":                        4,
		"\u3000\u00a0\u2003 y":                                4,
		"x\u017f DON'T":                                       3,
	} {
		if got := Count(text); got != want {
			t.Errorf("%.40q has %d tokens, not %d", text, got, want)
		}
	}
}

// The chain holds a provider to this.
func TestATextHasNoMoreTokensThanBytes(t *testing.T) {
	random := rand.New(rand.NewSource(1))
	for range 2000 {
		text := make([]rune, random.Intn(40))
		for at := range text {
			text[at] = rune(random.Intn(0x2ffff))
		}
		if got := Count(string(text)); got > uint64(len(string(text))) {
			t.Fatalf("%q has %d tokens in %d bytes", string(text), got, len(string(text)))
		}
	}
}

// One long word must not hold a provider up.
func TestALongWordIsCountedQuickly(t *testing.T) {
	Count("a") // loads the table
	began := time.Now()
	Count(strings.Repeat("ab", 500_000))
	if took := time.Since(began); took > 10*time.Second {
		t.Fatalf("a megabyte without a space took %s", took)
	}
}

// A seat counts every answer that is challenged; a long one is some 16,000
// tokens.
func BenchmarkCount(b *testing.B) {
	text := strings.Repeat("Why is the sky blue? 天空为什么是蓝色的？ ", 1000)
	Count(text)
	b.SetBytes(int64(len(text)))
	b.ResetTimer()
	for range b.N {
		Count(text)
	}
}
