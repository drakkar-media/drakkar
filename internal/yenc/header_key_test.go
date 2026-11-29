package yenc

import "testing"

func TestParseKeyValueRequiresTokenStart(t *testing.T) {
	line := []byte("=yend size=5 part=2 pcrc32=aaaaaaaa crc32=bbbbbbbb")
	if v, _ := parseKeyValue(line, "crc32"); v != "bbbbbbbb" {
		t.Fatalf("crc32 = %q, want the whole-file value, not pcrc32's", v)
	}
	if v, _ := parseKeyValue(line, "pcrc32"); v != "aaaaaaaa" {
		t.Fatalf("pcrc32 = %q", v)
	}
	if _, ok := parseKeyValue([]byte("=ybegin line=128 filesize=9"), "size"); ok {
		t.Fatal("size must not match inside filesize")
	}
}

func TestVerifyExpectedCRCIgnoresFileCRCForParts(t *testing.T) {
	data := []byte("hello")
	// Multipart footer listing only the whole-file crc32 (wrong for this part).
	body := []byte("=ybegin part=2 size=10\r\n=ypart begin=6 end=10\r\nxx\r\n=yend size=5 part=2 crc32=deadbeef\r\n")
	if err := verifyExpectedCRC(body, data); err != nil {
		t.Fatalf("a part must not be checked against the file crc32: %v", err)
	}
	single := []byte("=ybegin size=5\r\nxx\r\n=yend size=5 crc32=deadbeef\r\n")
	if err := verifyExpectedCRC(single, data); err == nil {
		t.Fatal("single-part post with a wrong crc32 must fail")
	}
}
