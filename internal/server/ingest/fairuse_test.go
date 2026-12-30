// SPDX-License-Identifier: MIT

package ingest_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi/opendata"
	"github.com/Jasper-Ben/RainVector/internal/server/ingest"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// The fair-use half of the loop: what it may schedule against the live feed
// (never sooner than the feed's own cadence), what it does when the provider
// asks for a wait (stop the round and stay away), what it does when the
// broker flaps (back the retries off, keep polling), and what a restart
// costs (no download for the pair the store already published). All of it
// against the same controlled provider and a clock the test drives by hand;
// no test here has ever spoken to KNMI (#51).

// pacedClock is a clock the test drives: After reports the wait it was asked
// for, Now says where the test has wound the clock to, and advance moves it
// there, delivering every timer whose wait has ended. Cooldowns and timers
// are the same promise only when one clock serves both sides of it.
type pacedClock struct {
	mu       sync.Mutex
	at       time.Time
	waiting  []waitingTimer
	requests chan time.Duration
}

type waitingTimer struct {
	after time.Duration
	built time.Time
	ch    chan time.Time
}

func newPacedClock() *pacedClock {
	return &pacedClock{at: time.Now(), requests: make(chan time.Duration, 512)}
}

func (c *pacedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *pacedClock) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	c.mu.Lock()
	c.waiting = append(c.waiting, waitingTimer{after: d, built: c.at, ch: ch})
	c.mu.Unlock()
	select {
	case c.requests <- d:
	default:
	}
	return ch
}

// nextRequest reports the next wait the loop asked for, or fails the test
// that waited too long to see one.
func (c *pacedClock) nextRequest(t *testing.T, within time.Duration) time.Duration {
	t.Helper()
	select {
	case d := <-c.requests:
		return d
	case <-time.After(within):
		t.Fatal("the loop asked for no timer in the test's window")
		return 0
	}
}

// advance winds the clock forward and delivers every timer now due.
func (c *pacedClock) advance(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	var keep []waitingTimer
	for _, timer := range c.waiting {
		if timer.built.Add(timer.after).After(c.at) {
			keep = append(keep, timer)
			continue
		}
		select {
		case timer.ch <- c.at:
		default:
		}
	}
	c.waiting = keep
	c.mu.Unlock()
}

// nextShortRequest waits for the next timer request inside the window
// (min, bound): the reconnect waits live there, above the settle window's
// one-millisecond asks and under the poll's hourly ones.
func (c *pacedClock) nextShortRequest(t *testing.T, min, bound time.Duration) time.Duration {
	t.Helper()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case d := <-c.requests:
			if d > min && d < bound {
				return d
			}
		case <-deadline.C:
			t.Fatal("no reconnect timer was requested in the test's window")
			return 0
		}
	}
}

// TestScheduledPollingNeverOutrunsTheFeedInterval: five minutes is the
// promise, so no flag and no jitter may schedule a listing closer than it
// against the live feed. A loop with no TestPace claim stands for the real
// deployment even though its provider is a fake: the flag asked for one
// second, and every wait the loop then asks for must be five minutes or
// more, however quiet the rounds stay.
func TestScheduledPollingNeverOutrunsTheFeedInterval(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	first := fixturePair(t, mustTime(t, "2026-02-15T00:00:00Z"))
	fake.set("radar_forecast", "2.0", first.forecastName, first.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", first.maskName, first.maskFile)
	clock := newPacedClock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{
			Store: store, Provider: fake,
			PollInterval: time.Second, // the flag that must not be obeyed
			Now:          clock.Now,
			After:        clock.After,
		})
	}()
	waitFor(t, "", func() string { return currentDigest(t, store) })

	floor := 5 * time.Minute
	waits := []time.Duration{clock.nextRequest(t, 5*time.Second)}
	for range 3 {
		clock.advance(waits[len(waits)-1])
		waits = append(waits, clock.nextRequest(t, 5*time.Second))
	}
	for i, wait := range waits {
		if wait < floor {
			t.Errorf("poll %d was scheduled %s from the previous round, under the five-minute floor", i+1, wait)
		}
		if wait > time.Hour*2 {
			t.Errorf("poll %d was scheduled %s away, past any reason", i+1, wait)
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

// quotaKNMI is the fake under a rate limit: every listing call answers the
// quota wall — until the test lifts it — and the wall names a wait.
type quotaKNMI struct {
	*fakeKNMI
	mu       sync.Mutex
	limit    time.Duration // the wait the wall names
	liftedAt int           // call number after which the wall lifts (0: never)
	calls    int           // gated calls, refused or honoured: what rounds asked
}

func (q *quotaKNMI) gate() (error, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.calls++
	if q.liftedAt > 0 && q.calls > q.liftedAt {
		return nil, false
	}
	return fmt.Errorf("the provider rate limits this key: %w", &opendata.QuotaError{RetryAfter: q.limit}), true
}

func (q *quotaKNMI) ListNewest(ctx context.Context, dataset, version, prefix string, limit int) ([]opendata.File, error) {
	if err, refused := q.gate(); refused {
		return nil, err
	}
	return q.fakeKNMI.ListNewest(ctx, dataset, version, prefix, limit)
}

func (q *quotaKNMI) Lookup(ctx context.Context, dataset, version, name string) (opendata.File, error) {
	if err, refused := q.gate(); refused {
		return opendata.File{}, err
	}
	return q.fakeKNMI.Lookup(ctx, dataset, version, name)
}

// TestAQuotaWallHoldsTheWholeRoundBack: a 429 that names a wait is the
// provider asking to be left alone for it, and a cache that honours it on
// the next listing but not after a notification, a tick, or the listing's
// own next candidate has not honoured it at all. Nothing reaches the
// provider inside the wait; the moment it passes, one round asks again —
// and the last good forecast, if there was one, never stops standing.
func TestAQuotaWallHoldsTheWholeRoundBack(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	first := fixturePair(t, mustTime(t, "2026-02-15T00:00:00Z"))
	fake.set("radar_forecast", "2.0", first.forecastName, first.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", first.maskName, first.maskFile)
	published := newFakeKNMI() // same files, never rate limited: run one
	_ = published
	clock := newPacedClock()
	quota := &quotaKNMI{fakeKNMI: fake, limit: time.Minute}
	source := newChannelSource(16)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		// TestPace belongs to a fake — and this provider is one. The
		// wait under test is the provider's minute, carried on a clock
		// the test winds; nothing here waits a real five minutes.
		done <- ingest.Run(ctx, &ingest.Options{
			Store: store, Provider: quota, Subscriber: source,
			PollInterval: time.Second,
			Now:          clock.Now,
			After:        clock.After,
			TestPace:     true,
		})
	}()

	// The startup round meets the wall and reports it: the store stays
	// empty, because nothing was ever published, but the loop lives.
	deadline := time.Now().Add(5 * time.Second)
	for quota.callsUnderLock() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := currentDigest(t, store); got != "" {
		t.Fatalf("a rate-limited first round published %s", short(got))
	}
	asked := quota.callsUnderLock()
	time.Sleep(100 * time.Millisecond) // the refusal is recorded before the waiting starts

	// Inside the minute, every wake-up is refused by the loop itself:
	// the poll ticks through a few of its short quiet rounds, and two
	// notifications arrive. None of them may reach the provider.
	clock.advance(4 * time.Second)
	source.publish(ingest.Event{Dataset: "radar_forecast", Version: "2.0", Name: first.forecastName})
	source.publish(ingest.Event{Dataset: "radar_forecast", Version: "2.0", Name: first.forecastName})
	time.Sleep(200 * time.Millisecond)
	if got := quota.callsUnderLock(); got != asked {
		t.Errorf("%d provider calls inside the wait the provider named, %d before it", got, asked)
	}

	// The minute passes — and with TestPace the minute the loop armed its
	// first retry with was jitters' doing at most a second wide, so 61
	// virtual seconds from the refusal the edge is behind the loop for
	// certain. The next timer proves the round resumed; that round still
	// meets the wall, and the wait re-arms — another notification inside
	// the re-armed minute buys nothing.
	clock.advance(61 * time.Second)
	source.publish(ingest.Event{Dataset: "radar_forecast", Version: "2.0", Name: first.forecastName})
	deadline = time.Now().Add(5 * time.Second)
	for quota.callsUnderLock() == asked && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if quota.callsUnderLock() == asked {
		t.Fatal("the round never resumed after the wait it was asked to wait out")
	}
	reasked := quota.callsUnderLock()
	clock.advance(3 * time.Second) // still well inside the re-armed minute
	source.publish(ingest.Event{Dataset: "radar_forecast", Version: "2.0", Name: first.forecastName})
	time.Sleep(200 * time.Millisecond)
	if got := quota.callsUnderLock(); got != reasked {
		t.Errorf("%d provider calls inside the re-armed wait, %d at its edge", got, reasked)
	}

	// And when the provider lifts the limit, the next round publishes.
	// The lift is stated before the minute runs out, so whichever wake
	// crosses the edge — a fired timer or this message — meets a wall
	// that has already stepped aside.
	quota.mu.Lock()
	quota.liftedAt = quota.calls
	quota.mu.Unlock()
	clock.advance(time.Minute) // the re-armed minute passes, this time over the wall
	source.publish(ingest.Event{Dataset: "radar_forecast", Version: "2.0", Name: first.forecastName})
	if got := waitFor(t, "", func() string { return currentDigest(t, store) }); got != digestOfPayloadOf(t, first) {
		t.Errorf("after the lift the cache serves %q, want the published pair", short(got))
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

func (q *quotaKNMI) callsUnderLock() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.calls
}

// lookupWall answers listings honestly and refuses only the lookup of the
// accumulation's record — the shape a round takes when the wall is met
// halfway through, with a download about to be spent.
type lookupWall struct {
	*fakeKNMI
	mu      sync.Mutex
	refuses bool
	calls   int
}

func (w *lookupWall) Lookup(ctx context.Context, dataset, version, name string) (opendata.File, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls++
	if w.refuses {
		return opendata.File{}, fmt.Errorf("the provider rate limits this key: %w", &opendata.QuotaError{RetryAfter: time.Minute})
	}
	return w.fakeKNMI.Lookup(ctx, dataset, version, name)
}

func (w *lookupWall) callsUnderLock() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.calls
}

func (w *lookupWall) setRefuses(on bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.refuses = on
}

// TestARoundRefusedHalfwayHoldsTheWholeRoundBack: the wall met at the
// accumulation lookup — after an honoured listing, with a download one
// step away — ends the round exactly like a wall met at the listing, and
// no wake-up inside the named minute spends the download it postponed.
func TestARoundRefusedHalfwayHoldsTheWholeRoundBack(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	first := fixturePair(t, mustTime(t, "2026-02-15T00:00:00Z"))
	fake.set("radar_forecast", "2.0", first.forecastName, first.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", first.maskName, first.maskFile)

	firstRun := func(ctx context.Context, options ingest.Options, done chan<- error) {
		options.Store = store
		options.PollInterval = time.Second
		options.TestPace = true
		go func() { done <- ingest.Run(ctx, &options) }()
	}
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	firstRun(ctx1, ingest.Options{Provider: fake}, done1)
	published := waitFor(t, "", func() string { return currentDigest(t, store) })
	cancel1()
	if err := <-done1; err != nil {
		t.Fatalf("the first run: %v", err)
	}

	wall := &lookupWall{fakeKNMI: fake, refuses: true}
	clock := newPacedClock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	firstRun(ctx, ingest.Options{
		Provider: wall, Now: clock.Now, After: clock.After,
	}, done)
	deadline := time.Now().Add(5 * time.Second)
	for wall.callsUnderLock() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if wall.callsUnderLock() == 0 {
		t.Fatal("the restarted round never asked for the accumulation's record")
	}
	if got := currentDigest(t, store); got != published {
		t.Fatalf("a refused lookup moved the cache to %s", short(got))
	}
	asked := wall.callsUnderLock()
	downloads := wall.downloadTotal()
	time.Sleep(100 * time.Millisecond) // the refusal is recorded before the waiting starts

	// Inside the minute, the timer ticks through its quiet rounds — the
	// rounds it would buy are the rounds the provider asked to postpone.
	clock.advance(4 * time.Second)
	if got := wall.callsUnderLock(); got != asked {
		t.Errorf("%d lookups inside the named minute, %d before it", got, asked)
	}
	if got := wall.downloadTotal(); got != downloads {
		t.Errorf("the postponed round spent %d downloads anyway", got-downloads)
	}

	// The minute passes; the lookup is asked again, still refused, and
	// the wait re-arms.
	clock.advance(61 * time.Second)
	deadline = time.Now().Add(5 * time.Second)
	for wall.callsUnderLock() == asked && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if wall.callsUnderLock() == asked {
		t.Fatal("the round never resumed after the wait it was asked to wait out")
	}
	reasked := wall.callsUnderLock()
	clock.advance(3 * time.Second)
	if got := wall.callsUnderLock(); got != reasked {
		t.Errorf("%d lookups inside the re-armed minute, %d at its edge", got, reasked)
	}

	// Lifted, the next round asks, agrees with the shelf, and still
	// spends no bytes: the wall cost waiting, never a second download.
	wall.setRefuses(false)
	clock.advance(time.Minute)
	if got := waitFor(t, "", func() string {
		if wall.callsUnderLock() > reasked {
			return "asked"
		}
		return ""
	}); got != "asked" {
		t.Fatal("the lifted minute passed without the round asking again")
	}
	if got := wall.downloadTotal(); got != downloads {
		t.Errorf("the wall ended in %d extra downloads; a round that found nothing should fetch nothing", got-downloads)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

// youngSessions is a subscriber whose every session the broker drops the
// moment it opened — a flap in its purest shape.
type youngSessions struct {
	mu       sync.Mutex
	streams  []chan<- ingest.Event
	opens    int
	interval time.Duration // how long each session lives
}

func (s *youngSessions) Subscribe(ctx context.Context) (<-chan ingest.Event, error) {
	out := make(chan ingest.Event, 4)
	s.mu.Lock()
	s.opens++
	s.streams = append(s.streams, out)
	s.mu.Unlock()
	go func() {
		<-time.After(s.streamLifespan())
		close(out)
	}()
	return out, nil
}

func (s *youngSessions) streamLifespan() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.interval
}

func (s *youngSessions) opened() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opens
}

// TestReconnectBacksOffFromShortLivedSessions: a broker that drops every
// session it grants must cost waiting, not hammering. The resubscribes
// spread out on a bounded curve, the listing is not re-asked between them
// (the flap reconciles at most once per interval), and the fallback poll
// keeps its own promise throughout — the cache stays reachable-forever
// while the notifications stay gone-for-now.
func TestReconnectBacksOffFromShortLivedSessions(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	first := fixturePair(t, mustTime(t, "2026-02-15T00:00:00Z"))
	fake.set("radar_forecast", "2.0", first.forecastName, first.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", first.maskName, first.maskFile)
	clock := newPacedClock()
	broker := &youngSessions{interval: time.Millisecond}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{
			Store: store, Provider: fake, Subscriber: broker,
			PollInterval: time.Hour, // the poll is not what is under test
			Now:          clock.Now,
			After:        clock.After,
			TestPace:     true,
		})
	}()
	waitFor(t, "", func() string { return currentDigest(t, store) })

	// The first stream dies young; its reconnect reconciles (that is the
	// reconnect promise). From then on, every resubscribe is a waited
	// one, and the waits grow. The hourly poll sits in the same queue;
	// a reconnect wait is anything a round of minutes below it.
	asked := fake.attemptsUnderLock()
	waits := []time.Duration{clock.nextShortRequest(t, 2*time.Millisecond, time.Minute)}
	for range 3 {
		clock.advance(waits[len(waits)-1] + time.Millisecond) // deliver; the session dies
		waits = append(waits, clock.nextShortRequest(t, 2*time.Millisecond, time.Minute))
	}
	for i := 1; i < len(waits); i++ {
		if waits[i] < waits[i-1] {
			t.Errorf("reconnect wait %d (%s) is shorter than the one before it (%s)", i, waits[i], waits[i-1])
		}
	}
	if broker.opened() > len(waits)+3 {
		t.Errorf("%d sessions opened for %d waited retries; a refused session was attempted unwaited", broker.opened(), len(waits))
	}
	// The reconnect promise is one listing for the episode: the settle
	// window a won-back session opens asks at most once per interval, and
	// under a flapping broker the interval never comes round again.
	if got := fake.attemptsUnderLock(); got > asked+1 {
		t.Errorf("the flap bought %d listing rounds on top of the reconnect promise's one", got-asked-1)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

func (f *fakeKNMI) attemptsUnderLock() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.attempts
}

// TestAReplayBurstReconcilesOnce: at-least-once delivery after a gap hands
// over everything the broker kept in one breath. Each of those events is a
// true statement, and each of them the same statement; a loop that ran one
// listing per line had not read the queue, only its first element (#51).
func TestAReplayBurstReconcilesOnce(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	first := fixturePair(t, mustTime(t, "2026-02-15T00:00:00Z"))
	fake.set("radar_forecast", "2.0", first.forecastName, first.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", first.maskName, first.maskFile)
	source := newChannelSource(16)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{
			Store: store, Provider: fake, Subscriber: source,
			PollInterval: time.Hour,
			TestPace:     true,
		})
	}()
	waitFor(t, "", func() string { return currentDigest(t, store) })

	// The replay: eight true announcements of files the cache may as well
	// already be looking at, all of them already in the queue by the time
	// the loop starts spending them.
	// The radar's own listing is what the burst is about; the longer-range
	// product's listing answers to the clock, and counting it here would be
	// counting a different feed's cadence against this promise.
	quiet := fake.listCountFor("radar_forecast")
	for range 8 {
		source.publish(ingest.Event{Dataset: "radar_forecast", Version: "2.0", Name: first.forecastName})
	}
	deadline := time.Now().Add(5 * time.Second)
	for fake.listCountFor("radar_forecast") == quiet && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if fake.listCountFor("radar_forecast") == quiet {
		t.Fatal("the replay bought no listing at all: the burst was not answered, only swallowed")
	}
	// Give any runaway per-event rounds their chance to pile on: the
	// queue answers the whole burst once, and every event still spends
	// at most the one listing the quiet round spends — what the burst
	// may not buy is one listing per message.
	time.Sleep(500 * time.Millisecond)
	if got := fake.listCountFor("radar_forecast"); got > quiet+1 {
		t.Errorf("eight replayed events bought %d rounds of this feed's listing; the queue wants one answer, not eight",
			got-quiet)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

func (f *fakeKNMI) listsUnderLock() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lists
}

// TestRestartAgainstAnUnchangedPairFetchesNoBytes is the restart promise:
// the store's own publication says which provider revisions its bytes were
// proved against, so a loop with no memory of its own can answer "did
// anything move?" from the shelf. The listing and the file records are
// still asked — they are the evidence question — but the pair is fetched
// zero times, and the same publication stands unchallenged.
func TestRestartAgainstAnUnchangedPairFetchesNoBytes(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	reference := mustTime(t, "2026-12-13T06:00:00Z")
	p := fixturePair(t, reference)
	fake.set("radar_forecast", "2.0", p.forecastName, p.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", p.maskName, p.maskFile)

	firstRun := func(ctx context.Context, done chan<- error) {
		go func() {
			done <- ingest.Run(ctx, &ingest.Options{
				Store: store, Provider: fake, PollInterval: time.Hour, TestPace: true,
			})
		}()
	}
	ctx1, stop1 := context.WithCancel(context.Background())
	defer stop1()
	done1 := make(chan error, 1)
	firstRun(ctx1, done1)
	published := waitFor(t, "", func() string { return currentDigest(t, store) })
	stop1()
	if err := <-done1; err != nil {
		t.Fatalf("the first run: %v", err)
	}
	fetchedBefore := fake.downloadTotal()

	// The restart: a new loop, no memory, the same store and provider.
	listsBefore := fake.listsUnderLock()
	ctx2, stop2 := context.WithCancel(context.Background())
	defer stop2()
	done2 := make(chan error, 1)
	firstRun(ctx2, done2)
	deadline := time.Now().Add(5 * time.Second)
	for fake.listsUnderLock() == listsBefore && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if fake.listsUnderLock() == listsBefore {
		t.Fatal("the restarted loop never listed: the evidence path was never taken")
	}
	time.Sleep(200 * time.Millisecond) // let any stray fetch show itself
	if got := fake.downloadTotal(); got != fetchedBefore {
		t.Errorf("the restart fetched %d files it had never seen, %d in all; the store already vouched for this pair", got-fetchedBefore, got)
	}
	if got := currentDigest(t, store); got != published {
		t.Errorf("the restart moved the cache to %s; an unchanged pair must not", short(got))
	}
	stop2()
	if err := <-done2; err != nil {
		t.Errorf("the second run: %v", err)
	}
}

// TestRestartFetchesARevisionThePublicationCannotVouchFor: the same
// promise read from the other side. The provider corrected the pair since
// the publication was made; the payload's evidence says so by disagreeing,
// and a restarted loop must spend the fetch — and publish the correction
// at the reference time the store already serves (#51, ADR 0010).
func TestRestartFetchesARevisionThePublicationCannotVouchFor(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	reference := mustTime(t, "2026-12-13T06:00:00Z")
	p := fixturePair(t, reference)
	fake.set("radar_forecast", "2.0", p.forecastName, p.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", p.maskName, p.maskFile)

	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() {
		done1 <- ingest.Run(ctx1, &ingest.Options{Store: store, Provider: fake, PollInterval: time.Hour, TestPace: true})
	}()
	if waitFor(t, "", func() string { return currentDigest(t, store) }) == "" {
		t.Fatal("the first run never published")
	}
	cancel1()
	if err := <-done1; err != nil {
		t.Fatalf("the first run: %v", err)
	}
	published := currentDigest(t, store)

	fake.mu.Lock()
	fake.datasets["radar_forecast@2.0"][p.forecastName].lastModified = p.forecastFile.lastModified.Add(45 * time.Minute)
	fake.datasets["nl_rdr_data_rtcor_5m@1.0"][p.maskName].lastModified = p.maskFile.lastModified.Add(45 * time.Minute)
	fake.mu.Unlock()
	before := fake.downloadTotal()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{Store: store, Provider: fake, PollInterval: time.Hour, TestPace: true})
	}()
	corrected := waitFor(t, published, func() string { return currentDigest(t, store) })
	if corrected == "" {
		t.Fatal("the corrected pair never reached the store after the restart")
	}
	if fake.downloadTotal() <= before {
		t.Error("the restart trusted stale evidence over the moved records: no fetch happened")
	}
	manifest, _, err := store.Manifest(t.Context(), "knmi", "nl")
	if err != nil {
		t.Fatal(err)
	}
	if !manifest.Snapshot.UpdatedFrom.Equal(reference) {
		t.Errorf("the correction moved the reference time to %s", manifest.Snapshot.UpdatedFrom)
	}
	// The publication must state the correction it is: the rewritten
	// forecast's record, carried under the bracket that makes a
	// lastModified-after-created a claim instead of a contradiction —
	// the digest moving alone would not tell a stale pair from a
	// correction, and this does.
	reader, _, err := store.Object(manifest.Snapshot.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(reader)
	reader.Close()
	if err != nil {
		t.Fatal(err)
	}
	opened, err := snapshot.Open(raw)
	if err != nil {
		t.Fatal(err)
	}
	var correctedSource *snapshot.Source
	for i := range opened.Metadata().Provenance.Sources {
		if opened.Metadata().Provenance.Sources[i].Role == snapshot.RoleForecast {
			correctedSource = &opened.Metadata().Provenance.Sources[i]
		}
	}
	if correctedSource == nil {
		t.Fatal("the corrected payload names no forecast source")
	}
	if want := reference.Add(2 * time.Minute).Add(45 * time.Minute); !correctedSource.LastModified.Equal(want) {
		t.Errorf("the payload's forecast record dates the revision %s, want %s", correctedSource.LastModified, want)
	}
	if !correctedSource.Bracketed {
		t.Error("a rewritten forecast was published without the bracket that lets it say so")
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

// TestUnverifiableEvidenceNeverSuppressesAFetch: evidence the loop cannot
// read is no evidence at all. With the payload unreadable behind its own
// address, the store cannot vouch for any revision, and the restart has to
// behave like a restart with nothing published: ask, fetch, and let the
// store settle whether the pointer moves (#51).
func TestUnverifiableEvidenceNeverSuppressesAFetch(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	reference := mustTime(t, "2026-12-13T06:00:00Z")
	p := fixturePair(t, reference)
	fake.set("radar_forecast", "2.0", p.forecastName, p.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", p.maskName, p.maskFile)

	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() {
		done1 <- ingest.Run(ctx1, &ingest.Options{Store: store, Provider: fake, PollInterval: time.Hour, TestPace: true})
	}()
	waitFor(t, "", func() string { return currentDigest(t, store) })
	cancel1()
	if err := <-done1; err != nil {
		t.Fatalf("the first run: %v", err)
	}

	// The shelf loses its voice: the payload's bytes no longer hash to
	// their own address. Nothing may be trusted from it.
	objects, err := filepath.Glob(filepath.Join(root, "objects", "*.bin.zz"))
	if err != nil || len(objects) != 1 {
		t.Fatalf("the store should hold one payload: %v", err)
	}
	raw, err := os.ReadFile(objects[0])
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)/2] ^= 0xff
	if err := os.WriteFile(objects[0], raw, 0o600); err != nil {
		t.Fatal(err)
	}

	before := fake.downloadTotal()
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := make(chan error, 1)
	go func() {
		done2 <- ingest.Run(ctx2, &ingest.Options{Store: store, Provider: fake, PollInterval: time.Hour, TestPace: true})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for fake.downloadTotal() == before && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if fake.downloadTotal() == before {
		t.Error("unreadable evidence suppressed the fetch it cannot speak against")
	}
	cancel2()
	err = <-done2
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Errorf("Run: %v", err)
	}
}
