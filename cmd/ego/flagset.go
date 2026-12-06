package main

import (
	"flag"
	"fmt"
	"strings"
)

// newFlagSet is flag.NewFlagSet whose usage text never shows the default of a flag that can hold a secret. Many
// defaults come from the environment (as the session secret and OTLP token once did), and the usage text is printed on any
// mistyped flag, into the pod's log.
func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage of %s:\n", name)
		hidden := map[*flag.Flag]string{}
		fs.VisitAll(func(f *flag.Flag) {
			if sensitiveFlag(f.Name) {
				hidden[f] = f.DefValue
				f.DefValue = ""
			}
		})
		fs.PrintDefaults()
		for f, v := range hidden {
			f.DefValue = v
		}
	}
	return fs
}

// sensitiveFlag is true for a flag whose value may be a secret.
func sensitiveFlag(name string) bool {
	for _, w := range []string{"secret", "token", "password", "key", "credential"} {
		if strings.Contains(name, w) {
			return true
		}
	}
	return false
}
