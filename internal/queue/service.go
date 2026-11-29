// Package queue exposes the queue/library read APIs and manual-NZB-import
// operations used by the HTTP API layer, backed by a Repository
// implementation (the production database.* store, or MemoryRepository for
// tests).
package queue

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"

	"github.com/drakkar-media/drakkar/internal/database"
	"github.com/drakkar-media/drakkar/internal/nzb"
	"github.com/drakkar-media/drakkar/internal/stream"
)

// Repository defines the persistence operations required by Service: queue
// and library listings for the UI, and the manual-NZB-import write path.
// database.Store (production) and MemoryRepository (tests) both implement it.
type Repository interface {
	ListQueue(ctx context.Context) ([]database.QueueSnapshot, error)
	ListLibraryItems(ctx context.Context) ([]database.LibraryItemSummary, error)
	ListReleaseSummaries(ctx context.Context, libraryItemID int64) ([]database.ReleaseSummary, error)
	ListContentMountEntries(ctx context.Context) ([]database.ContentMountEntry, error)
	ListContentMountEntriesForRelease(ctx context.Context, selectedReleaseID int64) ([]database.ContentMountEntry, error)
	ListCompletedSymlinkEntries(ctx context.Context) ([]database.CompletedSymlinkEntry, error)
	OpenVirtualMediaFile(ctx context.Context, virtualFileID int64) (stream.VirtualMediaFile, error)
	CreateImportedNZB(ctx context.Context, imported database.ImportedNZB) (database.QueueSnapshot, error)
	AttachImportedNZBToLibraryItem(ctx context.Context, libraryItemID int64, imported database.ImportedNZB) (database.QueueSnapshot, error)
	SetImportedNZBIndexed(ctx context.Context, queueItemID int64) error
	CancelNZBDocument(ctx context.Context, nzbDocumentID int64) error
}

// Service is the queue/library read-model and manual-NZB-import facade used
// by the HTTP API. It delegates all persistence to a Repository and, for
// import flows, to the shared nzb.Importer for parsing/validation.
type Service struct {
	repo           Repository
	importer       *nzb.Importer
	postImportHook func(context.Context, database.QueueSnapshot) error
}

// NewService creates a Service backed by the given Repository and nzb.Importer.
func NewService(repo Repository, importer *nzb.Importer) *Service {
	return &Service{
		repo:     repo,
		importer: importer,
	}
}

// SetPostImportHook registers a callback invoked after every successful NZB
// import (via ImportNZB, ImportNZBPath, or ImportNZBForLibraryItem), letting
// callers (e.g. the workflow service) kick off downstream processing such as
// preflight/publish without Service depending on those packages directly.
func (s *Service) SetPostImportHook(fn func(context.Context, database.QueueSnapshot) error) {
	s.postImportHook = fn
}

// ListQueue returns all queue items, ordered per the Repository implementation.
func (s *Service) ListQueue(ctx context.Context) ([]database.QueueSnapshot, error) {
	return s.repo.ListQueue(ctx)
}

// ListLibraryItems returns a summary of every tracked library item (movie or
// TV episode) for the library UI.
func (s *Service) ListLibraryItems(ctx context.Context) ([]database.LibraryItemSummary, error) {
	return s.repo.ListLibraryItems(ctx)
}

// ListReleaseSummaries returns the release candidates considered for the
// given library item, including the currently selected one if any.
func (s *Service) ListReleaseSummaries(ctx context.Context, libraryItemID int64) ([]database.ReleaseSummary, error) {
	return s.repo.ListReleaseSummaries(ctx, libraryItemID)
}

// ListContentMountEntries returns every virtual content-mount file across all
// selected releases, for the content filesystem's directory listing.
func (s *Service) ListContentMountEntries(ctx context.Context) ([]database.ContentMountEntry, error) {
	return s.repo.ListContentMountEntries(ctx)
}

// ListContentMountEntriesForRelease returns the virtual content-mount files
// belonging to a single selected release.
func (s *Service) ListContentMountEntriesForRelease(ctx context.Context, selectedReleaseID int64) ([]database.ContentMountEntry, error) {
	return s.repo.ListContentMountEntriesForRelease(ctx, selectedReleaseID)
}

// OpenVirtualMediaFile opens a readable stream for the given virtual file,
// used by the streaming/publish path to read media content out of the
// content mount.
func (s *Service) OpenVirtualMediaFile(ctx context.Context, virtualFileID int64) (stream.VirtualMediaFile, error) {
	return s.repo.OpenVirtualMediaFile(ctx, virtualFileID)
}

// ListCompletedSymlinkEntries returns every published symlink, for the
// completed-downloads view.
func (s *Service) ListCompletedSymlinkEntries(ctx context.Context) ([]database.CompletedSymlinkEntry, error) {
	return s.repo.ListCompletedSymlinkEntries(ctx)
}

// ImportNZB parses and imports an uploaded NZB file (not yet attached to any
// library item), then invokes the post-import hook if one is registered.
func (s *Service) ImportNZB(ctx context.Context, fileName string, src io.Reader) (database.QueueSnapshot, error) {
	item, err := s.importer.Import(ctx, s.repo, fileName, src)
	if err != nil {
		return database.QueueSnapshot{}, err
	}
	if s.postImportHook != nil {
		if err := s.postImportHook(ctx, item); err != nil {
			return database.QueueSnapshot{}, err
		}
	}
	return item, nil
}

// ImportNZBForLibraryItem attaches a manually-uploaded NZB file directly to
// an existing library item (movie or a specific TV episode), skipping the
// indexer search/candidate pipeline entirely.
func (s *Service) ImportNZBForLibraryItem(ctx context.Context, libraryItemID int64, fileName string, src io.Reader) (database.QueueSnapshot, error) {
	limit := s.importer.MaxUploadBytes()
	raw, err := io.ReadAll(io.LimitReader(src, limit+1))
	if err != nil {
		return database.QueueSnapshot{}, err
	}
	if len(raw) == 0 {
		return database.QueueSnapshot{}, nzb.ErrEmptyDocument
	}
	if err := nzb.ValidateUploadLimit(int64(len(raw)), limit); err != nil {
		return database.QueueSnapshot{}, err
	}
	hasher := sha256.New()
	hasher.Write(raw)
	idempotencyKey := fmt.Sprintf("manual-nzb-attach:%d:%s", libraryItemID, hex.EncodeToString(hasher.Sum(nil)))
	imported, err := nzb.BuildImportedNZB(fileName, raw, idempotencyKey, "")
	if err != nil {
		return database.QueueSnapshot{}, err
	}
	item, err := s.repo.AttachImportedNZBToLibraryItem(ctx, libraryItemID, imported)
	if err != nil {
		return database.QueueSnapshot{}, err
	}
	if err := s.repo.SetImportedNZBIndexed(ctx, item.QueueItemID); err != nil {
		return database.QueueSnapshot{}, err
	}
	item.State = database.QueuePreflight
	if s.postImportHook != nil {
		if err := s.postImportHook(ctx, item); err != nil {
			return database.QueueSnapshot{}, err
		}
	}
	return item, nil
}

// ImportNZBPath imports an NZB file already present on disk at path (e.g.
// dropped into a watch folder), then invokes the post-import hook if one is
// registered.
func (s *Service) ImportNZBPath(ctx context.Context, fileName, path string) (database.QueueSnapshot, error) {
	item, err := s.importer.ImportPath(ctx, s.repo, fileName, path)
	if err != nil {
		return database.QueueSnapshot{}, err
	}
	if s.postImportHook != nil {
		if err := s.postImportHook(ctx, item); err != nil {
			return database.QueueSnapshot{}, err
		}
	}
	return item, nil
}

// CancelNZB cancels the NZB document identified by nzbDocumentID, marking it
// failed/cancelled so it stops being served through the virtual NZB mount.
// This is the method the HTTP API calls.
func (s *Service) CancelNZB(ctx context.Context, nzbDocumentID int64) error {
	return s.repo.CancelNZBDocument(ctx, nzbDocumentID)
}

// CancelNZBDocument is equivalent to CancelNZB. It exists as a
// Repository-method-named alias for callers that prefer that naming; new
// callers should use CancelNZB.
func (s *Service) CancelNZBDocument(ctx context.Context, nzbDocumentID int64) error {
	return s.repo.CancelNZBDocument(ctx, nzbDocumentID)
}
