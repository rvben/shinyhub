package proxy

import "strings"

const sessionPathSegment = "/session/"

// maskSessionIDs replaces the segment after every /session/ in path. Shiny for
// Python and Shiny for R serve a session's downloads, uploads and dynamic
// routes under /session/<id>/, where knowing the id is what grants access.
func maskSessionIDs(path string) string {
	var out strings.Builder
	for {
		before, after, found := strings.Cut(path, sessionPathSegment)
		out.WriteString(before)
		if !found {
			return out.String()
		}
		out.WriteString(sessionPathSegment)
		id, _, _ := strings.Cut(after, "/")
		if id != "" {
			out.WriteString("{id}")
		}
		// The slash after the id stays in path, so /session/a/session/b masks
		// both.
		path = after[len(id):]
	}
}
