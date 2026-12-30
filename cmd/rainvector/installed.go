// SPDX-License-Identifier: MIT

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
	"github.com/Jasper-Ben/RainVector/internal/forecast"
	"github.com/Jasper-Ben/RainVector/internal/fsutil"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
	"github.com/Jasper-Ben/RainVector/internal/weather"
)

// installedFlags name the weather a command evaluates, which since issue #49 is
// a set rather than a file. Nothing here fetches anything: every payload was put
// there by an explicit refresh from a cache (issues #26 and #9) or written by the
// publisher, and a trip re-pairs nothing on open (ADR 0005: one snapshot reader).
//
// Two ways in, deliberately. `--snapshot` says exactly which payloads this answer
// is built from, which is how a comparison of two candidate files, or a machine
// that keeps its weather somewhere else than the cache directory, says what it
// means. With no flag the command reads what this directory's refresh installed:
// the installed set is the whole point of a combined answer, and a traveler who
// refreshed and then had to name two files to benefit from the second one would
// have refreshed for nothing.
type installedFlags struct {
	Snapshots []string `type:"existingfile" name:"snapshot" help:"An installed snapshot payload (rainvector-snapshot-v1) to evaluate. Repeat for each product; a payload says which product it is, so no flag names them. With no --snapshot, the commands evaluate what refresh installed in --dir."`

	Dir string `type:"path" help:"Directory the refreshed forecasts are read from, the one refresh writes. Defaults to rainvector/knmi inside the OS cache directory. Ignored when --snapshot names the payloads."`
}

// installed is the set a command answers from: the products in the order an
// answer prefers them, each with the freshness limit of its own product, and the
// file its weather came from. A product that is not installed is in here too,
// with no weather behind it, because an answer that cannot say which product was
// missing cannot say what its coverage means (issue #48 criterion 1).
type installed struct {
	products forecast.Combined
	weather  map[string]*decoded
	notes    []string
}

// open reads the installed set the flags name.
func (flags installedFlags) open() (*installed, error) {
	if len(flags.Snapshots) > 0 {
		return flags.named()
	}
	return flags.fromBook()
}

// named opens exactly the payloads the operator pointed at, in the order given.
// Two payloads of the same product is a refusal rather than a choice: the order
// of a combined answer is a claim about which product speaks first, and two of a
// kind would make the answer's silence about the difference into a fact about
// the weather.
func (flags installedFlags) named() (*installed, error) {
	set := &installed{weather: map[string]*decoded{}}
	for _, path := range flags.Snapshots {
		item, err := decodePayload(path)
		if err != nil {
			return nil, err
		}
		if clash, seen := set.weather[item.product.Key]; seen {
			return nil, fmt.Errorf("--snapshot names the %s product twice (%s and %s): one forecast per product, since a combined answer says which of them speaks for a minute and cannot say that of two copies of one product",
				item.product.Key, clash.path, item.path)
		}
		set.weather[item.product.Key] = item
	}
	// The order of a combined answer is its order of preference, and that belongs to
	// the product table rather than to the order flags were typed in: name the model
	// first and the answer would show model rain on minutes the radar can speak for,
	// which is the one thing ADR 0014 refuses (issue #49 criterion 4).
	for _, product := range snapshot.Products {
		item, ok := set.weather[product.Key]
		if !ok {
			continue
		}
		set.products = append(set.products, forecast.Product{
			Name: product.Key, Forecast: item.grid, StaleAfter: product.StaleAfter,
		})
	}
	return set, nil
}

// fromBook is the installed set as this directory's refresh left it: every
// product this build knows, each with the newest payload its book can vouch for.
// A product with nothing installed is named anyway, and a product whose file has
// gone unreadable is named as missing rather than ending the answer the other
// product can still give — the same independence a refresh reports, now on the
// reading side of the same book.
func (flags installedFlags) fromBook() (*installed, error) {
	dir, err := flags.directory()
	if err != nil {
		return nil, err
	}
	book, note := cacheclient.ReadBook(dir)
	set := &installed{weather: map[string]*decoded{}}
	var notes []string
	if note != "" {
		notes = append(notes, note)
	}
	for _, product := range snapshot.Products {
		state, installed := book.NewestUsable(dir, product)
		if !installed {
			set.products = append(set.products, forecast.Product{
				Name: product.Key, StaleAfter: product.StaleAfter,
			})
			continue
		}
		if source, ok := book.SourceOf(product, state.File); ok && book.Active != "" && source != book.Active {
			// Two caches, one answer. The address the command prints is the one
			// selected; this product's weather came from somewhere else, and the
			// answer says so rather than letting that address vouch for weather it
			// never sent (issue #49 criterion 5).
			notes = append(notes, fmt.Sprintf("%s comes from %s, which this answer did not ask; the selected cache is %s",
				product.Key, source, book.Active))
		}
		path := filepath.Join(dir, state.File)
		item, err := decodePayload(path)
		if err != nil {
			// Usable by the book's record and unreadable on disk is the book
			// being newer than the disk: the file was deleted, or rewritten
			// beneath a name that still matches. The other product's weather is
			// still there, so this one is reported rather than fatal.
			notes = append(notes, fmt.Sprintf("the %s forecast this directory installed could not be read (%v); the answer is built from the products that could be",
				product.Key, err))
			set.products = append(set.products, forecast.Product{
				Name: product.Key, StaleAfter: product.StaleAfter,
			})
			continue
		}
		set.products = append(set.products, forecast.Product{
			Name: product.Key, Forecast: item.grid, StaleAfter: product.StaleAfter,
		})
		set.weather[product.Key] = item
	}
	if len(set.weather) == 0 {
		return nil, nothingInstalled(dir, notes)
	}
	set.notes = notes
	return set, nil
}

// printNotes says the observations reading the set noticed on the way. None of
// them is the verdict, which is why they travel beside it.
func (i *installed) printNotes(out io.Writer) {
	for _, note := range i.notes {
		fmt.Fprintf(out, "note: %s\n", note)
	}
}

// directory is where this machine's refreshed forecasts live, the same default a
// refresh writes to: two commands reading and writing different defaults would
// leave a refresh installing weather the trip never sees.
func (flags installedFlags) directory() (string, error) {
	if flags.Dir != "" {
		return flags.Dir, nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("no default directory for refreshed weather: pass --dir (%w)", err)
	}
	return filepath.Join(cache, "rainvector", "knmi"), nil
}

// nothingInstalled is the refusal, with both ways out of it spelled out.
func nothingInstalled(dir string, notes []string) error {
	message := fmt.Sprintf("nothing is installed in %s, so there is no forecast to evaluate: run `rainvector refresh` for a cache's weather, or name a payload already on this machine with --snapshot.", dir)
	for _, note := range notes {
		message += " " + note
	}
	return errors.New(message)
}

// decoded is a forecast read once and then only sampled. Every candidate of a
// comparison reads this one object, so a refresh cannot move the basis of
// comparison partway through (DESIGN.md 6.4). Decoding leaves no file handle
// behind, so it is weather in memory and nothing that needs releasing.
type decoded struct {
	grid    *weather.Grid
	digest  string
	path    string
	product snapshot.Product
}

// decodePayload reads one payload and says which product it is. The payload's own
// checks protect its structure and samples, but only its digest-addressed name can
// tell us it has not been replaced by another valid snapshot (issue #9, ADR 0005),
// and only its own region says which product it is: a flag that named the product
// separately could disagree with the bytes, and the bytes are the evidence.
func decodePayload(path string) (*decoded, error) {
	payload, err := fsutil.ReadLimited(path, snapshot.MaxPayloadBytes)
	if err != nil {
		return nil, err
	}
	digest := snapshot.PayloadDigest(payload)
	name := filepath.Base(path)
	if stated, named := snapshot.PayloadNameDigest(name); named && digest != stated {
		return nil, fmt.Errorf("%s: snapshot digest mismatch: file hashes to %s, name says %s", name, digest, stated)
	}
	opened, err := snapshot.Open(payload)
	if err != nil {
		return nil, err
	}
	product, known := snapshot.ProductForRegion(opened.Region())
	if !known {
		return nil, fmt.Errorf("%s is a snapshot of %s/%s %s, which is not a product this build evaluates: the products are %s",
			name, opened.Region().Provider, opened.Region().Dataset, opened.Region().DatasetVersion, productKeys())
	}
	return &decoded{grid: opened.Weather(), digest: digest, path: path, product: product}, nil
}

// productKeys names the products this build evaluates, for the message that has
// to say which ones those are.
func productKeys() string {
	names := make([]string, 0, len(snapshot.Products))
	for _, product := range snapshot.Products {
		names = append(names, product.Key)
	}
	return strings.Join(names, " and ")
}

// overrideStaleness judges every product against one age, which is what an
// operator asking "what if I had accepted weather this old" asked for.
func (i *installed) overrideStaleness(after time.Duration) {
	for n := range i.products {
		i.products[n].StaleAfter = after
	}
}

// only is the single installed forecast when the set holds exactly one, and nil
// otherwise. A set of one needs no per-product blocks, because its headline lines
// are that product's own figures; a set of two is the case where an aggregate and
// its parts are different facts.
func (i *installed) only() *decoded {
	if len(i.weather) != 1 {
		return nil
	}
	for _, item := range i.weather {
		return item
	}
	return nil
}

// details is what one installed forecast says about its own make-up, which the
// answer prints beside the age rather than inside the metrics. A trip that runs
// past ValidTo is not dry out there, it is uncovered, and the Measured span is the
// one the product fills with rain already fallen rather than rain to come — a
// different claim about those minutes, so the answer names both spans instead of
// letting one describe the whole snapshot (GLOSSARY "Coverage"). The predicted
// span starts at the reference time and not at the first step for that same
// reason.
func (s *decoded) details() forecast.ProductDetails { return s.grid.Details() }

func (s *decoded) printDigest(out io.Writer) {
	fmt.Fprintf(out, "digest=%s\n", s.digest)
}

// printProducts says the answer's products: the headline the aggregate gives, and
// beside it one block per product when there is more than one to tell apart. The
// aggregate lines are the answer's own verdict — the newest reference and its age
// — which is what an answer has always led with; the blocks are the account of who
// spoke for which minutes, which a reader needs most when the two products
// disagree about their own ages (issue #48 criterion 5, issue #49 criterion 6).
//
// A single product gets no blocks: every figure in them is already on the
// headline, and a second copy of a number is not a disclosure.
func printProducts(out io.Writer, reports []forecast.ProductReport, set *installed) {
	for _, report := range reports {
		item := set.weather[report.Product]
		fmt.Fprintf(out, "product=%s", report.Product)
		switch {
		case report.Absent:
			fmt.Fprintf(out, " installed=no stale-after=%s\n", report.StaleAfter)
			continue
		case report.Failure != "":
			fmt.Fprintf(out, " failed=%s\n", report.Failure)
		default:
			fmt.Fprintf(out, " reference=%s age=%s stale-after=%s",
				formatTime(report.ReferenceTime), report.Age, report.StaleAfter)
			if report.Stale {
				fmt.Fprint(out, " stale=yes")
			}
			fmt.Fprintln(out)
		}
		fmt.Fprintf(out, "  covered=%s measured=%s interval=%s", report.Covered, report.Measured, report.Interval)
		if report.CellUnits != "" {
			fmt.Fprintf(out, " cell=%gx%g %s", report.CellSize[0], report.CellSize[1], report.CellUnits)
		}
		fmt.Fprintln(out)
		fmt.Fprintf(out, "  valid=%s..%s\n", formatTime(report.ValidFrom), formatTime(report.ValidTo))
		if !report.MeasuredFrom.IsZero() || !report.MeasuredTo.IsZero() {
			fmt.Fprintf(out, "  measured=%s..%s\n", formatTime(report.MeasuredFrom), formatTime(report.MeasuredTo))
		}
		if item != nil {
			fmt.Fprintf(out, "  snapshot=%s\n", item.path)
			fmt.Fprintf(out, "  digest=%s\n", item.digest)
		}
		for _, line := range report.Provenance {
			fmt.Fprintf(out, "  %s\n", line)
		}
	}
}
