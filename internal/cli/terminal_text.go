package cli

import (
	"strings"

	"github.com/rivo/uniseg"
)

// isANSIFinal reports whether r ends an escape sequence. Every sequence this
// package emits is a CSI ending in a letter.
func isANSIFinal(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

// truncateVisible treats a missing viewport width as unbounded. A label
// inside a bounded row can have zero remaining cells and must fit there.
func truncateVisible(line string, width int, ellipsis string) string {
	if width <= 0 {
		return line
	}
	return clipToCells(line, width, ellipsis)
}

// Measure grapheme clusters, including emoji presentation selectors and joined
// sequences. Code-point widths can underestimate a row and break cursor tracking.
func visibleWidth(text string) int {
	if !strings.Contains(text, "\x1b") {
		return uniseg.StringWidth(text)
	}
	// Strip colors before measuring so a style change inside a grapheme
	// doesn't split it into multiple cells.
	var plain strings.Builder
	plain.Grow(len(text))
	escape := false
	for _, r := range text {
		if escape {
			if isANSIFinal(r) {
				escape = false
			}
			continue
		}
		if r == '\x1b' {
			escape = true
			continue
		}
		plain.WriteRune(r)
	}
	return uniseg.StringWidth(plain.String())
}

// clipToCells keeps whole graphemes and marks a cut with an ellipsis.
// Close any terminal styling so the next row starts with a clean slate.
func clipToCells(text string, cells int, ellipsis string) string {
	if cells <= 0 {
		return ""
	}
	if visibleWidth(text) <= cells {
		return text
	}
	limit := max(0, cells-uniseg.StringWidth(ellipsis))
	var out strings.Builder
	out.Grow(min(cells, len(text)))
	used, painted := 0, strings.Contains(text, "\x1b")
	for len(text) > 0 {
		if text[0] == '\x1b' {
			end := 1
			for end < len(text) && !isANSIFinal(rune(text[end])) {
				end++
			}
			if end < len(text) {
				end++
			}
			out.WriteString(text[:end])
			text = text[end:]
			continue
		}
		end := strings.IndexByte(text, '\x1b')
		if end < 0 {
			end = len(text)
		}
		graphemes := uniseg.NewGraphemes(text[:end])
		for graphemes.Next() {
			if used+graphemes.Width() > limit {
				out.WriteString(ellipsis)
				if painted {
					out.WriteString(ansiReset)
				}
				return out.String()
			}
			used += graphemes.Width()
			out.WriteString(graphemes.Str())
		}
		text = text[end:]
	}
	return out.String()
}
