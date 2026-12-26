// Package htmlpage finds the places in an HTML page where ShinyHub may insert
// markup without parsing the page into a tree or changing any other byte.
package htmlpage

import (
	"bytes"

	xhtml "golang.org/x/net/html"
)

// HeadEnd returns the offset of the end tag that closes the document's head,
// or -1 when the page has none.
func HeadEnd(page []byte) int {
	last := LastTag(page, "</head")
	if last < 0 {
		return -1
	}
	return endTag(page, "head", last, true)
}

// BodyEnd returns the offset of the page's last body end tag, or -1 when the
// page has none. The text "</body>" inside a script, a comment or an attribute
// is not a tag: markup inserted there would land in the app's own code.
func BodyEnd(page []byte) int {
	last := LastTag(page, "</body")
	if last < 0 {
		return -1
	}
	return endTag(page, "body", last, false)
}

// LastTag returns the offset of the last text in page that starts like the tag
// prefix, such as "<title", in any case. It is only a lexical filter and skips
// plain text in bulk; a caller that must know whether the text is a tag still
// has to tokenize the page.
func LastTag(page []byte, prefix string) int {
	for end := len(page); end > 0; {
		i := bytes.LastIndexByte(page[:end], '<')
		if i < 0 {
			return -1
		}
		if len(page)-i >= len(prefix) && bytes.EqualFold(page[i:i+len(prefix)], []byte(prefix)) {
			return i
		}
		end = i
	}
	return -1
}

// endTag returns the offset of the first or last end tag called name that
// starts no later than last, or -1.
func endTag(page []byte, name string, last int, first bool) int {
	z := xhtml.NewTokenizer(bytes.NewReader(page))
	found, offset, foreign := -1, 0, 0
	for offset <= last {
		typ := z.Next()
		at := offset
		offset += len(z.Raw())
		if typ == xhtml.ErrorToken {
			break
		}
		if typ != xhtml.StartTagToken && typ != xhtml.EndTagToken && typ != xhtml.SelfClosingTagToken {
			continue
		}
		raw, _ := z.TagName()
		tag := string(raw)
		switch typ {
		case xhtml.StartTagToken:
			if tag == "svg" || tag == "math" {
				foreign++
			}
		case xhtml.SelfClosingTagToken:
			// <title/> and <style/> are complete elements inside SVG. The
			// tokenizer would otherwise read the rest of the page as their text.
			if foreign > 0 {
				z.NextIsNotRawText()
			}
		case xhtml.EndTagToken:
			if (tag == "svg" || tag == "math") && foreign > 0 {
				foreign--
			}
			if tag == name {
				found = at
				if first {
					return found
				}
			}
		}
	}
	return found
}
