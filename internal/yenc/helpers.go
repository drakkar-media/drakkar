package yenc

import (
	"bytes"
	"hash/crc32"
)

// nextLine returns the line starting at body[pos] and the position just past
// its terminator. "\r\n", a lone "\r" and "\n" each end a line, since NNTP
// article bodies may use any of them depending on the posting server. It
// yields exactly the lines strings.Split would after normalizing CRLF and CR
// to LF -- including a final (possibly empty) line after the last terminator
// -- but as zero-copy subslices of body. Iterate with
//
//	for pos := 0; pos <= len(body); { line, pos = nextLine(body, pos) ... }
//
// This replaced a splitLines that copied the ~768KB body three times plus
// once per line, a top allocator in production profiles.
func nextLine(body []byte, pos int) ([]byte, int) {
	rest := body[pos:]
	i := bytes.IndexAny(rest, "\r\n")
	if i < 0 {
		return rest, len(body) + 1
	}
	next := pos + i + 1
	if rest[i] == '\r' && i+1 < len(rest) && rest[i+1] == '\n' {
		next++
	}
	return rest[:i:i], next
}

// lastYendLine returns the last line of body starting with "=yend ", found
// by scanning backwards so callers don't walk the whole data section.
func lastYendLine(body []byte) ([]byte, bool) {
	prefix := []byte("=yend ")
	end := len(body)
	for {
		idx := bytes.LastIndex(body[:end], prefix)
		if idx < 0 {
			return nil, false
		}
		if idx == 0 || body[idx-1] == '\n' || body[idx-1] == '\r' {
			line, _ := nextLine(body, idx)
			return line, true
		}
		end = idx + len(prefix) - 1 // keep searching strictly before idx's match
	}
}

// verifyExpectedCRC verifies decoded against the last =yend line's
// crc32/pcrc32 values in body. No =yend line, or no parseable CRC, passes.
func verifyExpectedCRC(body []byte, decoded []byte) error {
	line, ok := lastYendLine(body)
	if !ok {
		return nil
	}
	// pcrc32 covers this part. crc32 covers the WHOLE file, so it may only
	// be compared against the decoded data of a single-part post; comparing
	// it against one part of a multipart post is a guaranteed false
	// mismatch (and a wrongful blocklist).
	if expected, ok := parseHexUint32(line, "pcrc32"); ok {
		if crc32.ChecksumIEEE(decoded) != expected {
			return ErrCRCMismatch
		}
		return nil
	}
	if _, multipart := parseKeyValue(line, "part"); multipart {
		return nil
	}
	if expected, ok := parseHexUint32(line, "crc32"); ok && crc32.ChecksumIEEE(decoded) != expected {
		return ErrCRCMismatch
	}
	return nil
}
