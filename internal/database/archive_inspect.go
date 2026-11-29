package database

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/drakkar-media/drakkar/internal/mediafile"
	"log/slog"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/drakkar-media/drakkar/internal/nntp"
	"github.com/drakkar-media/drakkar/internal/observability"
	"github.com/drakkar-media/drakkar/internal/par2"
	"github.com/drakkar-media/drakkar/internal/rarcrypto"
	"github.com/drakkar-media/drakkar/internal/stream"
)

// inspectHeaderLimit is the initial (and typically sufficient) number of
// bytes fetched from a RAR volume's start to parse its headers.
// inspectHeaderLimitMax is the largest prefix inspectRARWithRetries will ever
// fetch before giving up, for archives with unusually large or numerous
// headers.
const (
	inspectHeaderLimit    = 256 * 1024
	inspectHeaderLimitMax = 64 * 1024 * 1024
)

// Sentinel errors surfaced as an ImportedArchive's RejectReason. They
// distinguish why an archive couldn't be made playable so the UI/logs can
// explain it, and so shouldRetryRARInspect can tell a truncated header read
// (worth retrying with a larger prefix) from a genuine format problem.
var (
	errArchiveHeadersInvalid         = errors.New("archive_headers_invalid")
	errArchiveCompressionUnsupported = errors.New("archive_compression_unsupported")
	errArchiveSolidUnsupported       = errors.New("archive_solid_unsupported")
	errArchiveEncrypted              = errors.New("archive_encrypted")
	errArchiveVideoNotFound          = errors.New("archive_video_not_found")
	errNNTPArticleUnavailable        = errors.New("nntp_article_unavailable")
)

// fetchRangeBackground fetches a segment range at PriorityBackground when the
// fetcher supports priority tagging, falling back to the plain (default
// PriorityInteractive) FetchRange otherwise. Import-time archive inspection
// (par2/RAR header reads) must not compete with live playback for the
// scheduler's foreground lane -- confirmed live (2026-07-20): with 8
// concurrent import workers, mis-tagged interactive-priority header reads
// were starving real player segment fetches for the same 15-slot lane.
func fetchRangeBackground(ctx context.Context, fetcher stream.SegmentFetcher, segment stream.SegmentRange) ([]byte, error) {
	if pf, ok := fetcher.(stream.PrioritySegmentFetcher); ok {
		return pf.FetchRangePriority(ctx, segment, stream.PriorityBackground)
	}
	return fetcher.FetchRange(ctx, segment)
}

// inspectImportedArchives resolves each archive's playability by inspecting
// its RAR/7z headers over NNTP, up to maxParallelInspections concurrently
// with a per-archive 45s timeout. If fetcher is nil (no NNTP access
// configured yet), every archive is left in "pending" status rather than
// rejected, so it can be inspected later once a fetcher is available. Par2
// index files are fetched and parsed once up front (enrichFileByNameFromPar2)
// so all archive inspections benefit from the authoritative sizes/aliases
// without redoing that work per archive.
func inspectImportedArchives(ctx context.Context, archives []ImportedArchive, files []ImportedNZBFile, fetcher stream.SegmentFetcher, archivePassword string) []ImportedArchive {
	if len(archives) == 0 {
		return nil
	}
	if fetcher == nil {
		for i := range archives {
			if archives[i].Status == "" {
				archives[i].Status = "pending"
			}
		}
		return archives
	}
	fileByName := make(map[string]ImportedNZBFile, len(files))
	for _, file := range files {
		fileByName[file.FileName] = file
	}
	// Fetch all par2 index files in parallel, then update fileByName.
	enrichFileByNameFromPar2(ctx, files, fileByName, fetcher)
	// Inspect archives in parallel (fileByName is read-only from here).
	out := make([]ImportedArchive, len(archives))
	const maxParallelInspections = 4
	sem := make(chan struct{}, maxParallelInspections)
	var wg sync.WaitGroup
	for i, item := range archives {
		i, item := i, item
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer observability.Recover("archive-inspect")
			sem <- struct{}{}
			defer func() { <-sem }()
			inspected := item
			inspectCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
			err := inspectArchive(inspectCtx, &inspected, fileByName, fetcher, archivePassword)
			cancel()
			if err != nil {
				inspected.Status = "rejected"
				inspected.RejectReason = err.Error()
			}
			out[i] = inspected
		}()
	}
	wg.Wait()
	return out
}

// inspectArchive validates that archive's volumes form a contiguous,
// zero-based sequence before dispatching to the kind-specific inspector
// (inspectRARArchive or inspect7zArchive). A gap in the volume sequence means
// the NZB is missing a part, so inspection fails fast with
// errArchiveHeadersInvalid rather than attempting a doomed header parse.
func inspectArchive(ctx context.Context, archive *ImportedArchive, fileByName map[string]ImportedNZBFile, fetcher stream.SegmentFetcher, archivePassword string) error {
	if archive == nil {
		return nil
	}
	if !hasContiguousVolumes(archive.Volumes) {
		return errArchiveHeadersInvalid
	}
	if len(archive.Volumes) == 0 {
		return errArchiveHeadersInvalid
	}
	switch archive.Kind {
	case "rar":
		return inspectRARArchive(ctx, archive, fileByName, fetcher, archivePassword)
	case "7z":
		return inspect7zArchive(ctx, archive, fileByName, fetcher)
	default:
		return errArchiveHeadersInvalid
	}
}

// reconcileStoreMethodSize corrects an entry's declared unpacked size
// (SizeBytes, parsed straight from the uploader's own RAR header) when it
// exceeds totalVolumeBytes -- the total bytes actually posted across every
// volume of the archive, which already includes each volume's own RAR
// header/footer overhead, so real embedded-file content is always strictly
// less than it. For store method (m0, no compression), packed and unpacked
// are mathematically identical, so PackedSizeBytes is set to match
// afterward -- this is what assignArchiveRanges walks to build byte ranges,
// and SizeBytes is virtual_files.size_bytes, the promised content length
// used everywhere downstream.
//
// Confirmed live and verified byte-for-byte against a raw RAR5 header: one
// real-world upload had a genuinely corrupt UnpackSize field in its own
// header, encoding a value ~2.84x larger than the true total -- not a
// drakkar parsing bug, an upstream packer defect. totalVolumeBytes is a hard
// mathematical ceiling for a well-formed store-method archive, so comparing
// against it catches that class of corruption without an arbitrary
// magic-number threshold.
func reconcileStoreMethodSize(e *ImportedArchiveEntry, totalVolumeBytes int64) {
	if e.CompressionMethod != "m0" || e.SizeBytes == e.PackedSizeBytes {
		return
	}
	if totalVolumeBytes > 0 && e.SizeBytes > totalVolumeBytes {
		e.SizeBytes = totalVolumeBytes
	}
	e.PackedSizeBytes = e.SizeBytes
}

// inspectRARArchive determines the playable entries of a multi-volume RAR
// archive by combining two independent strategies, since neither is reliable
// alone:
//
//  1. The "legacy" flow: parse only the first volume's headers, which for
//     well-formed archives already describes every entry's total size, and
//     derive byte ranges across all volumes from per-volume sizes and
//     detected continuation offsets (assignArchiveRanges). Kept as the
//     fallback result (legacyEntries) for older scene archives where
//     continuation volumes don't expose their own standalone file headers.
//  2. The "per-volume" flow: parse every volume's own headers independently
//     (inspectRARWithRetries per volume) and reassemble each entry's ranges
//     from the per-volume fragments (aggregateRARVolumeEntries). This is
//     preferred when available because it derives each volume's real
//     contribution to an entry directly from that volume's own header,
//     rather than propagating a single first-volume size estimate forward.
//
// The per-volume result is used whenever more per-volume entries were found
// than the first-volume parse alone produced; otherwise the legacy result is
// used. A failure to parse an individual continuation volume's headers
// (errArchiveHeadersInvalid/errArchiveVideoNotFound) is tolerated and that
// volume is simply skipped from the per-volume flow, since the legacy flow
// can still cover it.
func inspectRARArchive(ctx context.Context, archive *ImportedArchive, fileByName map[string]ImportedNZBFile, fetcher stream.SegmentFetcher, archivePassword string) error {
	first, ok := fileByName[archive.Volumes[0].Path]
	if !ok {
		return errArchiveHeadersInvalid
	}
	for _, volume := range archive.Volumes {
		if _, ok := fileByName[volume.Path]; !ok {
			return errArchiveHeadersInvalid
		}
	}
	// Each volume's size needs a live fetch of its last article; doing them
	// one after another made a 100-volume set take ~100 round trips in a row
	// and run into the per-archive inspection timeout.
	sizes := make([]int64, len(archive.Volumes))
	parallelEach(ctx, len(archive.Volumes), archiveInspectParallelism, func(i int) {
		sizes[i] = importedFileEffectiveSize(ctx, fileByName[archive.Volumes[i].Path], fetcher)
	})
	volumeSizes := make(map[int]int64, len(archive.Volumes))
	for i, volume := range archive.Volumes {
		volumeSizes[volume.VolumeIndex] = sizes[i]
	}

	entries, err := inspectRARWithRetries(ctx, first, fetcher, archivePassword)
	if err != nil {
		return err
	}

	// Snapshot each first-volume entry's own header-declared PackedSizeBytes
	// before reconcileStoreMethodSize below can overwrite it. That call
	// rewrites PackedSizeBytes to the entry's total size across every
	// volume -- correct for assignArchiveRanges' legacy "total size, walk
	// forward" algorithm below, but wrong for aggregateRARVolumeEntries,
	// which needs each volume's own real, local contribution (the same
	// thing every OTHER volume's entry already supplies, unreconciled).
	// Confirmed against a real production RAR5 archive: volume 0's header
	// declares a per-volume data size that already correctly excludes a
	// trailing "QO" (Quick Open) service block RAR5 writes after a
	// volume's real data -- reconcileStoreMethodSize's overwrite replaced
	// that correct, smaller value with the file's cross-volume total, and
	// aggregateRARVolumeEntries' own safety clamp (available = volumeSize
	// - archiveOffset) then let the wrongly-inflated value straight
	// through as if the QO block's bytes were video content, splicing
	// RAR header/filename metadata into playback at that volume boundary.
	var volumeEntries []ImportedArchiveEntry
	for i := range entries {
		entry := entries[i]
		entry.VolumeIndex = 0
		volumeEntries = append(volumeEntries, entry)
	}

	// Keep the classic first-volume flow as a fallback for older scene archives
	// where continuation parts may not expose standalone file headers.
	volumeDataOffsets := fetchContinuationOffsets(ctx, archive.Volumes[1:], fileByName, fetcher)
	if len(archive.Volumes) > 1 {
		var totalVolumeBytes int64
		for _, sz := range volumeSizes {
			totalVolumeBytes += sz
		}
		for i := range entries {
			reconcileStoreMethodSize(&entries[i], totalVolumeBytes)
		}
	}
	legacyEntries := make([]ImportedArchiveEntry, len(entries))
	copy(legacyEntries, entries)
	assignArchiveRanges(legacyEntries, volumeSizes, volumeDataOffsets)

	// Continuation volume headers are read in parallel; results are then
	// combined in volume order exactly as the sequential loop did.
	type partResult struct {
		entries []ImportedArchiveEntry
		err     error
	}
	parts := make([]partResult, len(archive.Volumes))
	parallelEach(ctx, len(archive.Volumes), archiveInspectParallelism, func(i int) {
		if archive.Volumes[i].VolumeIndex == 0 {
			return
		}
		parts[i].entries, parts[i].err = inspectRARWithRetries(ctx, fileByName[archive.Volumes[i].Path], fetcher, archivePassword)
	})
	for vi, volume := range archive.Volumes {
		if volume.VolumeIndex == 0 {
			continue
		}
		partEntries, partErr := parts[vi].entries, parts[vi].err
		if partErr != nil {
			if errors.Is(partErr, errArchiveHeadersInvalid) || errors.Is(partErr, errArchiveVideoNotFound) {
				continue
			}
			return partErr
		}
		for i := range partEntries {
			partEntries[i].VolumeIndex = volume.VolumeIndex
		}
		volumeEntries = append(volumeEntries, partEntries...)
	}

	finalEntries := legacyEntries
	if len(volumeEntries) > len(entries) {
		aggregatedEntries, aggErr := aggregateRARVolumeEntries(volumeEntries, volumeSizes)
		if aggErr == nil {
			finalEntries = aggregatedEntries
		}
	}
	if err := validatePlayableArchiveEntries(finalEntries); err != nil {
		return err
	}
	archive.Entries = finalEntries
	archive.Status = "supported"
	archive.RejectReason = ""
	return nil
}

// inspectRARWithRetries parses file's RAR headers from a prefix of its
// decoded bytes, growing the prefix through successively larger limits
// (inspectHeaderLimit up to inspectHeaderLimitMax) until parsing succeeds or
// the whole file has been fetched. Starting small keeps the common case
// (small headers) cheap; retrying larger only kicks in for
// errArchiveHeadersInvalid/errArchiveVideoNotFound, which can mean the
// initial prefix simply didn't reach every file header yet.
func inspectRARWithRetries(ctx context.Context, file ImportedNZBFile, fetcher stream.SegmentFetcher, archivePassword string) ([]ImportedArchiveEntry, error) {
	available := importedFileEffectiveSize(ctx, file, fetcher)
	if available <= 0 {
		return nil, errArchiveHeadersInvalid
	}
	limits := []int64{
		inspectHeaderLimit,
		1024 * 1024,
		4 * 1024 * 1024,
		16 * 1024 * 1024,
		32 * 1024 * 1024,
		inspectHeaderLimitMax,
	}
	lastLimit := int64(0)
	for _, limit := range limits {
		if limit > available {
			limit = available
		}
		if limit <= 0 || limit == lastLimit {
			continue
		}
		lastLimit = limit
		prefix, err := readImportedFilePrefix(ctx, file, limit, fetcher)
		if err != nil {
			return nil, normalizeArchiveFetchError(err)
		}
		entries, err := inspectRARPrefix(prefix, archivePassword)
		slog.Debug("archive inspect: header prefix attempt", "file", file.FileName, "limit", limit, "err", err)
		if err == nil || !shouldRetryRARInspect(err) || limit == available {
			return entries, err
		}
	}
	return nil, errArchiveHeadersInvalid
}

func shouldRetryRARInspect(err error) bool {
	return errors.Is(err, errArchiveHeadersInvalid) || errors.Is(err, errArchiveVideoNotFound)
}

// normalizeArchiveFetchError reclassifies a segment-fetch error as
// errNNTPArticleUnavailable when its message indicates a missing NNTP
// article, so callers can distinguish "the release itself is gone" from a
// genuine archive-format problem.
func normalizeArchiveFetchError(err error) error {
	if err == nil {
		return nil
	}
	if nntp.IsArticleMissing(err) {
		return fmt.Errorf("%w: %w", errNNTPArticleUnavailable, err)
	}
	return err
}

func inspectRARPrefix(prefix []byte, archivePassword string) ([]ImportedArchiveEntry, error) {
	if len(prefix) >= 8 && string(prefix[:8]) == "Rar!\x1a\x07\x01\x00" {
		return inspectRAR5(prefix, archivePassword)
	}
	return inspectRAR4(prefix)
}

// fetchContinuationOffsets fetches 512-byte prefixes from continuation volumes
// (vol 1, 2, …) in parallel and returns the byte offset where data starts in
// each volume. Volumes whose fetch fails are omitted (offset falls back to 0).
func fetchContinuationOffsets(ctx context.Context, volumes []ImportedArchiveVolume, fileByName map[string]ImportedNZBFile, fetcher stream.SegmentFetcher) map[int]int64 {
	if len(volumes) == 0 {
		return nil
	}
	type result struct {
		index     int
		dataStart int64
	}
	results := make(chan result, len(volumes))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for _, vol := range volumes {
		vol := vol
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer observability.Recover("archive-volume-inspect")
			defer func() { <-sem }()
			f, ok := fileByName[vol.Path]
			if !ok {
				results <- result{vol.VolumeIndex, 0}
				return
			}
			p, err := readImportedFilePrefix(ctx, f, 512, fetcher)
			if err != nil {
				results <- result{vol.VolumeIndex, 0}
				return
			}
			var start int64
			if len(p) >= 8 && string(p[:8]) == "Rar!\x1a\x07\x01\x00" {
				start, _ = rar5FindDataStart(p)
			} else {
				start, _ = rar4FindDataStart(p)
			}
			results <- result{vol.VolumeIndex, start}
		}()
	}
	go func() {
		wg.Wait()
		close(results)
	}()
	offsets := make(map[int]int64, len(volumes))
	for r := range results {
		if r.dataStart > 0 {
			offsets[r.index] = r.dataStart
		}
	}
	return offsets
}

// rar5FindDataStart parses a RAR5 volume prefix and returns the byte offset
// where the first file block's data area begins.
func rar5FindDataStart(raw []byte) (int64, error) {
	if len(raw) < 8 || string(raw[:8]) != "Rar!\x1a\x07\x01\x00" {
		return 0, errArchiveHeadersInvalid
	}
	pos := 8
	for pos+5 <= len(raw) {
		pos += 4 // skip CRC32
		headerSize, hsLen := rar5ReadVint(raw, pos)
		if hsLen == 0 || headerSize <= 0 {
			break
		}
		pos += hsLen
		bodyEnd := pos + int(headerSize)
		if bodyEnd > len(raw) {
			break
		}
		headType, n := rar5ReadVint(raw, pos)
		if n == 0 {
			break
		}
		pos += n
		headFlags, n := rar5ReadVint(raw, pos)
		if n == 0 {
			break
		}
		pos += n
		if headFlags&0x0001 != 0 {
			if _, n2 := rar5ReadVint(raw, pos); n2 == 0 {
				break
			} else {
				pos += n2
			}
		}
		var dataAreaSize int64
		if headFlags&0x0002 != 0 {
			v, n2 := rar5ReadVint(raw, pos)
			if n2 == 0 {
				break
			}
			dataAreaSize = v
			pos += n2
		}
		if headType == 2 {
			return int64(bodyEnd), nil
		}
		if headType == 5 {
			break
		}
		pos = bodyEnd + int(dataAreaSize)
	}
	return 0, errArchiveHeadersInvalid
}

// rar4FindDataStart parses a RAR4 volume prefix and returns the byte offset
// where the first file block's (type 0x74) data begins.
func rar4FindDataStart(raw []byte) (int64, error) {
	if len(raw) < 7 || string(raw[:7]) != "Rar!\x1a\x07\x00" {
		return 0, errArchiveHeadersInvalid
	}
	offset := 7
	for offset <= len(raw)-7 {
		headType := raw[offset+2]
		headFlags := binary.LittleEndian.Uint16(raw[offset+3 : offset+5])
		headSize := int(binary.LittleEndian.Uint16(raw[offset+5 : offset+7]))
		if headSize < 7 {
			break
		}
		if headType == 0x74 {
			return int64(offset + headSize), nil
		}
		if headType == 0x7b {
			break
		}
		var addSize int64
		if headFlags&0x8000 != 0 && offset+headSize+4 <= len(raw) {
			addSize = int64(binary.LittleEndian.Uint32(raw[offset+headSize:]))
		}
		next := offset + headSize + int(addSize)
		if next <= offset {
			break
		}
		offset = next
	}
	return 0, errArchiveHeadersInvalid
}

// aggregateRARVolumeEntries reassembles one ImportedArchiveEntry per file
// path from the independent per-volume header parses produced by
// inspectRARArchive's per-volume flow. For each path, the per-volume
// fragments are sorted by volume order and concatenated into a single
// Ranges list, clamping each fragment's declared PackedSizeBytes to the
// actual bytes available in that volume (volumeSizes) since a header-
// declared size can overrun what the volume really contains.
//
// Fragments for the same path must agree on compression method,
// encryption, and solid flag, and must appear in strictly increasing volume
// order -- any violation is treated as an unreconcilable layout
// (errArchiveHeadersInvalid) rather than guessed at.
//
// After accumulating all fragments, SizeBytes (the header-declared unpacked
// size) is reconciled against PackedSizeBytes (the sum of each volume's own,
// capacity-clamped contribution -- effectively measured, not estimated):
//   - A difference of 16 bytes or less is treated as harmless rounding: the
//     accumulated packed size wins and the last range absorbs the residual.
//   - For store method (m0, where packed and unpacked are mathematically
//     required to be equal), any larger disagreement means the header field
//     is simply wrong -- in either direction, too large (a corrupt
//     unpacked-size field) or too small (an undercounted declared size that
//     would otherwise truncate the last bytes of every stream) -- so the
//     accumulated PackedSizeBytes always wins over the declared SizeBytes.
func aggregateRARVolumeEntries(parts []ImportedArchiveEntry, volumeSizes map[int]int64) ([]ImportedArchiveEntry, error) {
	if len(parts) == 0 {
		return nil, errArchiveHeadersInvalid
	}
	grouped := make(map[string][]ImportedArchiveEntry)
	for _, part := range parts {
		grouped[part.Path] = append(grouped[part.Path], part)
	}
	out := make([]ImportedArchiveEntry, 0, len(grouped))
	for _, groupedParts := range grouped {
		sort.SliceStable(groupedParts, func(i, j int) bool {
			if groupedParts[i].VolumeIndex != groupedParts[j].VolumeIndex {
				return groupedParts[i].VolumeIndex < groupedParts[j].VolumeIndex
			}
			return groupedParts[i].ArchiveOffset < groupedParts[j].ArchiveOffset
		})
		first := groupedParts[0]
		entry := ImportedArchiveEntry{
			Path:              first.Path,
			SizeBytes:         first.SizeBytes,
			CompressionMethod: first.CompressionMethod,
			Encrypted:         first.Encrypted,
			Solid:             first.Solid,
			VolumeIndex:       first.VolumeIndex,
			ArchiveOffset:     first.ArchiveOffset,
		}
		entryOffset := int64(0)
		for i, part := range groupedParts {
			if part.Path != entry.Path || part.CompressionMethod != entry.CompressionMethod {
				return nil, errArchiveHeadersInvalid
			}
			if part.Encrypted != entry.Encrypted || part.Solid != entry.Solid {
				return nil, errArchiveHeadersInvalid
			}
			if i > 0 && part.VolumeIndex <= groupedParts[i-1].VolumeIndex {
				return nil, errArchiveHeadersInvalid
			}
			if part.SizeBytes > entry.SizeBytes {
				entry.SizeBytes = part.SizeBytes
			}
			partPackedSize := part.PackedSizeBytes
			if partPackedSize <= 0 {
				return nil, errArchiveHeadersInvalid
			}
			if size, ok := volumeSizes[part.VolumeIndex]; ok {
				available := size - part.ArchiveOffset
				if available <= 0 {
					return nil, errArchiveHeadersInvalid
				}
				if partPackedSize > available {
					partPackedSize = available
				}
			}
			entry.Ranges = append(entry.Ranges, ImportedArchiveRange{
				VolumeIndex:   part.VolumeIndex,
				EntryOffset:   entryOffset,
				ArchiveOffset: part.ArchiveOffset,
				LengthBytes:   partPackedSize,
			})
			entryOffset += partPackedSize
			entry.PackedSizeBytes += partPackedSize
		}
		if entry.SizeBytes > 0 {
			diff := entry.SizeBytes - entry.PackedSizeBytes
			if diff < 0 {
				diff = -diff
			}
			if diff <= 16 && len(entry.Ranges) > 0 {
				entry.PackedSizeBytes = entry.SizeBytes
				last := &entry.Ranges[len(entry.Ranges)-1]
				last.LengthBytes += entry.SizeBytes - entryOffset
			} else if entry.CompressionMethod == "m0" {
				// Store method guarantees packed == unpacked. entry.PackedSizeBytes
				// was just accumulated from every volume's own real, capacity-clamped
				// contribution (each volume individually calibrated against live
				// segment data), so it's trustworthy over the header-declared
				// SizeBytes whenever they disagree by more than trivial rounding --
				// whether the header value is impossibly larger (a corrupt
				// unpacked-size field, confirmed on Transformers: Rise of the
				// Beasts -- see reconcileStoreMethodSize) or slightly smaller (an
				// undercounted declared size, confirmed on Lost S01E01, where the
				// live-calibrated segment sizes summed 127 bytes above the
				// declared value and every stream serving that file's Content-
				// Length was truncating the last 127 bytes of real content).
				entry.SizeBytes = entry.PackedSizeBytes
			}
		}
		out = append(out, entry)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return strings.ToLower(out[i].Path) < strings.ToLower(out[j].Path)
	})
	return out, nil
}

// isPar2IndexFile returns true for the primary .par2 index file.
// .vol*.par2 recovery files contain no FileDesc packets and are excluded.
func isPar2IndexFile(name string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(name)))
	if !strings.HasSuffix(base, ".par2") {
		return false
	}
	stem := base[:len(base)-5]
	return !strings.Contains(stem, ".vol")
}

// enrichFileByNameFromPar2 fetches all par2 index files found in files in
// parallel, parses their FileDesc packets in-memory (no disk write), and
// updates fileByName with the authoritative FileLength for known filenames.
// For obfuscated NZBs where no exact name matches, a size-based alias is added
// so archive inspection can locate volumes under their real names.
func enrichFileByNameFromPar2(ctx context.Context, files []ImportedNZBFile, fileByName map[string]ImportedNZBFile, fetcher stream.SegmentFetcher) {
	var par2Files []ImportedNZBFile
	for _, file := range files {
		if isPar2IndexFile(file.FileName) {
			par2Files = append(par2Files, file)
		}
	}
	if len(par2Files) == 0 {
		return
	}
	// Fetch all par2 index files concurrently (typically 1-3 per release).
	allDescs := make([][]par2.FileDesc, len(par2Files))
	var wg sync.WaitGroup
	for i, file := range par2Files {
		i, file := i, file
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer observability.Recover("par2-filedesc-read")
			// 512 KB covers all FileDesc packets in any realistic release.
			readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			data, err := readImportedFilePrefix(readCtx, file, 512*1024, fetcher)
			cancel()
			if err != nil {
				return
			}
			allDescs[i] = par2.ParseFileDescs(data)
		}()
	}
	wg.Wait()
	// An NZB file can stand in for one real name only: the size match used
	// to alias every similar-sized descriptor to the same first file.
	aliasedFrom := map[string]bool{}
	for _, descs := range allDescs {
		for _, d := range descs {
			if d.FileName == "" || d.FileLength > math.MaxInt64 {
				continue
			}
			if entry, ok := fileByName[d.FileName]; ok {
				// Exact name match: use par2 FileLength as authoritative size.
				entry.FileSizeBytes = int64(d.FileLength)
				fileByName[d.FileName] = entry
				continue
			}
			// Size-based alias for obfuscated NZBs: find the NZB file whose
			// estimated size is within 5% of the par2 FileLength and hasn't
			// already been aliased, then expose it under the real filename.
			if d.FileLength == 0 {
				continue
			}
			fl := int64(d.FileLength)
			for _, f := range files {
				if _, exists := fileByName[d.FileName]; exists {
					break
				}
				if aliasedFrom[f.FileName] {
					continue
				}
				diff := f.FileSizeBytes - fl
				if diff < 0 {
					diff = -diff
				}
				if diff*20 <= fl { // within 5%
					aliased := f
					aliased.FileName = d.FileName
					aliased.FileSizeBytes = fl
					fileByName[d.FileName] = aliased
					aliasedFrom[f.FileName] = true
				}
			}
		}
	}
}

// readImportedFilePrefix fetches the first limit decoded bytes of file over
// NNTP by resolving them to segment ranges (stream.ResolveRange) and fetching
// each at background priority. Returns an error if fewer than limit bytes
// could be assembled, so callers never silently operate on a truncated
// header.
func readImportedFilePrefix(ctx context.Context, file ImportedNZBFile, limit int64, fetcher stream.SegmentFetcher) ([]byte, error) {
	size := importedFileSegmentEnd(file)
	if file.FileSizeBytes > size {
		size = file.FileSizeBytes
	}
	if limit <= 0 || size <= 0 {
		return nil, errors.New("invalid archive size")
	}
	if limit > size {
		limit = size
	}
	spans := make([]stream.SegmentSpan, 0, len(file.Segments))
	for _, segment := range file.Segments {
		spans = append(spans, stream.SegmentSpan{
			MessageID: segment.MessageID,
			Start:     segment.DecodedStartOffset,
			End:       segment.DecodedEndOffset,
		})
	}
	ranges, err := stream.ResolveRange(spans, 0, limit)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, limit)
	for _, item := range ranges {
		block, err := fetchRangeBackground(ctx, fetcher, item)
		if err != nil {
			return nil, err
		}
		out = append(out, block...)
		if int64(len(out)) >= limit {
			return out[:limit], nil
		}
	}
	if int64(len(out)) < limit {
		return nil, errors.New("short archive header fetch")
	}
	return out[:limit], nil
}

func importedFileSegmentEnd(file ImportedNZBFile) int64 {
	var end int64
	for _, segment := range file.Segments {
		if segment.DecodedEndOffset > end {
			end = segment.DecodedEndOffset
		}
	}
	return end
}

func importedFileEffectiveSize(ctx context.Context, file ImportedNZBFile, fetcher stream.SegmentFetcher) int64 {
	// importedFileActualSize does a live fetch of the last segment's real
	// yEnc-declared end offset -- when it succeeds, that IS the volume's
	// true decoded size, not one more estimate to max() against the cruder
	// segmentEnd/FileSizeBytes guesses below. Taking the max of all three
	// previously meant a rough pre-fetch estimate that happened to
	// over-shoot the real size would always win over the accurate
	// measurement, since the real size is virtually never the *largest* of
	// the three. Confirmed live in production: a multi-volume stored_rar
	// release where every volume's real content (measured via this same
	// live fetch) was smaller than its FileSizeBytes estimate ended up
	// using the inflated estimate everywhere, which fed assignArchiveRanges
	// a wrong per-volume capacity and corrupted every volume's byte range.
	if actual, ok := importedFileActualSize(ctx, file, fetcher); ok {
		return actual
	}
	size := importedFileSegmentEnd(file)
	if file.FileSizeBytes > size {
		size = file.FileSizeBytes
	}
	return size
}

// rar5ReadVint reads a RAR5 variable-length integer starting at pos.
// Returns (value, bytesRead); bytesRead==0 means insufficient data or overflow.
func rar5ReadVint(data []byte, pos int) (int64, int) {
	var result int64
	var shift uint
	for i := 0; i < 8; i++ {
		if pos+i >= len(data) {
			return 0, 0
		}
		b := data[pos+i]
		result |= int64(b&0x7F) << shift
		shift += 7
		if b&0x80 == 0 {
			return result, i + 1
		}
	}
	return 0, 0
}

// parseRAR5EncryptionHeaderBody decodes a RAR5 encryption header's (type 4)
// body: version (vint, ignored), flags (vint, bit 0 = has password check),
// KDF iteration count as log2 (1 byte), a 16-byte salt, and -- when the
// password-check flag is set -- an 8-byte check value + 4-byte checksum
// (12 bytes total). Confirmed byte-for-byte against a real production
// archive's encryption header.
func parseRAR5EncryptionHeaderBody(body []byte) (rarcrypto.EncryptionParams, error) {
	pos := 0
	if _, n := rar5ReadVint(body, pos); n > 0 { // version
		pos += n
	} else {
		return rarcrypto.EncryptionParams{}, errArchiveHeadersInvalid
	}
	flags, n := rar5ReadVint(body, pos)
	if n == 0 {
		return rarcrypto.EncryptionParams{}, errArchiveHeadersInvalid
	}
	pos += n
	if pos+1+16 > len(body) {
		return rarcrypto.EncryptionParams{}, errArchiveHeadersInvalid
	}
	lg2 := body[pos]
	pos++
	var salt [16]byte
	copy(salt[:], body[pos:pos+16])
	pos += 16
	params := rarcrypto.EncryptionParams{Lg2Count: lg2, Salt: salt}
	if flags&0x0001 != 0 {
		if pos+8 > len(body) {
			return rarcrypto.EncryptionParams{}, errArchiveHeadersInvalid
		}
		var check [8]byte
		copy(check[:], body[pos:pos+8])
		params.HasPasswordCheck = true
		params.PasswordCheck = check
	}
	return params, nil
}

// inspectRAR5 walks a RAR5 volume's header blocks (as parsed from a decoded
// byte prefix) and collects one ImportedArchiveEntry per file header found.
// An encryption header (type 4) rejects the whole archive UNLESS
// archivePassword successfully derives and verifies a key against it, in
// which case decryption continues transparently and header parsing carries
// on against the decrypted bytes. Once a playable entry (video extension)
// is seen, it must be uncompressed and non-solid, and -- if encrypted --
// have a verified per-file encryption record, or inspection fails with the
// specific unsupported-feature error; non-playable entries (nfo, sfv, etc.)
// are collected but never fail inspection on their own. Returns
// errArchiveVideoNotFound if headers parsed cleanly but no playable entry
// was found, distinguishing "not a video release" from a corrupt/truncated
// parse (errArchiveHeadersInvalid).
func inspectRAR5(raw []byte, archivePassword string) ([]ImportedArchiveEntry, error) {
	if len(raw) < 8 || string(raw[:8]) != "Rar!\x1a\x07\x01\x00" {
		return nil, errArchiveHeadersInvalid
	}
	pos := 8
	var entries []ImportedArchiveEntry
	playableFound := false
	// headerCipherStart tracks where the encrypted-headers ciphertext
	// region began (see case 4), so a file entry's real content start can
	// be rounded up to the next AES block boundary relative to it. RAR5
	// pads the header-encryption ciphertext to a whole number of blocks,
	// so a file's own dataAreaStart -- computed from the DECRYPTED
	// header's own declared size, which knows nothing about that padding
	// -- would otherwise land a few bytes before where the file's
	// separately-keyed content actually starts. -1 means headers were
	// never encrypted, so no adjustment applies.
	headerCipherStart := -1

	for pos+5 <= len(raw) {
		pos += 4 // skip CRC32

		headerSize, hsLen := rar5ReadVint(raw, pos)
		if hsLen == 0 || headerSize <= 0 {
			break
		}
		pos += hsLen
		bodyStart := pos
		bodyEnd := bodyStart + int(headerSize)
		if bodyEnd > len(raw) {
			break
		}

		headType, n := rar5ReadVint(raw, pos)
		if n == 0 {
			break
		}
		pos += n

		headFlags, n := rar5ReadVint(raw, pos)
		if n == 0 {
			break
		}
		pos += n

		var extraAreaSize int64
		if headFlags&0x0001 != 0 {
			v, n2 := rar5ReadVint(raw, pos)
			if n2 == 0 {
				break
			}
			extraAreaSize = v
			pos += n2
		}

		var dataAreaSize int64
		if headFlags&0x0002 != 0 {
			v, n2 := rar5ReadVint(raw, pos)
			if n2 == 0 {
				break
			}
			dataAreaSize = v
			pos += n2
		}

		// dataAreaStart is the byte offset in this archive volume where packed
		// file data begins — immediately after the full header block.
		dataAreaStart := int64(bodyEnd)
		// type-specific fields occupy [pos, bodyEnd-extraAreaSize)
		typeEnd := bodyEnd - int(extraAreaSize)

		switch headType {
		case 4: // encryption header -- headers from here on are encrypted
			encParams, perr := parseRAR5EncryptionHeaderBody(raw[pos:bodyEnd])
			if perr != nil || archivePassword == "" {
				return nil, errArchiveEncrypted
			}
			key, derr := rarcrypto.DeriveKey(archivePassword, encParams)
			if derr != nil {
				// Definite wrong password (or, if this header carried no
				// password-check value, DeriveKey never fails here --
				// see its doc comment).
				return nil, errArchiveEncrypted
			}
			// Per RAR5's own encrypted-header scheme: the 16 bytes right
			// after this header's body are the IV for the ciphertext that
			// follows (not a stored/derived value -- IVs don't need to be
			// secret). Confirmed byte-for-byte against a real production
			// archive: decrypting with this exact scheme recovered the
			// archive's real embedded filename.
			if bodyEnd+rarcrypto.BlockSize > len(raw) {
				return nil, errArchiveHeadersInvalid
			}
			var iv [rarcrypto.BlockSize]byte
			copy(iv[:], raw[bodyEnd:bodyEnd+rarcrypto.BlockSize])
			cipherStart := bodyEnd + rarcrypto.BlockSize
			cipherLen := len(raw) - cipherStart
			cipherLen -= cipherLen % rarcrypto.BlockSize
			if cipherLen <= 0 {
				return nil, errArchiveHeadersInvalid
			}
			plaintext, decErr := rarcrypto.DecryptBlockAligned(raw[cipherStart:cipherStart+cipherLen], key, iv)
			if decErr != nil {
				return nil, errArchiveHeadersInvalid
			}
			// Splice the decrypted headers in place of their ciphertext so
			// the rest of this same walk continues unmodified -- lengths
			// match exactly (AES-CBC doesn't expand data), so pos stays
			// numerically valid across the swap.
			raw = append(append([]byte{}, raw[:cipherStart]...), plaintext...)
			pos = cipherStart
			headerCipherStart = cipherStart
			continue
		case 2: // file header
			if headerCipherStart >= 0 {
				if rem := (dataAreaStart - int64(headerCipherStart)) % rarcrypto.BlockSize; rem != 0 {
					dataAreaStart += rarcrypto.BlockSize - rem
				}
			}
			entry, isDir, err := parseRAR5FileHeader(raw, pos, typeEnd, bodyEnd, dataAreaStart, dataAreaSize, archivePassword)
			if err == nil && !isDir {
				entries = append(entries, entry)
				if isPlayableArchiveEntry(entry.Path) {
					playableFound = true
					if entry.Encrypted {
						if !entry.EncryptionVerified {
							return nil, errArchiveEncrypted
						}
						// Content decryption (see stream.EncryptedRarReader)
						// only handles a continuous, uncompressed data area
						// -- the same constraint unencrypted stored_rar
						// entries already have, just also required here.
					}
					if entry.Solid {
						return nil, errArchiveSolidUnsupported
					}
					if entry.CompressionMethod != "m0" {
						return nil, errArchiveCompressionUnsupported
					}
				}
			}
		case 5: // end of archive
			goto done
		}

		pos = bodyEnd + int(dataAreaSize)
	}
done:
	if len(entries) == 0 {
		return nil, errArchiveHeadersInvalid
	}
	if !playableFound {
		return entries, errArchiveVideoNotFound
	}
	return entries, nil
}

// parseRAR5FileHeader decodes a single RAR5 file-header block's fields
// (size, name, compression method, solid flag) into an ImportedArchiveEntry.
// isDir reports whether the header describes a directory rather than a file,
// so the caller can skip it.
func parseRAR5FileHeader(raw []byte, pos, end, bodyEnd int, dataStart, dataAreaSize int64, archivePassword string) (ImportedArchiveEntry, bool, error) {
	fileFlags, n := rar5ReadVint(raw, pos)
	if n == 0 || pos+n > end {
		return ImportedArchiveEntry{}, false, errArchiveHeadersInvalid
	}
	pos += n

	var unpackedSize int64
	if fileFlags&0x0008 == 0 { // size is known
		v, n2 := rar5ReadVint(raw, pos)
		if n2 == 0 || pos+n2 > end {
			return ImportedArchiveEntry{}, false, errArchiveHeadersInvalid
		}
		unpackedSize = v
		pos += n2
	}

	// attributes vint
	if _, n = rar5ReadVint(raw, pos); n == 0 || pos+n > end {
		return ImportedArchiveEntry{}, false, errArchiveHeadersInvalid
	}
	pos += n

	// optional mtime (uint32 LE)
	if fileFlags&0x0002 != 0 {
		if pos+4 > end {
			return ImportedArchiveEntry{}, false, errArchiveHeadersInvalid
		}
		pos += 4
	}

	// optional file CRC32 (uint32 LE)
	if fileFlags&0x0004 != 0 {
		if pos+4 > end {
			return ImportedArchiveEntry{}, false, errArchiveHeadersInvalid
		}
		pos += 4
	}

	// compression info vint
	// bits 0-5: version, bit 6: solid, bits 7-9: method (0=store)
	comprInfo, n := rar5ReadVint(raw, pos)
	if n == 0 || pos+n > end {
		return ImportedArchiveEntry{}, false, errArchiveHeadersInvalid
	}
	pos += n
	solid := comprInfo&0x40 != 0
	method := int((comprInfo >> 7) & 0x7)

	// host os vint
	if _, n = rar5ReadVint(raw, pos); n == 0 || pos+n > end {
		return ImportedArchiveEntry{}, false, errArchiveHeadersInvalid
	}
	pos += n

	// name: length vint + bytes
	nameLen, n := rar5ReadVint(raw, pos)
	if n == 0 || pos+n > end || int(nameLen) < 0 || pos+n+int(nameLen) > end {
		return ImportedArchiveEntry{}, false, errArchiveHeadersInvalid
	}
	pos += n
	name := string(raw[pos : pos+int(nameLen)])

	methodName := fmt.Sprintf("0x%02x", method)
	if method == 0 {
		methodName = "m0"
	}
	isDir := fileFlags&0x0001 != 0

	// Walk the extra area (fields the caller already excluded from [pos,
	// end) via typeEnd) looking for an encryption record (extra type 1) --
	// RAR5 gives each encrypted file its OWN salt/IV/KDF-iteration-count
	// here, independent of any archive-wide header-encryption key (see
	// case 4's handling in inspectRAR5). Confirmed byte-for-byte against a
	// real production archive: this exact layout, with the SAME
	// password, derives the SAME key its own stored password-check value
	// expects.
	encrypted := false
	encVerified := false
	var encSalt, encIV [16]byte
	var encLg2 uint8
	for extraPos := end; extraPos < bodyEnd; {
		esize, n := rar5ReadVint(raw, extraPos)
		if n == 0 || extraPos+n > bodyEnd {
			break
		}
		fieldStart := extraPos + n
		etype, n2 := rar5ReadVint(raw, fieldStart)
		if n2 == 0 {
			break
		}
		if etype == 1 {
			encrypted = true
			p := fieldStart + n2
			if _, vn := rar5ReadVint(raw, p); vn > 0 { // version
				p += vn
			}
			encFlags, fn := rar5ReadVint(raw, p)
			if fn > 0 && p+fn+1+16+16 <= bodyEnd {
				p += fn
				lg2 := raw[p]
				p++
				var salt, iv [16]byte
				copy(salt[:], raw[p:p+16])
				p += 16
				copy(iv[:], raw[p:p+16])
				p += 16
				params := rarcrypto.EncryptionParams{Lg2Count: lg2, Salt: salt, IV: iv}
				if encFlags&0x0001 != 0 && p+8 <= bodyEnd {
					var check [8]byte
					copy(check[:], raw[p:p+8])
					params.HasPasswordCheck = true
					params.PasswordCheck = check
				}
				encLg2, encSalt, encIV = lg2, salt, iv
				if archivePassword != "" && params.HasPasswordCheck {
					// DeriveKey only actually verifies the password when
					// HasPasswordCheck is set -- with no check value, key
					// derivation always succeeds regardless of whether the
					// password is right, so a bare "no error" can't be
					// trusted as proof of a correct password.
					if _, derr := rarcrypto.DeriveKey(archivePassword, params); derr == nil {
						encVerified = true
					}
				}
			}
		}
		extraPos = fieldStart + int(esize)
	}

	return ImportedArchiveEntry{
		Path:               filepath.Base(strings.ReplaceAll(name, `\`, "/")),
		SizeBytes:          unpackedSize,
		PackedSizeBytes:    dataAreaSize,
		CompressionMethod:  methodName,
		Encrypted:          encrypted,
		EncryptionVerified: encVerified,
		EncryptionSalt:     encSalt,
		EncryptionIV:       encIV,
		EncryptionLg2Count: encLg2,
		Solid:              solid,
		VolumeIndex:        0,
		ArchiveOffset:      dataStart,
	}, isDir, nil
}

// inspectRAR4 walks a RAR4 volume's header blocks and collects one
// ImportedArchiveEntry per file header (type 0x74), tracking archive-level
// flags from the main header (type 0x73) for encryption/solid detection.
// Same playable-entry feature gating and errArchiveVideoNotFound semantics
// as inspectRAR5.
func inspectRAR4(raw []byte) ([]ImportedArchiveEntry, error) {
	if len(raw) < 13 || string(raw[:7]) != "Rar!\x1a\x07\x00" {
		return nil, errArchiveHeadersInvalid
	}
	offset := 7
	var (
		mainFlags     uint16
		entries       []ImportedArchiveEntry
		playableFound bool
	)
	for offset+7 <= len(raw) {
		headType := raw[offset+2]
		headFlags := binary.LittleEndian.Uint16(raw[offset+3 : offset+5])
		headSize := int(binary.LittleEndian.Uint16(raw[offset+5 : offset+7]))
		if headSize < 7 || headSize > len(raw)-offset {
			return nil, errArchiveHeadersInvalid
		}
		body := raw[offset+7 : offset+headSize]
		switch headType {
		case 0x73:
			mainFlags = headFlags
		case 0x74:
			dataOffset := int64(offset) + int64(headSize)
			entry, packedSize, err := parseRAR4FileHeader(body, headFlags, mainFlags, dataOffset)
			if err != nil {
				return nil, err
			}
			entries = append(entries, entry)
			if isPlayableArchiveEntry(entry.Path) {
				playableFound = true
				if entry.Encrypted {
					return nil, errArchiveEncrypted
				}
				if entry.Solid {
					return nil, errArchiveSolidUnsupported
				}
				if entry.CompressionMethod != "m0" {
					return nil, errArchiveCompressionUnsupported
				}
			}
			if packedSize > math.MaxInt64-dataOffset {
				return nil, errArchiveHeadersInvalid
			}
			nextOffset := dataOffset + packedSize
			if nextOffset > math.MaxInt {
				return nil, errArchiveHeadersInvalid
			}
			offset = int(nextOffset)
			continue
		case 0x7b:
			offset = len(raw)
			continue
		}
		offset += headSize
	}
	if len(entries) == 0 {
		return nil, errArchiveHeadersInvalid
	}
	if !playableFound {
		return entries, errArchiveVideoNotFound
	}
	return entries, nil
}

// parseRAR4FileHeader decodes a single RAR4 file-header block's fields into
// an ImportedArchiveEntry, also returning the packed size so the caller can
// skip past this header's data block to the next header.
func parseRAR4FileHeader(body []byte, headFlags, mainFlags uint16, dataOffset int64) (ImportedArchiveEntry, int64, error) {
	if len(body) < 25 {
		return ImportedArchiveEntry{}, 0, errArchiveHeadersInvalid
	}
	packedSize := uint64(binary.LittleEndian.Uint32(body[0:4]))
	unpackedSize := uint64(binary.LittleEndian.Uint32(body[4:8]))
	method := body[18]
	nameSize := int(binary.LittleEndian.Uint16(body[19:21]))
	pos := 25
	if headFlags&0x0100 != 0 {
		if len(body) < pos+8 {
			return ImportedArchiveEntry{}, 0, errArchiveHeadersInvalid
		}
		highPacked := uint64(binary.LittleEndian.Uint32(body[pos : pos+4]))
		highUnpacked := uint64(binary.LittleEndian.Uint32(body[pos+4 : pos+8]))
		packedSize |= highPacked << 32
		unpackedSize |= highUnpacked << 32
		pos += 8
	}
	if packedSize > math.MaxInt64 || unpackedSize > math.MaxInt64 {
		return ImportedArchiveEntry{}, 0, errArchiveHeadersInvalid
	}
	if len(body) < pos+nameSize {
		return ImportedArchiveEntry{}, 0, errArchiveHeadersInvalid
	}
	name := string(body[pos : pos+nameSize])
	return ImportedArchiveEntry{
		Path:              filepath.Base(strings.ReplaceAll(name, `\`, "/")),
		SizeBytes:         int64(unpackedSize),
		PackedSizeBytes:   int64(packedSize),
		CompressionMethod: rarMethodName(method),
		Encrypted:         headFlags&0x0004 != 0 || mainFlags&0x0080 != 0,
		Solid:             mainFlags&0x0008 != 0,
		VolumeIndex:       0,
		ArchiveOffset:     dataOffset,
	}, int64(packedSize), nil
}

// assignArchiveRanges builds each entry's byte Ranges across volumes for the
// "legacy" first-volume-only inspection flow: starting from the entry's own
// VolumeIndex/ArchiveOffset (as parsed from the first volume's headers), it
// consumes PackedSizeBytes worth of data by walking forward through
// successive volumes, using each continuation volume's detected data-start
// offset (volumeDataOffsets, from fetchContinuationOffsets) instead of
// assuming data begins at offset 0. If the known volumes can't fully account
// for PackedSizeBytes (e.g. a missing/unreadable continuation volume),
// Ranges is cleared to nil so hasCompleteArchiveMapping rejects the entry
// rather than serving a truncated file.
func assignArchiveRanges(entries []ImportedArchiveEntry, volumeSizes map[int]int64, volumeDataOffsets map[int]int64) {
	for i := range entries {
		entry := &entries[i]
		if entry.PackedSizeBytes <= 0 || entry.VolumeIndex < 0 {
			continue
		}
		remaining := entry.PackedSizeBytes
		entryOffset := int64(0)
		volumeIndex := entry.VolumeIndex
		archiveOffset := entry.ArchiveOffset
		for remaining > 0 {
			// For continuation volumes use the fetched data-start offset.
			if volumeIndex != entry.VolumeIndex {
				if off, ok := volumeDataOffsets[volumeIndex]; ok {
					archiveOffset = off
				}
			}
			volumeSize, ok := volumeSizes[volumeIndex]
			if !ok || archiveOffset >= volumeSize {
				entry.Ranges = nil
				break
			}
			available := volumeSize - archiveOffset
			length := remaining
			if length > available {
				length = available
			}
			entry.Ranges = append(entry.Ranges, ImportedArchiveRange{
				VolumeIndex:   volumeIndex,
				EntryOffset:   entryOffset,
				ArchiveOffset: archiveOffset,
				LengthBytes:   length,
			})
			remaining -= length
			entryOffset += length
			volumeIndex++
			archiveOffset = 0
		}
		if remaining > 0 {
			entry.Ranges = nil
		}
	}
}

// validatePlayableArchiveEntries rejects the archive (errArchiveHeadersInvalid)
// if any playable (video) entry lacks a complete, gapless byte-range mapping.
// Non-playable entries are not required to have one.
func validatePlayableArchiveEntries(entries []ImportedArchiveEntry) error {
	for _, entry := range entries {
		if !isPlayableArchiveEntry(entry.Path) {
			continue
		}
		if !hasCompleteArchiveMapping(entry) {
			return errArchiveHeadersInvalid
		}
	}
	return nil
}

// hasCompleteArchiveMapping reports whether entry.Ranges forms a contiguous,
// gapless covering of exactly entry.PackedSizeBytes -- i.e. each range's
// EntryOffset picks up exactly where the previous one's coverage ended, with
// no overlaps, gaps, or shortfall. An entry with zero PackedSizeBytes is
// trivially complete only if it also has no ranges.
func hasCompleteArchiveMapping(entry ImportedArchiveEntry) bool {
	if entry.PackedSizeBytes < 0 {
		return false
	}
	if entry.PackedSizeBytes == 0 {
		return len(entry.Ranges) == 0
	}
	if len(entry.Ranges) == 0 {
		return false
	}
	expectedOffset := int64(0)
	var total int64
	for _, item := range entry.Ranges {
		if item.EntryOffset != expectedOffset || item.LengthBytes <= 0 {
			return false
		}
		expectedOffset += item.LengthBytes
		total += item.LengthBytes
	}
	return total == entry.PackedSizeBytes
}

func rarMethodName(method byte) string {
	switch method {
	case 0x30:
		return "m0"
	case 0x31:
		return "m1"
	case 0x32:
		return "m2"
	case 0x33:
		return "m3"
	case 0x34:
		return "m4"
	case 0x35:
		return "m5"
	default:
		return fmt.Sprintf("0x%02x", method)
	}
}

func hasContiguousVolumes(volumes []ImportedArchiveVolume) bool {
	if len(volumes) == 0 {
		return false
	}
	for i, volume := range volumes {
		if volume.VolumeIndex != i {
			return false
		}
	}
	return true
}

func isPlayableArchiveEntry(name string) bool {
	return mediafile.IsVideo(name)
}

// archiveInspectParallelism bounds concurrent article fetches while
// inspecting one archive (matches fetchContinuationOffsets).
const archiveInspectParallelism = 8

// parallelEach runs fn(0..n-1) with at most limit running at once and
// returns when all have finished. fn must write only its own index's slot.
func parallelEach(ctx context.Context, n, limit int, fn func(i int)) {
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	_ = ctx // every index runs: fn handles cancellation (falls back to estimates)
	for i := 0; i < n; i++ {
		sem <- struct{}{}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			defer observability.Recover("archive-inspect-volume")
			fn(i)
		}(i)
	}
	wg.Wait()
}
