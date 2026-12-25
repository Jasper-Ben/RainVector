// SPDX-License-Identifier: MIT

package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/logging"

	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// S3Config names the bucket a store lives in, and is the whole of what an
// operator has to say about a shelf: where it answers, which bucket, under what
// prefix, and how a name is attached to the address. Credentials are not in
// here on purpose: they come from the environment or the platform's own
// credential mechanism, so that no manifest, chart value or command line in
// this repository ever holds one (DESIGN.md 8.1).
type S3Config struct {
	// Bucket is required: a RainVector cache never writes to a bucket it
	// invented, and an endpoint that guesses one on the operator's behalf
	// would be a cache publishing into somebody else's shelf.
	Bucket string

	// Endpoint points at a provider other than the one the SDK's own endpoint
	// rules would pick — a RustFS, a Garage, an on-premise gateway. Empty means
	// the provider's published endpoint for Region.
	Endpoint string

	// Region is the signing region, which an S3-compatible provider that is
	// not Amazon's usually ignores but still requires to be a string.
	Region string

	// Prefix keeps several caches in one bucket. It is a key prefix, not a
	// path, and it is the store's own: the protocol's URLs never name it.
	Prefix string

	// PathStyle addresses the bucket in the path (endpoint/bucket/key) rather
	// than in the host (bucket.endpoint/key). Providers on a private network
	// usually have no wildcard DNS for the second form, and a cache that got
	// this wrong would talk to a host that does not exist.
	PathStyle bool

	// AllowInsecureHTTP says "this bucket is on a network I control, and the
	// hop to it is not where my threat model lives". It is an operator's
	// confirmation rather than a default: without it an http endpoint is
	// refused, the same way a cache's own public address is refused in
	// plaintext (ADR 0004).
	AllowInsecureHTTP bool

	// LeaseTTL is how long a lease this process holds is believed to be held
	// without being renewed. See hold: a bucket has no kernel to release a
	// lock for a process that died, so the promise is told as a deadline.
	// Zero means defaultLeaseTTL.
	LeaseTTL time.Duration

	// Logf receives lease losses and unusual acquisition events.
	Logf func(format string, args ...any)
}

// defaultLeaseTTL is how long a claim on a lease stands without renewal, and is
// renewed at a third of it. It is a trade stated rather than a constant found:
// long enough that a pod restarted under a rollout is not told the shelf is
// busy for ten minutes after its predecessor was killed without warning, short
// enough that a publisher which died uncleanly stops being believed dead within
// a coffee break.
const defaultLeaseTTL = 90 * time.Second

// OpenS3 opens the same store on an S3-compatible bucket: the same layout, the
// same publication order, the same protocol to the client, and a different
// answer to "what happens when two publishers meet" (ADR 0003).
//
// What this does at startup is read the shelf (open), and what it does not do
// is create the bucket: a cache that provisioned its own storage would be a
// cache that publishes into a bucket nobody decided it should have.
func OpenS3(config S3Config, options *Options) (*Store, error) {
	if err := config.check(); err != nil {
		return nil, err
	}
	if config.Logf == nil && options != nil {
		config.Logf = options.Logf
	}
	shelf, err := newBucket(config)
	if err != nil {
		return nil, err
	}
	return open(shelf, options)
}

// check is the configuration as a refusal: what has to be true before a request
// is ever signed.
func (c S3Config) check() error {
	if strings.TrimSpace(c.Bucket) == "" {
		return errors.New("storage: no bucket: an S3 cache publishes into a bucket that already exists, so name it with --s3-bucket")
	}
	if !isValidBucket(c.Bucket) {
		return fmt.Errorf("storage: the bucket %q is not a name S3 allows: 3 to 63 lower-case characters, letters, digits, dots and hyphens", c.Bucket)
	}
	if c.Prefix != "" {
		cleaned := strings.Trim(c.Prefix, "/")
		if cleaned == "" || strings.Contains(cleaned, "//") || strings.Contains(cleaned, "..") {
			return fmt.Errorf("storage: the key prefix %q is not a clean prefix", c.Prefix)
		}
	}
	if c.Endpoint == "" {
		return nil
	}
	parsed, err := url.Parse(c.Endpoint)
	if err != nil || parsed.Host == "" {
		return fmt.Errorf("storage: the storage endpoint %s is not a URL", safeEndpoint(c.Endpoint))
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return fmt.Errorf("storage: the storage endpoint %s carries a path, and a bucket's address is the origin: put the rest in --s3-prefix", safeEndpoint(c.Endpoint))
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("storage: the storage endpoint %s carries credentials, a query or a fragment; an S3 cache signs its requests and asks for none of these", safeEndpoint(c.Endpoint))
	}
	if parsed.Scheme != "https" {
		if parsed.Scheme != "http" {
			return fmt.Errorf("storage: the storage endpoint %s speaks %q; a bucket speaks http or https", safeEndpoint(c.Endpoint), parsed.Scheme)
		}
		if !isLoopback(parsed.Hostname()) && !c.AllowInsecureHTTP {
			// Payload and manifests are public weather, but the request that
			// fetches them carries a signature computed from a secret, and a
			// private presigned URL never should travel in the clear. An
			// operator who knows the hop is theirs says so.
			return fmt.Errorf("storage: the storage endpoint %q would sign requests over an open connection; use https, or say the network is private with --s3-allow-insecure-http", c.Endpoint)
		}
	}
	return nil
}

// isValidBucket is the naming rule S3 publishes, applied to the two forms that
// are actually legal (and refusing the ones that would be silently reinterpreted
// into a different bucket: a leading dot, an uppercase name, a trailing hyphen).
func isValidBucket(name string) bool {
	if len(name) < 3 || len(name) > 63 {
		return false
	}
	var previous byte
	for i := range len(name) {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '.' || c == '-':
			if i == 0 || previous == '.' || previous == '-' || c == '.' && i == len(name)-1 {
				return false
			}
		default:
			return false
		}
		previous = c
	}
	return true
}

// bucket is a store standing on an S3-compatible shelf.
type bucket struct {
	config S3Config
	client *s3.Client
	// who names this process to the shelf, so that a lease can be told from a
	// stranger's.
	who  string
	now  func() time.Time
	logf func(format string, args ...any)

	// The last time this shelf was proved to refuse a conditional write to a
	// name it already holds, which is what putNew's promise rests on.
	probeMu sync.Mutex
	probeOK bool
	probeAt time.Time

	// The latest local renewal for each lease name, identified by its exit
	// channel. A release for an earlier renewal can stop without reading the
	// shelf once another acquisition has registered here.
	holdsMu sync.Mutex
	holds   map[string]chan struct{}
	// acquisitions numbers the leases this process has taken out.
	acquisitions atomic.Uint64
}

// nextAcquisition names one acquisition of a lease by this process, which is the
// fact a claim cannot otherwise state about a holder that has leased the same
// name twice.
func (b *bucket) nextAcquisition() string {
	return fmt.Sprintf("%s/%d", b.who, b.acquisitions.Add(1))
}

func newBucket(config S3Config) (*bucket, error) {
	ctx := context.Background()
	logf := config.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	var options []func(*awsconfig.LoadOptions) error
	if config.Region != "" {
		options = append(options, awsconfig.WithRegion(config.Region))
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, options...)
	if err != nil {
		return nil, fmt.Errorf("storage: no storage credentials: %w", err)
	}
	// The SDK's own chatter goes where this deployment's other operational
	// lines go, minus its per-request debug noise: what a cache operator needs
	// from a storage client is the sentence explaining a failure, which the
	// SDK also returns as an error (ADR 0003's promise is that an outage is
	// stated, not that it is echoed).
	sdkLogger := logf
	cfg.Logger = logging.LoggerFunc(func(classification logging.Classification, format string, v ...any) {
		if classification == logging.Debug {
			return
		}
		sdkLogger("storage: "+format, v...)
	})

	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if config.Endpoint != "" {
			endpoint := config.Endpoint
			o.BaseEndpoint = &endpoint
		}
		o.UsePathStyle = config.PathStyle
		// Payloads are already content-addressed by their own digest, and an
		// extra integrity header per PUT is a compatibility question this
		// store would rather not ask of every provider (DESIGN.md 8.2: the
		// endpoint is tested, not assumed).
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
	})
	ttl := config.LeaseTTL
	if ttl <= 0 {
		ttl = defaultLeaseTTL
	}
	return &bucket{
		config: S3Config{
			Bucket: config.Bucket, Endpoint: config.Endpoint, Region: config.Region,
			Prefix: strings.Trim(config.Prefix, "/"), PathStyle: config.PathStyle,
			AllowInsecureHTTP: config.AllowInsecureHTTP, LeaseTTL: ttl,
		},
		client: client,
		who:    holderID(),
		now:    time.Now,
		logf:   logf,
	}, nil
}

func (b *bucket) shelf() string {
	address := b.config.Endpoint
	if address == "" {
		address = "region " + b.config.Region
	}
	if b.config.Prefix != "" {
		return fmt.Sprintf("bucket s3://%s/%s (%s)", b.config.Bucket, b.config.Prefix, address)
	}
	return fmt.Sprintf("bucket s3://%s (%s)", b.config.Bucket, address)
}

// full is a key as this bucket spells it.
func (b *bucket) full(key string) string {
	if b.config.Prefix == "" {
		return key
	}
	return b.config.Prefix + "/" + key
}

// relative is a bucket key as this store spells it, and false for a key that
// lives outside this store's prefix — which can only be another store sharing
// the bucket, and is none of this one's business.
func (b *bucket) relative(key string) (string, bool) {
	if b.config.Prefix == "" {
		return key, true
	}
	rest, found := strings.CutPrefix(key, b.config.Prefix+"/")
	return rest, found
}

func (b *bucket) ensure(ctx context.Context) error {
	// HeadBucket is the one request that answers the three ways a bucket
	// deployment is misconfigured before any forecast is involved: no such
	// bucket, no route to the endpoint, and a credential that will not open it.
	if _, err := b.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(b.config.Bucket)}); err != nil {
		return fmt.Errorf("storage: %s could not be opened: %w", b.shelf(), b.explain(err))
	}
	return nil
}

func (b *bucket) get(ctx context.Context, key string) ([]byte, error) {
	raw, _, err := b.read(ctx, key)
	return raw, err
}

// read is the one way this shelf's bytes come back: bounded the way a
// directory's reader bounds them (a payload is a payload and a manifest is a
// manifest, and anything bigger is not one), and carrying the version tag the
// shelf put on them, because a lease is acted on only under the version it was
// read at. Anything that does not need the tag calls get.
func (b *bucket) read(ctx context.Context, key string) ([]byte, string, error) {
	if err := cleanKey(key); err != nil {
		return nil, "", err
	}
	out, err := b.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(b.config.Bucket),
		Key:    aws.String(b.full(key)),
	})
	if err != nil {
		return nil, "", fmt.Errorf("storage: %s could not be read from %s: %w", key, b.shelf(), b.explain(err))
	}
	defer out.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(out.Body, maxKeyBytes(key)+1))
	if err != nil {
		return nil, "", fmt.Errorf("storage: %s could not be read from %s: %w", key, b.shelf(), err)
	}
	if int64(len(raw)) > maxKeyBytes(key) {
		return nil, "", fmt.Errorf("storage: %s on %s is past the %s its kind allows: %w",
			key, b.shelf(), sizeText(maxKeyBytes(key)), ErrCorrupt)
	}
	var tag string
	if out.ETag != nil {
		tag = *out.ETag
	}
	return raw, tag, nil
}

func (b *bucket) size(ctx context.Context, key string) (int64, bool, error) {
	if err := cleanKey(key); err != nil {
		return 0, false, err
	}
	out, err := b.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(b.config.Bucket),
		Key:    aws.String(b.full(key)),
	})
	if err != nil {
		if errors.Is(b.explain(err), fs.ErrNotExist) {
			return 0, false, nil
		}
		// The explained error, as everywhere else that wraps one: the code the
		// provider answered with is a fact for this package's sentinel tests,
		// and the advice an operator reads is a fact for them. Wrapping the
		// raw error here would keep the advice out of the one message that a
		// read failure actually prints.
		return 0, false, fmt.Errorf("storage: %s could not be inspected on %s: %w", key, b.shelf(), b.explain(err))
	}
	if out.ContentLength == nil {
		return 0, true, nil // a provider that will not say; the read still bounds itself
	}
	return *out.ContentLength, true, nil
}

func (b *bucket) put(ctx context.Context, key string, raw []byte) error {
	if err := cleanKey(key); err != nil {
		return err
	}
	if _, err := b.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(b.config.Bucket),
		Key:    aws.String(b.full(key)),
		Body:   bytes.NewReader(raw),
		// The length is stated rather than chunked: a provider that has to
		// decode a chunked body to learn how big the object is has never been
		// the one this was tested against (DESIGN.md 8.2).
		ContentLength: aws.Int64(int64(len(raw))),
	}); err != nil {
		return fmt.Errorf("storage: %s could not be written to %s: %w", key, b.shelf(), b.explain(err))
	}
	return nil
}

func (b *bucket) remove(ctx context.Context, key string) error {
	if err := cleanKey(key); err != nil {
		return err
	}
	if _, err := b.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(b.config.Bucket),
		Key:    aws.String(b.full(key)),
	}); err != nil {
		return fmt.Errorf("storage: %s could not be removed from %s: %w", key, b.shelf(), b.explain(err))
	}
	return nil
}

// putMatch overwrites a name only while it is still the version named.
func (b *bucket) putMatch(ctx context.Context, key string, raw []byte, tag string) error {
	if err := cleanKey(key); err != nil {
		return err
	}
	_, err := b.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(b.config.Bucket),
		Key:           aws.String(b.full(key)),
		Body:          bytes.NewReader(raw),
		ContentLength: aws.Int64(int64(len(raw))),
		IfMatch:       aws.String(tag),
	})
	if err != nil {
		return fmt.Errorf("storage: %s could not be conditionally written on %s: %w", key, b.shelf(), b.explain(err))
	}
	return nil
}

// removeMatch deletes a name only while it is still the version named, and says
// so when the shelf refused: the caller decides whether a refusal ends its
// business — a claim that moved since it was read is somebody else's now — or is
// a reason to look at the shelf again.
//
// This is what makes a lease safe to take over. Two publishers can both read the
// same expired claim, and the one that reaches for it second must delete the
// claim it read and not the claim the other wrote in the meantime; a delete that
// names the version it saw is refused by the shelf when that version is gone, so
// the loser of the race goes back to waiting instead of deleting the winner's
// lease out from under it. An unconditional delete here would be two publishers
// that each hold what they believe is the only lease, publishing twice into one
// shelf (ADR 0003), which is the failure this whole package exists to prevent.
func (b *bucket) removeMatch(ctx context.Context, key, tag string) error {
	if err := cleanKey(key); err != nil {
		return err
	}
	if _, err := b.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket:  aws.String(b.config.Bucket),
		Key:     aws.String(b.full(key)),
		IfMatch: aws.String(tag),
	}); err != nil {
		return fmt.Errorf("storage: %s could not be removed from %s: %w", key, b.shelf(), b.explain(err))
	}
	return nil
}

func (b *bucket) list(ctx context.Context, prefix string) ([]string, error) {
	if prefix == "" || strings.HasPrefix(prefix, "/") || strings.Contains(prefix, "..") {
		return nil, fmt.Errorf("storage: %q is not a prefix this store could list: %w", prefix, ErrCorrupt)
	}
	var (
		keys   []string
		token  *string
		rounds int
	)
	for {
		out, err := b.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket:            aws.String(b.config.Bucket),
			Prefix:            aws.String(b.full(prefix)),
			ContinuationToken: token,
		})
		if err != nil {
			return nil, fmt.Errorf("storage: %s could not be listed on %s: %w", prefix, b.shelf(), b.explain(err))
		}
		for _, object := range out.Contents {
			if object.Key == nil {
				continue
			}
			key, mine := b.relative(*object.Key)
			if mine {
				keys = append(keys, key)
			}
		}
		if out.IsTruncated == nil || !*out.IsTruncated {
			return keys, nil
		}
		token = out.NextContinuationToken
		// A shelf with more pages than this is a shelf being listed under
		// someone else's feet; refusing is better than a walk that never ends.
		if rounds++; rounds > 100 {
			return nil, fmt.Errorf("storage: listing %s on %s did not end: %w", prefix, b.shelf(), ErrCorrupt)
		}
	}
}

// S3 can refuse a conditional mutation with 412 if the version no longer
// matches, or with 409 if another mutation wins while it is in flight. Either
// way, reread the shelf rather than acting again on the version we had.
var (
	errVersionMoved       = errors.New("storage: the version changed during the request")
	errPreconditionFailed = fmt.Errorf("%w: the condition did not hold", errVersionMoved)
)

// checkConditionalWrites asks the shelf, once an hour, whether it actually
// refuses a second conditional write to a name it already holds. An endpoint
// that ignores If-None-Match would otherwise turn this package's one-writer
// promise into two publishers agreeing to disagree, and that is a fact about the
// deployment that has to be said at startup rather than discovered during an
// outage (DESIGN.md 8.2: compatibility is tested, not assumed).
func (b *bucket) checkConditionalWrites(ctx context.Context) error {
	b.probeMu.Lock()
	defer b.probeMu.Unlock()
	if b.probeOK && b.now().Sub(b.probeAt) <= time.Hour {
		return nil
	}
	probe := leasesDir + "/.write-check-" + b.who
	var err error
	for range 2 {
		err = b.probeConditionalWrites(ctx, probe)
		if !errors.Is(err, errVersionMoved) {
			break
		}
		// A 409 says a request raced us, not that the shelf enforced our
		// condition. Retry once so a working shelf can answer the question
		// itself. If it still cannot, leave the result uncached for the next
		// acquisition rather than calling the shelf safe or broken.
	}
	if err != nil {
		_ = b.removeOnce(ctx, probe)
		if errors.Is(err, errVersionMoved) {
			return fmt.Errorf("storage: the conditional write check on %s could not settle: %w", b.shelf(), err)
		}
		return err
	}
	if err := b.removeOnce(ctx, probe); err != nil {
		return err
	}
	b.probeOK, b.probeAt = true, b.now()
	return nil
}

func (b *bucket) probeConditionalWrites(ctx context.Context, probe string) error {
	raw := []byte("probe")
	for attempt := range 2 {
		err := b.putNew(ctx, probe, raw)
		if errors.Is(err, errPreconditionFailed) {
			continue // the probe object can already be there after an interrupted check
		}
		if err != nil {
			return err
		}
		if attempt == 1 {
			return fmt.Errorf("storage: %s accepted a second write to a name that was already taken, so it cannot keep a cache's single writer: refuse this deployment until conditional writes work", b.shelf())
		}
	}
	// The probe needs evidence that the shelf enforced the condition we
	// supplied. Only a failed precondition proves that; a raced request
	// is not evidence either way.
	if err := b.putMatch(ctx, probe, raw, mismatchedTag); !errors.Is(err, errPreconditionFailed) {
		if errors.Is(err, errVersionMoved) {
			return err
		}
		return fmt.Errorf("storage: %s did not refuse a write under a version tag that never matched it, so it cannot keep a cache's single writer: refuse this deployment until conditional overwrites work", b.shelf())
	}
	if err := b.removeMatch(ctx, probe, mismatchedTag); !errors.Is(err, errPreconditionFailed) {
		if errors.Is(err, errVersionMoved) {
			return err
		}
		return fmt.Errorf("storage: %s did not refuse a delete under a version tag that never matched it, so it cannot keep a cache's single writer: refuse this deployment until conditional deletes work", b.shelf())
	}
	return nil
}

// putNew asks the shelf to write only while the key is empty. The shelf, not
// the publisher, refuses the second claimant (ADR 0003).
func (b *bucket) putNew(ctx context.Context, key string, raw []byte) error {
	if err := cleanKey(key); err != nil {
		return err
	}
	if _, err := b.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(b.config.Bucket),
		Key:           aws.String(b.full(key)),
		Body:          bytes.NewReader(raw),
		ContentLength: aws.Int64(int64(len(raw))),
		IfNoneMatch:   aws.String("*"),
	}); err != nil {
		return fmt.Errorf("storage: %s could not be claimed on %s: %w", key, b.shelf(), b.explain(err))
	}
	return nil
}

func (b *bucket) removeOnce(ctx context.Context, key string) error {
	if _, err := b.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(b.config.Bucket),
		Key:    aws.String(b.full(key)),
	}); err != nil {
		return fmt.Errorf("storage: %s could not be removed from %s: %w", key, b.shelf(), b.explain(err))
	}
	return nil
}

// safeEndpoint is an endpoint with the parts nobody needs to see taken out. A
// mistake is worth quoting back to whoever made it, and a key inside the address
// is not: what an operator needs from the message is the host they typed, which
// survives; what must not survive is the secret they typed into it, because an
// error like this one ends up in a log, and a log is read by more people than a
// command line is (DESIGN.md 8: credentials are not to be exposed).
func safeEndpoint(raw string) string {
	raw = endpointSecret.ReplaceAllString(raw, "${1}***@")
	if cut := strings.IndexAny(raw, "?#"); cut >= 0 {
		raw = raw[:cut]
	}
	return raw
}

var endpointSecret = regexp.MustCompile(`(://)[^/@]*@`)

// mismatchedTag is a version tag no object has ever carried, which is what a
// conditional delete needs to be told in order to be refused: see the probe in
// checkConditionalWrites.
const mismatchedTag = `"00000000000000000000000000000000"`

// claim is what a lease says on the shelf: who holds it, which of that process's
// acquisitions of the name it is, and until when. The acquisition is there because
// a claim's other two facts cannot settle the argument a release has to win: a
// process that let a lease run out and took the name again is, to the bucket, the
// same holder as the one whose release callback is still being called, and the
// conditional delete that tells those two apart can only be written after reading
// the one thing that can — a number this process hands out one at a time
// (ADR 0003).
type claim struct {
	Holder      string    `json:"holder"`
	Acquisition string    `json:"acquisition,omitempty"`
	At          time.Time `json:"at"`
	Until       time.Time `json:"until"`
}

// hold takes a lease out of a shelf that has no locks.
//
// The claim is created conditionally, so exactly one of the publishers asking at
// the same moment is told it won; it names its holder and a deadline, and the
// holder renews it in the background while it is alive. A holder that is killed
// outright is therefore believed alive until the deadline and believed dead after
// it, which is the one thing a bucket cannot do better without a third service to
// agree with (ADR 0003): a deployment prevents overlap by how it rolls out, and
// the lease is what makes an overlap refuse rather than double-publish.
func (b *bucket) hold(ctx context.Context, name string, block bool) (lease, error) {
	key := leaseKey(name)
	interval := b.config.LeaseTTL / 3
	// One number per acquisition, and the same one however many times the race
	// below comes round: what is named is this process's attempt, not the request
	// that happens to win it.
	acquisition := b.nextAcquisition()
	attempt := ctx
	retriedEmpty := false
	var stopRetry context.CancelFunc
	defer func() {
		if retriedEmpty && errors.Is(attempt.Err(), context.DeadlineExceeded) {
			b.logf("the %s lease claim kept disappearing on %s; giving up at the retry deadline", name, b.shelf())
		}
		if stopRetry != nil {
			stopRetry()
		}
	}()
	for {
		if err := attempt.Err(); err != nil {
			return lease{}, err
		}
		at := b.now()
		wanted := claim{Holder: b.who, Acquisition: acquisition, At: at.UTC(), Until: at.UTC().Add(b.config.LeaseTTL)}
		raw, err := json.Marshal(wanted)
		if err != nil {
			return lease{}, err
		}
		// A conflict in the capability check says nothing about the lease
		// key. Only a refusal of the create itself sends us to read it.
		if err := b.checkConditionalWrites(attempt); err != nil {
			return lease{}, err
		}
		createErr := b.putNew(attempt, key, append(raw, '\n'))
		if createErr != nil && !errors.Is(createErr, errVersionMoved) {
			return lease{}, createErr
		}
		if createErr == nil {
			retriedEmpty = false
			work, release, end := b.keep(ctx, key, name, interval, wanted)
			lock := lease{
				work:    work,
				release: release,
				verify: func(ctx context.Context) error {
					err := b.verifyClaim(ctx, key, name, acquisition)
					if errors.Is(err, ErrLeaseHeld) {
						end(err)
					}
					return err
				},
			}
			if name == ingestLeaseName {
				verify := lock.verify
				lock.status = func() (IngestStatus, func(IngestStatus) error, error) {
					return b.claimStatus(work, verify, acquisition)
				}
			}
			return lock, nil
		}
		// Amazon S3 can answer a conditional create with 409 when a
		// concurrent DELETE wins. That says the version moved, not
		// that somebody holds the name: ask what is there now.
		held, tag, err := b.readClaim(attempt, key)
		if errors.Is(err, fs.ErrNotExist) {
			// A release that has already finished is not worth waiting
			// for. Retry immediately, just once for a non-blocking caller.
			if block || !retriedEmpty {
				if !retriedEmpty {
					attempt, stopRetry = b.retryEmptyClaim(ctx, name, block)
				}
				retriedEmpty = true
				continue
			}
			return lease{}, createErr
		}
		if err != nil {
			return lease{}, err
		}
		if block {
			retriedEmpty = false
			if stopRetry != nil {
				stopRetry()
				attempt, stopRetry = ctx, nil
			}
		}
		if held.Until.After(b.now()) {
			if !block {
				return lease{}, fmt.Errorf("%w: %s, held by %s until %s",
					ErrLeaseHeld, name, held.Holder, held.Until.Format(time.RFC3339))
			}
			select {
			case <-ctx.Done():
				return lease{}, ctx.Err()
			case <-time.After(interval):
			}
			continue
		}
		// The claim is stale: whoever wrote it is not renewing it. It is
		// deleted under the version this process just read, and the race is run
		// again. The version is what makes that safe: two publishers that both
		// decided the same deadline had run out are still racing on a
		// conditional write, and the one that arrives second finds its delete
		// refused because the name it read is already the winner's claim, so it
		// waits again rather than removing the winner's lease (removeMatch).
		err = b.removeMatch(ctx, key, tag)
		if err == nil || errors.Is(err, fs.ErrNotExist) || errors.Is(err, errVersionMoved) {
			// Gone, already gone, or somebody's by now: each of those says "the
			// race is still being run", and the loop runs it again.
			continue
		}
		return lease{}, err
	}
}

func (b *bucket) retryEmptyClaim(ctx context.Context, name string, block bool) (context.Context, context.CancelFunc) {
	b.logf("the %s lease claim disappeared during acquisition on %s; retrying the conditional create", name, b.shelf())
	// Bound a shelf that never settles on an empty name even for callers
	// without a deadline. An actual claim ends this retry, not the lock wait.
	if _, bounded := ctx.Deadline(); block && !bounded {
		return context.WithTimeout(ctx, b.config.LeaseTTL)
	}
	return ctx, nil
}

// verifyClaim checks the claim this publication acquired. A process can take
// over one of its own expired claims, so the holder alone cannot tell an older
// publication whether it still has the right to move the pointer.
func (b *bucket) verifyClaim(ctx context.Context, key, name, acquisition string) error {
	held, _, err := b.readClaim(ctx, key)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: %s, whose claim is no longer on %s at all", ErrLeaseHeld, name, b.shelf())
		}
		return err
	}
	if !held.mine(b.who, acquisition) {
		return fmt.Errorf("%w: %s, taken over by a different acquisition held by %s on %s", ErrLeaseHeld, name, held.Holder, b.shelf())
	}
	if !held.Until.After(b.now()) {
		return fmt.Errorf("%w: %s, whose deadline of %s on %s passed while this process was busy",
			ErrLeaseHeld, name, held.Until.Format(time.RFC3339), b.shelf())
	}
	return nil
}

// keep renews one acquisition and ends its work if it cannot keep the claim.
func (b *bucket) keep(ctx context.Context, key, name string, interval time.Duration, owned claim) (context.Context, func(), context.CancelCauseFunc) {
	work, end := context.WithCancelCause(ctx)
	done := make(chan struct{})
	lost := func(format string, args ...any) {
		select {
		case <-done:
			return
		default:
		}
		reason := fmt.Sprintf(format, args...)
		cause := fmt.Errorf("%w: %s", ErrLeaseHeld, reason)
		end(cause)
		if context.Cause(work) == cause {
			b.logf("%s", reason)
		}
	}
	acquisition := owned.Acquisition
	var once sync.Once
	stop := func() { once.Do(func() { close(done) }) }
	// Renewal joins the goroutine before it deletes anything. A release that
	// only signalled and walked away could delete the claim while a renewal of
	// its own was still in the air: the renewal would land afterwards with a
	// newer version tag, the conditional delete would miss, and the claim would
	// sit out its deadline with nobody holding it — which the next process to
	// start pays for by waiting a lease TTL to learn that nothing is coming.
	exited := make(chan struct{})
	b.holdsMu.Lock()
	if b.holds == nil {
		b.holds = map[string]chan struct{}{}
	}
	// An expired acquisition's release callback can still be in flight.
	b.holds[key] = exited
	b.holdsMu.Unlock()
	go func() {
		defer close(exited)
		defer end(nil)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		until := owned.Until
		expiry := time.NewTimer(until.Sub(b.now()))
		defer expiry.Stop()
		expired := func() {
			lost("the %s lease passed its deadline without a renewal on %s", name, b.shelf())
		}
		confirmDeadline := func(deadline time.Time) {
			if !until.Equal(deadline) {
				until = deadline
				expiry.Reset(until.Sub(b.now()))
			}
		}
		// With no answer, keep the last confirmed deadline but do not
		// write. A definitive loss ends the work rather than waiting.
		readVersion := func(renew context.Context) (tag string, keep bool) {
			held, seen, err := b.readClaim(renew, key)
			if err != nil {
				if work.Err() != nil {
					return "", false
				}
				if errors.Is(err, fs.ErrNotExist) {
					lost("the %s lease is no longer on %s", name, b.shelf())
					return "", false
				}
				b.logf("the %s lease could not be checked on %s: %v", name, b.shelf(), err)
				return "", true
			}
			if !held.mine(b.who, acquisition) {
				lost("the %s lease was taken over by %s on %s", name, held.Holder, b.shelf())
				return "", false
			}
			if !held.Until.After(b.now()) {
				expired()
				return "", false
			}
			confirmDeadline(held.Until)
			return seen, true
		}
		var seen string
		for {
			select {
			case <-done:
				return
			case <-work.Done():
				return
			case <-expiry.C:
				expired()
				return
			case <-ticker.C:
			}
			// A renewal in flight cannot keep the lease alive past the last
			// deadline the shelf confirmed, even if the shelf stops answering.
			remaining := until.Sub(b.now())
			if remaining <= 0 {
				expired()
				return
			}
			renew, cancelRenewal := context.WithTimeout(work, min(remaining, interval+10*time.Second))
			if seen == "" {
				var keep bool
				seen, keep = readVersion(renew)
				if !keep {
					cancelRenewal()
					return
				}
				if seen == "" {
					cancelRenewal()
					continue
				}
			}
			at := b.now().UTC()
			if !until.After(at) {
				cancelRenewal()
				expired()
				return
			}
			next := claim{Holder: b.who, Acquisition: acquisition, At: at, Until: at.Add(b.config.LeaseTTL)}
			raw, err := json.Marshal(next)
			if err != nil {
				cancelRenewal()
				return
			}
			// Renew only against the version this acquisition last read.
			err = b.putMatch(renew, key, append(raw, '\n'), seen)
			seen = ""
			if errors.Is(err, errVersionMoved) || errors.Is(err, fs.ErrNotExist) {
				// A PUT that timed out may have reached the shelf after
				// all. If it still names this live acquisition, keep the
				// version it shows for the next tick. A release checks
				// that same identity only to remove its claim, not to
				// resume work it already gave up.
				var keep bool
				seen, keep = readVersion(renew)
				cancelRenewal()
				if !keep {
					return
				}
				continue
			}
			cancelRenewal()
			if err != nil {
				if work.Err() != nil {
					return
				}
				b.logf("the %s lease could not be renewed on %s: %v", name, b.shelf(), err)
				continue
			}
			confirmDeadline(next.Until)
		}
	}()
	var released sync.Once
	return work, func() {
		// This callback speaks for one acquisition. If the name has been leased
		// again since, the claim on the shelf belongs to that later one, and
		// removing it here would hand the shelf to a third process while a
		// publisher is still writing it.
		if !b.stillHolds(key, exited) {
			return
		}
		// A callback called twice is a caller that has lost track, and asking the
		// shelf twice is a way to delete what a later holder wrote in between.
		// This latch is not the one stop() uses: sync.Once is not reentrant, and
		// a latch that waits on itself is a process that never shuts down.
		released.Do(func() {
			stop()
			select {
			case <-exited:
			case <-time.After(10 * time.Second):
				// The renewal goroutine was still somewhere in a request when this
				// process decided to stop. Waiting longer would be a restart held up
				// by a socket, and the delete below names whatever version the shelf
				// reports and asks again if that version has moved in the meantime.
				b.logf("the %s lease renewal had not finished as it was released on %s", name, b.shelf())
			}
			// The claim is left in place when it is somebody else's by now, and
			// deleted when it is still this process's, so that a deployment coming
			// up behind this one does not have to wait out a deadline that nobody
			// is holding any more. The delete names the version that was just read,
			// and the acquisition is asked again before each attempt: the wait for
			// the renewal can outlast this process's own deadline, and a store that
			// leased the name again meanwhile holds a claim this callback has no
			// right to remove, however much the name inside the claim agrees with
			// its own.
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			for range 3 {
				if !b.stillHolds(key, exited) {
					return
				}
				held, seen, err := b.readClaim(ctx, key)
				if errors.Is(err, fs.ErrNotExist) {
					return // another delete already released it
				}
				if err != nil {
					b.logf("the %s lease could not be read to release it on %s: %v", name, b.shelf(), err)
					break
				}
				if !held.mine(b.who, acquisition) {
					// Somebody else's claim, or this process's own name written by
					// a later acquisition of it: either way it is not this one's to
					// remove, and whoever holds it will release it. This test is
					// inside the loop rather than only at the top of the callback
					// because a name can be leased again in the interval between
					// asking the shelf and being answered by it.
					break
				}
				err = b.removeMatch(ctx, key, seen)
				if err == nil || errors.Is(err, fs.ErrNotExist) {
					return
				}
				if !errors.Is(err, errVersionMoved) {
					b.logf("the %s lease was not released on %s, so the next publisher there waits for its deadline: %v", name, b.shelf(), err)
					return
				}
				// Refused because the version moved between the read and the delete.
				// Reading the shelf again is the only answer a bucket allows, and a
				// claim of ours that is still there is a claim of ours to remove.
			}
		})
	}, end
}

// mine identifies a claim this acquisition can renew or release. A legacy
// claim without an acquisition still expires normally but cannot match.
func (c claim) mine(who, acquisition string) bool {
	return c.Holder == who && c.Acquisition == acquisition
}

// stillHolds reports whether exited belongs to the latest local acquisition
// of this key. The claim on the shelf still needs to match before it is deleted.
func (b *bucket) stillHolds(key string, exited chan struct{}) bool {
	b.holdsMu.Lock()
	defer b.holdsMu.Unlock()
	return b.holds[key] == exited
}

// readClaim reads a lease claim and the version tag the shelf has for it, and
// says so plainly when the key holds something that is not one. The tag comes
// along because a claim is only ever acted on under the version it was read at:
// see removeMatch and the renewal in keep.
func (b *bucket) readClaim(ctx context.Context, key string) (claim, string, error) {
	raw, tag, err := b.read(ctx, key)
	if err != nil {
		return claim{}, "", err
	}
	var held claim
	if err := json.Unmarshal(raw, &held); err != nil || held.Holder == "" || held.Until.IsZero() {
		return claim{}, "", fmt.Errorf("storage: %s on %s is not a lease this store can read: %w", key, b.shelf(), ErrCorrupt)
	}
	if tag == "" {
		return claim{}, "", fmt.Errorf("storage: %s on %s came back with no version tag, and a lease that cannot name the claim it means cannot be taken over or released safely: %w",
			key, b.shelf(), ErrCorrupt)
	}
	return held, tag, nil
}

// explain says whether the name is missing, a conditional mutation was
// refused, or the shelf itself is unreachable or unwilling. The status and
// code ride along: an operator needs the sentence the provider said.
func (b *bucket) explain(err error) error {
	if err == nil {
		return nil
	}
	var notFound *types.NotFound
	var noSuchKey *types.NoSuchKey
	if errors.As(err, &notFound) || errors.As(err, &noSuchKey) {
		return fmt.Errorf("%w: %w", fs.ErrNotExist, err)
	}
	var api smithy.APIError
	if errors.As(err, &api) {
		switch api.ErrorCode() {
		case "NoSuchKey", "404", "NotFound":
			return fmt.Errorf("%w: %w", fs.ErrNotExist, err)
		case "PreconditionFailed", "ConditionalRequestFailed", "PreconditionFailedException":
			return fmt.Errorf("%w: %w", errPreconditionFailed, err)
		case "ConditionalRequestConflict":
			return fmt.Errorf("%w: %w", errVersionMoved, err)
		// Forbidden is what several implementations answer where Amazon's would
		// say AccessDenied, and an operator reading only the code would be told
		// that something is forbidden without being told which of the two things
		// to go and fix: a key pair that is wrong, or a right key pair whose
		// identity was never given this bucket.
		case "AccessDenied", "InvalidAccessKeyId", "SignatureDoesNotMatch", "Forbidden":
			return fmt.Errorf("storage: %s refused the credentials this process has — either the key pair is wrong, or this identity was never given this bucket: %w", b.shelf(), err)
		case "NoSuchBucket":
			return fmt.Errorf("storage: %s does not exist: a cache never creates its own bucket (DESIGN.md 8.1): %w", b.shelf(), err)
		}
	}
	return err
}

// holderID names this process to the shelf: enough of a host and a pid to read
// in an operator's log, and enough randomness to be unique among two containers
// that share a host name.
func holderID() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown"
	}
	random := make([]byte, 4)
	if _, err := rand.Read(random); err != nil {
		random = []byte{0, 0, 0, 0}
	}
	return fmt.Sprintf("%s-%d-%s", host, os.Getpid(), hex.EncodeToString(random))
}

// maxKeyBytes is the ceiling a key's bytes may have, whichever shelf holds it:
// the payload bound docs/protocol.md puts on a download, and a much smaller one
// for documents, which are names, digests and times.
func maxKeyBytes(key string) int64 {
	if strings.HasPrefix(key, objectsDir+"/") {
		return snapshot.MaxPayloadBytes
	}
	return maxDocumentBytes
}
