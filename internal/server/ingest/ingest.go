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
	"io"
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
	// the feed-cadence polling floor and shortens the reconnect curve,
	// both of which exist to keep a real loop polite to the real KNMI
	// (DESIGN.md 4.2, issue #51). A production deployment has no reason to
	// set it, and a fake provider has no one to be polite to.
	TestPace bool
}

// Defaults: react by polling every five minutes if no notification has said
// anything, and never poll more late than once an hour. A forecast is
// published every five minutes, so a quiet five minutes is the smallest
// thing worth waiting out before asking anyway — and the floor is that same
// cadence spelled as a promise: fair use asks a cache to enquire of a feed
// no oftener than the feed answers (#51).
const (
	defaultPollInterval    = 5 * time.Minute
	defaultMaxPollInterval = time.Hour

	// fairUsePollInterval is the floor: neither a flag, nor jitter, nor a
	// wake-up may schedule a listing closer than the feed's own cadence
	// against the live provider. Only a loop that declared a test pace — a
	// loop pointed at a fake — gets to hurry.
	fairUsePollInterval = 5 * time.Minute

	// The reconnect curve: a broker that keeps refusing sessions, or keeps
	// losing them young, is waited out with a bounded, jittered exponential
	// rather than hammered; the fallback poll keeps the cache current while
	// the next attempt is deferred (#51).
	reconnectBase = 2 * time.Second
	// settleWindow is the grace a session gets, at being won back or at
	// being first granted, to hand over the events it kept before the
	// loop spends the reconciliation its return buys (#51).
	settleWindow = 500 * time.Millisecond
	reconnectCap = 15 * time.Minute
	// sessionGrace is how long a stream must have lasted for its loss to
	// read as an ordinary blip rather than a flap.
	sessionGrace = time.Minute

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
	if r.poll < fairUsePollInterval && !options.TestPace {
		// The floor is the fair-use promise (DESIGN.md 4.2): a loop aimed
		// at the real provider never schedules a listing closer than the
		// feed's own cadence, whatever the flag said. Only a loop that
		// declared a test pace — a loop pointed at a fake — gets to hurry.
		r.poll = fairUsePollInterval
	}
	r.sessionGrace, r.reconnectBase, r.reconnectCap = sessionGrace, reconnectBase, reconnectCap
	r.settleWindow = settleWindow
	if !options.TestPace {
		r.floor = fairUsePollInterval
	} else {
		r.sessionGrace = 10 * time.Millisecond
		r.reconnectBase = 5 * time.Millisecond
		r.reconnectCap = 160 * time.Millisecond
		r.settleWindow = time.Millisecond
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

	// settle, settleHint and settleWindow are the session's return: the
	// window a restored or first-granted session gets to tell what it
	// kept, and whether it said anything while the window stood. A window
	// that heard nothing asks only what the interval has not asked
	// recently; one that heard something spends exactly one listing at
	// its close (#51).
	settle             <-chan time.Time
	settleHint         bool
	windowOpen         bool
	settleWindow       time.Duration
	lastSettledListing time.Time

	// lastListed is when this loop last asked the listing anything,
	// answered or refused: the allowance every once-per-interval
	// reconciliation spends against.
	lastListed time.Time

	// streamOpened, connectFails and retry are the reconnect curve: how
	// long the current session has lasted, how many sessions in a row have
	// been brief or refused, and when the next attempt may be asked for.
	// The fallback poll keeps running while the door is closed, so waiting
	// costs reaction speed and no correctness (#51).
	streamOpened  time.Time
	deathAt       time.Time
	connectFails  int
	sessionGrace  time.Duration
	reconnectBase time.Duration
	reconnectCap  time.Duration
	retry         <-chan time.Time

	// cooldownUntil is the provider's own "come back later" — a quota wall
	// or a server error that named a wait. Every wake-up honours it: no
	// candidate, tick or notification buys an upstream request inside the
	// wait, and a round that meets one stops instead of falling through
	// to the next candidate (#51).
	cooldownUntil time.Time
	coolingSaid   bool
	haltRound     bool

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
	// provider has?" for the accumulation — a manifest names the forecast.
	// The records of the published pair survive a restart anyway, written
	// into the payload's own provenance by the publication that used them:
	// a loop with no memory reads them back from the current publication
	// before it spends a download a restart was never meant to cost (#51).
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
	// The startup subscription settles too: a restart can resume the
	// same broker session, and the replay it hands over arrives as
	// asynchronously as any reconnect's (#51). A refused door deafens
	// the loop from now, and the first successful session will answer
	// for the gap like any other.
	events := r.subscribe(ctx)
	if events == nil && r.options.Subscriber != nil {
		r.deathAt = r.now()
		r.armRetry()
	} else if events != nil {
		r.openSettle()
	}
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
				r.settle = nil // the window of a closed stream outlives nothing
				events = r.streamLost(ctx, arm)
				continue
			}
			// The event says something happened somewhere; the listing says
			// what. Acting on a message's name directly would let a forged,
			// stale, or out-of-order message order the cache's calendar —
			// and so the name is not repeated here either: it arrives from
			// the broker's payload and belongs to nobody's validation,
			// while whatever reconciles next is named by the listing.
			//
			// A replay arrives as a queue: an at-least-once broker that
			// kept the day's events hands them over in one breath, and
			// every one of them says exactly what the first one did — go
			// and look. Answering them one by one would turn the replay
			// into the listing loop the deduplication rule exists to stop,
			// so whatever else is already in hand is spent before the
			// listing is asked. A stream that ends among them is answered
			// after the round it cannot cancel (#51).
			ended := false
		drain:
			for {
				select {
				case _, alive := <-events:
					if !alive {
						ended = true
						break drain
					}
				default:
					break drain
				}
			}
			if ended {
				events = nil
			}
			if r.windowOpen {
				// A session still settling — a restored one being told
				// its replay, or the startup one being told what the
				// broker kept across the restart (the adapter registers
				// its handler before connecting precisely for this): the
				// message joins the ones it is bringing, and the whole
				// queue is answered once when the window closes. A loss
				// inside the window still needs its new session — and
				// still owes the answer this message was keeping (#51).
				// A reopen timer is NOT a window: news arriving while an
				// older answer waits the budget out is news, and news
				// never waits (#51).
				r.settleHint = true
				if ended {
					r.windowOpen = false
					events = r.streamLost(ctx, arm)
				}
				continue
			}
			r.logf("ingest: a notification said something moved; reconciling against the listing")
			r.reconcile(ctx)
			arm()
			if ended {
				events = r.streamLost(ctx, arm)
			}
		case <-r.tick:
			r.reconcile(ctx)
			// A subscription that failed — at startup or on a previous
			// attempt — is retried by every poll until it works. Without
			// this the loop would poll alone forever after one broker
			// refusal at boot, because there is no closed channel left to
			// remind it; the poll is the reminder. A pending reconnect
			// wait is that reminder already, and the poll does not
			// duplicate it (#51).
			if events == nil && r.retry == nil {
				events = r.subscribe(ctx)
				if events == nil && r.options.Subscriber != nil {
					if r.deathAt.Before(r.lastListed) {
						r.deathAt = r.now() // deaf since this refusal, not longer
					}
					r.armRetry()
				} else if events != nil {
					r.openSettle()
				}
			}
			arm()
		case <-r.retry:
			r.retry = nil
			if events != nil {
				continue // a poll reopened the stream while the wait ran
			}
			events = r.subscribe(ctx)
			if events == nil && r.options.Subscriber != nil {
				r.armRetry()
			} else if events != nil {
				r.openSettle()
			}
		case <-r.settle:
			r.settle = nil
			r.windowOpen = false
			// The window's promise, once per interval: everything the
			// session kept, and everything the mailbox added meanwhile,
			// answered by one listing — and a session that kept nothing
			// is still asked the question its return was meant to pay
			// for, the gap it waited through having published in
			// silence (#51). The asking keeps the interval's budget,
			// spent at the first window and then once per interval:
			// a broker that drops streams — young or healthy, keeping
			// or replaying — turns every drop into a listing round no
			// other rule would forgive, and an answer deferred is not
			// an answer lost: the hint waits for the next window whose
			// budget does hold (#11).
			// A deferred answer is not a parked one: the window reopens
			// the moment the reason for deferring expires — the budget
			// turning, or the upstream's wait lifting — so a kept hint
			// rides its own timer, not whatever the quiet-poll backoff
			// has drifted into.
			if !r.lastSettledListing.IsZero() {
				if left := r.poll - r.now().Sub(r.lastSettledListing); left > 0 {
					r.settle = r.after(left)
					continue
				}
			}
			if !r.cooldownUntil.IsZero() {
				if left := r.cooldownUntil.Sub(r.now()); left > 0 {
					r.settle = r.after(left + time.Millisecond)
					continue
				}
			}
			if !r.settleHint && !r.deathAt.After(r.lastListed) {
				continue // a round since the death already asked
			}
			r.lastSettledListing = r.now()
			r.logf("ingest: the session settled; reconciling what the gap was for")
			r.reconcile(ctx)
			arm()
		}
	}
}

// streamLost is the reconnect pass. The listing waits for the session's
// answer, not the death's: a broker that grants subscriptions and drops
// them immediately must not turn every drop into a listing round the
// fair-use spacing exists to prevent (#11). A stream that dies after
// holding a while means the loop was deaf, and one ordinary blip
// reconnects at once — into a settle window that answers whatever the new
// session kept. A stream that dies young — or a run of refused connections
// — is a flap, and the next session is asked for on the bounded retry
// curve while the fallback poll holds the cache current (#51).
func (r *loop) streamLost(ctx context.Context, arm func()) <-chan Event {
	r.deathAt = r.now() // the deaf interval opens now, whatever the listing waits for
	// The window of the session that just died dies with it — but not
	// the hints it heard: a message delivered is a message that moved,
	// whoever delivered it, and the next window answers for them too.
	r.settle = nil
	if r.now().Sub(r.streamOpened) < r.sessionGrace {
		r.connectFails++
	} else {
		r.connectFails = 0
	}
	r.logf("ingest: the notification stream ended; the listing waits for the session's answer (#11, #51)")
	if r.connectFails > 0 {
		r.armRetry()
		return nil
	}
	events := r.subscribe(ctx)
	if events == nil && r.options.Subscriber != nil {
		// The one immediate attempt was refused; the curve takes the
		// next ones. Without this the loop would sit on the fallback
		// poll alone until an hour had passed, having asked the broker
		// exactly once (#51).
		r.armRetry()
	} else if events != nil {
		r.openSettle()
	}
	return events
}

// openSettle lets a just-restored session hand over what it kept before
// the loop asks anyone anything: a listing belongs to the session's
// return, not to the moment the old one died — a listing taken before a
// gap opened cannot say what the gap published, and a listing asked at
// every death spends itself on each flap of a broker that drops streams
// faster than the poll. Replayed messages arriving within the settle
// window join one reconciliation at the window's end; a session that
// kept nothing pays nothing beyond the interval's own round; and a
// broker that only refuses connections leaves the fallback poll where
// the fair-use spacing put it, unadvanced by rounds that never reached
// the provider (#51).
func (r *loop) openSettle() {
	if r.options.Subscriber == nil {
		return
	}
	r.windowOpen = true
	r.settle = r.after(r.settleWindow)
}

// armRetry spaces the next session attempt: exponentially longer for each
// brief or refused session in a row, bounded, jittered — and never instead
// of the fallback poll, which keeps answering while the door is closed (#51).
func (r *loop) armRetry() {
	if r.options.Subscriber == nil || r.retry != nil {
		return
	}
	r.retry = r.after(r.nextReconnect())
}

func (r *loop) nextReconnect() time.Duration {
	d := r.reconnectBase
	if r.connectFails > 1 {
		d = r.reconnectBase << min(r.connectFails-1, 12)
	}
	if d > r.reconnectCap || d <= 0 {
		d = r.reconnectCap
	}
	if r.jitter > 0 {
		d = time.Duration(float64(d) * (1 + r.jitter*(rand.Float64()*2-1)))
		if d > r.reconnectCap {
			d = r.reconnectCap
		}
	}
	return d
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
		r.connectFails++
		r.logf("ingest: notifications unavailable, polling until the next attempt: %v", err)
		return nil
	}
	r.streamOpened = r.now()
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
		// One-way jitter: a thousand loops told to spread their polling
		// spread out in time — which for a fair-use promise means later,
		// never sooner than the interval, so no configuration at least
		// the floor's size is ever asked for a shorter one than its
		// length (#51).
		interval = time.Duration(float64(interval) * (1 + r.jitter*rand.Float64()))
		if interval > r.maxPoll {
			// The bound is the promise; jitter is only how the loop lands
			// near it. An interval that jitters past the cap is a poll the
			// fair-use story did not ask for.
			interval = r.maxPoll
		}
	}
	// And a floor jitter would otherwise jitter under is the promise the
	// feed's cadence makes to KNMI: spread later, never sooner (#51).
	if r.floor > 0 && interval < r.floor {
		interval = r.floor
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
	r.haltRound = false
	if until := r.cooldownUntil; !until.IsZero() {
		if left := until.Sub(r.now()); left > 0 {
			// The provider asked for a wait, and a wait is not a
			// suggestion. Candidate fall-through, timer ticks and
			// notification wakes all land here, and none of them buys an
			// upstream request inside the pause (#51).
			r.quietPolls++
			if !r.coolingSaid {
				r.coolingSaid = true
				r.logf("ingest: waiting out the %s the provider still asks for before asking again", left.Truncate(time.Second))
			}
			return
		}
		r.cooldownUntil = time.Time{}
		r.coolingSaid = false
	}
	r.lastListed = r.now() // the asking happened, answered or refused
	// A window's kept hint is answered by the first listing that asks —
	// live, ticked or settled — and by nothing less: a round the
	// cooldown gate turns away never contacted the provider, and an
	// answer erased without the asking is an answer lost (#51).
	files, err := r.options.Provider.ListNewest(ctx,
		knmi.RadarForecastDataset, knmi.RadarForecastVersion, forecastNamePrefix, listingDepth)
	if err == nil {
		r.settleHint = false
	}
	if err != nil {
		r.noteFailure(ctx, fmt.Sprintf("the provider listing failed, keeping what is published: %v", err))
		r.noteProviderError(err)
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
				if err != nil {
					// The asking of this question is an upstream request
					// like any other: if it met a refusal that named a
					// wait, falling through to the download would repeat
					// the refusal and buy it twice (#51).
					r.noteProviderError(err)
					if r.haltRound {
						return
					}
				} else if r.currentRecords(ctx, file, mask) {
					r.quietPolls++ // a round that found nothing earns a longer wait
					return
				}
			}
		}
		if r.ingestFile(ctx, file) {
			r.quietPolls = 0
			return
		}
		if r.haltRound {
			// The round met a refusal that named a wait: the next
			// candidate is the same refusal, paid for again (#51).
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
func (r *loop) currentRecords(ctx context.Context, forecast, mask opendata.File) bool {
	if r.seen == nil {
		// A restarted loop has one memory left: the publication itself. The
		// payload names the provider records its bytes were bracketed
		// against, so the question "did anything move while we were down?"
		// is answered from the shelf before it is asked of the provider
		// with a download (#51).
		r.seen = r.publishedRecords(ctx)
		if r.seen == nil {
			return false
		}
	}
	same := func(a, b opendata.File) bool {
		return a.Name == b.Name && a.Size == b.Size &&
			a.Created.Equal(b.Created) && a.LastModified.Equal(b.LastModified)
	}
	return same(r.seen.forecast, forecast) && same(r.seen.mask, mask)
}

// publishedRecords reads the verified revision evidence out of the store's
// current publication: the payload is content-addressed, so the records it
// names are the records its bytes were proved against. An empty store, a
// payload that will not open, or provenance that does not name the whole
// pair is no evidence at all — and no evidence never suppresses a fetch
// that may be needed (#51).
func (r *loop) publishedRecords(ctx context.Context) *pairRecords {
	manifest, have := r.current(ctx)
	if !have {
		return nil
	}
	reader, _, err := r.options.Store.ObjectContext(ctx, manifest.Snapshot.SHA256)
	if err != nil {
		return nil
	}
	defer reader.Close()
	raw, err := io.ReadAll(reader)
	if err != nil {
		return nil
	}
	opened, err := snapshot.Open(raw)
	if err != nil {
		return nil
	}
	if opened.Metadata().Body.SHA256 != manifest.Snapshot.BodySHA256 {
		// The manifest is what clients are told; evidence that does not
		// agree with it — about the samples or about the forecast's
		// provider record, which the manifest names as the publication's
		// own source — is no evidence about what is served, however well
		// the payload opens (the object's own hash the store already
		// checked; this checks the promise) (#51).
		return nil
	}
	var forecastSource *snapshot.Source
	for i := range opened.Metadata().Provenance.Sources {
		if opened.Metadata().Provenance.Sources[i].Role == snapshot.RoleForecast {
			forecastSource = &opened.Metadata().Provenance.Sources[i]
		}
	}
	if forecastSource == nil ||
		manifest.Source.Revision != forecastSource.File ||
		manifest.Source.ETag != forecastSource.SHA256 ||
		!manifest.Source.LastModified.Equal(forecastSource.LastModified) {
		return nil
	}
	if err := snapshot.KNMIRadarDomain.Check(opened); err != nil {
		// Evidence the domain would not have published is not evidence.
		// A store that came from somewhere else, or a payload the
		// publisher's own rules refuse, may name a pair — but trusting
		// it could suppress a fetch that is needed, and no evidence
		// never does that (#51).
		return nil
	}
	records := &pairRecords{}
	for _, source := range opened.Metadata().Provenance.Sources {
		record := opendata.File{
			Name: source.File, Size: source.Bytes,
			Created: source.Created, LastModified: source.LastModified,
		}
		switch source.Role {
		case snapshot.RoleForecast:
			records.forecast = record
		case snapshot.RoleDomainMask:
			records.mask = record
		}
	}
	if records.forecast.Name == "" || records.mask.Name == "" ||
		records.forecast.Created.IsZero() || records.mask.Created.IsZero() {
		return nil
	}
	return records
}

// noteProviderError gives the loop the memory of a refusal that asked for a
// wait: the round stops where it stands, and no wake-up asks the provider
// anything until the wait has passed. The quota wall and the busy server
// are the two refusals KNMI states in HTTP; a plain outage already had the
// polling backoff, and a refused key is final and unrepeatable (#51, #18).
func (r *loop) noteProviderError(err error) {
	var quota *opendata.QuotaError
	var busy *opendata.BusyError
	var wait time.Duration
	switch {
	case errors.As(err, &quota):
		wait = quota.RetryAfter
	case errors.As(err, &busy):
		wait = busy.RetryAfter
	default:
		return
	}
	r.haltRound = true
	if wait < r.poll {
		wait = r.poll
	}
	r.cooldownUntil = r.now().Add(wait)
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
		r.noteProviderError(err)
		return false
	}
	forecastBytes, err := r.options.Provider.Download(ctx, knmi.RadarForecastDataset, knmi.RadarForecastVersion, file.Name)
	if err != nil {
		r.noteFailure(ctx, fmt.Sprintf("%s: %v", file.Name, err))
		r.noteProviderError(err)
		return false
	}
	maskBytes, err := r.options.Provider.Download(ctx, knmi.DomainMaskDataset, knmi.DomainMaskVersion, maskName)
	if err != nil {
		r.noteFailure(ctx, fmt.Sprintf("%s: %v", maskName, err))
		r.noteProviderError(err)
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
			r.noteProviderError(err)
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
