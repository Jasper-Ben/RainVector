// SPDX-License-Identifier: MIT

// Command rainvector-cache publishes and serves RainVector forecast snapshots.
//
// It is a separate program from rainvector on purpose: a cache is a long-running
// service for strangers, and the code that reads a provider's files with a
// personal key must not be the same process that answers anonymous requests for
// weather (DESIGN.md 4.3, ADR 0003). One command writes a store, the other reads
// it. Neither needs a key once a payload exists, and neither ever sees a route,
// a departure time or a coordinate — a cache that could answer a question about a
// trip would eventually answer one.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/alecthomas/kong"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi/notify"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi/opendata"
	"github.com/Jasper-Ben/RainVector/internal/server/distribution"
	"github.com/Jasper-Ben/RainVector/internal/server/ingest"
	"github.com/Jasper-Ben/RainVector/internal/server/storage"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
	"github.com/Jasper-Ben/RainVector/internal/version"
)

// publishCmd puts one forecast snapshot into a store, and is the only command
// here that touches provider files.
type publishCmd struct {
	Store storeFlags `embed:""`

	Forecast     string `type:"existingfile" help:"KNMI radar_forecast HDF5 file, the same file trip would read."`
	Accumulation string `type:"existingfile" help:"Exact-time accumulation file carrying the domain mask (ADR 0008). Required with --forecast."`
	Revisions    string `type:"existingfile" help:"JSON map of KNMI Open Data revision records the two files were verified at. Required with --forecast."`
	Payload      string `type:"existingfile" help:"Publish an already-encoded snapshot payload instead of provider files. Reads no key and reaches no provider."`

	PublishedAt string `default:"now" help:"When this publication was made, as RFC 3339. A time in the future is refused: a cache's clock is its clients' clock."`
	Replaces    string `default:"" help:"The publication time this one supersedes. Defaults to whatever the store points at now."`
}

// Run publishes one snapshot and prints the two addresses clients will be
// pointed at. Nothing here starts a service or reads a key: an operator who
// wants a scheduled publication runs this command from one, so the process that
// holds provider credentials never answers a stranger's request (ADR 0003).
func (cmd *publishCmd) Run(host runContext) error {
	payload, err := cmd.payload()
	if err != nil {
		return err
	}
	publishedAt, err := parseTime(cmd.PublishedAt, "published-at")
	if err != nil {
		return err
	}
	if publishedAt.After(time.Now()) {
		return fmt.Errorf("--published-at %s is in the future: a snapshot published from a clock that runs ahead will look older than it is to every client, and no client can tell", cmd.PublishedAt)
	}
	replaces, err := parseTime(cmd.Replaces, "replaces")
	if err != nil {
		return err
	}
	// Read the payload, and settle what it is, before the store is opened or a
	// pointer is anywhere near a rename: a cache advertises a snapshot by pointing at
	// it, so a snapshot this command is about to point clients at has to be one a
	// client will accept. Publishing a forecast that covers a corner of the domain, or
	// an hour of the horizon, would leave the latest manifest offering weather that
	// every client is obliged to refuse — and a command that published it and then
	// complained would have left the failure on the operator's disk rather than in its
	// exit status (DESIGN.md 4.1; issue #9's failed publication leaves the previous
	// forecast intact).
	opened, err := snapshot.Open(payload)
	if err != nil {
		return err
	}
	// The domain comes from the product the payload says it is, because the
	// payload is the only statement here about what is being published: an
	// operator pointing a cache at a longer-range snapshot must not have to
	// name a second flag that could disagree with the bytes.
	product, known := snapshot.ProductForRegion(opened.Region())
	if !known {
		return fmt.Errorf("refusing to publish this payload: it is %s/%s %s as %s, which is not a product this cache knows",
			opened.Region().Provider, opened.Region().Dataset, opened.Region().DatasetVersion, opened.Region().ID)
	}
	if err := product.Domain.Check(opened); err != nil {
		return fmt.Errorf("refusing to publish this payload: %w", err)
	}
	store, err := cmd.Store.open(&storage.Options{Logf: logCache})
	if err != nil {
		return err
	}
	manifest, err := store.Publish(context.Background(), storage.Publication{
		Payload:     payload,
		PublishedAt: publishedAt,
		Replaces:    replaces,
	})
	if err != nil {
		return err
	}
	// What a client will be pointed at, in the address form it will use — not
	// this machine's file layout, which is nobody else's business and changes
	// when the store's layout does. The region comes from the payload, as every
	// other fact about it does: this command never lets an operator name a
	// region the bytes do not describe.
	region := opened.Region()
	reference, err := protocol.ManifestPath(region.Provider, region.ID)
	if err != nil {
		return err
	}
	object, err := protocol.ObjectPath(manifest.Snapshot.SHA256)
	if err != nil {
		return err
	}
	fmt.Fprintf(host.stdout, "manifest=%s\nobject=%s\n", reference, object)
	return nil
}

// payload produces the file clients will fetch, from whichever input was named.
// Two inputs and never a mixture: encoding a provider pair and pasting an
// unrelated payload beside it would publish a forecast whose provenance describes
// different weather than its samples (ADR 0001).
func (cmd *publishCmd) payload() ([]byte, error) {
	switch {
	case cmd.Payload != "" && cmd.Forecast != "":
		return nil, errors.New("name one source: provider files or --payload, not both")
	case cmd.Payload != "":
		return readLimited(cmd.Payload, snapshot.MaxPayloadBytes)
	case cmd.Forecast == "":
		return nil, errors.New("publish needs --forecast and --accumulation, or --payload")
	}
	if cmd.Accumulation == "" || cmd.Revisions == "" {
		return nil, errors.New("--forecast needs --accumulation for the domain mask and --revisions for the provider records behind both files (ADR 0008)")
	}
	product, err := knmi.Open(cmd.Forecast)
	if err != nil {
		return nil, err
	}
	observation, err := knmi.Open(cmd.Accumulation)
	if err != nil {
		return nil, err
	}
	raw, err := readLimited(cmd.Revisions, maxRevisionsBytes)
	if err != nil {
		return nil, err
	}
	var revisions map[string]knmi.FileRevision
	if err := json.Unmarshal(raw, &revisions); err != nil {
		return nil, fmt.Errorf("read KNMI file revisions: %w", err)
	}
	masked, err := product.WithDomainMask(observation,
		revisions[product.Source.Name], revisions[observation.Source.Name])
	if err != nil {
		return nil, err
	}
	forecast, err := snapshot.KNMI(product, masked)
	if err != nil {
		return nil, err
	}
	return snapshot.Encode(forecast)
}

// serveCmd is the anonymous half: it reads a store and answers, and reads no key
// and no provider.
type serveCmd struct {
	Store   storeFlags `embed:""`
	Listen  string     `default:"127.0.0.1:8080" help:"Address to listen on."`
	BaseURL string     `help:"The address this cache is reachable at, which its documents name. Required to serve beyond loopback, and https there: an anonymous download of CC BY weather has no reason to travel in plaintext."`
	Prefix  string     `default:"" help:"Full path prefix to answer under, including the protocol's own api/v1 segment. Defaults to api/v1, or to the mount path in --base-url with api/v1 inside it."`
}

// Run serves a store until the process is asked to stop. It reads no key and
// contacts no provider: everything it can answer was published before it
// started, which is what lets a cache run on a host with no route to the
// provider at all (ADR 0003).
func (cmd *serveCmd) Run(host runContext) error {
	prefix, err := cmd.prefix()
	if err != nil {
		return err
	}
	if err := cmd.checkTransport(); err != nil {
		return err
	}
	// No --base-url is a cache that has not been told where it is reachable,
	// which is the normal state for a private HTTP upstream behind a proxy that
	// terminates TLS (ADR 0004) and for every test here. It is allowed: the
	// documents then state relative addresses only, which is all a client needs
	// and nothing a deployment address can contradict.
	options := &storage.Options{}
	if cmd.BaseURL != "" {
		base, err := storage.BaseURL(cmd.BaseURL)
		if err != nil {
			return err
		}
		options.BaseURL = base
	}
	store, err := cmd.Store.open(options)
	if err != nil {
		return err
	}
	handler := distribution.New(store)
	handler.Prefix = prefix
	handler.Logf = func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "rainvector-cache: "+format+"\n", args...)
	}
	server := &http.Server{
		Addr:    cmd.Listen,
		Handler: handler,
		// A cache serves strangers, so the time it will spend waiting for a
		// request's headers is bounded rather than whatever a client takes.
		ReadHeaderTimeout: 10 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errs := make(chan error, 1)
	go func() { errs <- server.ListenAndServe() }()
	fmt.Fprintf(host.stdout, "serving %s from %s on %s\n", prefix, store.Shelf(), cmd.Listen)
	select {
	case err := <-errs:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	}
}

// prefix is where under the host this cache answers. A --base-url that names a
// path is a deployment behind a proxy, and its documents must say the same thing
// its routes do (DESIGN.md 5.2), so the path is taken from it unless an operator
// states a prefix of their own.
func (cmd *serveCmd) prefix() (string, error) {
	if cmd.Prefix != "" {
		prefix := strings.Trim(cmd.Prefix, "/")
		if prefix == "" {
			return "", errors.New("--prefix cannot be empty: the protocol's addresses begin with a path segment")
		}
		return prefix, nil
	}
	if cmd.BaseURL != "" {
		parsed, err := url.Parse(cmd.BaseURL)
		if err != nil {
			return "", fmt.Errorf("--base-url: %w", err)
		}
		// The path in a base URL is where the deployment is mounted, and the
		// protocol's own prefix sits inside that, because a document that named
		// its addresses without it would send clients somewhere else.
		if path := strings.Trim(parsed.Path, "/"); path != "" {
			return path + "/" + protocol.Prefix, nil
		}
	}
	return protocol.Prefix, nil
}

// checkTransport refuses to answer to the open internet in a configuration that
// would leak which regions a device fetches to anyone watching: a cache bound to
// a routable address must know the https address it is reachable at, which is
// also the address it puts in its own documents. Loopback is exempt, because
// that is where a test's own server lives.
func (cmd *serveCmd) checkTransport() error {
	host, _, err := net.SplitHostPort(cmd.Listen)
	if err != nil {
		host = cmd.Listen
	}
	// Loopback is exempt, because that is where a test's own server lives.
	// A bind to every interface is reachable beyond this machine by the
	// same fact as a routable address is, and the container of a compose
	// deployment binds exactly this way behind its proxy: what makes it
	// safe is not the interface but knowing the https address it is
	// published at.
	if host == "localhost" || strings.HasPrefix(host, "127.") || host == "::1" {
		return nil
	}
	if !strings.HasPrefix(cmd.BaseURL, "https://") {
		return fmt.Errorf("--listen %s is reachable beyond this machine, so --base-url must name the https address this cache is served at", cmd.Listen)
	}
	return nil
}

// maxRevisionsBytes bounds the provider-records file this command reads. The
// records are names, digests and times; the whole archive of them for one
// dataset fits far inside this.
const maxRevisionsBytes = 1 << 20

// readLimited reads a file with a ceiling, so a mistyped path to something huge
// is an error rather than this process's memory.
func readLimited(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("%s is %d bytes, past the %d this command can use", path, info.Size(), limit)
	}
	return io.ReadAll(file)
}

// readSecretFile reads a credentials file under the same rules the client
// binary enforces (cmd/rainvector's connection command): a regular file,
// readable by nobody but its owner, of bounded size. O_NONBLOCK matters:
// opening a FIFO blocking would hang the daemon before the refusal.
func readSecretFile(path string) (string, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s is readable by group or others; make it readable only by you (chmod go-rwx) before using it as a secret file", path)
	}
	raw, err := io.ReadAll(io.LimitReader(file, 1<<16+1))
	if err != nil {
		return "", err
	}
	if len(raw) > 1<<16 {
		return "", fmt.Errorf("%s is past what any key can be", path)
	}
	return string(raw), nil
}

func parseTime(value, flag string) (time.Time, error) {
	if value == "" || value == "now" {
		return time.Time{}, nil
	}
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("--%s: %q is not an RFC 3339 time", flag, value)
	}
	return at.UTC(), nil
}

// pruneCmd reclaims the objects no forecast on offer needs any more. It is a command
// rather than a background job because an operator should decide when a cache is
// allowed to forget: a deployment runs it on a schedule, the way it would configure a
// bucket's lifecycle rule, and a cache that deletes on its own initiative is a cache
// nobody can reason about during an outage (ADR 0005; DESIGN.md: retention).
type pruneCmd struct {
	Store storeFlags `embed:""`
}

func (cmd *pruneCmd) Run(host runContext) error {
	store, err := cmd.Store.open(&storage.Options{Logf: logCache})
	if err != nil {
		return err
	}
	ctx := host.ctx
	if ctx == nil {
		notified, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		ctx = notified
	}
	removed, err := store.Prune(ctx)
	if err != nil {
		return err
	}
	for _, one := range removed {
		fmt.Fprintf(host.stdout, "removed=%s\n", one)
	}
	fmt.Fprintf(host.stdout, "pruned=%d\n", len(removed))
	return nil
}

// runContext carries the host's stdout to commands: Kong binds it by its
// concrete type, keeping main() honest about where output goes. The context
// is the host's lifetime — nil for the ordinary program, whose long-running
// commands stop at the terminal's signals themselves, and a test's own
// context where a test needs to say "stop" without killing the process that
// runs it.
type runContext struct {
	stdout io.Writer
	ctx    context.Context
}

// cacheCLI is the whole command set: the four things a cache deployment does,
// named by what an operator does with them rather than by the packages behind
// them. A test that the deployment files' flags are the flags this program
// accepts is written against this type.
type cacheCLI struct {
	Version bool       `help:"Print the version and exit."`
	Publish publishCmd `cmd:"" help:"Publish one forecast snapshot into a cache store."`
	Serve   serveCmd   `cmd:"" help:"Serve a cache store's catalog, manifests and payloads."`
	Ingest  ingestCmd  `cmd:"" help:"Keep a cache store current from KNMI's files, forever."`
	Prune   pruneCmd   `cmd:"" help:"Reclaim stored objects no manifest names any more."`
}

func run(args []string, stdout io.Writer) error {
	return runWithContext(nil, args, stdout)
}

func runWithContext(ctx context.Context, args []string, stdout io.Writer) error {
	var cli cacheCLI
	parser, err := kong.New(&cli,
		kong.Name("rainvector-cache"),
		kong.Description("Publish and serve RainVector forecast snapshots."),
		kong.UsageOnError(),
	)
	if err != nil {
		return err
	}
	// --version alone names no command, which is everything this program
	// requires of it: Kong's refusal of a command-less grammar arrives as a
	// parse error after the flag itself has been read, and a version answer
	// must not wait on the command the operator never meant to run.
	parsed, err := parser.Parse(args)
	if cli.Version {
		fmt.Fprintf(stdout, "rainvector-cache %s\n", version.String())
		return nil
	}
	if err != nil {
		return err
	}
	return parsed.Run(runContext{stdout: stdout, ctx: ctx})
}

// ingestCmd is the cache's long-lived provider half: it holds the key, talks
// to KNMI, and writes the store that serve answers from — and it answers no
// stranger. It is the scheduled publish of the publish command grown into a
// loop, for a deployment that wants the cache current without a cron
// (DESIGN.md 4.2). ADR 0003 still splits the processes: this one never
// listens on a socket, and the serving process needs neither key nor route.
type ingestCmd struct {
	Store   storeFlags `embed:""`
	APIURL  string     `name:"api-url" default:"https://api.dataplatform.knmi.nl" help:"KNMI Open Data endpoint to read listings and bytes from."`
	KeyFile string     `type:"path" help:"File holding the personal KNMI Open Data API key, readable by nobody but its owner. Defaults to rainvector/knmi-open-data-api-key inside the OS configuration directory; KNMI_OPEN_DATA_API_KEY is honoured when no file is configured. The same key authenticates the Notification Service."`

	// Notifications is the loop's ears, not its authority: knmi subscribes
	// to KNMI's file events, off polls the listing alone. Both modes act
	// only on what the listing confirms, so "off" costs reaction speed and
	// nothing at all in correctness.
	Notifications string `default:"knmi" enum:"knmi,off" help:"knmi watches the KNMI Notification Service and polls as fallback; off polls only."`
	ClientID      string `default:"" help:"Notification Service client id. The broker replays missed events to a named session, so a deployment must give one stable id unique to itself; the broker keeps one session per name, so two installs sharing a name displace each other. Empty means the host name, which a Kubernetes pod's is not: a rollout changes it, and that is exactly when events get missed — on Kubernetes, pass an explicit id."`

	// NotificationKeyFile names the Notification Service token when it is
	// not the Open Data key. KNMI's portal issues keys per product, and
	// many products share one consumer key, so the Open Data key is the
	// default and a separate token is one flag away rather than a
	// surprise failure at the broker.
	NotificationKeyFile string        `name:"notification-key-file" type:"path" help:"File holding the Notification Service token, for the deployment whose notification token is not its Open Data key. KNMI_NOTIFICATION_SERVICE_KEY is honoured when no file is configured; without either, the Open Data key is offered."`
	PollInterval        time.Duration `type:"duration" default:"5m" help:"First fallback poll spacing; quiet rounds back off from it. Against the live KNMI feed it is never below the feed's own five-minute cadence, however set (KNMI fair use); only a loop pointed at a test endpoint may poll faster."`

	// Products names which of the two forecasts this cache ingests, by the
	// same key a client's refresh uses. Empty is both, which is what a cache
	// is for; naming one is a deployment's answer to a key that cannot read
	// the other dataset or an uplink that cannot pay for it. The provider
	// needs no second secret either way: one Open Data key lists and fetches
	// both datasets, and the notification token is unchanged.
	Products []string `name:"product" help:"Ingest only this product: nowcast (the five-minute radar nowcast) or longer-range (the hourly HARMONIE run). Repeat the flag for both; empty ingests both. A cache that publishes one product leaves every device that asks for the trip's whole answer short of half of it."`

	// logf receives the loop's lines; the test puts its own here rather
	// than fighting the process-global stderr for them.
	logf func(format string, args ...any)
}

// Run keeps the store current until the host's lifetime ends: signals stop
// it the way they stop serve, and a test's cancelled context stops it the
// way a test needs. The lease is the whole safety story against double
// publication — two loops over one store would fetch twice the quota to
// publish the same bytes, and their bookkeeping, not least the status page
// /metrics reads, would race.
func (cmd *ingestCmd) Run(host runContext) error {
	key, err := providerKey(cmd.KeyFile)
	if err != nil {
		return err
	}
	// The key travels to KNMI and only to KNMI: the same rule refresh
	// enforces for --api-url, because a key that will be offered to
	// whatever --api-url says is a key an operator has already sent.
	if err := opendata.EndpointAllowed(cmd.APIURL); err != nil {
		return err
	}
	store, err := cmd.Store.open(&storage.Options{Logf: logCache})
	if err != nil {
		return err
	}
	return cmd.ingest(host, store, key)
}

func (cmd *ingestCmd) ingest(host runContext, store *storage.Store, key string) error {
	ctx := host.ctx
	if ctx == nil {
		notified, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		ctx = notified
	}

	// The notification key is resolved only when notifications are on: a
	// deployment that polls must not be grounded by a stale key file for a
	// service it chose not to call.
	var subscriber ingest.Subscriber
	if cmd.Notifications == "knmi" {
		notificationKey, err := notificationKey(cmd.NotificationKeyFile, key)
		if err != nil {
			return err
		}
		clientID := cmd.ClientID
		if clientID == "" {
			if hostname, err := os.Hostname(); err == nil {
				clientID = "rainvector-cache-" + hostname
			}
		}
		subscriber = &notify.Subscriber{Password: notificationKey, ClientID: clientID}
	}

	logf := cmd.logf
	if logf == nil {
		logf = logCache
	}
	// One client for both feeds, and one notice log beside it: the provider
	// says in a response header that a dataset is going away, and the only
	// person who can act on that is the operator of the cache that ingests it.
	deprecations := new(opendata.DeprecationLog)
	sources, err := cmd.feeds()
	if err != nil {
		return err
	}
	return ingest.Run(ctx, &ingest.Options{
		Started:      func() { fmt.Fprintf(host.stdout, "ingesting into %s\n", store.Shelf()) },
		Store:        store,
		Provider:     &opendata.Client{BaseURL: cmd.APIURL, APIKey: key, Deprecations: deprecations},
		Subscriber:   subscriber,
		Sources:      sources,
		Deprecations: deprecations,
		PollInterval: cmd.PollInterval,
		Logf:         logf,
		// An endpoint that is not KNMI's own is the provider somebody
		// invented for a test: only such a loop may poll below the
		// minute, because the minute is a promise made to KNMI.
		TestPace: opendata.IsLoopback(cmd.APIURL),
	})
}

// feeds is which products this cache ingests, named the way a client's refresh
// names them. Both by default, because a cache that published only one would
// leave every device that asked for the trip's whole answer short of half of it.
// One product is the flag's for a deployment whose key cannot read the other
// dataset, or whose uplink cannot pay for 11 MB an hour of rain nobody asked
// about — and it is stated as a flag rather than guessed from the key, because a
// cache that silently dropped a product would be a cache whose clients cannot
// tell an outage from a policy.
func (cmd *ingestCmd) feeds() ([]ingest.Source, error) {
	named := cmd.Products
	if len(named) == 0 {
		return ingest.DefaultSources, nil
	}
	var sources []ingest.Source
	namedOnce := map[string]bool{}
	for _, name := range named {
		source, ok := ingest.SourceForKey(name)
		if !ok {
			return nil, fmt.Errorf("--product %q is not a product this cache ingests; the choices are %s and %s",
				name, snapshot.NowcastProduct.Key, snapshot.LongerRangeProduct.Key)
		}
		if namedOnce[source.Product.Key] {
			// One feed per product, because a second would ask the same provider the
			// same questions twice over and spend the polling allowance of a product
			// that has no second feed to spend it on.
			return nil, fmt.Errorf("--product %s was named twice: this cache runs one feed per product",
				source.Product.Key)
		}
		namedOnce[source.Product.Key] = true
		sources = append(sources, source)
	}
	return sources, nil
}

// providerKey reads the Open Data key the way rainvector refresh reads it —
// the file's whitespace is the file's problem, the environment is the
// fallback — because an operator who configured one machine should find the
// cache configured by the same act.
func providerKey(keyFile string) (string, error) {
	if keyFile == "" {
		if config, err := os.UserConfigDir(); err == nil {
			candidate := filepath.Join(config, "rainvector", "knmi-open-data-api-key")
			if _, err := os.Stat(candidate); err == nil {
				keyFile = candidate
			}
		}
	}
	if keyFile != "" {
		raw, err := readSecretFile(keyFile)
		if err != nil {
			return "", err
		}
		if key := strings.TrimSpace(raw); key != "" {
			return key, nil
		}
		return "", fmt.Errorf("%s holds no key", keyFile)
	}
	if key := strings.TrimSpace(os.Getenv("KNMI_OPEN_DATA_API_KEY")); key != "" {
		return key, nil
	}
	return "", errors.New("no KNMI Open Data API key: set KNMI_OPEN_DATA_API_KEY, write the key to $XDG_CONFIG_HOME/rainvector/knmi-open-data-api-key readable only by you, or pass --key-file")
}

// notificationKey resolves the broker password: the named file, the
// environment, or the Open Data key this process already holds.
func notificationKey(keyFile, fallback string) (string, error) {
	if keyFile != "" {
		raw, err := readSecretFile(keyFile)
		if err != nil {
			return "", err
		}
		if key := strings.TrimSpace(raw); key != "" {
			return key, nil
		}
		return "", fmt.Errorf("%s holds no key", keyFile)
	}
	if key := strings.TrimSpace(os.Getenv("KNMI_NOTIFICATION_SERVICE_KEY")); key != "" {
		return key, nil
	}
	return fallback, nil
}

func logCache(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "rainvector-cache: "+format+"\n", args...)
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "rainvector-cache:", err)
		os.Exit(1)
	}
}

// storeFlags is the shelf a command works on, and it is the same on every
// command: either a directory this host owns, or a bucket that already exists.
// The two are alternatives rather than settings, which is why naming both is an
// error and naming neither is one too — a cache that guessed where its forecasts
// live would be a cache publishing into a shelf nobody chose (ADR 0003).
type storeFlags struct {
	// No path mapper: kong's would read an empty value as the working
	// directory, and an empty value is what a deployment passes when this is
	// not the store it chose (deploy/compose names both stores from one file,
	// leaving the other's variables empty). A cache that took its shelf to be
	// wherever it happened to start would be publishing into nobody's volume.
	Root string `help:"Store directory to work on: the filesystem shelf, on a host directory or a mounted volume."`

	S3Bucket            string `name:"s3-bucket" help:"Bucket to work on instead of a directory. It has to exist already: a cache never provisions its own storage."`
	S3Endpoint          string `name:"s3-endpoint" help:"Address of an S3-compatible endpoint that is not Amazon's, as in http://rustfs:9000. Credentials come from the environment or the platform's own mechanism, never from a flag."`
	S3Region            string `name:"s3-region" default:"us-east-1" help:"Region to sign storage requests in, which a provider that is not Amazon's usually reads as a formality."`
	S3Prefix            string `name:"s3-prefix" help:"Key prefix this cache's own keys start with, for a bucket that carries more than one cache."`
	S3PathStyle         bool   `name:"s3-path-style" help:"Address the bucket in the path rather than in the host name: what a provider on a private network usually needs."`
	S3AllowInsecureHTTP bool   `name:"s3-allow-insecure-http" help:"Say that an http storage endpoint is on a network you control, so that plaintext to it is a choice rather than a default. Credentials are never sent in the clear either way."`
}

// open is the one place the shelf is chosen, so that no command can read a
// different store from the one another command wrote.
func (flags *storeFlags) open(options *storage.Options) (*storage.Store, error) {
	switch {
	case flags.Root != "" && flags.S3Bucket != "":
		return nil, errors.New("one store at a time: this command names both a directory (--root) and a bucket (--s3-bucket)")
	case flags.S3Bucket != "":
		return storage.OpenS3(storage.S3Config{
			Bucket:            flags.S3Bucket,
			Endpoint:          flags.S3Endpoint,
			Region:            flags.S3Region,
			Prefix:            flags.S3Prefix,
			PathStyle:         flags.S3PathStyle,
			AllowInsecureHTTP: flags.S3AllowInsecureHTTP,
		}, options)
	case flags.Root != "":
		return storage.Open(flags.Root, options)
	default:
		return nil, errors.New("no store: name either a directory (--root) or a bucket (--s3-bucket, with --s3-endpoint where the provider is not Amazon's)")
	}
}
