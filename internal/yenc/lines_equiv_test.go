package yenc

import (
	"bytes"
	"hash/crc32"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
)

// refSplitLines is the previous allocation-heavy splitter, kept as the
// reference that nextLine must match exactly.
func refSplitLines(body []byte) [][]byte {
	normalized := strings.ReplaceAll(string(body), "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	raw := strings.Split(normalized, "\n")
	out := make([][]byte, 0, len(raw))
	for _, line := range raw {
		out = append(out, []byte(line))
	}
	return out
}

func iterLines(body []byte) [][]byte {
	var out [][]byte
	for pos := 0; pos <= len(body); {
		var line []byte
		line, pos = nextLine(body, pos)
		out = append(out, line)
	}
	return out
}

// refLastYend mirrors the old verifyExpectedCRCLines footer lookup.
func refLastYend(lines [][]byte) ([]byte, bool) {
	for i := len(lines) - 1; i >= 0; i-- {
		if bytes.HasPrefix(lines[i], []byte("=yend ")) {
			return lines[i], true
		}
	}
	return nil, false
}

// refParsePartInfo is the previous line-slice header parser.
func refParsePartInfo(lines [][]byte) (PartInfo, bool) {
	var info PartInfo
	var hasBegin, hasPart bool
	for _, line := range lines {
		if bytes.HasPrefix(line, []byte("=ybegin ")) {
			if v, ok := parseKeyValue(line, "size"); ok {
				info.TotalSize, _ = strconv.ParseInt(v, 10, 64)
			}
			hasBegin = true
			continue
		}
		if bytes.HasPrefix(line, []byte("=ypart ")) {
			if v, ok := parseKeyValue(line, "begin"); ok {
				info.Begin, _ = strconv.ParseInt(v, 10, 64)
			}
			if v, ok := parseKeyValue(line, "end"); ok {
				info.End, _ = strconv.ParseInt(v, 10, 64)
			}
			hasPart = true
			continue
		}
		if hasBegin && hasPart {
			break
		}
		if hasBegin && len(line) > 0 && !bytes.HasPrefix(line, []byte("=y")) {
			break
		}
	}
	return info, hasBegin
}

func randomBody(r *rand.Rand) []byte {
	pieces := []string{"\r\n", "\r", "\n", "\r\r\n", "=yend ", "=ybegin ", "=ypart ", "=y", "x", "ab", "=", "..", " size=5 crc32=deadbeef", " begin=3 end=9"}
	var b []byte
	for range r.IntN(40) {
		b = append(b, pieces[r.IntN(len(pieces))]...)
	}
	return b
}

func TestNextLineMatchesReferenceSplit(t *testing.T) {
	fixed := []string{"", "\n", "\r", "\r\n", "\r\r\n", "\n\r", "a", "a\r\nb", "a\rb\nc\r\n", "a\r\n\r\n"}
	r := rand.New(rand.NewPCG(1, 2))
	inputs := make([][]byte, 0, 20000)
	for _, s := range fixed {
		inputs = append(inputs, []byte(s))
	}
	for range 20000 {
		inputs = append(inputs, randomBody(r))
	}
	for _, in := range inputs {
		want := refSplitLines(in)
		got := iterLines(in)
		if len(got) != len(want) {
			t.Fatalf("%q: %d lines, want %d", in, len(got), len(want))
		}
		for i := range want {
			if !bytes.Equal(got[i], want[i]) {
				t.Fatalf("%q line %d: %q want %q", in, i, got[i], want[i])
			}
		}
		wl, wok := refLastYend(want)
		gl, gok := lastYendLine(in)
		if wok != gok || !bytes.Equal(wl, gl) {
			t.Fatalf("%q: lastYendLine = %q,%v want %q,%v", in, gl, gok, wl, wok)
		}
		wi, wiok := refParsePartInfo(want)
		gi, giok := ParsePartInfo(in)
		if wi != gi || wiok != giok {
			t.Fatalf("%q: info %+v,%v want %+v,%v", in, gi, giok, wi, wiok)
		}
	}
}

// Real-shaped article: decode must reproduce the payload byte-for-byte,
// including lines that begin with "." or "..", every escape, and CRC.
func TestDecodeArticleLargeRoundTrip(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	payload := make([]byte, 700*1024)
	for i := range payload {
		payload[i] = byte(r.IntN(256))
	}
	enc := encode(payload)
	var body strings.Builder
	body.WriteString("=ybegin part=1 total=1 line=128 size=716800 name=x.bin\r\n=ypart begin=1 end=716800\r\n")
	for i := 0; i < len(enc); {
		if enc[i] == '.' {
			// Escape a leading dot as real posters do: the rapidyenc build
			// treats its input as an NNTP stream and strips a line's first dot.
			body.WriteString("=n")
			i++
		}
		if i >= len(enc) {
			body.WriteString("\r\n")
			break
		}
		n := min(128, len(enc)-i)
		if enc[i+n-1] == '=' && i+n < len(enc) {
			n++ // never split an escape across lines
		}
		body.WriteString(enc[i : i+n])
		body.WriteString("\r\n")
		i += n
	}
	crc := crc32.ChecksumIEEE(payload)
	body.WriteString("=yend size=716800 part=1 pcrc32=")
	body.WriteString(strings.ToLower(hex8(crc)))
	body.WriteString("\r\n")

	got, info, err := DecodeArticleWithInfo([]byte(body.String()))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("decoded payload mismatch")
	}
	if info.Begin != 1 || info.End != 716800 || info.TotalSize != 716800 {
		t.Fatalf("info = %+v", info)
	}
}

func hex8(v uint32) string {
	const digits = "0123456789abcdef"
	b := make([]byte, 8)
	for i := 7; i >= 0; i-- {
		b[i] = digits[v&0xf]
		v >>= 4
	}
	return string(b)
}

func BenchmarkDecodeArticleWithInfo(b *testing.B) {
	payload := bytes.Repeat([]byte("0123456789abcdefghij"), 700*1024/20)
	enc := encode(payload)
	var body strings.Builder
	body.WriteString("=ybegin part=1 total=1 line=128 size=1 name=x.bin\r\n=ypart begin=1 end=2\r\n")
	for i := 0; i < len(enc); i += 128 {
		body.WriteString(enc[i:min(i+128, len(enc))])
		body.WriteString("\r\n")
	}
	body.WriteString("=yend size=1 part=1\r\n")
	raw := []byte(body.String())
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	for b.Loop() {
		if _, _, err := DecodeArticleWithInfo(raw); err != nil {
			b.Fatal(err)
		}
	}
}
