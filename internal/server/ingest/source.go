// SPDX-License-Identifier: MIT

package ingest

import (
	"context"
	"regexp"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi/opendata"
	"github.com/Jasper-Ben/RainVector/internal/server/storage"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// A Source is one product's feed: what to ask the provider for, how often that
// feed answers, and what turning one of its files into a publication means.
//
// The loop's machinery is shared — one lease, one notification stream, one
// backoff, one door to KNMI, because a cache is one process and fair use counts
// questions, not answers (#51). The products are separate, because a night when
// the model run is late says nothing about the radar, and a cache that let one
// product's trouble set the other's pace would serve a stale nowcast for a reason
// that has nothing to do with rain.
type Source struct {
	// Product is what the cache calls this product, and carries both the region
	// its payloads are filed under and the domain they have to satisfy.
	Product snapshot.Product

	// Dataset, Version and Prefix are what reconciliation lists. The prefix only
	// narrows the listing: a name the product does not recognize is skipped
	// rather than fetched, so a feed whose files interleave several parameters of
	// one run needs the depth below to reach its own.
	Dataset, Version, Prefix string

	// Depth is how far down the listing a reconciliation looks. A feed whose
	// prefix names one file per run needs the newest handful; a feed whose newest
	// entries are several parameters of the same run needs enough of them to
	// reach past the run whose file this product wants has not appeared in yet.
	Depth int

	// Floor is how often this feed answers at its quickest, which is the
	// shortest spacing fair use allows a listing to have against the live
	// provider: enquire of a feed no oftener than the feed answers (#51). The
	// loop's own timer runs at the quickest feed's pace and asks each feed only
	// when its own floor has passed, so an hourly product costs an hourly
	// question however often the five-minute one is asked.
	Floor time.Duration

	// Announced says whether the provider's notification stream speaks of this
	// feed's files. A message is a hint that something moved *somewhere*, so it
	// spends the listing of the feed it could be about and no other: a cache with
	// an hourly feed still answers a notification with one request, which is what
	// the promise that a quiet round costs one listing means (#51).
	Announced bool

	// ReferenceTime parses the run a file name names, and refuses a name that is
	// not this product's. It is what lets a listing full of other parameters of
	// the same run be walked past rather than fetched.
	ReferenceTime func(name string) (time.Time, bool)

	// Companion names the file every candidate needs beside it — the accumulation
	// whose five minutes say where the radar was looking — and is nil for a
	// product whose own rectangle is its mask, which has no second file to wait
	// for and so publishes the moment its parameter appears.
	Companion *CompanionSource

	// publish turns the staged files into a publication, or a reason not to. It
	// is where a product's own reading and normalizing lives; the loop's half —
	// the bracket, the staging, the store's ordering rule — is the same for both.
	publish func(r *loop, f *feed, ctx context.Context, staged []stagedFile) (bool, string)
}

// CompanionSource is the second file of a pair.
type CompanionSource struct {
	Dataset, Version string

	// Name states the companion a candidate needs, from the run the candidate's
	// own name names.
	Name func(reference time.Time) string
}

// stagedFile is one downloaded file, on disk and where it came from.
type stagedFile struct {
	path   string
	record sourceRecord
}

// sourceRecord is a provider's listing entry for one file, tagged with the role
// its bytes played, which is how a publication's provenance and the loop's memory
// of what it last looked at say the same thing.
type sourceRecord struct {
	role string
	file opendata.File
}

// RadarFeed is the nowcast: five-minute files, each needing the accumulation of
// the five minutes before its reference time before it can be published.
var RadarFeed = Source{
	Product: snapshot.NowcastProduct,
	Dataset: knmi.RadarForecastDataset, Version: knmi.RadarForecastVersion,
	Prefix: forecastNamePrefix, Depth: listingDepth,
	Floor:         fairUsePollInterval,
	Announced:     true,
	ReferenceTime: fileReferenceTime,
	Companion: &CompanionSource{
		Dataset: knmi.DomainMaskDataset, Version: knmi.DomainMaskVersion,
		Name: func(reference time.Time) string {
			return maskNamePrefix + reference.Format("200601021504") + ".h5"
		},
	},
	publish: publishRadarPair,
}

// LongerRangeFeed is the HARMONIE Dutch-domain run: one file an hour, no
// companion, and sixty hours in it. Its listing interleaves the run's other
// parameters — the instantaneous rate, the rainfall and solid-precipitation
// accumulations, which a trip has no use for — under names that differ only
// after the run's timestamp, so the prefix cannot select this one and the depth
// has to reach past them.
var LongerRangeFeed = Source{
	Product: snapshot.LongerRangeProduct,
	Dataset: knmi.LongerRangeDataset, Version: knmi.LongerRangeVersion,
	Prefix: longerRangeNamePrefix, Depth: longerRangeListingDepth,
	Floor:         longerRangeFloor,
	ReferenceTime: longerRangeReferenceTime,
	publish:       publishModelRun,
}

// DefaultSources is what a cache ingests when it is not told otherwise: both
// products the client's refresh asks for, since a cache that served one of them
// would make every device that asked pay for the other's absence.
var DefaultSources = []Source{RadarFeed, LongerRangeFeed}

const (
	// longerRangeNamePrefix is the run's name up to its timestamp. The parameter
	// that follows the timestamp is what the reference-time pattern below, and
	// not the prefix, checks.
	longerRangeNamePrefix = "uwcw-ha-det-nl-2km_"

	// longerRangeListingDepth is how far down that feed's listing a round looks:
	// the run publishes four parameters, so the newest handful of entries can be
	// four files of a run this product has no use for and one of the run before.
	// Ten is two runs' worth with room for a correction in the middle.
	longerRangeListingDepth = 10

	// longerRangeFloor is the run's own cadence: KNMI publishes a HARMONIE
	// forecast file once an hour, so asking that listing more often is asking
	// for an answer that cannot exist yet (fair use, #51;
	// docs/feasibility/knmi-longer-range-forecast.md on when a run appears).
	longerRangeFloor = time.Hour

	// maskNamePrefix names the accumulation file a radar forecast asks for.
	maskNamePrefix = "RAD_NL25_RAC_RT_"
)

// longerRangeNameTime parses the run out of a parameter file's name, and only
// out of this parameter's name: the run's other parameters are published under
// nearly the same name, and a file of the wrong one would decode into a forecast
// of something else entirely.
var longerRangeNameTime = regexp.MustCompile(
	`^uwcw-ha-det-nl-2km_(\d{8}T\d{2})_` + regexp.QuoteMeta(knmi.LongerRangeVariable) + `\.nc$`)

func longerRangeReferenceTime(name string) (time.Time, bool) {
	match := longerRangeNameTime.FindStringSubmatch(name)
	if match == nil {
		return time.Time{}, false
	}
	at, err := time.Parse("20060102T15", match[1])
	if err != nil {
		return time.Time{}, false
	}
	return at.UTC(), true
}

// feed is one Source's place in a running loop: its source, the timing and
// memory that belong to it alone, and the page of the status file it writes.
type feed struct {
	source Source

	// lastListed is when this feed was last asked, answered or refused: what
	// the feed's own floor is measured against, so that a loop woken every
	// five minutes by the radar's stream asks the model's listing once an hour.
	lastListed time.Time

	// seen remembers the provider records of the last files this feed looked at,
	// which is what makes "is what we serve still what the provider has?" cost a
	// listing rather than a download.
	seen []sourceRecord

	// status is this feed's page of the store's report: the totals the serving
	// process answers /metrics with, counted for this product alone.
	status storage.IngestStatus
}

// SourceForKey finds a feed by the product key a client's refresh names, which
// is how an operator's --product flag reaches the loop.
func SourceForKey(key string) (Source, bool) {
	for _, source := range DefaultSources {
		if source.Product.Key == key {
			return source, true
		}
	}
	return Source{}, false
}
