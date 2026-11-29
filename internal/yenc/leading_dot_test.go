package yenc

import (
	"fmt"
	"hash/crc32"
	"testing"
)

// A yEnc data line may legitimately start with an unescaped "." (byte 0x04
// encodes to '.'). The transport has already reversed NNTP dot-stuffing, so
// both decoder builds must keep that byte.
func TestDecodeArticleKeepsUnescapedLeadingDot(t *testing.T) {
	line1 := []byte("abc")
	line2 := []byte{0x04, 'x', 'y'} // encodes to ".", "\xa2", "\xa3"
	line3 := []byte{0x04, 0x04}     // encodes to ".."
	payload := append(append(append([]byte{}, line1...), line2...), line3...)
	body := []byte(fmt.Sprintf("=ybegin part=1 total=1 line=128 size=%d name=t.bin\r\n=ypart begin=1 end=%d\r\n%s\r\n%s\r\n%s\r\n=yend size=%d part=1 pcrc32=%08x\r\n",
		len(payload), len(payload), encode(line1), encode(line2), encode(line3), len(payload), crc32.ChecksumIEEE(payload)))
	got, err := DecodeArticle(body)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("got %x, want %x", got, payload)
	}
}
