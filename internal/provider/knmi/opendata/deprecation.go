// SPDX-License-Identifier: MIT

package opendata

import (
	"slices"
	"sync"
	"time"
)

// DeprecationHeader is the response header KNMI carries a product's retirement
// notice in: text naming what is being withdrawn and, when KNMI has said one, by
// when
// (https://developer.dataplatform.knmi.nl/deprecation-radar-forecast-1-0).
const DeprecationHeader = "X-KNMI-Deprecation"

// DeprecationLog is what a cache keeps of that header: the last statement it was
// given, and how many answers it read to find out.
//
// It exists because a dataset can be retired while it keeps working. The census
// that verified the longer-range product read the header on every listing
// response for nine months and counted what it saw
// (docs/feasibility/knmi-longer-range-forecast.md, "Obligations"): the absence of
// a notice in one's own traffic is the current state of the product, never a
// standing one, and a cache that stopped looking would report "no notice" from
// stale evidence. The count is what tells those two apart — sixty answers read in
// the last hour with no notice means something, and zero answers read means the
// client has not been asking.
//
// A log is safe for concurrent use, which is what lets one client serve the
// nowcast loop and the model loop at the same time.
type DeprecationLog struct {
	mu         sync.Mutex
	statement  string
	seenAt     time.Time
	statements []string
	answers    int64
	flagged    int64
}

// The distinct notices a log remembers are never capped, and that is a decision
// rather than an oversight: what grows the list is a *different* retirement
// statement, which is one per provider dataset per announcement, and a cache that
// had to forget one would be forgetting the news it exists to report. A provider
// that sent a new notice on every answer would be noticed in the counts long
// before the list mattered.

// Observe records one answer's header, which is empty on the overwhelming
// majority of them. at is when the answer arrived, so a log can be driven from a
// test clock as well as from a live client.
func (l *DeprecationLog) Observe(header string, at time.Time) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.answers++
	if header == "" {
		return
	}
	l.flagged++
	l.statement = header
	l.seenAt = at
	for _, kept := range l.statements {
		if kept == header {
			return
		}
	}
	l.statements = append(l.statements, header)
}

// Statements are the distinct notices this client has been handed, oldest answer
// first, deduplicated so a notice repeated on every listing for an hour is one
// entry rather than twelve.
//
// The list exists because one log serves a cache's feeds, and two feeds are two
// products that can each be retiring. Reporting only the newest would let a model
// notice overwrite a radar notice inside one round and log neither; an operator
// reads one line per retirement, which is the shape of the news.
func (l *DeprecationLog) Statements() []string {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.statements)
}

// Latest is the most recent statement this client was given, and when it was
// given. A false second result means no answer has ever carried a notice, which
// report as the state of the traffic rather than as a claim about the product.
func (l *DeprecationLog) Latest() (statement string, seenAt time.Time, stated bool) {
	if l == nil {
		return "", time.Time{}, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.statement, l.seenAt, l.flagged > 0
}

// Counts is how many answers this client has read, and how many of them carried a
// notice. An operator reading "no notice" beside zero answers is being told the
// client is not asking, not that the product is safe.
func (l *DeprecationLog) Counts() (answers, withNotice int64) {
	if l == nil {
		return 0, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.answers, l.flagged
}
