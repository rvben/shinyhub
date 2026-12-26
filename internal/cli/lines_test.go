package cli

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// longLine is longer than any fixed line buffer a reader might use by default.
var longLine = strings.Repeat("x", 300_000)

func TestFollowingARunShowsALineOfAnyLength(t *testing.T) {
	for _, args := range [][]string{
		{"schedule", "run", "demo", "job", "--follow", "-o", "table"},
		{"schedule", "logs", "demo", "job", "--run", "9", "--follow", "-o", "table"},
		{"schedule", "logs", "demo", "job", "--run", "9", "-o", "table"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			scheduleTestServer(t, map[string]http.HandlerFunc{
				"GET /api/apps/demo/schedules": func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprint(w, `{"items":[{"id":7,"name":"job","enabled":true}]}`)
				},
				"POST /api/apps/demo/schedules/7/run": func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprint(w, `{"run_id":9}`)
				},
				"GET /api/apps/demo/schedules/7/runs/9/logs": func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("follow") != "true" {
						fmt.Fprintf(w, "%s\nafter\n", longLine)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "id: 1\ndata: %s\n\n: heartbeat\n\nid: 2\ndata: after\n\nevent: complete\ndata:\n\n", longLine)
				},
				"GET /api/apps/demo/schedules/7/runs/9": func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprint(w, `{"status":"succeeded","exit_code":0}`)
				},
			})
			out, err := execCLI(t, args...)
			if err != nil {
				t.Fatalf("a succeeded run is reported as failed: %v", err)
			}
			if out != longLine+"\nafter\n" {
				t.Fatalf("output is not the run's two lines: %d bytes, end %q", len(out), out[max(0, len(out)-40):])
			}
		})
	}
}

func TestAppsLogsShowALineOfAnyLength(t *testing.T) {
	for _, mode := range []string{"--follow", "--no-follow"} {
		t.Run(mode, func(t *testing.T) {
			setupCLITestHandler(t, func(w http.ResponseWriter, r *http.Request) {
				if mode == "--no-follow" {
					fmt.Fprintf(w, "%s\nafter\n", longLine)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: %s\n\n: heartbeat\n\ndata: after\n\n", longLine)
			})
			out, _, err := execCLISplit(t, "apps", "logs", "demo", mode, "-o", "table")
			if err != nil {
				t.Fatal(err)
			}
			if out != longLine+"\nafter\n" {
				t.Fatalf("output is not the app's two lines: %d bytes, end %q", len(out), out[max(0, len(out)-40):])
			}
		})
	}
}

// The tail shown with a failed deploy ends with the error the app stopped on,
// also when an earlier line was long.
func TestLogTailContinuesBehindALongLine(t *testing.T) {
	got := parsePlainLines(strings.NewReader("start\n"+longLine+"\n\nTraceback\nKeyError\n"), 2)
	if !slices.Equal(got, []string{"Traceback", "KeyError"}) {
		t.Fatalf("tail = %.80q, want the last two lines", got)
	}
}

func TestEachLine(t *testing.T) {
	broken := errors.New("connection reset")
	for _, tc := range []struct {
		name string
		in   io.Reader
		want []string
		err  error
	}{
		{"line endings", strings.NewReader("a\r\n\nb\n"), []string{"a", "", "b"}, nil},
		{"last line without an ending", strings.NewReader("a\nb"), []string{"a", "b"}, nil},
		{"empty", strings.NewReader(""), nil, nil},
		{"broken off", io.MultiReader(strings.NewReader("a\npart"), errorReader{broken}), []string{"a", "part"}, broken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			err := eachLine(tc.in, func(line string) { got = append(got, line) })
			if !slices.Equal(got, tc.want) || !errors.Is(err, tc.err) {
				t.Fatalf("lines %q, error %v; want %q, %v", got, err, tc.want, tc.err)
			}
		})
	}
}

type errorReader struct{ err error }

func (r errorReader) Read([]byte) (int, error) { return 0, r.err }
