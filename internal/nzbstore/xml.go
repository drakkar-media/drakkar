package nzbstore

import (
	"bytes"
	"encoding/xml"
	"strconv"
)

// ToXML renders the store as an NZB document, including <head> metadata
// (so an embedded archive password survives a round trip).
func (s *Store) ToXML() []byte {
	var b bytes.Buffer
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
	b.WriteString("<!DOCTYPE nzb PUBLIC \"-//newzBin//DTD NZB 1.1//EN\" \"http://www.newzbin.com/DTD/nzb/nzb-1.1.dtd\">\n")
	b.WriteString("<nzb xmlns=\"http://www.newzbin.com/DTD/2003/nzb\">\n")
	if len(s.Head) > 0 {
		b.WriteString(" <head>\n")
		for _, m := range s.Head {
			b.WriteString("  <meta type=\"")
			_ = xml.EscapeText(&b, []byte(m.Type))
			b.WriteString("\">")
			_ = xml.EscapeText(&b, []byte(m.Value))
			b.WriteString("</meta>\n")
		}
		b.WriteString(" </head>\n")
	}
	for _, f := range s.Files {
		b.WriteString(" <file poster=\"")
		_ = xml.EscapeText(&b, []byte(f.Poster))
		b.WriteString("\" date=\"")
		b.WriteString(strconv.FormatInt(f.Date, 10))
		b.WriteString("\" subject=\"")
		_ = xml.EscapeText(&b, []byte(f.Subject))
		b.WriteString("\">\n  <groups>\n")
		for _, g := range f.Groups {
			b.WriteString("   <group>")
			_ = xml.EscapeText(&b, []byte(g))
			b.WriteString("</group>\n")
		}
		b.WriteString("  </groups>\n  <segments>\n")
		for _, seg := range f.Segments {
			b.WriteString("   <segment bytes=\"")
			b.WriteString(strconv.FormatInt(seg.Bytes, 10))
			b.WriteString("\" number=\"")
			b.WriteString(strconv.Itoa(seg.Number))
			b.WriteString("\">")
			_ = xml.EscapeText(&b, []byte(seg.ID))
			b.WriteString("</segment>\n")
		}
		b.WriteString("  </segments>\n </file>\n")
	}
	b.WriteString("</nzb>\n")
	return b.Bytes()
}
