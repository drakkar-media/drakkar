package database

import (
	"context"
	"crypto/md5"
	"encoding/binary"
	"testing"
)

func par2FileDescPacket(name string, length uint64, hash16k [16]byte) []byte {
	body := make([]byte, 56)
	copy(body[32:48], hash16k[:])
	binary.LittleEndian.PutUint64(body[48:56], length)
	body = append(body, []byte(name)...)
	for len(body)%4 != 0 {
		body = append(body, 0)
	}
	pkt := make([]byte, 64)
	copy(pkt[0:8], "PAR2\x00PKT")
	binary.LittleEndian.PutUint64(pkt[8:16], uint64(64+len(body)))
	copy(pkt[48:64], "PAR 2.0\x00FileDesc")
	return append(pkt, body...)
}

func singleSegmentFile(name, id string, data []byte) ImportedNZBFile {
	return ImportedNZBFile{
		FileName: name, Subject: `"` + name + `" yEnc (1/1)`, FileSizeBytes: int64(len(data)),
		Segments: []ImportedNZBSegment{{Number: 1, MessageID: id, DecodedStartOffset: 0, DecodedEndOffset: int64(len(data))}},
	}
}

func TestDeobfuscateRecoversNamesFromPAR2(t *testing.T) {
	video := make([]byte, 40000)
	copy(video, []byte{0x1a, 0x45, 0xdf, 0xa3})
	for i := 4; i < len(video); i++ {
		video[i] = byte(i)
	}
	index := par2FileDescPacket("Real.Movie.2024.1080p.mkv", uint64(len(video)), md5.Sum(video[:par2HashBytes]))
	fetcher := multiFileFetcherStub{byMessageID: map[string][]byte{"v@x": video, "p@x": index}}
	imported := ImportedNZB{Files: []ImportedNZBFile{
		singleSegmentFile("a8f3c1e90b2d", "v@x", video),
		singleSegmentFile("77de01aa9c", "p@x", index),
	}}
	out := deobfuscateImportedFiles(context.Background(), imported, fetcher)
	if out.Files[0].FileName != "Real.Movie.2024.1080p.mkv" {
		t.Fatalf("video not renamed: %+v", out.Files[0])
	}
	if got := parseNZBSubjectFilename(out.Files[0].Subject); got != "Real.Movie.2024.1080p.mkv" {
		t.Fatalf("subject must carry the real name for later matching, parsed %q from %q", got, out.Files[0].Subject)
	}
	if !isPlayableMediaFileSize(out.Files[0]) {
		t.Log("(size below playable minimum in this fixture; naming is what is tested)")
	}
}

func TestDeobfuscateFallsBackToMagicForALoneVideo(t *testing.T) {
	video := make([]byte, 20000)
	copy(video, []byte{0x1a, 0x45, 0xdf, 0xa3})
	fetcher := multiFileFetcherStub{byMessageID: map[string][]byte{"v@x": video}}
	out := deobfuscateImportedFiles(context.Background(), ImportedNZB{Files: []ImportedNZBFile{singleSegmentFile("x9f8e7d6", "v@x", video)}}, fetcher)
	if out.Files[0].FileName != "x9f8e7d6.mkv" {
		t.Fatalf("got %q", out.Files[0].FileName)
	}
}

func TestDeobfuscateLeavesNormalReleasesAlone(t *testing.T) {
	fetcher := multiFileFetcherStub{byMessageID: map[string][]byte{}} // any fetch would fail
	in := ImportedNZB{Files: []ImportedNZBFile{singleSegmentFile("Movie.2024.mkv", "a@x", make([]byte, 10)), singleSegmentFile("Movie.2024.nfo", "b@x", make([]byte, 10))}}
	out := deobfuscateImportedFiles(context.Background(), in, fetcher)
	if out.Files[0].FileName != "Movie.2024.mkv" || out.Files[1].FileName != "Movie.2024.nfo" {
		t.Fatalf("normal names changed: %+v", out.Files)
	}
}

func isPlayableMediaFileSize(f ImportedNZBFile) bool {
	return isPlayableMedia(f.FileName, f.FileSizeBytes)
}
