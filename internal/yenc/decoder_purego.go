//go:build !rapidyenc || !cgo

package yenc

import (
	"bytes"
	"errors"
)

// Sentinel errors returned by DecodeArticle/DecodeArticleWithInfo,
// identical between the purego and rapidyenc build variants so callers can
// match on them regardless of which decoder was compiled in.
var (
	// ErrMissingBegin indicates the article body has no "=ybegin " header line.
	ErrMissingBegin = errors.New("yenc begin header missing")
	// ErrMissingEnd indicates the article body has no "=yend " footer line,
	// or the footer appears before the begin header.
	ErrMissingEnd = errors.New("yenc end footer missing")
	// ErrCRCMismatch indicates the decoded payload's CRC32 does not match the
	// crc32/pcrc32 value declared in the "=yend " footer.
	ErrCRCMismatch = errors.New("yenc crc mismatch")
)

// DecoderInfo identifies which decode implementation this binary was built
// with -- logged once at startup so a Dockerfile regression that silently
// drops back to this pure-Go path (e.g. losing the rapidyenc build tag or
// CGO_ENABLED) is visible instead of just showing up as unexplained CPU load.
func DecoderInfo() string {
	return "purego (no CGO/rapidyenc build tag)"
}

// DecodeArticle decodes a yEnc-encoded NNTP article body and verifies its
// CRC32 against the "=yend " footer.
//
// Errors:
//   - ErrMissingBegin: no "=ybegin " header line found.
//   - ErrMissingEnd: no "=yend " footer line found after the header.
//   - ErrCRCMismatch: decoded payload fails CRC verification.
func DecodeArticle(body []byte) ([]byte, error) {
	return decodeArticle(body)
}

// DecodeArticleWithInfo decodes body and parses its yEnc header info.
// Callers that need both (e.g. the segment cache) use this instead of
// DecodeArticle plus ParsePartInfo.
func DecodeArticleWithInfo(body []byte) ([]byte, PartInfo, error) {
	info, _ := ParsePartInfo(body)
	decoded, err := decodeArticle(body)
	if err != nil {
		return nil, PartInfo{}, err
	}
	return decoded, info, nil
}

// decodeArticle decodes the yEnc data section of body, walking lines as
// zero-copy subslices (see nextLine). Data runs from the line after the
// LAST "=ybegin " seen before the first "=yend " line, up to that "=yend ".
//
// Decoding walks each byte with the yEnc escape rule (a literal '=' escapes
// the following byte, which is then unmasked by an extra -64 before the
// common -42 unmask), so a decoded data line's own content — including one
// that happens to start with ".." — is never reinterpreted as an NNTP
// dot-stuffing artifact; that unstuffing already happened at the transport
// layer before this function runs.
func decodeArticle(body []byte) ([]byte, error) {
	var out []byte
	started := false
	ended := false
	for pos := 0; pos <= len(body); {
		var line []byte
		line, pos = nextLine(body, pos)
		if bytes.HasPrefix(line, []byte("=ybegin ")) {
			// A later =ybegin restarts the data section.
			if out == nil {
				out = make([]byte, 0, len(body)) // decoded is never larger than encoded
			}
			out = out[:0]
			started = true
			continue
		}
		if bytes.HasPrefix(line, []byte("=yend ")) {
			ended = true
			break
		}
		// Skip yEnc control lines that may appear in the data section
		// (=ypart is placed immediately after =ybegin in multipart articles).
		if !started || bytes.HasPrefix(line, []byte("=y")) {
			continue
		}
		// NNTP dot-stuffing is already reversed at the wire level in
		// nntp.readMultilineBody before this function ever sees the body —
		// unstuffing again here would incorrectly strip a legitimate leading
		// byte from any decoded data line that happens to start with "..".
		for i := 0; i < len(line); i++ {
			b := line[i]
			if b == '=' {
				i++
				if i >= len(line) {
					break
				}
				b = line[i] - 64
			}
			out = append(out, b-42)
		}
	}
	if !started {
		return nil, ErrMissingBegin
	}
	if !ended {
		return nil, ErrMissingEnd
	}
	if err := verifyExpectedCRC(body, out); err != nil {
		return nil, err
	}
	return out, nil
}
