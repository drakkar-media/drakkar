package database

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

var packedMessageIDsMagic = []byte{'D', 'M', 'S', 'G', 'Z', '1', 0}

// packMessageIDs stores message IDs as a compact length-prefixed blob wrapped
// in zstd. The legacy text[] column remains a read fallback during migration.
func packMessageIDs(ids []string) []byte {
	if len(ids) == 0 {
		return nil
	}
	raw := make([]byte, 0, len(ids)*48)
	raw = binary.AppendUvarint(raw, uint64(len(ids)))
	for _, id := range ids {
		raw = binary.AppendUvarint(raw, uint64(len(id)))
		raw = append(raw, id...)
	}
	compressed := nzbZstdEncoder.EncodeAll(raw, make([]byte, 0, len(raw)/3))
	out := make([]byte, 0, len(packedMessageIDsMagic)+len(compressed))
	out = append(out, packedMessageIDsMagic...)
	out = append(out, compressed...)
	return out
}

func unpackMessageIDs(packed []byte, legacyRaw string) ([]string, error) {
	if len(packed) == 0 {
		return parsePostgresArray(legacyRaw), nil
	}
	if !bytes.HasPrefix(packed, packedMessageIDsMagic) {
		return nil, errors.New("message_ids_packed has invalid format")
	}
	body, err := nzbZstdDecoder.DecodeAll(packed[len(packedMessageIDsMagic):], nil)
	if err != nil {
		return nil, fmt.Errorf("decompress message ids: %w", err)
	}
	count, n := binary.Uvarint(body)
	if n <= 0 {
		return nil, errors.New("message_ids_packed missing count")
	}
	body = body[n:]
	out := make([]string, 0, int(count))
	for i := uint64(0); i < count; i++ {
		size, n := binary.Uvarint(body)
		if n <= 0 {
			return nil, errors.New("message_ids_packed truncated length")
		}
		body = body[n:]
		if size > uint64(len(body)) {
			return nil, errors.New("message_ids_packed truncated value")
		}
		out = append(out, string(body[:size]))
		body = body[size:]
	}
	if len(body) != 0 {
		return nil, errors.New("message_ids_packed has trailing data")
	}
	return out, nil
}

