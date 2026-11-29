package database

import (
	"bytes"
	"fmt"

	"github.com/klauspost/compress/zstd"
)

// zstdMagic is the first 4 bytes of every zstandard frame (0xFD2FB528 little-endian).
var zstdMagic = []byte{0x28, 0xB5, 0x2F, 0xFD}

// nzbZstdEncoder and nzbZstdDecoder are package-level singletons reused across
// every compress/decompress call rather than constructed per-call. NZB writes
// are infrequent, so the encoder serializes calls and uses lower-memory history
// storage instead of retaining one full encoder per CPU. EncodeAll and
// DecodeAll remain safe for concurrent callers.
var (
	nzbZstdEncoder, _ = zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.SpeedDefault),
		zstd.WithEncoderConcurrency(1),
		zstd.WithLowerEncoderMem(true),
	)
	nzbZstdDecoder, _ = zstd.NewReader(nil)
)

// compressNZBXML compresses raw NZB XML with zstd. NZB files are repetitive XML
// so typical compression ratio is ~70-80%.
func compressNZBXML(src []byte) []byte {
	if len(src) == 0 {
		return nil // stored as NULL (store-backed documents keep no XML)
	}
	return nzbZstdEncoder.EncodeAll(src, make([]byte, 0, len(src)/4))
}

// decompressNZBXML decompresses zstd-compressed NZB XML. If the data does not
// start with the zstd magic number it is returned as-is — this provides
// transparent backward compatibility with existing uncompressed rows in the DB.
func decompressNZBXML(src []byte) ([]byte, error) {
	if len(src) < 4 || !bytes.Equal(src[:4], zstdMagic) {
		return src, nil
	}
	out, err := nzbZstdDecoder.DecodeAll(src, make([]byte, 0, len(src)*4))
	if err != nil {
		return nil, fmt.Errorf("decompress nzb xml: %w", err)
	}
	return out, nil
}

// CompressNZBXML is the exported entry point to this package's zstd NZB XML
// compression, for one-off migration tools outside package database (e.g.
// cmd/compress-nzb) that need byte-for-byte the same compression this
// package uses at write time, rather than reimplementing their own encoder.
func CompressNZBXML(src []byte) []byte {
	return compressNZBXML(src)
}

// IsNZBXMLCompressed reports whether data already starts with the zstd frame
// magic number, i.e. whether it was already compressed by CompressNZBXML.
// Migration tools (e.g. cmd/compress-nzb) use this to skip rows that don't
// need re-compressing.
func IsNZBXMLCompressed(data []byte) bool {
	return len(data) >= 4 && bytes.Equal(data[:4], zstdMagic)
}
