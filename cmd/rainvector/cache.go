// SPDX-License-Identifier: MIT

package main

import (
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
)

// printCacheAnswer says in the CLI's voice what a cache refresh answered with for
// one product: the verb, the product it is about, and the snapshot that answer
// describes. The rules behind the verb belong to cacheclient, which both this
// command and the Android binding call; this function only speaks.
//
// The product is named on the answer's own line rather than in a line of its own,
// so that the block a reader sees for a product begins with what happened to that
// product. One refresh now answers for two of them, and the record that names both
// is stated once by the caller rather than twice by each block.
func printCacheAnswer(verb, product string, out io.Writer, dir string, state cacheclient.State) {
	if state.File == "" {
		fmt.Fprintf(out, "%s %s: nothing is installed yet\n", verb, product)
		return
	}
	fmt.Fprintf(out, "%s %s snapshot reference=%s age=%s\n", verb, product, formatTime(state.Reference),
		wallClock().Sub(state.Reference).Truncate(time.Second))
	fmt.Fprintf(out, "snapshot=%s\n", filepath.Join(dir, state.File))
	if state.Revision != "" {
		fmt.Fprintf(out, "source=%s published=%s\n", state.Revision, formatTime(state.PublishedAt))
	}
	fmt.Fprintf(out, "valid=%s..%s\n", formatTime(state.ValidFrom), formatTime(state.ValidTo))
}

// printNotes says the observations a refresh noticed on its way to its
// verdict, one to a line. They travel with the answer rather than inside it,
// because none of them is the verdict.
func printNotes(out io.Writer, notes []string) {
	for _, note := range notes {
		fmt.Fprintf(out, "note: %s\n", note)
	}
}
