//go:build rapidyenc && cgo

package yenc

import (
	"bytes"
	"errors"
	"io"
	"strings"

	rapidyenc "github.com/mnightingale/rapidyenc"
)

// Sentinel errors returned by DecodeArticle/DecodeArticleWithInfo, identical
// to the purego build's errors of the same name (see decoder_purego.go) so
// callers can match on them regardless of which decoder was compiled in.
var (
	ErrMissingBegin = errors.New("yenc begin header missing")
	ErrMissingEnd   = errors.New("yenc end footer missing")
	ErrCRCMismatch  = errors.New("yenc crc mismatch")
)

// DecoderInfo identifies which decode implementation this binary was built
// with -- logged once at startup so it's easy to confirm the SIMD decoder is
// really active in a given deployment rather than a silently-reverted build.
func DecoderInfo() string {
	return "rapidyenc (" + rapidyenc.DecodeKernel() + ")"
}

// DecodeArticle decodes a yEnc-encoded NNTP article body via the
// rapidyenc SIMD decoder and verifies its CRC32 against the "=yend " footer,
// matching the purego build's function of the same name — see
// decoder_purego.go.
//
// Errors:
//   - ErrMissingBegin: no "=ybegin " header line found.
//   - ErrMissingEnd: no "=yend " footer line found after the header.
//   - ErrCRCMismatch: decoded payload fails CRC verification.
func DecodeArticle(body []byte) ([]byte, error) {
	return decodeArticleRapid(body)
}

// DecodeArticleWithInfo decodes body and parses its yEnc header info from a
// matching the purego build's function of the same name.
func DecodeArticleWithInfo(body []byte) ([]byte, PartInfo, error) {
	info, _ := ParsePartInfo(body)
	decoded, err := decodeArticleRapid(body)
	if err != nil {
		return nil, PartInfo{}, err
	}
	return decoded, info, nil
}

// decodeArticleRapid decodes body via the rapidyenc C library and verifies
// its CRC32 against the last "=yend " footer in body.
//
// rapidyenc.Decoder expects an NNTP multiline-body stream terminated by the
// standard ".\r\n" end marker, which has already been stripped by the
// transport layer by the time body reaches this package — the terminator is
// re-appended here purely to satisfy the decoder's framing, not to signal
// real dot-stuffed content. A MultiReader supplies it without copying body.
func decodeArticleRapid(body []byte) ([]byte, error) {
	// rapidyenc also reverses NNTP dot-stuffing, but body arrives already
	// unstuffed by the transport (readMultilineBody), so a data line that
	// genuinely starts with "." would lose that byte (CRC mismatch). Re-stuff
	// those lines first; most encoders escape a leading dot, so this is
	// normally a no-copy pass.
	body = restuffLeadingDots(body)
	decoder := rapidyenc.NewDecoder(
		io.MultiReader(bytes.NewReader(body), strings.NewReader(".\r\n")),
		rapidyenc.WithStatusLineAlreadyRead(),
	)
	response, err := decoder.Next()
	if err != nil {
		return nil, mapRapidYencError(err)
	}
	if response == nil {
		return nil, ErrMissingBegin
	}
	// rapidyenc already verified pcrc32 (or crc32) while decoding and
	// reported a mismatch through decoder.Next; recomputing CRC32 over the
	// whole part here was a second full pass for nothing.
	return response.Data, nil
}

// restuffLeadingDots returns body with every line that starts with "."
// prefixed by an extra "." (RFC 3977 dot-stuffing). It returns body itself,
// uncopied, when no line starts with ".".
func restuffLeadingDots(body []byte) []byte {
	count := 0
	if len(body) > 0 && body[0] == '.' {
		count++
	}
	count += bytes.Count(body, []byte("\n."))
	if count == 0 {
		return body
	}
	out := make([]byte, 0, len(body)+count)
	lineStart := true
	for _, c := range body {
		if lineStart && c == '.' {
			out = append(out, '.')
		}
		out = append(out, c)
		lineStart = c == '\n'
	}
	return out
}

// mapRapidYencError translates rapidyenc's own error types (and, as a
// fallback, its error message text for cases the library does not expose a
// typed error for) into this package's sentinel errors, so callers see the
// same error values regardless of which decoder build is active.
func mapRapidYencError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, rapidyenc.ErrDataMissing):
		return ErrMissingBegin
	case errors.Is(err, rapidyenc.ErrDataCorruption):
		if strings.Contains(err.Error(), "\"=yend\"") {
			return ErrMissingEnd
		}
		return ErrMissingEnd
	case errors.Is(err, rapidyenc.ErrCrcMismatch):
		return ErrCRCMismatch
	default:
		if strings.Contains(err.Error(), "\"=ybegin\"") {
			return ErrMissingBegin
		}
		if strings.Contains(err.Error(), "\"=yend\"") {
			return ErrMissingEnd
		}
		return err
	}
}
