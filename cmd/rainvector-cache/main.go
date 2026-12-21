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
	"strings"
	"syscall"
	"time"

	"github.com/alecthomas/kong"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/server/distribution"
	"github.com/Jasper-Ben/RainVector/internal/server/storage"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// publishCmd puts one forecast snapshot into a store, and is the only command
// here that touches provider files.
type publishCmd struct {
	Root string `required:"" type:"path" help:"Store directory to publish into."`

	Forecast     string `type:"existingfile" help:"KNMI radar_forecast HDF5 file, the same file trip would read."`
	Accumulation string `type:"existingfile" help:"Exact-time accumulation file carrying the domain mask (ADR 0008). Required with --forecast."`
	Revisions    string `type:"existingfile" help:"JSON map of KNMI Open Data revision records the two files were verified at. Required with --forecast."`
	Payload      string `type:"existingfile" help:"Publish an already-encoded snapshot payload instead of provider files. Reads no key and reaches no provider."`

	PublishedAt string `default:"now" help:"When this publication was made, as RFC 3339. A time in the future is refused: a cache's clock is its clients' clock."`
	Replaces    string `default:"" help:"The publication time this one supersedes. Defaults to whatever the store points at now."`
}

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
	store, err := storage.Open(cmd.Root, nil)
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
	opened, err := snapshot.Open(payload)
	if err != nil {
		return err
	}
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
	Root    string `required:"" type:"path" help:"Store directory to serve."`
	Listen  string `default:"127.0.0.1:8080" help:"Address to listen on."`
	BaseURL string `help:"The address this cache is reachable at, which its documents name. Required to serve beyond loopback, and https there: an anonymous download of CC BY weather has no reason to travel in plaintext."`
	Prefix  string `default:"" help:"Full path prefix to answer under, including the protocol's own api/v1 segment. Defaults to api/v1, or to the mount path in --base-url with api/v1 inside it."`
}

func (cmd *serveCmd) Run(host runContext) error {
	prefix, err := cmd.prefix()
	if err != nil {
		return err
	}
	if err := cmd.checkTransport(); err != nil {
		return err
	}
	base, err := storage.BaseURL(cmd.BaseURL)
	if err != nil {
		return err
	}
	store, err := storage.Open(cmd.Root, &storage.Options{BaseURL: base})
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
	fmt.Fprintf(host.stdout, "serving %s from %s on %s\n", prefix, cmd.Root, cmd.Listen)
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
	if host == "" || host == "::" || host == "0.0.0.0" || strings.HasPrefix(host, "0:") {
		return fmt.Errorf("--listen %s answers every interface, which needs --base-url naming this cache over https", cmd.Listen)
	}
	if host != "localhost" && !strings.HasPrefix(host, "127.") && host != "::1" {
		if !strings.HasPrefix(cmd.BaseURL, "https://") {
			return fmt.Errorf("--listen %s is reachable beyond this machine, so --base-url must name the https address this cache is served at", cmd.Listen)
		}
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

// runContext carries the host's stdout to commands: Kong binds it by its
// concrete type, keeping main() honest about where output goes.
type runContext struct{ stdout io.Writer }

func run(args []string, stdout io.Writer) error {
	var cli struct {
		Publish publishCmd `cmd:"" help:"Publish one forecast snapshot into a cache store."`
		Serve   serveCmd   `cmd:"" help:"Serve a cache store's catalog, manifests and payloads."`
	}
	parser, err := kong.New(&cli,
		kong.Name("rainvector-cache"),
		kong.Description("Publish and serve RainVector forecast snapshots."),
		kong.UsageOnError(),
	)
	if err != nil {
		return err
	}
	parsed, err := parser.Parse(args)
	if err != nil {
		return err
	}
	return parsed.Run(runContext{stdout: stdout})
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "rainvector-cache:", err)
		os.Exit(1)
	}
}
