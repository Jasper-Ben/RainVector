// SPDX-License-Identifier: MIT

// Package ingest keeps a cache's forecast current. It is the half of a cache
// that holds provider credentials and the half that publishes, and it is kept
// apart from the serving process entirely (ADR 0003): a scheduler that reads
// KNMI with an operator's key must never be reachable by a stranger's request.
//
// The loop has three ways of learning about a file — a notification, the
// listing read when it starts or resubscribes, and bounded fallback polling —
// and one way of doing something about one: fetch the pair, prove it (the
// records bracketing the download, the accumulation pairing with the
// forecast's own analysis, the payload opening and checking like any client
// would make it open), and hand it to the store. The store alone decides
// whether a pointer moves, which means the loop cannot make freshness go
// backwards even when an event, a stale cache, and a retry all disagree about
// what is newest (DESIGN.md 4.2, ADR 0005). A late event is refused by the
// store rather than argued with; a failed fetch, decode, or publication
// leaves the last good forecast exactly as readable as it was; and what the
// loop asked the provider for is decided by the provider's listing, not by
// the message that woke it up — notifications are hints, the listing is
// evidence (#11).
package ingest

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi/opendata"
	"github.com/Jasper-Ben/RainVector/internal/server/storage"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// Event is one notification: the provider says something happened to a file.
// It is a hint at most — everything it can cause is checked against the
// listing before a byte is fetched.
type Event struct {
	Dataset, Version, Name string
}

// Subscriber is where notifications come from: each Subscribe hands over the
// current stream of events, whose channel closes when the subscription dies.
// Reconnecting and replaying what the broker kept are the adapter's business
// (internal/provider/knmi/notify); reconciliation is this loop's, and it runs
// whether or not the adapter recovered anything.
type Subscriber interface {
	Subscribe(ctx context.Context) (<-chan Event, error)
}

// Provider is the KNMI Open Data API as the ingestion loop uses it, which is
// exactly the surface *opendata.Client has.
type Provider interface {
	ListNewest(ctx context.Context, dataset, version, prefix string, limit int) ([]opendata.File, error)
	Lookup(ctx context.Context, dataset, version, name string) (opendata.File, error)
	Download(ctx context.Context, dataset, version, name string) ([]byte, error)
}

// Options wires one ingestion loop. Store and Provider are required; a nil
// Subscriber makes the loop polling-only, which is a complete cache — just a
// slower-reacting one (DESIGN.md 4.2 step 7).
type Options struct {
	Store    *storage.Store
	Provider Provider

	// Subscriber, when set, is resubscribed each time its stream closes,
	// with a reconciliation in between.
	Subscriber Subscriber

	// Now is the clock for polling and backoff; a test replaces it with one
	// it advances by hand.
	Now func() time.Time

	// Logf, when set, receives notable events for the operator's log. It
	// never receives a key or a signed URL: those exist only inside the
	// provider client, which refuses to name them (opendata's transport
	// reason).
	Logf func(format string, args ...any)

	// PollInterval starts the fallback polling, which backs off to
	// MaxPollInterval across polls that find nothing new (fair use asks
	// exactly that: notifications are the channel, polling is the net).
	PollInterval    time.Duration
	MaxPollInterval time.Duration

	// After spaces the polls; it defaults to time.After and exists so a
	// test can hold the clock.
	After func(d time.Duration) <-chan time.Time

	// Started, when set, announces that this loop has acquired the ingest
	// lease and can begin reading the provider.
	Started func()

	// TestPace declares that this loop's provider is a fiction: it lifts
	// the one-minute polling floor, which exists to keep a real loop polite
	// to the real KNMI (DESIGN.md 4.2). A production deployment has no
	// reason to set it, and a fake provider has no one to be polite to.
	TestPace bool
}

// Defaults: react by polling every five minutes if no notification has said
// anything, and never poll more often than once a minute or more late than
// once an hour. A forecast is published every five minutes, so a quiet five
// minutes is the smallest thing worth waiting out before asking anyway.
const (
	defaultPollInterval    = 5 * time.Minute
	defaultMaxPollInterval = time.Hour
	minimumPollInterval    = time.Minute

	// listingDepth is how far into the listing a reconciliation looks:
	// anything older than the newest handful is a gap in the provider's own
	// publication order, which polling and corrections are meant to paper
	// over only briefly (DESIGN.md 4.2 step 7).
	listingDepth = 3

	forecastNamePrefix = "RAD_NL25_RAC_FM_"
)

var forecastNameTime = regexp.MustCompile(`^RAD_NL25_RAC_FM_(\d{12})\.h5$`)

// Run is the ingestion loop, and it is the whole public surface: it
// reconciles, subscribes, reacts, backs off, and reconciles again until ctx
// is cancelled or it loses the ingest lease. Losing the lease returns its
// cause; ordinary cancellation does not. Provider trouble is logged and waited out,
// because a cache that gave up on an outage would take the last good
// forecast's side with its polling.
func Run(ctx context.Context, options *Options) error {
	if options == nil || options.Store == nil || options.Provider == nil {
		return errors.New("ingest: a store and a provider are required")
	}
	r := &loop{options: options, now: options.Now, poll: options.PollInterval, maxPoll: options.MaxPollInterval}
	if r.now == nil {
		r.now = time.Now
	}
	if r.poll <= 0 {
		r.poll = defaultPollInterval
	}
	if r.poll < minimumPollInterval && !options.TestPace {
		// The floor is the fair-use promise (DESIGN.md 4.2): a loop aimed
		// at the real provider never polls more often than once a minute,
		// whatever the flag said. Only a loop that declared a test pace —
		// a loop pointed at a fake — gets to hurry.
		r.poll = minimumPollInterval
	}
	if !options.TestPace {
		r.floor = minimumPollInterval
	}
	r.jitter = defaultJitter
	if r.maxPoll < r.poll {
		r.maxPoll = defaultMaxPollInterval
	}
	if options.After == nil {
		r.after = time.After
	} else {
		r.after = options.After
	}
	held, err := options.Store.Lease(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return stopped(ctx)
		}
		return err
	}
	defer held.Release()
	work := held.Context()
	if work.Err() != nil {
		return stopped(work)
	}
	r.status = held.InitialStatus()
	r.record = held.RecordIngest
	if options.Started != nil {
		options.Started()
	}
	return r.run(work)
}

func stopped(ctx context.Context) error {
	if cause := context.Cause(ctx); errors.Is(cause, storage.ErrLeaseHeld) {
		return cause
	}
	return nil
}

// defaultJitter spreads retries so a fleet of caches restarted at the same
// moment does not ask the provider the same question in the same second
// (DESIGN.md 4.2 step 7: backoff and jitter).
const defaultJitter = 0.15

type loop struct {
	options *Options
	now     func() time.Time
	poll    time.Duration
	maxPoll time.Duration
	// floor is the shortest wait jitter may ever produce: the fair-use
	// minute (DESIGN.md 4.2), or nothing for a loop pointed at a fake.
	floor  time.Duration
	after  func(d time.Duration) <-chan time.Time
	jitter float64
	tick   <-chan time.Time

	quietPolls int

	// lastStreamEnd is when a notification stream last died; it is the
	// flap detector of the closed-stream branch.
	lastStreamEnd time.Time

	// status is this loop's page in the store's state/ingest.json: totals
	// and timestamps, no diary. It is written after every round that moved
	// or failed to move something, which is what lets the serving process —
	// a different process, sharing only the directory (ADR 0003) — answer
	// /metrics for the half of the cache it does not run.
	status      storage.IngestStatus
	record      func(storage.IngestStatus) error
	dirtyStatus bool

	// seen remembers the provider records of the last pair this loop looked
	// at. The manifest alone cannot answer "is what we serve still what the
	// provider has?" for the accumulation — a manifest names the forecast —
	// so the records themselves are the memory, rebuilt from the provider on
	// a restart, which is exactly what reconciling with the newest file
	// after a restart means (DESIGN.md 4.2 step 7).
	seen *pairRecords
}

type pairRecords struct {
	forecast, mask opendata.File
}

func (r *loop) logf(format string, args ...any) {
	if r.options.Logf != nil {
		r.options.Logf(format, args...)
	}
}

func (r *loop) run(ctx context.Context) error {
	r.reconcile(ctx)
	events := r.subscribe(ctx)
	arm := r.arm()
	arm()
	for {
		select {
		case <-ctx.Done():
			return stopped(ctx)
		case event, open := <-events:
			_ = event
			if !open {
				events = nil
				// Reconciliation on a lost stream is the reconnect pass —
				// but only if the loop has not asked the provider within
				// an interval. A broker that grants subscriptions and
				// drops them immediately would otherwise turn every drop
				// into a listing round the fair-use spacing exists to
				// prevent (#11); the resubscribe itself stays immediate.
				// A stream that dies after holding for a while means the
				// loop was deaf: reconcile. A stream that dies immediately
				// after its predecessor died means the broker is flapping
				// subscriptions — reconcile once per interval at most, so
				// the reconnect promise never becomes a listing hammer
				// (#11). The resubscribe itself stays immediate.
				if r.now().Sub(r.lastStreamEnd) >= r.poll {
					r.logf("ingest: the notification stream ended, reconciling before resubscribing")
					r.reconcile(ctx)
					r.lastStreamEnd = r.now()
					// A reconciled round earns a fresh poll deadline; a
					// suppressed one does not. Re-arming on every drop
					// would slide the fallback poll forever past a broker
					// that drops streams faster than the poll interval —
					// the flap would then starve both healing paths (#11).
					arm()
				} else {
					r.logf("ingest: the notification stream is flapping; resubscribing, reconciling at most once per interval")
				}
				events = r.subscribe(ctx)
				continue
			}
			// The event says something happened somewhere; the listing says
			// what. Acting on a message's name directly would let a forged,
			// stale, or out-of-order message order the cache's calendar —
			// and so the name is not repeated here either: it arrives from
			// the broker's payload and belongs to nobody's validation,
			// while whatever reconciles next is named by the listing.
			r.logf("ingest: a notification said something moved; reconciling against the listing")
			r.reconcile(ctx)
			arm()
		case <-r.tick:
			r.reconcile(ctx)
			// A subscription that failed — at startup or on a previous
			// attempt — is retried by every poll until it works. Without
			// this the loop would poll alone forever after one broker
			// refusal at boot, because there is no closed channel left to
			// remind it; the poll is the reminder.
			if events == nil {
				events = r.subscribe(ctx)
			}
			arm()
		}
	}
}

// subscribe asks for the event stream once, and answers nil when it cannot
// be had. Nil is never permanent: the poll retries, so a broker that
// refuses the first attempt costs reaction speed, never correctness.
func (r *loop) subscribe(ctx context.Context) <-chan Event {
	if r.options.Subscriber == nil || ctx.Err() != nil {
		return nil
	}
	events, err := r.options.Subscriber.Subscribe(ctx)
	if err != nil {
		r.logf("ingest: notifications unavailable, polling until the next attempt: %v", err)
		return nil
	}
	return events
}

// arm replaces the pending poll with a fresh one spaced by the current
// backoff, which is how "poll until it moves, then leave it alone" becomes
// one channel rather than a scheduler.
func (r *loop) arm() func() {
	return func() {
		r.tick = r.after(r.nextPoll())
	}
}

// nextPoll waits a full interval after news and backs off exponentially,
// capped, while nothing arrives. The cap matters more than the curve: fair
// use tolerates a poll per five minutes, not a poll per second after a
// provider has gone quiet (DESIGN.md 4.2 step 7).
func (r *loop) nextPoll() time.Duration {
	interval := r.poll
	if r.quietPolls > 0 {
		interval = r.poll << min(r.quietPolls, 6)
		if interval > r.maxPoll || interval <= 0 {
			interval = r.maxPoll
		}
	}
	if r.jitter > 0 {
		interval = time.Duration(float64(interval) * (1 + r.jitter*(rand.Float64()*2-1)))
		if interval > r.maxPoll {
			// The bound is the promise; jitter is only how the loop lands
			// near it. An interval that jitters past the cap is a poll the
			// fair-use story did not ask for — and a floor it jitters
			// under is the promise the minute makes to KNMI.
			interval = r.maxPoll
		}
		if r.floor > 0 && interval < r.floor {
			interval = r.floor
		}
	}
	return interval
}

// reconcile asks the provider what it has, and ingests the newest file that
// the store does not already serve. It is the startup pass, the reconnect
// pass, and the poll — one routine with three callers, which is how a missed
// notification and a missed restart heal the same way.
func (r *loop) reconcile(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	// A round that noticed something the status file has not said yet —
	// usually a failed status write waiting for its next chance — writes
	// the file before the round ends, however the round ends (#11: stale
	// metrics after a transient write failure are still stale metrics).
	defer r.flushStatus(ctx)
	files, err := r.options.Provider.ListNewest(ctx,
		knmi.RadarForecastDataset, knmi.RadarForecastVersion, forecastNamePrefix, listingDepth)
	if err != nil {
		r.noteFailure(ctx, fmt.Sprintf("the provider listing failed, keeping what is published: %v", err))
		r.quietPolls++
		return
	}
	for _, file := range files {
		if ctx.Err() != nil {
			return
		}
		reference, ok := fileReferenceTime(file.Name)
		if !ok {
			continue
		}
		manifest, have := r.current(ctx)
		if have {
			if reference.Before(manifest.Snapshot.UpdatedFrom) {
				continue // an older file cannot be what reconciliation is for
			}
			if reference.Equal(manifest.Snapshot.UpdatedFrom) {
				// Same minutes as served — but is what is served still what
				// the provider has? A manifest names only the forecast file,
				// so the question goes to the listing for both records: the
				// forecast's against the manifest's, and the accumulation's
				// against what this loop last saw. That asking is the
				// reconciliation of an ambiguous ordering (#11): a
				// notification cannot say whether a correction happened,
				// and the answer "nothing moved" then costs no download.
				maskName := "RAD_NL25_RAC_RT_" + reference.Format("200601021504") + ".h5"
				mask, err := r.options.Provider.Lookup(ctx, knmi.DomainMaskDataset, knmi.DomainMaskVersion, maskName)
				if err == nil && r.currentRecords(file, mask) {
					r.quietPolls++ // a round that found nothing earns a longer wait
					return
				}
			}
		}
		if r.ingestFile(ctx, file) {
			r.quietPolls = 0
			return
		}
		// The newest file did not become a snapshot — its accumulation is
		// not out yet, or the pair refused verification. The listing's
		// next candidate may still be newer than what is published: a
		// head of the listing that cannot pair must not hide a complete
		// pair beneath it (#11). Older-than-current candidates are
		// filtered by the reference-time rule at the top of the loop, so
		// descending here cannot move the cache backwards.
	}
	r.quietPolls++
}

// currentRecords reports whether the provider's records for the pair are the
// very ones this loop last looked at, against a manifest that already names
// this forecast file at this record.
func (r *loop) currentRecords(forecast, mask opendata.File) bool {
	if r.seen == nil {
		return false
	}
	same := func(a, b opendata.File) bool {
		return a.Name == b.Name && a.Size == b.Size &&
			a.Created.Equal(b.Created) && a.LastModified.Equal(b.LastModified)
	}
	return same(r.seen.forecast, forecast) && same(r.seen.mask, mask)
}

// ingestFile fetches one forecast and its accumulation, brackets the
// downloads with the provider's records, proves the pair by content, and
// publishes what results. True says the store moved. Every way this can
// fail — a refused key, a vanished companion, bytes that will not decode, a
// rollback the store refuses — leaves the published forecast exactly as it
// was and the loop free to try the next thing (DESIGN.md 4.2, issue stories
// 49 and 50).
func (r *loop) ingestFile(ctx context.Context, file opendata.File) bool {
	reference, ok := fileReferenceTime(file.Name)
	if !ok {
		return false
	}
	maskName := "RAD_NL25_RAC_RT_" + reference.Format("200601021504") + ".h5"
	mask, err := r.options.Provider.Lookup(ctx, knmi.DomainMaskDataset, knmi.DomainMaskVersion, maskName)
	if err != nil {
		r.noteFailure(ctx, fmt.Sprintf("%s: %v", maskName, err))
		return false
	}
	forecastBytes, err := r.options.Provider.Download(ctx, knmi.RadarForecastDataset, knmi.RadarForecastVersion, file.Name)
	if err != nil {
		r.noteFailure(ctx, fmt.Sprintf("%s: %v", file.Name, err))
		return false
	}
	maskBytes, err := r.options.Provider.Download(ctx, knmi.DomainMaskDataset, knmi.DomainMaskVersion, maskName)
	if err != nil {
		r.noteFailure(ctx, fmt.Sprintf("%s: %v", maskName, err))
		return false
	}
	// The bracket: what the listing said before and what it says now, with
	// the bytes in between. A file that moved during the download is no
	// file — its identity was the question the download was answering.
	for _, ask := range []struct {
		dataset, version string
		want             opendata.File
		size             int64
	}{{knmi.RadarForecastDataset, knmi.RadarForecastVersion, file, int64(len(forecastBytes))},
		{knmi.DomainMaskDataset, knmi.DomainMaskVersion, mask, int64(len(maskBytes))}} {
		now, err := r.options.Provider.Lookup(ctx, ask.dataset, ask.version, ask.want.Name)
		if err != nil {
			r.noteFailure(ctx, fmt.Sprintf("%s: the record could not be re-read: %v", ask.want.Name, err))
			return false
		}
		if !now.Created.Equal(ask.want.Created) || !now.LastModified.Equal(ask.want.LastModified) || now.Size != ask.want.Size {
			r.noteFailure(ctx, fmt.Sprintf("%s: the provider published a different revision while it was downloading, keeping the current forecast", ask.want.Name))
			return false
		}
		if now.Size != ask.size {
			r.noteFailure(ctx, fmt.Sprintf("%s: the bytes fetched do not match the record's size", ask.want.Name))
			return false
		}
	}
	// The records are remembered only once the outcome settles: a pair
	// whose staging or publication failed must stay worth re-fetching when
	// the next event says "something changed", even though the provider's
	// listing will look unchanged — a failed round has no right to spend
	// the next round's download for it (#11: the correction that could
	// never be retried).
	records := &pairRecords{forecast: file, mask: mask}
	staging, err := os.MkdirTemp("", "rainvector-ingest-*")
	if err != nil {
		r.noteFailure(ctx, fmt.Sprintf("the staging directory could not be made: %v", err))
		return false
	}
	defer os.RemoveAll(staging)
	forecastPath := filepath.Join(staging, file.Name)
	maskPath := filepath.Join(staging, maskName)
	if err := os.WriteFile(forecastPath, forecastBytes, 0o600); err != nil {
		r.noteFailure(ctx, fmt.Sprintf("the staging directory could not hold the forecast: %v", err))
		return false
	}
	if err := os.WriteFile(maskPath, maskBytes, 0o600); err != nil {
		r.noteFailure(ctx, fmt.Sprintf("the staging directory could not hold the accumulation: %v", err))
		return false
	}
	accepted, reason := r.publishPair(ctx, forecastPath, maskPath, file, mask)
	switch {
	case accepted:
		r.seen = records
		r.notePublished(ctx, file.Name)
	case reason == alreadyCurrent:
		// Quiet in the way a poll is quiet: the loop confirmed its bytes
		// are current, which is a success without a publication.
		r.seen = records
		r.noteQuiet(ctx)
	default:
		r.noteFailure(ctx, fmt.Sprintf("%s: %s", file.Name, reason))
	}
	return accepted
}

// publishPair turns the staged pair into a publication, or a reason not to.
// The revisions carry the bracket the caller completed, which is what lets a
// corrected file pair at all (#11), and the pairing, the payload checks, and
// the store's ordering rule are the same ones every other path runs.
func (r *loop) publishPair(ctx context.Context, forecastPath, maskPath string, file, mask opendata.File) (bool, string) {
	product, err := knmi.Open(forecastPath)
	if err != nil {
		return false, fmt.Sprintf("the forecast does not decode: %v", err)
	}
	companion, err := product.DomainMaskFilename()
	if err != nil {
		return false, fmt.Sprintf("the forecast is not a supported product: %v", err)
	}
	if companion != mask.Name {
		return false, fmt.Sprintf("the forecast names %s as its accumulation, but %s was fetched", companion, mask.Name)
	}
	observation, err := knmi.Open(maskPath)
	if err != nil {
		return false, fmt.Sprintf("the accumulation does not decode: %v", err)
	}
	masked, err := product.WithDomainMask(observation,
		knmi.FileRevision{Size: file.Size, Created: file.Created, LastModified: file.LastModified, Bracketed: true},
		knmi.FileRevision{Size: mask.Size, Created: mask.Created, LastModified: mask.LastModified, Bracketed: true})
	if err != nil {
		return false, fmt.Sprintf("the pair cannot be verified: %v", err)
	}
	forecast, err := snapshot.KNMI(product, masked)
	if err != nil {
		return false, fmt.Sprintf("the forecast cannot become a snapshot: %v", err)
	}
	raw, err := snapshot.Encode(forecast)
	if err != nil {
		return false, fmt.Sprintf("the snapshot cannot be encoded: %v", err)
	}
	// The encoded bytes go through the same door the client will bring
	// them to: what the store is about to advertise, a refresh would
	// accept (DESIGN.md's one validator states what the product is).
	opened, err := snapshot.Open(raw)
	if err != nil {
		return false, fmt.Sprintf("the encoded payload does not read back: %v", err)
	}
	if err := snapshot.KNMIRadarDomain.Check(opened); err != nil {
		return false, fmt.Sprintf("the payload is not what this region publishes: %v", err)
	}
	_, err = r.options.Store.Publish(ctx, storage.Publication{Payload: raw})
	switch {
	case err == nil:
		return true, ""
	case errors.Is(err, storage.ErrNothingNew):
		return false, alreadyCurrent
	default:
		return false, fmt.Sprintf("the store refused the publication: %v", err)
	}
}

// alreadyCurrent names the outcome that is neither a publication nor a
// failure: the provider's newest pair is byte-for-byte what the store
// already points at.
const alreadyCurrent = "these bytes are already what the cache publishes"

// notePublished, noteQuiet, and noteFailure are the loop's pen: what it
// writes to the log and to the status file is the same sentence, so the two
// can never disagree about what happened.
func (r *loop) notePublished(ctx context.Context, name string) {
	r.logf("ingest: published %s", name)
	r.status.PublishedTotal++
	r.status.LastPublished = r.now().UTC()
	r.dirtyStatus = true
	r.flushStatus(ctx)
}

func (r *loop) noteQuiet(ctx context.Context) {
	r.status.LastPublished = r.now().UTC()
	r.dirtyStatus = true
	r.flushStatus(ctx)
}

func (r *loop) noteFailure(ctx context.Context, reason string) {
	if ctx.Err() != nil {
		return // a round the lease cut short is not a failure for the next holder to report
	}
	r.logf("ingest: %s", reason)
	r.status.FailuresTotal++
	r.status.LastFailureAt = r.now().UTC()
	r.status.LastFailure = reason
	r.dirtyStatus = true
	r.flushStatus(ctx)
}

func (r *loop) flushStatus(ctx context.Context) {
	if !r.dirtyStatus || ctx.Err() != nil {
		return
	}
	if err := r.record(r.status); err != nil {
		r.logf("ingest: the status could not be written: %v", err)
		return
	}
	r.dirtyStatus = false
}

func (r *loop) current(ctx context.Context) (protocol.Manifest, bool) {
	m, _, err := r.options.Store.Manifest(ctx, "knmi", "nl")
	if err != nil {
		return protocol.Manifest{}, false
	}
	return m, m.Snapshot.SHA256 != ""
}

func fileReferenceTime(name string) (time.Time, bool) {
	match := forecastNameTime.FindStringSubmatch(name)
	if match == nil {
		return time.Time{}, false
	}
	at, err := time.Parse("200601021504", match[1])
	if err != nil {
		return time.Time{}, false
	}
	return at.UTC(), true
}
