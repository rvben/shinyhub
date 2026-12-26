package htmlpage

import (
	"strings"
	"testing"
)

// The marker | is the expected offset; a page without one has no such tag.
func checkOffset(t *testing.T, find func([]byte) int, marked string) {
	t.Helper()
	want := strings.IndexByte(marked, '|')
	page := strings.Replace(marked, "|", "", 1)
	if got := find([]byte(page)); got != want {
		t.Errorf("%s: offset %d, want %d", marked, got, want)
	}
}

func TestBodyEnd(t *testing.T) {
	for _, page := range []string{
		"<html><body>x|</body></html>",
		"<HTML><BODY>x|</BODY >\n</HTML >\n",
		"<body>x|</body>",
		"<body>x|</body><!-- built by a tool -->",
		"<body>x|</body><head></head>",
		"<body>a</body>b|</body></html>",
		`<body>x|</body><script>var tail = "</body>";</script></html>`,
		`<body><script>var tail = "</body></html>";</script>`,
		`<body><script>popup.write("<body></body></html>")</script>x`,
		"<body>x<!-- </body> -->",
		`<body><p title="</body>">x</p>`,
		"<body><textarea></body></textarea>",
		"<body><svg><title/><style/></svg>x|</body><!-- end -->",
		`<body><iframe src="report.html"/></body></html>`,
		"<body>x<!-- old footer </body></html>",
		"<body><textarea>x</body></html>",
		"<body><script>x</body></html>",
		"<body>x</bodyguard>",
		"<body>unclosed",
		"no tags",
		"",
	} {
		checkOffset(t, BodyEnd, page)
	}
}

func TestHeadEnd(t *testing.T) {
	for _, page := range []string{
		"<html><head>|</head><body></body></html>",
		"<HEAD><TITLE>x</TITLE>|</HEAD >",
		`<head>|</head><body><script>popup.write("<head></head>")</script></body>`,
		`<head><script>var s = "</head>";</script>|</head><body></body>`,
		"<head><!-- </head> -->|</head>",
		"<body>x</body><head>|</head>",
		`<body><script>popup.write("<head></head>")</script></body>`,
		"<header></header>",
		"<body>no head</body>",
	} {
		checkOffset(t, HeadEnd, page)
	}
}
