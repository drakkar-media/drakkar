package database

import "testing"

func TestOldStyleRARVolumeIndex(t *testing.T) {
	cases := map[string]int{".r00": 1, ".r99": 100, ".s00": 101, ".s05": 106, ".z99": 900, ".r100": 101, ".r150": 151}
	for ext, want := range cases {
		if got, ok := oldStyleRARVolumeIndex(ext); !ok || got != want {
			t.Errorf("%s = %d,%v want %d", ext, got, ok, want)
		}
	}
	for _, bad := range []string{".rar", ".nfo", ".srt", ".s1", ".q00", ".sfv"} {
		if _, ok := oldStyleRARVolumeIndex(bad); ok {
			t.Errorf("%s must not be a RAR volume", bad)
		}
	}
}

func TestDetectImportedArchivesGroupsBeyondR99AndIgnoresCase(t *testing.T) {
	var files []ImportedNZBFile
	files = append(files, ImportedNZBFile{FileName: "Release.rar"})
	for i := 0; i < 100; i++ {
		files = append(files, ImportedNZBFile{FileName: "release.r" + pad2(i)})
	}
	files = append(files, ImportedNZBFile{FileName: "Release.s00"}, ImportedNZBFile{FileName: "Release.s01"})
	archives := DetectImportedArchives(files)
	if len(archives) != 1 {
		t.Fatalf("expected one archive, got %d", len(archives))
	}
	vols := archives[0].Volumes
	if len(vols) != 103 || !hasContiguousVolumes(vols) {
		t.Fatalf("expected 103 contiguous volumes, got %d contiguous=%v", len(vols), hasContiguousVolumes(vols))
	}
}

func pad2(i int) string {
	if i < 10 {
		return "0" + string(rune('0'+i))
	}
	return string(rune('0'+i/10)) + string(rune('0'+i%10))
}
