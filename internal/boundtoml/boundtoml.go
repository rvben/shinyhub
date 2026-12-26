// Package boundtoml decodes TOML that the server did not write itself, such as
// a manifest in a bundle an app can change while it runs.
//
// The size of such a document says little about what it costs. The decoder
// keeps the full path of every key, so the cost grows with the square of the
// nesting depth: 16 KiB of nested keys takes more than a gigabyte. What it
// costs is therefore estimated before it is decoded, and its nesting is
// limited.
package boundtoml

import (
	"bytes"
	"errors"
	"math"

	"github.com/BurntSushi/toml"
)

// ErrTooComplex reports a document that was not decoded because of what
// decoding it would cost.
var ErrTooComplex = errors.New("too many or too deeply nested keys")

// Decode is toml.Decode for a document whose Cost is at most limit and whose
// arrays and inline tables are nested at most maxNesting deep.
func Decode(data []byte, v any, limit int) (toml.MetaData, error) {
	cost, tooDeep := estimate(data, limit)
	if tooDeep || cost > limit {
		return toml.MetaData{}, ErrTooComplex
	}
	return toml.Decode(string(data), v)
}

// elementCost is what a value costs apart from the path of its key.
const elementCost = 8

// maxNesting is how deep arrays and inline tables can be inside each other. The
// decoder calls itself for each level, which takes far more than a value does
// otherwise. What people and tools write has a few levels.
const maxNesting = 128

// Cost estimates what decoding a document takes: the length of the full path
// of each key, tables on the way to it included, plus a fixed amount for every
// value. It stops counting when it is past limit, which a document nested
// deeper than maxNesting always is. The estimate for a document that is not
// valid TOML covers what the decoder does before it finds that out.
func Cost(data []byte, limit int) int {
	cost, tooDeep := estimate(data, limit)
	if tooDeep {
		if limit == math.MaxInt {
			return limit
		}
		return limit + 1
	}
	return cost
}

func estimate(data []byte, limit int) (cost int, tooDeep bool) {
	var (
		// table is the length of the path in the last table header, outer
		// that of what encloses the current key: the table and the keys of the
		// open inline tables and arrays, whose own lengths are in open.
		table, outer int
		open         []int
		// key is the length of the current key so far. It includes a value
		// that follows the key, which ends before the next key starts.
		key int
		// header is true inside a table header, value after the "=" of a key
		// that is not in an inline table.
		header, value bool
	)
	for i := 0; i < len(data) && cost <= limit; i++ {
		switch c := data[i]; c {
		case ' ', '\t', '\r':
		case '#':
			for i+1 < len(data) && data[i+1] != '\n' {
				i++
			}
		case '\n':
			key = 0
			if len(open) == 0 {
				outer, header, value = table, false, false
			}
		case '"', '\'':
			n := stringLen(data[i:])
			key += n
			i += n - 1
		case '.', '=':
			key++
			cost += outer + key + elementCost
			if c == '=' && len(open) == 0 {
				value = true
			}
		case ',':
			cost += outer + elementCost
			key = 0
		case '[', '{':
			if c == '[' && len(open) == 0 && !value {
				outer, key, header = 0, 0, true
				continue
			}
			if len(open) == maxNesting {
				return cost, true
			}
			cost += outer + key + elementCost
			open = append(open, key)
			outer += key
			key = 0
		case ']', '}':
			if header {
				cost += key + elementCost
				table, header = key+1, false
				continue
			}
			if n := len(open); n > 0 {
				outer -= open[n-1]
				open = open[:n-1]
			}
			key = 0
		default:
			key++
		}
	}
	return cost, false
}

// stringLen returns the length of the string literal data starts with, its
// quotes included.
func stringLen(data []byte) int {
	quote := data[:1]
	triple := bytes.Repeat(quote, 3)
	delim := quote
	if bytes.HasPrefix(data, triple) {
		delim = triple
	}
	for i := len(delim); i < len(data); i++ {
		switch {
		case data[i] == '\\' && quote[0] == '"':
			i++
		case len(delim) == 1 && data[i] == '\n':
			return i
		case bytes.HasPrefix(data[i:], delim):
			i += len(delim)
			// A multi-line string can end with one or two quotes of its own.
			for extra := 0; len(delim) == 3 && extra < 2 && i < len(data) && data[i] == quote[0]; extra++ {
				i++
			}
			return i
		}
	}
	return len(data)
}
