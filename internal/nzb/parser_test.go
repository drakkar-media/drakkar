package nzb

import (
	"strings"
	"testing"
)

const sampleNZB = `<?xml version="1.0" encoding="UTF-8"?>
<nzb>
  <file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000">
    <groups><group>alt.binaries.movies</group></groups>
    <segments>
      <segment bytes="1000" number="2">&lt;msg2&gt;</segment>
      <segment bytes="1000" number="1">&lt;msg1&gt;</segment>
    </segments>
  </file>
</nzb>`

func TestParseNZB(t *testing.T) {
	doc, err := Parse(strings.NewReader(sampleNZB))
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Files) != 1 {
		t.Fatalf("expected 1 file, got %d", len(doc.Files))
	}
	if doc.Files[0].Segments[0].Number != 1 {
		t.Fatalf("segments not sorted: %+v", doc.Files[0].Segments)
	}
}

// TestDocumentPasswordValueAttrForm covers the <meta type="password"
// value="..."/> form (self-closing, value as an attribute).
func TestDocumentPasswordValueAttrForm(t *testing.T) {
	const nzbWithPasswordAttr = `<?xml version="1.0" encoding="UTF-8"?>
<nzb>
  <head>
    <meta type="category" value="TV"/>
    <meta type="password" value="s3cr3t"/>
  </head>
  <file subject="&quot;show.mkv&quot;" poster="poster" date="1710000000">
    <groups><group>alt.binaries.tv</group></groups>
    <segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments>
  </file>
</nzb>`
	doc, err := Parse(strings.NewReader(nzbWithPasswordAttr))
	if err != nil {
		t.Fatal(err)
	}
	if got := doc.Password(); got != "s3cr3t" {
		t.Fatalf("Password() = %q, want %q", got, "s3cr3t")
	}
}

// TestDocumentPasswordChardataForm covers the real-world form confirmed
// live against several actual indexer NZBs: <meta type="password">value</meta>,
// with the value as element character data rather than an attribute.
func TestDocumentPasswordChardataForm(t *testing.T) {
	const nzbWithPasswordChardata = `<?xml version="1.0" encoding="UTF-8"?>
<nzb>
  <head>
    <meta type="category">TV &gt; HD</meta>
    <meta type="name">show.name</meta>
    <meta type="Password">lbITGEvDLs7C7R4WLuaZ</meta>
  </head>
  <file subject="&quot;show.mkv&quot;" poster="poster" date="1710000000">
    <groups><group>alt.binaries.tv</group></groups>
    <segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments>
  </file>
</nzb>`
	doc, err := Parse(strings.NewReader(nzbWithPasswordChardata))
	if err != nil {
		t.Fatal(err)
	}
	if got := doc.Password(); got != "lbITGEvDLs7C7R4WLuaZ" {
		t.Fatalf("Password() = %q, want %q", got, "lbITGEvDLs7C7R4WLuaZ")
	}
}

func TestDocumentPasswordAbsent(t *testing.T) {
	doc, err := Parse(strings.NewReader(sampleNZB))
	if err != nil {
		t.Fatal(err)
	}
	if got := doc.Password(); got != "" {
		t.Fatalf("Password() = %q, want empty for an NZB with no <head> at all", got)
	}
}

func TestParseSubjectFilename(t *testing.T) {
	got := ParseSubjectFilename(`"Dune (2021).mkv" yEnc`)
	if got != "Dune (2021).mkv" {
		t.Fatalf("got %s", got)
	}
}

// TestParseSubjectFilenameUsesLastQuotedSegmentNotFirstToLastSpan guards a
// real bug: a common posting convention repeats the filename in an earlier
// quoted segment too (e.g. a group/poster tag also wrapped in quotes),
// giving the subject line TWO separate quoted segments. Spanning from the
// FIRST opening quote to the LAST closing quote returns everything glued
// together in between -- the poster tag, stray quotes, and all -- instead
// of just the real filename immediately before "yEnc".
func TestParseSubjectFilenameUsesLastQuotedSegmentNotFirstToLastSpan(t *testing.T) {
	got := ParseSubjectFilename(`Group presents "Dune (2021)" [01/20] - "Dune (2021).mkv" yEnc (1/1917) 734004718`)
	if got != "Dune (2021).mkv" {
		t.Fatalf("ParseSubjectFilename() = %q, want %q", got, "Dune (2021).mkv")
	}
}

func TestArchivePasswordSources(t *testing.T) {
	parse := func(x string) *Document {
		doc, err := Parse(strings.NewReader(x))
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}
	plain := `<?xml version="1.0"?><nzb><file poster="p" date="1" subject="&quot;a.rar&quot; yEnc (1/1)"><groups><group>g</group></groups><segments><segment bytes="1" number="1">x@y</segment></segments></file></nzb>`
	meta := `<?xml version="1.0"?><nzb><head><meta type="pwd">metapw</meta></head><file poster="p" date="1" subject="s"><groups><group>g</group></groups><segments><segment bytes="1" number="1">x@y</segment></segments></file></nzb>`
	subject := `<?xml version="1.0"?><nzb><file poster="p" date="1" subject="Release {{subjpw}} &quot;a.rar&quot;"><groups><group>g</group></groups><segments><segment bytes="1" number="1">x@y</segment></segments></file></nzb>`
	cases := []struct {
		xml, name, want string
	}{
		{meta, "Release{{namepw}}.nzb", "metapw"},
		{plain, "Release{{namepw}}.nzb", "namepw"},
		{plain, "Release /password:slashpw", "slashpw"},
		{subject, "Release.nzb", "subjpw"},
		{plain, "Release.nzb", ""},
	}
	for _, c := range cases {
		if got := parse(c.xml).ArchivePassword(c.name); got != c.want {
			t.Errorf("ArchivePassword(%q) = %q, want %q", c.name, got, c.want)
		}
	}
	if got := StripPasswordFromName("Release{{pw}}.nzb"); got != "Release.nzb" {
		t.Errorf("StripPasswordFromName = %q", got)
	}
}

func TestNameWithPassword(t *testing.T) {
	got, err := NameWithPassword("Release{{old}}.nzb", " new ")
	if err != nil || got != "Release.nzb{{new}}" {
		t.Fatalf("NameWithPassword = %q, %v", got, err)
	}
	if got, _ := NameWithPassword("Release.nzb", ""); got != "Release.nzb" {
		t.Fatalf("empty password must leave the name alone, got %q", got)
	}
	if _, err := NameWithPassword("Release.nzb", "a}}b"); err == nil {
		t.Fatal("braces must be rejected")
	}
}
