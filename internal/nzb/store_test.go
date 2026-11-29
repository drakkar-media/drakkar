package nzb

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"os"
	"reflect"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/drakkar-media/drakkar/internal/database"
	"github.com/drakkar-media/drakkar/internal/nzbstore"
)

const storeTestNZB = `<?xml version="1.0" encoding="iso-8859-1"?>
<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">
 <head><meta type="password">s3cret</meta><meta type="name">Release</meta></head>
 <file poster="poster &lt;p@x&gt;" date="1700000000" subject="Release [1/3] - &quot;release.part01.rar&quot; yEnc (1/3)">
  <groups><group>alt.binaries.a</group><group>alt.binaries.b</group></groups>
  <segments>
   <segment bytes="790000" number="2"> b@x </segment>
   <segment bytes="790000" number="1">a@x</segment>
   <segment bytes="790000" number="2">b-dup@x</segment>
   <segment bytes="12345" number="4">d@x</segment>
  </segments>
 </file>
 <file poster="p" date="1700000001" subject="Release [2/3] - &quot;release.part02.rar&quot; yEnc (1/1)">
  <groups><group>alt.binaries.a</group></groups>
  <segments><segment bytes="500" number="1">c@x</segment></segments>
 </file>
</nzb>`

func comparableImport(n database.ImportedNZB) database.ImportedNZB {
	n.XML, n.Store = nil, nil
	return n
}

// Importing from a stored document must be indistinguishable from
// importing the original XML: same files, segment order, estimated
// offsets, archive detection and password.
func assertStoreEquivalent(t *testing.T, name string, raw []byte) {
	t.Helper()
	direct, err := BuildImportedNZB(name, raw, "k", "u")
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	blob, err := nzbstore.Encode(direct.Store)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := nzbstore.Decode(blob)
	if err != nil {
		t.Fatal(err)
	}
	fromStore := BuildImportedNZBFromStore(name, decoded, "k", "u")
	if !reflect.DeepEqual(comparableImport(direct), comparableImport(fromStore)) {
		t.Fatalf("%s: store import differs from XML import\nxml   %+v\nstore %+v", name, comparableImport(direct), comparableImport(fromStore))
	}
	// The rebuilt XML must itself import identically.
	again, err := BuildImportedNZB(name, decoded.ToXML(), "k", "u")
	if err != nil {
		t.Fatalf("%s: rebuilt XML does not parse: %v", name, err)
	}
	if !reflect.DeepEqual(comparableImport(direct), comparableImport(again)) {
		t.Fatalf("%s: rebuilt XML imports differently", name)
	}
}

func TestStoreImportEquivalence(t *testing.T) {
	assertStoreEquivalent(t, "release.nzb", []byte(storeTestNZB))
	imported, _ := BuildImportedNZB("release.nzb", []byte(storeTestNZB), "k", "u")
	if imported.ArchivePassword != "s3cret" {
		t.Fatalf("password = %q", imported.ArchivePassword)
	}
}

// TestStoreImportEquivalenceCorpus runs the same check over real NZBs when
// DRAKKAR_NZB_CORPUS points at a file of base64 (optionally zstd) NZBs, one
// per line. Real NZBs are not committed to the repository.
func TestStoreImportEquivalenceCorpus(t *testing.T) {
	path := os.Getenv("DRAKKAR_NZB_CORPUS")
	if path == "" {
		t.Skip("DRAKKAR_NZB_CORPUS not set")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dec, _ := zstd.NewReader(nil)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 512<<20), 512<<20)
	n := 0
	for sc.Scan() {
		raw, err := base64.StdEncoding.DecodeString(sc.Text())
		if err != nil {
			continue
		}
		if x, err := dec.DecodeAll(raw, nil); err == nil {
			raw = x
		}
		if _, err := Parse(bytes.NewReader(raw)); err != nil {
			continue
		}
		assertStoreEquivalent(t, "corpus.nzb", raw)
		n++
	}
	t.Logf("checked %d NZBs", n)
}
