// SPDX-License-Identifier: MIT

package main

import (
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
)

// printCacheAnswer says in the CLI's voice what a cache refresh answered
// with: the verb, the snapshot that answer describes, and where the record of
// it lives. The rules behind the verb belong to cacheclient, which both this
// command and the Android binding call; this function only speaks.
func printCacheAnswer(verb string, out io.Writer, dir string, state cacheclient.State) {
	if state.File == "" {
		fmt.Fprintf(out, "%s: nothing is installed yet\n", verb)
		return
	}
	fmt.Fprintf(out, "%s snapshot reference=%s age=%s\n", verb, formatTime(state.Reference),
		wallClock().Sub(state.Reference).Truncate(time.Second))
	fmt.Fprintf(out, "snapshot=%s\n", filepath.Join(dir, state.File))
	if state.Revision != "" {
		fmt.Fprintf(out, "source=%s published=%s\n", state.Revision, formatTime(state.PublishedAt))
	}
	fmt.Fprintf(out, "valid=%s..%s\n", formatTime(state.ValidFrom), formatTime(state.ValidTo))
	fmt.Fprintf(out, "cache=%s\n", filepath.Join(dir, cacheclient.StateName))
}

// printNotes says the observations a refresh noticed on its way to its
// verdict, one to a line. They travel with the answer rather than inside it,
// because none of them is the verdict.
func printNotes(out io.Writer, notes []string) {
	for _, note := range notes {
		fmt.Fprintf(out, "note: %s\n", note)
	}
}
