// SPDX-License-Identifier: MIT

package mobile

import (
	"fmt"
	"strings"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
	"github.com/Jasper-Ben/RainVector/internal/forecast"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// The combined forecast on a phone reads the same installed set the CLI
// reads: every product this build knows, each from the selected cache's own
// record, each answering for the minutes it can and naming itself when it
// cannot (issue #50 criterion 4, ADR 0014). Which minute belongs to which
// product is the core's rule, not this file's; what lives here is the set the
// rule is handed and the JSON face that states its verdicts.

// installedProduct is what the selected source left in this directory for
// one product, and whatever could be read of it.
type installedProduct struct {
	product snapshot.Product
	// state is that cache's own record: a directory holding another
	// operator's snapshot still says nothing is installed for this one
	// (issue #1 story 40, issue #17 criterion 3).
	state cacheclient.State
	// opened is the payload behind the record, or nil when nothing was ever
	// installed or the record's file could not be read.
	opened *snapshot.Snapshot
	// failure says why a record's file could not be read, and is empty
	// whenever opened is not nil.
	failure string
}

// installedSet is every product this build knows, in the order an answer
// prefers them, as one cache's records describe them.
type installedSet []installedProduct

// installedForSource reads every product this build knows from the selected
// source's records alone. A product whose file has gone unreadable is named
// as such in the notes rather than ending the answer the other product can
// still give — the same independence a refresh reports, on the reading side
// of the same book (issue #48 criterion 1, issue #49 criterion 3).
func installedForSource(dir, base string) (installedSet, []string) {
	book, bookErr := cacheclient.ReadBook(dir)
	var notes []string
	if bookErr != nil {
		notes = append(notes, bookErr.Error())
	}
	products := make(installedSet, 0, len(snapshot.Products))
	for _, product := range snapshot.Products {
		one := installedProduct{product: product, state: book.Record(base, product)}
		if one.state.File != "" {
			opened, err := openInstalled(dir, one.state)
			if err != nil {
				one.failure = err.Error()
				notes = append(notes, fmt.Sprintf(
					"the %s forecast this directory holds could not be read (%s); the answer is built from the products that could be",
					product.Key, one.failure))
			} else {
				one.opened = opened
			}
		}
		products = append(products, one)
	}
	return products, notes
}

func (products installedSet) anyInstalled() bool {
	for _, one := range products {
		if one.state.File != "" {
			return true
		}
	}
	return false
}

func (products installedSet) anyReadable() bool {
	for _, one := range products {
		if one.opened != nil {
			return true
		}
	}
	return false
}

// unreadable names the products a record claims and the disk cannot show,
// for the refusal that has to say which ones.
func (products installedSet) unreadable() []string {
	var names []string
	for _, one := range products {
		if one.state.File != "" && one.opened == nil {
			names = append(names, fmt.Sprintf("the %s forecast cannot be read (%s)", one.product.Key, one.failure))
		}
	}
	return names
}

// combined is the answer's weather input in the order an answer prefers it,
// a product nobody installed named by nothing but its own name and limit —
// stated, never hidden (issue #48 criterion 1).
func (products installedSet) combined() forecast.Combined {
	set := make(forecast.Combined, 0, len(products))
	for _, one := range products {
		item := forecast.Product{Name: one.product.Key, StaleAfter: one.product.StaleAfter}
		if one.opened != nil {
			item.Forecast = one.opened
		}
		set = append(set, item)
	}
	return set
}

// digests identifies the payloads an answer could read its weather from, in
// the order the products are preferred: the app checks one comparison against
// the next so a row is never asked a question the wrong weather would answer
// (issue #15 criterion 2, issue #50 criterion 5). A record whose bytes the
// disk no longer answers for contributes no digest — its payload is not part
// of any answer's weather, and counting it would let a comparison survive the
// loss of a product its candidates leaned on.
func (products installedSet) digests() string {
	var held []string
	for _, one := range products {
		if one.opened != nil && one.state.Digest != "" {
			held = append(held, one.state.Digest)
		}
	}
	return strings.Join(held, "+")
}

// statuses is the weather panel: what this machine holds of each product,
// each aged against its own limit, stated without asking anybody anything.
func (products installedSet) statuses(now time.Time) []any {
	list := make([]any, 0, len(products))
	for _, one := range products {
		object := productIdentity(one)
		if one.opened != nil {
			fillFacts(object, one.opened, now, one.product.StaleAfter)
			object["provenance"] = one.opened.Provenance()
		}
		list = append(list, object)
	}
	return list
}

// answers merges an answer's per-product reports into the product blocks the
// app renders: the core's verdict per product (age, freshness, the minutes
// it spoke for, its interval and resolution, its own attribution), beside
// the record facts — file, digest, whose cache the bytes came from — that a
// report has no reason to carry.
func (products installedSet) answers(reports []forecast.ProductReport) []any {
	byName := make(map[string]forecast.ProductReport, len(reports))
	for _, report := range reports {
		byName[report.Product] = report
	}
	list := make([]any, 0, len(products))
	for _, one := range products {
		object := productIdentity(one)
		report, reported := byName[one.product.Key]
		switch {
		case reported && !report.Absent && one.opened != nil:
			object["reference"] = formatInstant(report.ReferenceTime)
			object["ageSeconds"] = int64(report.Age / time.Second)
			object["staleAfterSeconds"] = int64(report.StaleAfter / time.Second)
			object["stale"] = report.Stale
			object["coveredSeconds"] = int64(report.Covered / time.Second)
			object["measuredSeconds"] = int64(report.Measured / time.Second)
			fillDetails(object, report.ProductDetails)
			object["provenance"] = report.Provenance
			if report.Failure != "" {
				object["failure"] = report.Failure
			}
		case one.state.File != "":
			// A record with no readable forecast behind it: installed, and
			// unable to speak — named as a failure rather than as the short
			// coverage figure it otherwise leaves behind (issue #48 criterion 3).
			object["usable"] = false
			failure := one.failure
			if failure == "" {
				failure = report.Failure
			}
			object["failure"] = failure
		}
		list = append(list, object)
	}
	return list
}

// productIdentity is what a product's block knows about itself whatever the
// answer found in it.
func productIdentity(one installedProduct) map[string]any {
	object := map[string]any{"product": one.product.Key}
	if one.state.File == "" {
		object["installed"] = false
		return object
	}
	object["installed"] = true
	object["file"] = one.state.File
	if one.state.Digest != "" {
		object["digest"] = one.state.Digest
	}
	if one.state.Base != "" {
		object["base"] = one.state.Base
	}
	if !one.state.Expires.IsZero() {
		object["expires"] = formatInstant(one.state.Expires)
	}
	if one.opened == nil {
		object["usable"] = false
		object["reason"] = one.failure
	}
	return object
}

// fillFacts says what a payload answers about itself at one instant, aged
// against one limit: downloading an old forecast never makes it newly
// issued, and no product is judged by another's clock (issue #1 story 26,
// issue #48 criterion 1).
func fillFacts(object map[string]any, opened *snapshot.Snapshot, now time.Time, staleAfter time.Duration) {
	reference := opened.ReferenceTime()
	age := now.Sub(reference)
	object["reference"] = formatInstant(reference)
	object["ageSeconds"] = int64(age / time.Second)
	object["staleAfterSeconds"] = int64(staleAfter / time.Second)
	object["stale"] = age > staleAfter
	fillDetails(object, opened.Details())
}

// fillDetails states a product's own make-up — interval, resolution, both
// spans — because the two products do not share them, and quoting the
// nowcast's five minutes for a model's hour would claim a precision the
// forecast does not have (issue #48 criterion 5).
func fillDetails(object map[string]any, details forecast.ProductDetails) {
	if !details.ValidFrom.IsZero() {
		object["validFrom"] = formatInstant(details.ValidFrom)
	}
	if !details.ValidTo.IsZero() {
		object["validTo"] = formatInstant(details.ValidTo)
	}
	if !details.MeasuredFrom.IsZero() {
		object["measuredFrom"] = formatInstant(details.MeasuredFrom)
		object["measuredTo"] = formatInstant(details.MeasuredTo)
	}
	if details.Interval != 0 {
		object["intervalSeconds"] = int64(details.Interval / time.Second)
	}
	if details.CellUnits != "" {
		object["cellSize"] = []any{details.CellSize[0], details.CellSize[1]}
		object["cellUnits"] = details.CellUnits
	}
}

// foldProducts is one view of every candidate's reports, which is what a
// window needs to say whether any of its trips had to lean on old weather:
// a product counts as having spoken if any candidate's minutes were answered
// with it (the CLI's fold, in the same words for the same reason).
func foldProducts(candidates []forecast.CandidateDeparture) []forecast.ProductReport {
	var folded []forecast.ProductReport
	at := map[string]int{}
	for _, candidate := range candidates {
		for _, report := range candidate.Result.Products {
			index, seen := at[report.Product]
			if !seen {
				index = len(folded)
				at[report.Product] = index
				folded = append(folded, report)
				continue
			}
			folded[index].Covered += report.Covered
			folded[index].Measured += report.Measured
			if folded[index].Failure == "" {
				folded[index].Failure = report.Failure
			}
		}
	}
	return folded
}

// leanedOnStale is the answer's own verdict, in ADR 0014's sense: "stale"
// describes the minutes that had to fall back on an old product, not the
// mere existence of one, so a product that answered nothing is disclosed in
// its own block and does not age the headline.
func leanedOnStale(reports []forecast.ProductReport) bool {
	for _, report := range reports {
		if !report.Absent && report.Stale && report.Covered > 0 {
			return true
		}
	}
	return false
}
