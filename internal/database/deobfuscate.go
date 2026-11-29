package database

import (
	"bytes"
	"context"
	"crypto/md5"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/drakkar-media/drakkar/internal/mediafile"
	"github.com/drakkar-media/drakkar/internal/par2"
	"github.com/drakkar-media/drakkar/internal/stream"
)

// Obfuscated releases post every file under a random name ("a8f3c1e9...",
// no extension), so nothing was recognised as a video or an archive volume
// and the release ended as "no publishable files". deobfuscateImportedFiles
// recovers the real names before archive detection:
//
//  1. Only files whose extension is not a known one are probed, so ordinary
//     releases cost nothing.
//  2. PAR2 index files (by name, or recognised by content) list every
//     file's real name together with the MD5 of its first 16 KB; a probed
//     file whose first 16 KB hash matches gets that name and exact size.
//  3. Without a PAR2 match, magic bytes give a lone video or a lone archive
//     its extension (a multi-volume set cannot be ordered without PAR2).
//
// A renamed file's subject is rewritten around the real name, because
// later steps (stored-RAR volume matching, per-file checks) derive the file
// name from the subject. Re-importing the same NZB (retry, repair) runs the
// same deterministic steps again.
const (
	deobfuscateMaxProbes = 400
	par2HashBytes        = 16 * 1024
	par2IndexReadBytes   = 512 * 1024
	par2IndexMaxReads    = 3
)

var knownReleaseExts = map[string]bool{
	".rar": true, ".7z": true, ".zip": true, ".par2": true, ".nfo": true, ".sfv": true,
	".srt": true, ".sub": true, ".idx": true, ".ass": true, ".ssa": true, ".vtt": true,
	".jpg": true, ".jpeg": true, ".png": true, ".txt": true, ".nzb": true, ".md5": true,
	".url": true, ".exe": true, ".iso": true, ".img": true,
}

// looksObfuscated reports whether name lacks any extension Drakkar knows.
func looksObfuscated(name string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(name)))
	if base == "" {
		return false
	}
	if mediafile.IsVideo(base) {
		return false
	}
	ext := filepath.Ext(base)
	if knownReleaseExts[ext] {
		return false
	}
	if _, ok := oldStyleRARVolumeIndex(ext); ok {
		return false
	}
	if strings.Contains(base, ".7z.") {
		return false
	}
	return true
}

var (
	par2Magic = []byte("PAR2\x00PKT")
	rarMagic4 = []byte("Rar!\x1a\x07\x00")
	rarMagic5 = []byte("Rar!\x1a\x07\x01\x00")
	sevenZip  = []byte{'7', 'z', 0xbc, 0xaf, 0x27, 0x1c}
)

func deobfuscateImportedFiles(ctx context.Context, imported ImportedNZB, fetcher stream.SegmentFetcher) ImportedNZB {
	if fetcher == nil || len(imported.Files) == 0 {
		return imported
	}
	var probe []int
	for i, f := range imported.Files {
		if looksObfuscated(f.FileName) && len(f.Segments) > 0 {
			probe = append(probe, i)
		}
	}
	if len(probe) == 0 {
		return imported
	}
	if len(probe) > deobfuscateMaxProbes {
		probe = probe[:deobfuscateMaxProbes]
	}

	probeCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	heads := make([][]byte, len(probe))
	parallelEach(probeCtx, len(probe), archiveInspectParallelism, func(k int) {
		f := imported.Files[probe[k]]
		limit := int64(par2HashBytes)
		if f.FileSizeBytes > 0 && f.FileSizeBytes < limit {
			limit = f.FileSizeBytes
		}
		if data, err := readImportedFilePrefix(probeCtx, f, limit, fetcher); err == nil {
			heads[k] = data
		}
	})

	// PAR2 index candidates: named index files, plus probed files that turn
	// out to be PAR2 (smallest first -- the index is the small one).
	var indexFiles []ImportedNZBFile
	for _, f := range imported.Files {
		if isPar2IndexFile(f.FileName) {
			indexFiles = append(indexFiles, f)
		}
	}
	var par2Probes []int
	for k, h := range heads {
		if bytes.HasPrefix(h, par2Magic) {
			par2Probes = append(par2Probes, k)
		}
	}
	sort.Slice(par2Probes, func(a, b int) bool {
		return imported.Files[probe[par2Probes[a]]].FileSizeBytes < imported.Files[probe[par2Probes[b]]].FileSizeBytes
	})
	for _, k := range par2Probes {
		if len(indexFiles) >= par2IndexMaxReads {
			break
		}
		indexFiles = append(indexFiles, imported.Files[probe[k]])
	}
	descs := make([][]par2.FileDesc, len(indexFiles))
	parallelEach(probeCtx, len(indexFiles), archiveInspectParallelism, func(i int) {
		if data, err := readImportedFilePrefix(probeCtx, indexFiles[i], par2IndexReadBytes, fetcher); err == nil {
			descs[i] = par2.ParseFileDescs(data)
		}
	})
	byHash := map[[16]byte]par2.FileDesc{}
	for _, list := range descs {
		for _, d := range list {
			if d.FileName != "" {
				byHash[d.Hash16k] = d
			}
		}
	}

	taken := map[string]bool{}
	for _, f := range imported.Files {
		taken[strings.ToLower(f.FileName)] = true
	}
	files := append([]ImportedNZBFile(nil), imported.Files...)
	renamed := 0
	rename := func(i int, name string, size int64) {
		name = filepath.Base(strings.TrimSpace(name))
		if name == "" || taken[strings.ToLower(name)] {
			return
		}
		taken[strings.ToLower(name)] = true
		f := files[i]
		// Exactly one quoted name, so every subject parser (some take the
		// first-to-last quote span) reads the real file name.
		f.Subject = `"` + name + `" yEnc [obfuscated: ` + strings.ReplaceAll(strings.TrimSpace(f.Subject), `"`, "") + `]`
		f.FileName = name
		if size > 0 {
			f.FileSizeBytes = size
		}
		files[i] = f
		renamed++
	}

	var unmatchedVideo, unmatchedRAR, unmatched7z []int
	for k, h := range heads {
		if len(h) == 0 || bytes.HasPrefix(h, par2Magic) {
			continue
		}
		i := probe[k]
		if d, ok := byHash[md5.Sum(h)]; ok {
			rename(i, d.FileName, int64(d.FileLength))
			continue
		}
		switch {
		case bytes.HasPrefix(h, rarMagic4) || bytes.HasPrefix(h, rarMagic5):
			unmatchedRAR = append(unmatchedRAR, i)
		case bytes.HasPrefix(h, sevenZip):
			unmatched7z = append(unmatched7z, i)
		case videoExtFromMagic(h) != "":
			unmatchedVideo = append(unmatchedVideo, i)
		}
	}
	// Without PAR2 only unambiguous cases can be named.
	if len(unmatchedRAR) == 1 {
		rename(unmatchedRAR[0], files[unmatchedRAR[0]].FileName+".rar", 0)
	}
	if len(unmatched7z) == 1 {
		rename(unmatched7z[0], files[unmatched7z[0]].FileName+".7z", 0)
	}
	for _, i := range unmatchedVideo {
		k := indexOf(probe, i)
		rename(i, files[i].FileName+videoExtFromMagic(heads[k]), 0)
	}

	if renamed == 0 {
		if len(unmatchedRAR) > 1 {
			slog.Info("deobfuscate: multi-volume archive without a matching PAR2 index; cannot order volumes", "volumes", len(unmatchedRAR))
		}
		return imported
	}
	slog.Info("deobfuscate: recovered real file names", "renamed", renamed, "probed", len(probe))
	imported.Files = files
	imported.Archives = DetectImportedArchives(files)
	return imported
}

func indexOf(xs []int, v int) int {
	for i, x := range xs {
		if x == v {
			return i
		}
	}
	return -1
}

// videoExtFromMagic names the container of a file from its first bytes.
func videoExtFromMagic(h []byte) string {
	switch {
	case len(h) >= 4 && h[0] == 0x1a && h[1] == 0x45 && h[2] == 0xdf && h[3] == 0xa3:
		return ".mkv"
	case len(h) >= 12 && string(h[4:8]) == "ftyp":
		return ".mp4"
	case len(h) >= 12 && string(h[0:4]) == "RIFF" && string(h[8:12]) == "AVI ":
		return ".avi"
	case len(h) >= 189 && h[0] == 0x47 && h[188] == 0x47:
		return ".ts"
	default:
		return ""
	}
}
