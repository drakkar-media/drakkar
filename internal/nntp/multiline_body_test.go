package nntp

import (
	"bufio"
	"bytes"
	"io"
	"strings"
	"testing"
)

// buildWireBody returns a dot-stuffed multiline body of about size bytes made
// of lineLen-byte lines (CRLF-terminated), plus the expected unstuffed body.
func buildWireBody(size, lineLen int) (wire, want []byte) {
	var w, e bytes.Buffer
	for i := 0; e.Len() < size; i++ {
		line := bytes.Repeat([]byte{byte('a' + i%26)}, lineLen)
		if i%7 == 0 {
			line[0] = '.' // exercise dot-stuffing
		}
		if line[0] == '.' {
			w.WriteByte('.')
		}
		w.Write(line)
		w.WriteString("\r\n")
		e.Write(line)
		e.WriteString("\r\n")
	}
	w.WriteString(".\r\n")
	return w.Bytes(), e.Bytes()
}

func TestReadMultilineBodyCases(t *testing.T) {
	long := strings.Repeat("x", 10000) // > bufio default 4096
	cases := []struct {
		name, in, want string
	}{
		{"crlf", "a\r\nb\r\n.\r\n", "a\r\nb\r\n"},
		{"lf only", "a\nb\n.\n", "a\nb\n"},
		{"dot stuffed", "..a\r\n...\r\n..\r\n.\r\n", ".a\r\n..\r\n.\r\n"},
		{"single dot content not terminator", ".x\r\n.\r\n", ".x\r\n"},
		{"empty body", ".\r\n", ""},
		{"stops at terminator", "a\r\n.\r\ntrailing\r\n", "a\r\n"},
		{"long line", long + "\r\n.\r\n", long + "\r\n"},
		{"long dot-stuffed line", ".." + long + "\r\n.\r\n", "." + long + "\r\n"},
		{"long line containing dots", long + ".." + long + "\r\n.\r\n", long + ".." + long + "\r\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := bufio.NewReaderSize(strings.NewReader(tc.in), 16)
			got, err := readMultilineBody(r)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			// Default-size reader too.
			got, err = readMultilineBody(bufio.NewReader(strings.NewReader(tc.in)))
			if err != nil || string(got) != tc.want {
				t.Fatalf("default reader: got %q, %v", got, err)
			}
		})
	}
}

// A long line whose buffer-full boundary lands right after a "." must not be
// mistaken for a terminator or dot-stuffing on the continuation fragment.
func TestReadMultilineBodyFragmentBoundaryDots(t *testing.T) {
	in := strings.Repeat("y", 16) + "..\r\n" + strings.Repeat("z", 16) + ".\r\n.\r\n"
	want := strings.Repeat("y", 16) + "..\r\n" + strings.Repeat("z", 16) + ".\r\n"
	got, err := readMultilineBody(bufio.NewReaderSize(strings.NewReader(in), 16))
	if err != nil || string(got) != want {
		t.Fatalf("got %q, %v; want %q", got, err, want)
	}
}

func TestReadMultilineBodyEOF(t *testing.T) {
	for _, in := range []string{"a\r\nb", "a\r\n", strings.Repeat("q", 5000)} {
		if _, err := readMultilineBody(bufio.NewReader(strings.NewReader(in))); err != io.EOF {
			t.Fatalf("%q: err = %v, want io.EOF", in[:min(len(in), 10)], err)
		}
	}
}

func TestReadMultilineBodyLarge(t *testing.T) {
	wire, want := buildWireBody(768*1024, 128)
	got, err := readMultilineBody(bufio.NewReader(bytes.NewReader(wire)))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("large body mismatch")
	}
}

func BenchmarkReadMultilineBody(b *testing.B) {
	wire, _ := buildWireBody(768*1024, 128)
	src := bytes.NewReader(wire)
	r := bufio.NewReader(src)
	b.SetBytes(int64(len(wire)))
	b.ReportAllocs()
	for b.Loop() {
		src.Reset(wire)
		r.Reset(src)
		if _, err := readMultilineBody(r); err != nil {
			b.Fatal(err)
		}
	}
}
