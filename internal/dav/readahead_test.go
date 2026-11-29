package dav

import (
	"context"
	"os"
	"testing"

	"github.com/drakkar-media/drakkar/internal/stream"
)

type armSessionFile struct {
	size     int64
	notified int
}

func (f *armSessionFile) Name() string { return "x.mkv" }
func (f *armSessionFile) Size() int64  { return f.size }
func (f *armSessionFile) ReadAt(_ context.Context, dst []byte, _ int64) (int, error) {
	return len(dst), nil
}
func (f *armSessionFile) StartSession(string)                     {}
func (f *armSessionFile) NotifyRead(string, int64)                { f.notified++ }
func (f *armSessionFile) Seek(string, int64)                      {}
func (f *armSessionFile) StopSession(string)                      {}
func (f *armSessionFile) RegisterMeta(string, stream.SessionMeta) {}

type armProvider struct {
	ContentProvider
	vf stream.VirtualMediaFile
}

func (p armProvider) OpenVirtualMediaFile(context.Context, int64) (stream.VirtualMediaFile, error) {
	return p.vf, nil
}

type armFileInfo struct{ os.FileInfo }

func (armFileInfo) Name() string { return "x.mkv" }

// A short probe read must not start read-ahead; sustained sequential reads
// must, also when the request starts in the middle of the file.
func TestReadAheadArmsAfterSequentialMegabyte(t *testing.T) {
	sf := &armSessionFile{size: 100 << 20}
	f := &virtualFile{ctx: context.Background(), db: armProvider{vf: sf}, virtualFileID: 1, size: sf.size, fi: armFileInfo{}}
	buf := make([]byte, 32<<10)
	if _, err := f.Seek(50<<20, 0); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ { // 64 KB probe
		if _, err := f.Read(buf); err != nil {
			t.Fatal(err)
		}
	}
	if sf.notified != 0 {
		t.Fatalf("probe read armed read-ahead (%d notifications)", sf.notified)
	}
	for i := 0; i < 40; i++ { // ~1.3 MB more
		if _, err := f.Read(buf); err != nil {
			t.Fatal(err)
		}
	}
	if sf.notified == 0 {
		t.Fatal("sustained sequential reads never armed read-ahead")
	}
}
