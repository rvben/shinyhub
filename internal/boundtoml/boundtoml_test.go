package boundtoml

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// pathBytes is the total length of the paths the decoder kept for data, or -1
// when it does not accept data.
func pathBytes(data []byte) int {
	var v map[string]any
	meta, err := toml.Decode(string(data), &v)
	if err != nil {
		return -1
	}
	n := 0
	for _, key := range meta.Keys() {
		n += len(strings.Join(key, "."))
	}
	return n
}

// accepted holds documents of every shape the decoder accepts. In them, K
// stands for a key long enough to stand out from the fixed cost of a value.
var accepted = expandKeys(map[string]string{
	"empty":               "",
	"plain":               "Ka = 1\nKb = 'x'\n",
	"dotted":              "Ka.Kb.Kc.Kd = 1\n",
	"table":               "[Ka.Kb.Kc]\nKd = 1\nKe = 2\n",
	"array of tables":     "[[Ka.Kb]]\nKc = 1\n[[Ka.Kb]]\nKc = 1\n",
	"quoted keys":         "['Ka.Kb'.\"Kc\\\"]\"]\n\"K=\" = 1\n'K#' = 2\n",
	"empty key":           "\"\" = 1\n[Ka]\n\"\" = 1\nKb = 1\n",
	"inline":              "Ka = {Kb = {Kc.Kd = [{Ke = 1}, {Ke = 2}], Kf = 1}, Kg = 1}\n",
	"inline lines":        "Ka = {\n Kb = 1, # }\n Kc = {Kd = 1},\n Ke = 1\n}\n",
	"array lines":         "[K]\nKa = [ # ]\n [1, 2], # [\n [{Kb = 1}],\n]\nKc = 1\n",
	"brackets in strings": "[K]\nKa = \"]}\\\"[{\"\nKb = '[{\"'\nKc = {Kd = \"}\", Ke = 1}\n",
	"multi-line":          "[K]\nKa = \"\"\"\n[x]\n\\\"\"\"\\\\\"\"\"\nKb = '''\n[y]\n''\\'''\nKc = 1\n",
	"quotes at the end":   "[K]\nKa = \"\"\"x\"\"\"\"\"\nKb = '''x'''''\nKc = \"\"\"\"\"\"\nKd = ''\nKe = 1\nKf = 1\nKg = 1\n",
	"escaped quotes":      "[K]\nKa = \"\"\"x\\\"\"\"\"\nKb = 1\n",
	"key after quotes":    "Ka = {Kb = \"\"\"x\"\"\"\", Kc = 1, Kd = '''x'''', Ke = 1, Kf = 1, Kg = 1}\n",
	"key after a table":   "[K]\nKa = {Kb = {}, Kc = 1, Kd = [], Ke = 1, Kf = 1, Kg = 1}\n",
	"quotes in comments":  "[K] # '''\nKa = 1 # \"\"\"\nKb = 1\nKc = 1\n",
	"byte order mark":     "\xef\xbb\xbf[Ka.Kb]\nKc = 1\n",
	"utf-16 mark":         "\xff\xfe[Ka.Kb]\nKc = 1\n",
	"crlf":                "[Ka.Kb] # x\r\nKc = 1\r\nKd = \"\"\"\r\n\\\r\n\"\"\"\r\nKe = 1\r\n",
	"values with dots":    "[Ka]\nKb = 1.5\nKc = 1979-05-27T07:32:00.5Z\nKd = [1.5, inf, -nan]\n",
})

func expandKeys(docs map[string]string) map[string]string {
	for name, doc := range docs {
		docs[name] = strings.ReplaceAll(doc, "K", strings.Repeat("K", 200))
	}
	return docs
}

func TestCostCoversEveryKey(t *testing.T) {
	for name, doc := range accepted {
		t.Run(name, func(t *testing.T) {
			kept := pathBytes([]byte(doc))
			if kept < 0 {
				t.Fatalf("the decoder does not accept %q", doc)
			}
			if cost := Cost([]byte(doc), math.MaxInt); cost < kept {
				t.Errorf("Cost(%q) = %d, but its keys take %d", doc, cost, kept)
			}
		})
	}
}

// A table costs the same wherever it is in the document, so the cost of a long
// manifest grows with its length.
func TestCostOfTablesAddsUp(t *testing.T) {
	var doc string
	var sum int
	for _, table := range []string{
		"[ka.kb] # [x.y]\nkc = 1\n",
		"[[kd.ke]]\nkf = {kg = [1, 2]}\n",
		"['k h'.ki]\nkj = [\n  {kk = \"[\"},\n]\n",
	} {
		doc += table
		sum += Cost([]byte(table), math.MaxInt)
	}
	if cost := Cost([]byte(doc), math.MaxInt); cost != sum {
		t.Errorf("Cost(%q) = %d, want %d, the sum for its tables", doc, cost, sum)
	}
}

// What the estimate takes for a string must be what the decoder takes for one:
// otherwise a document could hide its keys from the estimate.
func FuzzCostCoversEveryKey(f *testing.F) {
	for _, doc := range accepted {
		f.Add([]byte(doc))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 4<<10 {
			return
		}
		if kept, cost := pathBytes(data), Cost(data, math.MaxInt); cost < kept {
			t.Errorf("Cost(%q) = %d, but its keys take %d", data, cost, kept)
		}
	})
}

func TestDecodeRefusesWhatCostsTooMuch(t *testing.T) {
	const limit = 1 << 20
	long := strings.Repeat("k", 32<<10)
	docs := map[string]string{
		"dotted key":        strings.Repeat("a.", 8<<10) + "a = 1\n",
		"table header":      "[" + strings.Repeat("a.", 8<<10) + "a]\n",
		"inline tables":     "a = " + strings.Repeat("{a = ", 4<<10) + "1" + strings.Repeat("}", 4<<10) + "\n",
		"below a long name": "[" + long + "]\n" + manyKeys(64),
		"in a long name":    long + " = {" + strings.ReplaceAll(manyKeys(64), "\n", ", ") + "z = 1}\n",
		"many keys":         manyKeys(200 << 10),
		"many elements":     "a = [" + strings.Repeat("{},", 200<<10) + "]\n",
		"nested arrays":     "a = " + strings.Repeat("[", 1<<10) + strings.Repeat("]", 1<<10) + "\n",
	}
	for name, doc := range docs {
		t.Run(name, func(t *testing.T) {
			var v map[string]any
			if _, err := Decode([]byte(doc), &v, limit); !errors.Is(err, ErrTooComplex) {
				t.Errorf("Decode = %v, want ErrTooComplex", err)
			}
		})
	}
}

func TestDecodeNestingLimit(t *testing.T) {
	shapes := map[string]func(int) string{
		"arrays": func(depth int) string {
			return "a = " + strings.Repeat("[", depth) + strings.Repeat("]", depth) + "\n"
		},
		"inline tables": func(depth int) string {
			return "a = " + strings.Repeat("{b = ", depth) + "1" + strings.Repeat("}", depth) + "\n"
		},
	}
	for name, doc := range shapes {
		for _, depth := range []int{1, maxNesting, maxNesting + 1} {
			var v map[string]any
			_, err := Decode([]byte(doc(depth)), &v, 1<<20)
			if depth <= maxNesting && err != nil {
				t.Errorf("%s at depth %d: Decode = %v, want success", name, depth, err)
			}
			if depth > maxNesting && !errors.Is(err, ErrTooComplex) {
				t.Errorf("%s at depth %d: Decode = %v, want ErrTooComplex", name, depth, err)
			}
		}
		var v map[string]any
		if _, err := Decode([]byte(doc(maxNesting+1)), &v, math.MaxInt); !errors.Is(err, ErrTooComplex) {
			t.Errorf("%s at depth %d with no cost limit: Decode = %v, want ErrTooComplex", name, maxNesting+1, err)
		}
	}
}

func TestDecodeAcceptsLongValues(t *testing.T) {
	doc := "[app.env]\n"
	for i := range 100 {
		doc += fmt.Sprintf("KEY_%d = '''%s'''\n", i, strings.Repeat("{a.b=[1,\n", 7<<10))
	}
	var v struct {
		App struct{ Env map[string]string }
	}
	if _, err := Decode([]byte(doc), &v, 1<<20); err != nil {
		t.Fatal(err)
	}
	if len(v.App.Env) != 100 {
		t.Errorf("decoded %d keys, want 100", len(v.App.Env))
	}
}

func manyKeys(n int) string {
	var doc strings.Builder
	for i := range n {
		fmt.Fprintf(&doc, "k%x = 1\n", i)
	}
	return doc.String()
}
