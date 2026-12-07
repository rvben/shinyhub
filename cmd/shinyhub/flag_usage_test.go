package main

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// pflag prints the first back-quoted span of a flag's usage as the name of
// the flag's value, so a back-quoted command example in the usage text turns
// "--name string" into "--name shinyhub use <name>" in --help. A value name
// is one word.
func TestFlagHelpShowsOneWordValueNames(t *testing.T) {
	checked := 0
	var walk func(c *cobra.Command, path string)
	walk = func(c *cobra.Command, path string) {
		check := func(f *pflag.Flag) {
			checked++
			if name, _ := pflag.UnquoteUsage(f); strings.ContainsAny(name, " \t") {
				t.Errorf("%s --%s: --help prints the value name as %q; drop the backquotes from the flag's usage text", path, f.Name, name)
			}
		}
		c.LocalFlags().VisitAll(check)
		for _, sub := range c.Commands() {
			walk(sub, path+" "+sub.Name())
		}
	}
	walk(buildRoot(), "shinyhub")
	if checked < 100 {
		t.Fatalf("only %d flags visited; the walk is not seeing the command tree", checked)
	}
}
