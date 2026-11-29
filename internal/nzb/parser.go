package nzb

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/net/html/charset"
)

// Document is the parsed representation of an NZB XML file's root <nzb> element.
type Document struct {
	XMLName xml.Name  `xml:"nzb"`
	Head    NZBHead   `xml:"head"`
	Files   []NZBFile `xml:"file"`
}

// NZBHead is the NZB's optional <head> element -- free-form <meta type="...">
// key/value pairs some posters/indexers attach (category, name, and,
// notably, "password" -- a de facto convention several indexers use for
// releases whose archive requires one, confirmed live: NZBFinder's own
// site documents it as "Password is inside NZB and is auto-detected by
// most downloaders").
type NZBHead struct {
	Meta []NZBMeta `xml:"meta"`
}

// NZBMeta is a single <meta type="..."> value="..." OR the newer
// <meta type="...">value</meta> element form -- both appear in the wild, so
// this reads both the attribute and the character data and Password()
// prefers whichever is non-empty.
type NZBMeta struct {
	Type       string `xml:"type,attr"`
	ValueAttr  string `xml:"value,attr"`
	ValueChars string `xml:",chardata"`
}

func (m NZBMeta) value() string {
	if v := strings.TrimSpace(m.ValueChars); v != "" {
		return v
	}
	return strings.TrimSpace(m.ValueAttr)
}

// Password returns the NZB's embedded archive password, if its <head> has
// a <meta type="password"> entry -- "" if there isn't one. Matching is
// case-insensitive on the type attribute since posters/indexers aren't
// perfectly consistent about it.
func (d *Document) Password() string {
	for _, m := range d.Head.Meta {
		switch strings.ToLower(strings.TrimSpace(m.Type)) {
		case "password", "pass", "pwd":
			if v := m.value(); v != "" {
				return v
			}
		}
	}
	return ""
}

var (
	// passwordBracesRe is the SABnzbd/NZBGet "name{{password}}.nzb" form.
	passwordBracesRe = regexp.MustCompile(`\{\{\s*([^{}]+?)\s*\}\}`)
	// passwordSlashRe is the "name /password:xyz" and "/pwd=xyz" form.
	passwordSlashRe = regexp.MustCompile(`(?i)/(?:password|pwd)[:=]\s*([^\s/]+)`)
)

// ArchivePassword resolves the archive password for this NZB, in order:
// <head> meta (password/pass/pwd), then the {{pw}} or /password:pw
// conventions in the NZB's own file name (pass the raw name, before any
// path sanitizing -- the slash form would otherwise be cut off), then the
// same conventions in a file subject.
func (d *Document) ArchivePassword(rawFileName string) string {
	if pw := d.Password(); pw != "" {
		return pw
	}
	if pw := passwordFromName(rawFileName); pw != "" {
		return pw
	}
	for _, f := range d.Files {
		if pw := passwordFromName(f.Subject); pw != "" {
			return pw
		}
	}
	return ""
}

func passwordFromName(name string) string {
	for _, re := range []*regexp.Regexp{passwordBracesRe, passwordSlashRe} {
		if m := re.FindStringSubmatch(name); len(m) > 1 {
			if pw := strings.TrimSpace(m[1]); pw != "" {
				return pw
			}
		}
	}
	return ""
}

// ErrInvalidPassword is returned for a password that cannot be carried in
// the {{password}} name convention.
var ErrInvalidPassword = errors.New("archive password must not contain { or }")

// NameWithPassword attaches a user-supplied archive password to an NZB name
// using the {{password}} convention ArchivePassword reads, so every import
// path (upload, URL, SABnzbd) carries it the same way.
func NameWithPassword(name, password string) (string, error) {
	password = strings.TrimSpace(password)
	if password == "" {
		return name, nil
	}
	if strings.ContainsAny(password, "{}") {
		return "", ErrInvalidPassword
	}
	return StripPasswordFromName(name) + "{{" + password + "}}", nil
}

// StripPasswordFromName removes a {{password}} or /password:x suffix from
// an NZB name so the password never shows up as part of the release name.
func StripPasswordFromName(name string) string {
	name = passwordBracesRe.ReplaceAllString(name, "")
	name = passwordSlashRe.ReplaceAllString(name, "")
	return strings.TrimSpace(name)
}

// NZBFile is a single <file> entry in an NZB document: one posted file
// (potentially split across multiple article segments) making up part of
// the release.
type NZBFile struct {
	Subject  string       `xml:"subject,attr"`
	Poster   string       `xml:"poster,attr"`
	Date     int64        `xml:"date,attr"`
	Groups   []string     `xml:"groups>group"`
	Segments []NZBSegment `xml:"segments>segment"`
}

// NZBSegment is one <segment> article reference within an NZBFile.
// DecodedFrom and DecodedTo are not present in the NZB XML (see the xml:"-"
// tags) -- Parse populates them with each segment's estimated decoded byte
// offsets within the reconstructed file.
type NZBSegment struct {
	Number      int    `xml:"number,attr"`
	Bytes       int64  `xml:"bytes,attr"`
	MessageID   string `xml:",chardata"`
	DecodedFrom int64  `xml:"-"`
	DecodedTo   int64  `xml:"-"`
}

// newznabError represents the Newznab API error response format:
// <error code="100" description="Incorrect user credentials" />
type newznabError struct {
	XMLName     xml.Name `xml:"error"`
	Code        string   `xml:"code,attr"`
	Description string   `xml:"description,attr"`
}

// Parse reads and decodes an NZB XML document from r, sorting each file's
// segments by number and populating their estimated decoded byte offsets.
// If the payload is actually a Newznab API error response rather than a
// valid NZB, Parse returns that error's code/description instead of a raw
// XML decoding failure.
func Parse(r io.Reader) (*Document, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("parse nzb xml: read body: %w", err)
	}
	var doc Document
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.CharsetReader = charset.NewReaderLabel
	if err := dec.Decode(&doc); err != nil {
		// Check if it's a Newznab API error response rather than an NZB.
		var apiErr newznabError
		dec2 := xml.NewDecoder(bytes.NewReader(data))
		dec2.CharsetReader = charset.NewReaderLabel
		if xmlErr := dec2.Decode(&apiErr); xmlErr == nil && apiErr.Code != "" {
			return nil, fmt.Errorf("indexer error %s: %s", apiErr.Code, apiErr.Description)
		}
		return nil, fmt.Errorf("parse nzb xml: %w", err)
	}
	finalizeDocument(&doc)
	return &doc, nil
}

// finalizeDocument orders each file's segments by number and computes their
// estimated decoded offsets. It runs after XML parsing and after rebuilding
// a document from a store, so both paths produce identical results.
//
// The sort is stable: with duplicate segment numbers (seen in real posts)
// an unstable sort could order the duplicates differently on each parse,
// shifting every later offset between an import and a re-import.
func finalizeDocument(doc *Document) {
	for i := range doc.Files {
		segs := doc.Files[i].Segments
		sort.SliceStable(segs, func(a, b int) bool { return segs[a].Number < segs[b].Number })
		var offset int64
		for j := range segs {
			decodedSize := estimateDecodedSize(segs[j].Bytes)
			segs[j].DecodedFrom = offset
			segs[j].DecodedTo = offset + decodedSize
			offset += decodedSize
			segs[j].MessageID = strings.TrimSpace(segs[j].MessageID)
		}
	}
}

// estimateDecodedSize converts the NZB segment encoded byte count to an
// approximate decoded size. yEnc overhead is ~3% (line-breaks + escape chars),
// so the decoded payload is roughly 97% of the encoded article body.
// The actual size is confirmed by the yEnc =ypart header but is not available
// at parse time; the preflight step may update stored offsets after fetching.
func estimateDecodedSize(encoded int64) int64 {
	if encoded <= 0 {
		return 0
	}
	return int64(float64(encoded) * 0.97)
}

// ParseSubjectFilename extracts the filename from a Usenet post subject
// line, preferring the double-quoted segment (e.g. `"movie.mkv" yEnc
// (1/20)`) and falling back to the first whitespace-delimited field when no
// quotes are present.
//
// Uses the LAST complete quoted pair, not a first-quote-to-last-quote span:
// a common convention repeats the filename in an earlier quoted segment too
// (e.g. `Group presents "movie.mkv" [01/20] - "movie.mkv" yEnc (1/1917)`),
// and spanning from the first opening quote to the last closing quote in
// that case returns everything in between glued together -- poster tag,
// stray quotes, and all -- instead of just the real filename immediately
// before "yEnc".
func ParseSubjectFilename(subject string) string {
	end := strings.LastIndex(subject, "\"")
	if end >= 0 {
		if start := strings.LastIndex(subject[:end], "\""); start >= 0 {
			return subject[start+1 : end]
		}
	}
	fields := strings.Fields(subject)
	if len(fields) == 0 {
		return ""
	}
	return strings.Trim(fields[0], "\"")
}
