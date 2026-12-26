package cli

import (
	"bufio"
	"errors"
	"io"
	"strings"
)

// eachLine calls fn with every line of r, without its line ending. Log output
// has no longest line: one JSON record or data dump can be megabytes, so a line
// of any length is delivered whole. A last line without an ending is delivered
// too, also when reading then fails.
func eachLine(r io.Reader, fn func(line string)) error {
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadString('\n')
		if err == nil || line != "" {
			fn(strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r"))
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// eachEventLine calls fn with the text of every data line in the server-sent
// event stream r. Comments (heartbeats), other fields and the event that marks
// the end of a run carry no log output.
func eachEventLine(r io.Reader, fn func(line string)) error {
	event := ""
	return eachLine(r, func(line string) {
		if line == "" {
			event = ""
			return
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			event = value
		case "data":
			if event != "complete" {
				fn(value)
			}
		}
	})
}
