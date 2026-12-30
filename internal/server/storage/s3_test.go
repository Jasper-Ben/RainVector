// SPDX-License-Identifier: MIT

package storage

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// These tests stand the store up on an S3-compatible shelf they answer
// themselves: the same publication, the same pointers, the same lease, held
// together by a fake that speaks the HTTP the bucket protocol is made of. What
// an endpoint's real behaviour means for a deployment is a different claim and is
// proved somewhere else — against RustFS in tools/helm-smoke.sh — and these
// tests are honest about which half they can show (DESIGN.md 8.2: compatibility
// is tested, not assumed).

const testBucket = "rainvector-test"

// fakeBucket is the half of S3 this package asks of it — HEAD/GET/PUT/DELETE on
// a key, a prefixed listing, a conditional write — plus the two failures an
// operator actually hits: a shelf that stops answering, and a shelf that accepts
// a conditional write it should have refused.
type fakeBucket struct {
	mu      sync.Mutex
	objects map[string][]byte
	// down is the storage outage: every request is refused the way a bucket
	// under pressure refuses it.
	down bool
	// ignoreConditions is the endpoint that does not implement If-None-Match
	// and does not say so, which is the compatibility failure this package
	// promises to detect rather than run on.
	ignoreConditions bool
	// ignoreDeleteConditions honours a conditional create and ignores a
	// conditional delete, which is the half-implemented endpoint that would let
	// a late publisher remove a lease another one had just taken over.
	ignoreDeleteConditions bool
	// refuse answers every request with this S3 error code, which is how a
	// deployment whose credentials stopped being accepted is reproduced: the
	// bucket is there, and this process is not welcome at it.
	refuse string
	// refuseStatus is the HTTP status that comes with refuse, because the
	// codes arrive with the statuses they were specified with, and a fake that
	// invented its own would be testing nothing.
	refuseStatus int
	// maxKeys makes a listing answer in pages, because a bucket's listing is
	// paginated whether or not this test's shelf is big.
	maxKeys int32
	// holdPuts, when non-nil, is a shelf that answers a write only when the test
	// lets it: the way to keep one request of ours in the air while the process
	// decides what to do with the version it read.
	holdPuts chan struct{}
	// arrivals, when set, hears about each request as it comes in, which is how a
	// test learns that a write it is waiting behind has arrived at the shelf rather
	// than merely having been decided upon.
	arrivals chan string

	requests map[string]int
}

func newFakeBucket() *fakeBucket {
	return &fakeBucket{objects: map[string][]byte{}, requests: map[string]int{}, maxKeys: 1000}
}

// etagOf is the version tag the fake puts on bytes, which is what a tag is for:
// it changes when the object's content changes and not when it does not, the way
// a bucket's MD5 of an un-partitioned object does. A constant would make every
// conditional delete match, and the lease tests would be asserting nothing.
func etagOf(body []byte) string {
	return `"` + fmt.Sprintf("%x", md5.Sum(body)) + `"`
}

func (f *fakeBucket) handler() http.Handler {
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests[request.Method+" "+bucketOf(request.URL.Path)]++
		if f.arrivals != nil {
			select {
			case f.arrivals <- request.Method + " " + request.URL.Path:
			default: // a listener that is not keeping up is no reason to stop
			}
		}
		if f.down {
			// The SDK retries this a few times and then fails, which is the
			// path a storage outage takes.
			writeS3Error(response, http.StatusServiceUnavailable, "ServiceUnavailable", "Please reduce your request rate")
			return
		}
		// Every request this package sends is signed, and a request that was
		// not is a bug in this package rather than a hole in the fake.
		if auth := request.Header.Get("Authorization"); !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") {
			writeS3Error(response, http.StatusBadRequest, "AccessDenied", "the test shelf only answers signed requests: "+auth)
			return
		}
		if hash := request.Header.Get("x-amz-content-sha256"); hash == "" {
			writeS3Error(response, http.StatusBadRequest, "AccessDenied", "no payload digest on a signed request")
			return
		}
		if f.refuse != "" {
			status := f.refuseStatus
			if status == 0 {
				status = http.StatusForbidden
			}
			writeS3Error(response, status, f.refuse, "the test shelf does not know this identity")
			return
		}
		bucket, key := splitPath(request.URL.Path)
		if bucket != testBucket {
			writeS3Error(response, http.StatusNotFound, "NoSuchBucket", "the named bucket was never created")
			return
		}
		if key == "" {
			switch request.Method {
			case http.MethodHead:
				response.WriteHeader(http.StatusOK) // HeadBucket: it is there, go on
				return
			case http.MethodGet:
				f.list(response, request)
				return
			}
			writeS3Error(response, http.StatusMethodNotAllowed, "MethodNotAllowed", request.Method)
			return
		}
		switch request.Method {
		case http.MethodPut:
			body, err := io.ReadAll(request.Body)
			if err != nil {
				writeS3Error(response, http.StatusBadRequest, "IncompleteBody", err.Error())
				return
			}
			if gate := f.holdPuts; gate != nil {
				// A shelf can keep and apply a complete request even after
				// its sender stops waiting. It does not serialize other I/O
				// behind the write we have paused.
				f.mu.Unlock()
				<-gate
				f.mu.Lock()
			}
			_, exists := f.objects[key]
			if request.Header.Get("If-None-Match") == "*" && exists {
				if f.ignoreConditions {
					// The compatibility failure under test: the shelf shrugs.
				} else {
					writeS3Error(response, http.StatusPreconditionFailed, "PreconditionFailed", "at least one of the preconditions you specified did not hold")
					return
				}
			}
			// A conditional overwrite: the writer meant the version it read, and
			// the name having moved since is the failure it asked to be told
			// about (the lease renewal is the client that sends this).
			if want := request.Header.Get("If-Match"); want != "" && !f.ignoreConditions {
				if !exists {
					writeS3Error(response, http.StatusNotFound, "NoSuchKey", "the specified key does not exist")
					return
				}
				if want != etagOf(f.objects[key]) {
					writeS3Error(response, http.StatusPreconditionFailed, "PreconditionFailed", "at least one of the preconditions you specified did not hold")
					return
				}
			}
			f.objects[key] = body
			response.Header().Set("ETag", etagOf(body))
			response.WriteHeader(http.StatusOK)
		case http.MethodGet:
			body, exists := f.objects[key]
			if !exists {
				writeS3Error(response, http.StatusNotFound, "NoSuchKey", "the specified key does not exist")
				return
			}
			response.Header().Set("Content-Length", fmt.Sprint(len(body)))
			response.Header().Set("ETag", etagOf(body))
			response.WriteHeader(http.StatusOK)
			_, _ = response.Write(body)
		case http.MethodHead:
			body, exists := f.objects[key]
			if !exists {
				response.Header().Set("Content-Type", "application/xml")
				response.WriteHeader(http.StatusNotFound)
				return
			}
			response.Header().Set("Content-Length", fmt.Sprint(len(body)))
			response.Header().Set("ETag", etagOf(body))
			response.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			// A conditional delete removes the name only while it is still the
			// version named; this is the primitive a lease takeover and a lease
			// release are built on, so the fake has to be honest about it.
			if want := request.Header.Get("If-Match"); want != "" && !f.ignoreDeleteConditions && !f.ignoreConditions {
				body, exists := f.objects[key]
				if !exists {
					writeS3Error(response, http.StatusNotFound, "NoSuchKey", "the specified key does not exist")
					return
				}
				if want != etagOf(body) {
					writeS3Error(response, http.StatusPreconditionFailed, "PreconditionFailed", "at least one of the preconditions you specified did not hold")
					return
				}
			}
			delete(f.objects, key)
			response.WriteHeader(http.StatusNoContent)
		default:
			writeS3Error(response, http.StatusMethodNotAllowed, "MethodNotAllowed", request.Method)
		}
	})
}

// list answers ListObjectsV2, including the paging a real bucket always offers.
func (f *fakeBucket) list(response http.ResponseWriter, request *http.Request) {
	_, prefix := splitPath(request.URL.Path)
	query := request.URL.Query()
	if got := query.Get("prefix"); got != "" {
		prefix = got
	}
	after := query.Get("continuation-token")
	var keys []string
	for key := range f.objects {
		if strings.HasPrefix(key, prefix) && (after == "" || key > after) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys) // a bucket lists in lexicographic order, and this package depends on it
	limit := f.maxKeys
	if limit <= 0 || int(limit) > len(keys) {
		limit = int32(len(keys))
	}
	var body strings.Builder
	body.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
	fmt.Fprintf(&body, "<Name>%s</Name><Prefix>%s</Prefix><KeyCount>%d</KeyCount><MaxKeys>%d</MaxKeys><IsTruncated>%t</IsTruncated>",
		testBucket, prefix, limit, f.maxKeys, limit < int32(len(keys)))
	for _, key := range keys[:limit] {
		fmt.Fprintf(&body, "<Contents><Key>%s</Key><Size>%d</Size></Contents>", key, len(f.objects[key]))
	}
	if limit < int32(len(keys)) {
		fmt.Fprintf(&body, "<NextContinuationToken>%s</NextContinuationToken>", keys[limit-1])
	}
	body.WriteString("</ListBucketResult>")
	response.Header().Set("Content-Type", "application/xml")
	response.WriteHeader(http.StatusOK)
	_, _ = response.Write([]byte(body.String()))
}

func (f *fakeBucket) put(key string, raw []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = raw
}

func (f *fakeBucket) get(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, ok := f.objects[key]
	return raw, ok
}

func (f *fakeBucket) names(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var keys []string
	for key := range f.objects {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	return keys
}

func (f *fakeBucket) setDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

func writeS3Error(response http.ResponseWriter, status int, code, message string) {
	response.Header().Set("Content-Type", "application/xml")
	response.WriteHeader(status)
	fmt.Fprintf(response, "<?xml version=\"1.0\" encoding=\"UTF-8\"?><Error><Code>%s</Code><Message>%s</Message></Error>", code, message)
}

func bucketOf(path string) string {
	bucket, _ := splitPath(path)
	return bucket
}

func splitPath(path string) (bucket, key string) {
	trimmed := strings.TrimPrefix(path, "/")
	bucket, key, _ = strings.Cut(trimmed, "/")
	return bucket, key
}

// serveBucket is the shelf under test, at an address, in a test that cleans up
// after it. The AWS SDK is pointed at it the way an operator points a cache at a
// RustFS or a Garage: an endpoint, a bucket, path-style addressing.
func serveBucket(t *testing.T) (*fakeBucket, string) {
	t.Helper()
	fake := newFakeBucket()
	return fake, serveShelf(t, fake.handler())
}

func serveShelf(t *testing.T, handler http.Handler) string {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	// Pin the credential chain to a pair of test values and away from this
	// machine's own: a test that inherits a real profile is a test that can
	// talk to a real provider.
	t.Setenv("AWS_ACCESS_KEY_ID", "rainvector-test-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "rainvector-test-secret")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_CONFIG_FILE", "/dev/null")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/dev/null")
	return server.URL
}

// serveWithMutationConflict changes one key just as a conditional request is
// about to act on it. Like S3, it refuses that request without applying it.
func serveWithMutationConflict(t *testing.T, method, key string, change func([]byte) []byte) (*fakeBucket, string) {
	t.Helper()
	fake := newFakeBucket()
	next := fake.handler()
	full := "cache/" + key
	var fired atomic.Bool
	endpoint := serveShelf(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, object := splitPath(r.URL.Path)
		conditional := r.Header.Get("If-Match") != "" || r.Header.Get("If-None-Match") == "*"
		if r.Method == method && object == full && conditional && fired.CompareAndSwap(false, true) {
			fake.mu.Lock()
			if raw := change(fake.objects[full]); raw != nil {
				fake.objects[full] = raw
			} else {
				delete(fake.objects, full)
			}
			fake.mu.Unlock()
			writeS3Error(w, http.StatusConflict, "ConditionalRequestConflict", "a competing request moved this version")
			return
		}
		next.ServeHTTP(w, r)
	}))
	return fake, endpoint
}

// openOnBucket is OpenS3 with this test's endpoint and prefix.
func openOnBucket(t *testing.T, endpoint string, options *Options) *Store {
	t.Helper()
	store, err := OpenS3(bucketConfig(endpoint), options)
	if err != nil {
		t.Fatalf("opening a store on a bucket: %v", err)
	}
	return store
}

func bucketConfig(endpoint string) S3Config {
	return S3Config{Bucket: testBucket, Endpoint: endpoint, Region: "us-east-1", PathStyle: true, Prefix: "cache"}
}

func TestBucketStoreHoldsAndServesWhatWasPublished(t *testing.T) {
	fake, endpoint := serveBucket(t)
	store := openOnBucket(t, endpoint, nil)
	payload := tinyPayload(t, nil)
	at := time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)

	published, err := publish(t, store, payload, at, time.Time{})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	manifest, validator, err := store.Manifest(t.Context(), "knmi", "nl")
	if err != nil {
		t.Fatalf("the manifest of a store that just published: %v", err)
	}
	if manifest.Snapshot.SHA256 != digestOf(payload) || validator == "" {
		t.Errorf("published %s with validator %q, want %s", manifest.Snapshot.SHA256, validator, digestOf(payload))
	}
	if published.Snapshot.Href != objectReference(published.Snapshot.SHA256) {
		t.Errorf("the manifest points at %q, the payload's own reference is %q",
			published.Snapshot.Href, objectReference(published.Snapshot.SHA256))
	}

	// The payload landed under the name its digest gives it, inside the store's
	// own prefix: the layout of a directory store, spelled in bucket keys.
	key := "cache/" + objectKey(digestOf(payload))
	if raw, exists := fake.get(key); !exists {
		t.Fatalf("the object never reached the bucket; keys are %v", fake.names("cache/"))
	} else if digestOf(raw) != digestOf(payload) {
		t.Error("the bucket holds bytes that are not the payload that was published")
	}

	fetched, size, err := store.Object(published.Snapshot.SHA256)
	if err != nil {
		t.Fatalf("the address in the manifest does not resolve: %v", err)
	}
	defer fetched.Close()
	raw, err := io.ReadAll(fetched)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(raw)) != size || digestOf(raw) != published.Snapshot.SHA256 {
		t.Errorf("the object resolved to %d of %d promised bytes", len(raw), size)
	}

	catalog, _, err := store.Catalog()
	if err != nil {
		t.Fatalf("the catalog of a bucket store holding one forecast: %v", err)
	}
	if len(catalog.Forecasts) != 1 || catalog.Forecasts[0].Region != "nl" {
		t.Fatalf("the catalog lists %v", catalog.Forecasts)
	}

	// A restart is the second half of the promise: everything a client will be
	// told is re-derived from the shelf, and nothing from this process.
	reopened := openOnBucket(t, endpoint, nil)
	if again, againETag, err := reopened.Manifest(t.Context(), "knmi", "nl"); err != nil {
		t.Fatalf("a restarted cache cannot say what it holds: %v", err)
	} else if againETag != validator || again.Snapshot.SHA256 != manifest.Snapshot.SHA256 {
		t.Error("a restarted cache restated the publication differently")
	}
}

func TestBucketStoreWithNothingOnItIsNotEmptyButUnpublished(t *testing.T) {
	_, endpoint := serveBucket(t)
	store := openOnBucket(t, endpoint, nil)
	if _, _, err := store.Catalog(); !errors.Is(err, ErrNothingPublished) {
		t.Errorf("an empty bucket answered %v, want nothing published", err)
	}
	if _, _, err := store.Manifest(t.Context(), "knmi", "nl"); !errors.Is(err, ErrNothingPublished) {
		t.Errorf("a region nothing was published for answered %v, want nothing published", err)
	}
}

func TestBucketPublicationThatCannotWriteLeavesTheLastForecast(t *testing.T) {
	fake, endpoint := serveBucket(t)
	store := openOnBucket(t, endpoint, nil)
	first := tinyPayload(t, nil)
	if _, err := publish(t, store, first, time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC), time.Time{}); err != nil {
		t.Fatal(err)
	}
	before, beforeETag, err := store.Manifest(t.Context(), "knmi", "nl")
	if err != nil {
		t.Fatal(err)
	}

	fake.setDown(true)
	second := tinyPayload(t, func(forecast *snapshot.Forecast) {})
	if _, err := publish(t, store, second, time.Date(2026, 12, 13, 6, 10, 0, 0, time.UTC), time.Time{}); err == nil {
		t.Fatal("a publication against a shelf that refuses everything reported success")
	}
	fake.setDown(false)

	after, afterETag, err := store.Manifest(t.Context(), "knmi", "nl")
	if err != nil {
		t.Fatalf("the last good forecast stopped being served while the shelf was down: %v", err)
	}
	if after.Snapshot.SHA256 != before.Snapshot.SHA256 || afterETag != beforeETag {
		t.Error("the failed publication moved the pointer")
	}
}

func TestBucketStoreRefusesAForecastThatMovesTheReferenceTimeBackwards(t *testing.T) {
	_, endpoint := serveBucket(t)
	store := openOnBucket(t, endpoint, nil)
	newer := shiftedPayload(t, 10*time.Minute)
	older := shiftedPayload(t, -10*time.Minute)
	if _, err := publish(t, store, newer, time.Date(2026, 12, 13, 6, 20, 0, 0, time.UTC), time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := publish(t, store, older, time.Date(2026, 12, 13, 6, 25, 0, 0, time.UTC), time.Time{}); err == nil {
		t.Fatal("a late file moved the cache's forecast backwards")
	} else if !strings.Contains(err.Error(), "backwards") {
		t.Errorf("the refusal says %q", err)
	}
}

func TestBucketStoreOpensOnlyABucketThatIsThere(t *testing.T) {
	_, endpoint := serveBucket(t)
	config := bucketConfig(endpoint)
	config.Bucket = "rainvector-other-bucket"
	if _, err := OpenS3(config, nil); err == nil {
		t.Fatal("a cache opened a bucket that does not exist")
	} else if !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("the refusal says %q, and should say that the bucket is missing", err)
	}
}

func TestBucketStoreNamesItsConfigurationBeforeItSignsAnything(t *testing.T) {
	for _, test := range []struct {
		what   string
		config S3Config
		says   string
	}{
		{"no bucket", S3Config{}, "no bucket"},
		{"an invented bucket name", S3Config{Bucket: "Rain"}, "not a name S3 allows"},
		{"a bucket named like a path", S3Config{Bucket: "a/b"}, "not a name S3 allows"},
		{"plaintext to a provider", S3Config{Bucket: testBucket, Endpoint: "http://storage.example"}, "open connection"},
		{"plaintext on this machine", S3Config{Bucket: testBucket, Endpoint: "http://127.0.0.1:9000"}, ""},
		{"plaintext the operator vouched for", S3Config{Bucket: testBucket, Endpoint: "http://storage.example", AllowInsecureHTTP: true}, ""},
		{"a prefix inside the endpoint", S3Config{Bucket: testBucket, Endpoint: "https://storage.example/s3"}, "--s3-prefix"},
		{"credentials in the endpoint", S3Config{Bucket: testBucket, Endpoint: "https://key:secret@storage.example"}, "credentials"},
		{"a prefix that climbs out", S3Config{Bucket: testBucket, Prefix: "../other"}, "clean prefix"},
	} {
		err := test.config.check()
		if test.says == "" {
			if err != nil {
				t.Errorf("%s: refused a usable configuration: %v", test.what, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), test.says) {
			t.Errorf("%s: error is %v, want it to say %q", test.what, err, test.says)
		}
	}
}

func TestBucketLeaseRefusesASecondPublisher(t *testing.T) {
	_, endpoint := serveBucket(t)
	first := openOnBucket(t, endpoint, nil)
	held, err := first.Lease(t.Context())
	if err != nil {
		t.Fatalf("taking a lease: %v", err)
	}
	second := openOnBucket(t, endpoint, nil)
	if _, err := second.Lease(t.Context()); !errors.Is(err, ErrLeaseHeld) {
		t.Errorf("the second publisher was told %v, want ErrLeaseHeld", err)
	}

	held.Release()
	// A released lease is taken by the next process without waiting for a
	// deadline, which is what makes a clean restart of the ingestion loop
	// cheap.
	if cause := context.Cause(held.Context()); cause != context.Canceled {
		t.Errorf("a released lease's context cause is %v, want context.Canceled", cause)
	}
	next, err := second.Lease(t.Context())
	if err != nil {
		t.Fatalf("a lease nobody holds was refused: %v", err)
	}
	next.Release()
}

func TestBucketLeaseCreateConflictChecksTheCurrentClaim(t *testing.T) {
	for _, testCase := range []struct {
		name            string
		block           bool
		conflicts       int32
		live            bool
		withoutDeadline bool
		wantConflict    bool
		wantPuts        int32
	}{
		{name: "free, blocking", block: true, conflicts: 1, wantPuts: 2},
		{name: "free after several conflicts, blocking", block: true, conflicts: 3, wantPuts: 4},
		{name: "free, non-blocking", conflicts: 1, wantPuts: 2},
		{name: "live, non-blocking", conflicts: 1, live: true, wantPuts: 1},
		{name: "another conflict, non-blocking", conflicts: 2, wantConflict: true, wantPuts: 2},
		{name: "repeated conflicts without a deadline", block: true, withoutDeadline: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fake := newFakeBucket()
			next := fake.handler()
			name := ingestLeaseName
			if testCase.block {
				name = publicationLockName
			}
			key := "cache/" + leaseKey(name)
			const holder = "the-live-lease-holder"
			until := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
			if testCase.live {
				raw, err := json.Marshal(claim{Holder: holder, Acquisition: holder + "/1",
					At: until.Add(-time.Hour), Until: until})
				if err != nil {
					t.Fatal(err)
				}
				fake.put(key, raw)
			}
			var puts atomic.Int32
			endpoint := serveShelf(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, object := splitPath(r.URL.Path)
				if r.Method == http.MethodPut && object == key && r.Header.Get("If-None-Match") == "*" {
					if n := puts.Add(1); testCase.withoutDeadline || n <= testCase.conflicts {
						writeS3Error(w, http.StatusConflict, "ConditionalRequestConflict", "a competing request moved this version")
						return
					}
				}
				next.ServeHTTP(w, r)
			}))
			var ctx context.Context
			var cancel context.CancelFunc
			shelf := openOnBucket(t, endpoint, nil).b.(*bucket)
			if testCase.withoutDeadline {
				ctx, cancel = context.WithCancel(context.Background())
				guard := time.AfterFunc(5*time.Second, cancel)
				defer guard.Stop()
				shelf.config.LeaseTTL = 100 * time.Millisecond
			} else {
				ctx, cancel = context.WithTimeout(t.Context(), 5*time.Second)
			}
			defer cancel()
			lock, err := shelf.hold(ctx, name, testCase.block)
			if err == nil {
				defer lock.release()
			}
			switch {
			case testCase.live:
				if !errors.Is(err, ErrLeaseHeld) || !strings.Contains(err.Error(), holder) ||
					!strings.Contains(err.Error(), until.Format(time.RFC3339)) {
					t.Errorf("a live claim after conflict returned %v, want ErrLeaseHeld naming %s and its deadline", err, holder)
				}
			case testCase.wantConflict:
				if err == nil || errors.Is(err, ErrLeaseHeld) || !strings.Contains(err.Error(), "ConditionalRequestConflict") {
					t.Errorf("the second conflict returned %v, want the conflict, not a held lease", err)
				}
			case testCase.withoutDeadline:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("persistent conflicts returned %v, want the retry deadline", err)
				}
				return
			default:
				if err != nil {
					t.Errorf("a free lease was refused after a conflict: %v", err)
				} else if err := lock.verify(ctx); err != nil {
					t.Errorf("the retry did not take the lease: %v", err)
				}
			}
			if got := puts.Load(); got != testCase.wantPuts {
				t.Errorf("the shelf saw %d creates, want %d", got, testCase.wantPuts)
			}
		})
	}
}

func TestBucketIngestInheritsAPreFenceReport(t *testing.T) {
	fake, endpoint := serveBucket(t)
	fake.put("cache/"+statusKey(), []byte(`{
		"publishedTotal": 17,
		"failuresTotal": 3,
		"lastPublished": "2026-12-13T06:05:00Z",
		"lastFailureAt": "2026-12-13T06:10:00Z",
		"lastFailure": "provider unavailable"
	}`))
	store := openOnBucket(t, endpoint, nil)
	want := IngestStatus{
		PublishedTotal: 17,
		FailuresTotal:  3,
		LastPublished:  time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC),
		LastFailureAt:  time.Date(2026, 12, 13, 6, 10, 0, 0, time.UTC),
		LastFailure:    "provider unavailable",
	}
	if got, seen, err := store.IngestStatus(t.Context()); err != nil || !seen || !equalStatus(got, want) {
		t.Fatalf("the old report could not be read: got %+v, present %t, err %v", got, seen, err)
	}
	held, err := store.Lease(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	if got := held.InitialStatus(); !equalStatus(got, want) {
		t.Errorf("the new acquisition inherited %+v, want %+v", got, want)
	}
	want.PublishedTotal++
	if err := held.RecordIngest(want); err != nil {
		t.Fatal(err)
	}
	if got, seen, err := store.IngestStatus(t.Context()); err != nil || !seen || !equalStatus(got, want) {
		t.Errorf("the upgraded report did not continue the old totals: got %+v, present %t, err %v", got, seen, err)
	}
}

func TestBucketProbeConflictDoesNotProveItChecksTheCondition(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		conflicts int32
		broken    bool
	}{
		{name: "working after conflict", conflicts: 1},
		{name: "broken after conflict", conflicts: 1, broken: true},
		{name: "inconclusive until the next check", conflicts: 2},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fake := newFakeBucket()
			fake.ignoreDeleteConditions = testCase.broken
			next := fake.handler()
			var deletes atomic.Int32
			endpoint := serveShelf(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, key := splitPath(r.URL.Path)
				if r.Method == http.MethodDelete && r.Header.Get("If-Match") == mismatchedTag &&
					strings.HasPrefix(key, "cache/"+leasesDir+"/.write-check-") && deletes.Add(1) <= testCase.conflicts {
					writeS3Error(w, http.StatusConflict, "ConditionalRequestConflict", "a competing request moved this version")
					return
				}
				next.ServeHTTP(w, r)
			}))
			store := openOnBucket(t, endpoint, nil)
			held, err := store.Lease(t.Context())
			if testCase.broken {
				if err == nil {
					held.Release()
					t.Fatal("the conflict passed a probe on a shelf that ignores conditional deletes")
				}
				if got := deletes.Load(); got != 2 || !strings.Contains(err.Error(), "conditional deletes") {
					t.Errorf("the shelf was not checked after the conflict: %d deletes, error %v", got, err)
				}
				return
			}
			if testCase.conflicts == 2 {
				if err == nil {
					held.Release()
					t.Fatal("the lease was granted without demonstrating conditional deletes")
				}
				if !strings.Contains(err.Error(), "ConditionalRequestConflict") {
					t.Errorf("an inconclusive probe was not reported as a conflict: %v", err)
				}
				held, err = store.Lease(t.Context())
			}
			if err != nil {
				t.Fatalf("the working shelf was refused after a probe conflict: %v", err)
			}
			defer held.Release()
			if got, want := deletes.Load(), testCase.conflicts+1; got != want {
				t.Errorf("a working shelf was accepted after %d deletes, want %d (including a refused precondition)", got, want)
			}
		})
	}
}

func TestBucketIngestInheritsTheReportThatWonAWriteConflict(t *testing.T) {
	for _, initiallyPresent := range []bool{false, true} {
		name := "create"
		if initiallyPresent {
			name = "overwrite"
		}
		t.Run(name, func(t *testing.T) {
			fake, endpoint := serveWithMutationConflict(t, http.MethodPut, statusKey(), func([]byte) []byte {
				return []byte(`{"publishedTotal":18,"failuresTotal":3,"lastFailure":"reported by the previous holder"}`)
			})
			if initiallyPresent {
				fake.put("cache/"+statusKey(), []byte(`{"publishedTotal":17,"failuresTotal":3}`))
			}
			store := openOnBucket(t, endpoint, nil)
			held, err := store.Lease(t.Context())
			if err != nil {
				t.Fatalf("the new holder could not start after a status write conflict: %v", err)
			}
			defer held.Release()
			want := IngestStatus{PublishedTotal: 18, FailuresTotal: 3, LastFailure: "reported by the previous holder"}
			if got := held.InitialStatus(); !equalStatus(got, want) {
				t.Errorf("the new holder inherited %+v, want the report that won the conflict: %+v", got, want)
			}
			want.PublishedTotal++
			if err := held.RecordIngest(want); err != nil {
				t.Fatal(err)
			}
			if got, seen, err := store.IngestStatus(t.Context()); err != nil || !seen || !equalStatus(got, want) {
				t.Errorf("the report did not continue from the winning write: got %+v, present %t, err %v", got, seen, err)
			}
		})
	}
}

func TestBucketTakeoverRechecksTheClaimAfterADeleteConflict(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	const holder = "the-previous-holder"
	raw := func(until time.Time) []byte {
		t.Helper()
		encoded, err := json.Marshal(claim{Holder: holder, Acquisition: holder + "/1",
			At: until.Add(-time.Hour), Until: until})
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	expired := raw(now.Add(-time.Hour))
	for _, testCase := range []struct {
		name string
		next []byte
		live bool
	}{
		{name: "gone"},
		{name: "still expired", next: raw(now.Add(-time.Minute))},
		{name: "renewed", next: raw(now.Add(time.Hour)), live: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			key := leaseKey(ingestLeaseName)
			fake, endpoint := serveWithMutationConflict(t, http.MethodDelete, key, func([]byte) []byte {
				return testCase.next
			})
			fake.put("cache/"+key, expired)
			store := openOnBucket(t, endpoint, nil)
			held, err := store.Lease(t.Context())
			if err == nil {
				defer held.Release()
			}
			if testCase.live {
				if !errors.Is(err, ErrLeaseHeld) || !strings.Contains(err.Error(), holder) ||
					!strings.Contains(err.Error(), now.Add(time.Hour).Format(time.RFC3339)) {
					t.Errorf("the renewed claim returned %v, want ErrLeaseHeld naming the holder and its deadline", err)
				}
				if got, _ := fake.get("cache/" + key); !bytes.Equal(got, testCase.next) {
					t.Error("the takeover changed the claim that won the conflict")
				}
			} else if err != nil {
				t.Errorf("the expired lease was not acquired after a delete conflict: %v", err)
			} else {
				rival, err := openOnBucket(t, endpoint, nil).Lease(t.Context())
				if err == nil {
					defer rival.Release()
				}
				if !errors.Is(err, ErrLeaseHeld) {
					t.Errorf("another publisher could acquire the lease the takeover had just won: %v", err)
				}
			}
		})
	}
}

func TestBucketReleaseRechecksTheAcquisitionAfterADeleteConflict(t *testing.T) {
	for _, later := range []bool{false, true} {
		name := "renewed"
		if later {
			name = "later acquisition"
		}
		t.Run(name, func(t *testing.T) {
			key := leaseKey(ingestLeaseName)
			fake, endpoint := serveWithMutationConflict(t, http.MethodDelete, key, func(raw []byte) []byte {
				var held claim
				if err := json.Unmarshal(raw, &held); err != nil {
					t.Errorf("the shelf could not read its own claim: %v", err)
					return raw
				}
				held.Until = held.Until.Add(time.Minute)
				if later {
					held.Acquisition = held.Holder + "/2"
				}
				next, err := json.Marshal(held)
				if err != nil {
					t.Errorf("encoding the winning claim: %v", err)
					return raw
				}
				return next
			})
			store := openOnBucket(t, endpoint, nil)
			held, err := store.Lease(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			held.Release()
			raw, found := fake.get("cache/" + key)
			if later {
				var current claim
				if !found || json.Unmarshal(raw, &current) != nil || current.Acquisition != store.b.(*bucket).who+"/2" {
					t.Errorf("release did not leave the later acquisition in place: %s", raw)
				}
			} else if found {
				t.Errorf("release left its renewed claim on the shelf: %s", raw)
			}
		})
	}
}

func TestBucketLeaseIsTakenOverOnceItsDeadlineRunsOut(t *testing.T) {
	_, endpoint := serveBucket(t)
	shelfTTL := defaultLeaseTTL

	// The claim on the shelf says when its holder will have renewed it by. A
	// holder that was killed outright is therefore believed alive until that
	// moment and believed dead after it, which is the whole of what a bucket
	// can promise about a process it cannot see (ADR 0003). An operator who
	// does not want to wait that long stops the old process properly, whose
	// release deletes the claim.
	waiter := openOnBucket(t, endpoint, nil)
	stale := time.Now().UTC().Add(-2 * shelfTTL)
	// A claim from before acquisition IDs still expires and can be taken over.
	raw, err := json.Marshal(claim{Holder: "a-process-that-is-gone", At: stale, Until: stale.Add(shelfTTL)})
	if err != nil {
		t.Fatal(err)
	}
	if err := waiter.b.(*bucket).put(context.Background(), leaseKey("ingest"), append(raw, '\n')); err != nil {
		t.Fatal(err)
	}

	lock, err := waiter.Lease(t.Context())
	if err != nil {
		t.Fatalf("a publisher was refused a lease whose holder had already passed its deadline: %v", err)
	}
	held, _, err := waiter.b.(*bucket).readClaim(context.Background(), leaseKey("ingest"))
	if err != nil {
		t.Fatal(err)
	}
	if held.Holder != waiter.b.(*bucket).who {
		t.Errorf("the shelf says %q holds the lease, not this process", held.Holder)
	}

	// A live claim is a different answer, and the same one a directory gives.
	second := openOnBucket(t, endpoint, nil)
	if _, err := second.Lease(t.Context()); !errors.Is(err, ErrLeaseHeld) {
		t.Errorf("a live claim was answered with %v, want ErrLeaseHeld", err)
	}
	lock.Release()
}

// TestBucketTakeoverRemovesOnlyTheClaimItRead is the race two publishers have
// when a holder died: both look at the same expired claim, and one of them is
// slow. The fast one takes the lease over; the slow one then reaches for the
// claim it read, which is by then somebody else's live claim, and an
// unconditional delete at that moment is a second writer let in by the first
// one's cleanup.
func TestBucketTakeoverRemovesOnlyTheClaimItRead(t *testing.T) {
	_, endpoint := serveBucket(t)
	ctx := context.Background()
	slow := openOnBucket(t, endpoint, nil)
	quick := openOnBucket(t, endpoint, nil)
	key := leaseKey("ingest")

	stale := time.Now().UTC().Add(-2 * defaultLeaseTTL)
	raw, err := json.Marshal(claim{Holder: "a-process-that-is-gone", Acquisition: "a-process-that-is-gone/1", At: stale, Until: stale.Add(defaultLeaseTTL)})
	if err != nil {
		t.Fatal(err)
	}
	if err := slow.b.(*bucket).put(ctx, key, append(raw, '\n')); err != nil {
		t.Fatal(err)
	}

	// The slow publisher reads the expired claim and stops there, which is what
	// the other publisher's whole advantage amounts to in a test.
	_, tag, err := slow.b.(*bucket).readClaim(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := quick.Lease(t.Context())
	if err != nil {
		t.Fatalf("the fast publisher was refused a lease whose holder had passed its deadline: %v", err)
	}
	defer lock.Release()

	// The slow publisher arrives at the delete it meant, which names the claim it
	// read rather than the one that replaced it. The shelf refuses it and says
	// which of the two it found: whether a refusal ends the caller's business or
	// is a reason to look again is the caller's judgement, and a primitive that
	// answered "done" to a refusal would take that judgement away.
	if err := slow.b.(*bucket).removeMatch(ctx, key, tag); !errors.Is(err, errVersionMoved) {
		t.Fatalf("the late delete reported %v, and should have named a claim taken by somebody else", err)
	}
	held, _, err := slow.b.(*bucket).readClaim(ctx, key)
	if err != nil {
		t.Fatalf("the winner's claim is not on the shelf where it was left: %v", err)
	}
	if held.Holder != quick.b.(*bucket).who {
		t.Errorf("the shelf says %q holds the lease, not %q", held.Holder, quick.b.(*bucket).who)
	}

	// And the promise the whole race was about: one publisher, not two.
	later := openOnBucket(t, endpoint, nil)
	if _, err := later.Lease(t.Context()); !errors.Is(err, ErrLeaseHeld) {
		t.Errorf("a third publisher was told %v, want ErrLeaseHeld", err)
	}
}

// TestBucketReleaseLeavesAClaimAnotherPublisherTook is the same race from the
// other end: a holder that was busy rather than dead comes back to release a
// lease that its own deadline gave away in the meantime. Releasing then has to
// leave the shelf alone. It is written through the claim on the shelf rather
// than a second Lease call because what matters is the state the slow holder
// finds, and that state is exactly what a takeover leaves behind.
func TestBucketReleaseLeavesAClaimAnotherPublisherTook(t *testing.T) {
	_, endpoint := serveBucket(t)
	ctx := context.Background()
	slow := openOnBucket(t, endpoint, nil)
	key := leaseKey("ingest")

	lock, err := slow.Lease(t.Context())
	if err != nil {
		t.Fatalf("taking a lease: %v", err)
	}

	// Somebody else holds it now — the claim that names this process is gone,
	// and the one in its place has this process's deadline already behind it.
	taken := time.Now().UTC()
	raw, err := json.Marshal(claim{Holder: "whoever-took-it", Acquisition: "whoever-took-it/1", At: taken, Until: taken.Add(defaultLeaseTTL)})
	if err != nil {
		t.Fatal(err)
	}
	if err := slow.b.(*bucket).put(ctx, key, append(raw, '\n')); err != nil {
		t.Fatal(err)
	}

	lock.Release()

	held, _, err := slow.b.(*bucket).readClaim(ctx, key)
	if err != nil {
		t.Fatalf("the slow holder deleted the claim it no longer held: %v", err)
	}
	if held.Holder != "whoever-took-it" {
		t.Errorf("the shelf says %q holds the lease; the release should not have touched it", held.Holder)
	}
}

// TestBucketLeaseRefusesToCommitAfterItWasTakenOver is the other half of the
// promise a lease makes: a publisher that is entitled to write is the one the
// shelf still names. Publication calls this immediately before it moves the
// pointer (publish.go), so what is under test here is the answer the shelf gives
// to that question, in the two shapes the pointer can arrive at it in.
func TestBucketLeaseRefusesToCommitAfterItWasTakenOver(t *testing.T) {
	_, endpoint := serveBucket(t)
	ctx := context.Background()
	b := openOnBucket(t, endpoint, nil).b.(*bucket)
	key := leaseKey(publicationLockName)

	lock, err := b.hold(ctx, publicationLockName, true)
	if err != nil {
		t.Fatalf("taking the publication lock: %v", err)
	}
	defer lock.release()
	if err := lock.verify(ctx); err != nil {
		t.Fatalf("a publisher was refused its own lease: %v", err)
	}
	owned, _, err := b.readClaim(ctx, key)
	if err != nil {
		t.Fatal(err)
	}

	// Somebody took it over: the claim is live and it is not this process's.
	now := time.Now().UTC()
	raw, err := json.Marshal(claim{Holder: "whoever-took-it", Acquisition: "whoever-took-it/1", At: now, Until: now.Add(defaultLeaseTTL)})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.put(ctx, key, append(raw, '\n')); err != nil {
		t.Fatal(err)
	}
	if err := lock.verify(ctx); !errors.Is(err, ErrLeaseHeld) {
		t.Errorf("committing after a takeover was answered with %v, want ErrLeaseHeld", err)
	}

	// A claim that is still this process's but whose deadline has run out is the
	// same situation in slower clothing: this process was busy for longer than it
	// said it would be, and is no longer entitled to the shelf it stopped
	// renewing.
	later := time.Now().UTC()
	owned.At = later.Add(-2 * defaultLeaseTTL)
	owned.Until = later.Add(-time.Minute)
	raw, err = json.Marshal(owned)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.put(ctx, key, append(raw, '\n')); err != nil {
		t.Fatal(err)
	}
	if err := lock.verify(ctx); !errors.Is(err, ErrLeaseHeld) {
		t.Errorf("committing past the lease's own deadline was answered with %v, want ErrLeaseHeld", err)
	}
}

func TestBucketStoreRefusesAShelfThatIgnoresConditionalWrites(t *testing.T) {
	fake, endpoint := serveBucket(t)
	fake.ignoreConditions = true
	store := openOnBucket(t, endpoint, nil)
	if _, err := store.Lease(t.Context()); err == nil {
		t.Fatal("a lease was granted on a shelf that lets anybody overwrite it")
	} else if !strings.Contains(err.Error(), "conditional write") {
		t.Errorf("the refusal says %q, and should name the missing capability", err)
	}
	// Publication needs the same promise, so a shelf that cannot keep it
	// cannot be published to either: the alternative would be a cache whose
	// single-writer rule is a hope.
	if _, err := publish(t, store, tinyPayload(t, nil), time.Now().UTC(), time.Time{}); err == nil {
		t.Fatal("a publication was carried out on a shelf that lets anybody overwrite its pointers' lock")
	}
}

func TestBucketExpiredPublicationCannotCommitUnderALaterAcquisition(t *testing.T) {
	at := time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)
	const ttl = time.Minute
	clock := &fakeClock{at: at}
	initial := tinyPayload(t, nil)
	older := shiftedPayload(t, time.Minute)
	newer := shiftedPayload(t, 2*time.Minute)

	// The older publication has read the pointer when it records the supersession.
	// The newer one has moved the pointer when the shelf stores its manifest, but
	// keeps its claim until the PUT answers and Publish returns.
	staleAtNote, resumeStale := make(chan struct{}), make(chan struct{})
	freshAtCommit, resumeFresh := make(chan struct{}), make(chan struct{})
	staleNote := "cache/" + supersededKey(digestOf(initial), at)
	pointer := "cache/" + manifestKey("knmi", "nl")
	var freshCommitted atomic.Bool
	next := newFakeBucket().handler()
	pause := func(r *http.Request, arrived, resume chan struct{}) {
		close(arrived)
		select {
		case <-resume:
		case <-r.Context().Done():
		}
	}
	endpoint := serveShelf(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, key := splitPath(r.URL.Path)
		if r.Method == http.MethodPut && key == staleNote {
			pause(r, staleAtNote, resumeStale)
		}
		next.ServeHTTP(w, r)
		if r.Method == http.MethodPut && key == pointer && clock.now().After(at) && freshCommitted.CompareAndSwap(false, true) {
			pause(r, freshAtCommit, resumeFresh)
		}
	}))
	config := bucketConfig(endpoint)
	config.LeaseTTL = ttl
	store, err := OpenS3(config, &Options{Now: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	store.b.(*bucket).now = clock.now
	if _, err := publish(t, store, initial, at, time.Time{}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	start := func(payload []byte, at time.Time) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := store.Publish(ctx, Publication{Payload: payload, PublishedAt: at})
			done <- err
		}()
		return done
	}
	await := func(atGate <-chan struct{}, done <-chan error, stage string) {
		t.Helper()
		select {
		case <-atGate:
		case err := <-done:
			t.Fatalf("publication returned before %s: %v", stage, err)
		case <-ctx.Done():
			t.Fatalf("publication did not reach %s: %v", stage, ctx.Err())
		}
	}
	stale := start(older, at)
	await(staleAtNote, stale, "recording the older publication's supersession")
	clock.mu.Lock()
	clock.at = at.Add(2 * ttl)
	clock.mu.Unlock()
	fresh := start(newer, clock.now())
	await(freshAtCommit, fresh, "storing the newer manifest")
	before, tag := mustManifest(t, store)
	if want := digestOf(newer); before.Snapshot.SHA256 != want {
		t.Fatalf("the newer publication did not move the manifest: want %s, got %s", want, before.Snapshot.SHA256)
	}

	close(resumeStale)
	select {
	case err := <-stale:
		if !errors.Is(err, ErrLeaseHeld) {
			t.Errorf("the expired publication should fail with ErrLeaseHeld, got %v", err)
		}
	case <-ctx.Done():
		t.Fatal("the expired publication did not finish")
	}
	after, newTag := mustManifest(t, store)
	if after.Snapshot.SHA256 != before.Snapshot.SHA256 || newTag != tag {
		t.Errorf("the expired publication moved the newer manifest: %s to %s", before.Snapshot.SHA256, after.Snapshot.SHA256)
	}
	close(resumeFresh)
	select {
	case err := <-fresh:
		if err != nil {
			t.Fatalf("the newer publication failed: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("the newer publication did not finish")
	}
}

func TestBucketManifestStopsReadingWhenIngestLeaseEnds(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			fake := newFakeBucket()
			next := fake.handler()
			payload := tinyPayload(t, nil)
			path := "cache/" + manifestKey("knmi", "nl")
			if method == http.MethodHead {
				path = "cache/" + objectKey(digestOf(payload))
			}
			requested, unblock := make(chan struct{}), make(chan struct{})
			var armed atomic.Bool
			endpoint := serveShelf(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, key := splitPath(r.URL.Path)
				if r.Method == method && key == path && armed.CompareAndSwap(true, false) {
					close(requested)
					select {
					case <-unblock:
					case <-r.Context().Done():
						return
					}
				}
				next.ServeHTTP(w, r)
			}))
			defer close(unblock)
			store := openOnBucket(t, endpoint, nil)
			if _, err := publish(t, store, payload, time.Now(), time.Time{}); err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			held, err := store.Lease(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer held.Release()
			armed.Store(true)
			done := make(chan error, 1)
			go func() {
				_, _, err := store.Manifest(held.Context(), "knmi", "nl")
				done <- err
			}()
			deadline := time.After(5 * time.Second)
			select {
			case <-requested:
			case err := <-done:
				t.Fatalf("Manifest returned before the stalled %s: %v", method, err)
			case <-deadline:
				t.Fatalf("Manifest did not send %s", method)
			}
			stop()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("stalled %s returned %v, want context.Canceled", method, err)
				}
			case <-deadline:
				t.Fatalf("stalled %s did not stop with the ingest lease", method)
			}
		})
	}
}

func TestBucketPruneCancelsAStalledManifestRead(t *testing.T) {
	fake := newFakeBucket()
	next := fake.handler()
	pointer := "cache/" + manifestKey("knmi", "nl")
	requested, unblock := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	endpoint := serveShelf(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, key := splitPath(r.URL.Path)
		if r.Method == http.MethodGet && key == pointer && armed.CompareAndSwap(true, false) {
			close(requested)
			select {
			case <-unblock:
			case <-r.Context().Done():
				return
			}
		}
		next.ServeHTTP(w, r)
	}))
	defer close(unblock)
	store := openOnBucket(t, endpoint, nil)
	if _, err := publish(t, store, tinyPayload(t, nil), time.Now(), time.Time{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	armed.Store(true)
	done := make(chan error, 1)
	go func() {
		_, err := store.Prune(ctx)
		done <- err
	}()
	deadline := time.After(5 * time.Second)
	select {
	case <-requested:
	case err := <-done:
		t.Fatalf("prune returned before reading the pointer: %v", err)
	case <-deadline:
		t.Fatal("prune did not reach the pointer")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("the cancelled prune returned %v, want context.Canceled", err)
		}
	case <-deadline:
		t.Fatal("prune did not stop reading the pointer")
	}
}

func TestBucketExpiredPruneKeepsARepublishedPayloadAndNote(t *testing.T) {
	at := time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)
	const ttl = time.Minute
	clock := &fakeClock{at: at}
	fake := newFakeBucket()
	next := fake.handler()
	readingNotes, resume := make(chan struct{}), make(chan struct{})
	var resumeOnce sync.Once
	unpause := func() { resumeOnce.Do(func() { close(resume) }) }
	endpoint := serveShelf(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Query().Get("prefix") == "cache/"+supersededPrefix() {
			close(readingNotes)
			<-resume
		}
		next.ServeHTTP(w, r)
	}))
	defer unpause()
	config := bucketConfig(endpoint)
	config.LeaseTTL = ttl
	open := func() *Store {
		t.Helper()
		store, err := OpenS3(config, &Options{Now: clock.now})
		if err != nil {
			t.Fatal(err)
		}
		store.b.(*bucket).now = clock.now
		return store
	}
	pruner, publisher := open(), open()
	payload := tinyPayload(t, nil)
	if _, err := publish(t, publisher, payload, at, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := publish(t, publisher, revisedPayload(t), at, time.Time{}); err != nil {
		t.Fatal(err)
	}
	digest := digestOf(payload)
	note := "cache/" + supersededKey(digest, at)
	if _, found := fake.get(note); !found {
		t.Fatal("the replacement did not leave a supersession note")
	}

	clock.mu.Lock()
	clock.at = at.Add(ValidityHorizon + time.Minute)
	clock.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := pruner.Prune(ctx)
		done <- err
	}()
	select {
	case <-readingNotes: // prune has already read which payloads the manifests name
	case err := <-done:
		t.Fatalf("prune returned before reading the notes: %v", err)
	case <-ctx.Done():
		t.Fatal("prune did not reach the notes")
	}

	clock.mu.Lock()
	clock.at = clock.at.Add(2 * ttl)
	clock.mu.Unlock()
	if _, err := publisher.Publish(ctx, Publication{Payload: payload}); err != nil {
		t.Fatalf("republishing under a later lease: %v", err)
	}
	unpause()
	select {
	case err := <-done:
		if !errors.Is(err, ErrLeaseHeld) {
			t.Errorf("expired prune returned %v, want ErrLeaseHeld", err)
		}
	case <-ctx.Done():
		t.Fatal("the expired prune did not finish")
	}
	if _, found := fake.get(note); !found {
		t.Error("the expired prune removed the republished payload's note")
	}
	if body, _, err := publisher.Object(digest); err != nil {
		t.Errorf("the republished payload did not survive the expired prune: %v", err)
	} else {
		body.Close()
	}
}

// TestBucketStoreRefusesAShelfThatIgnoresConditionalDeletes is the half-built
// endpoint: it honours a conditional create and shrugs at a conditional delete,
// which is enough to let a late publisher delete a lease it never held. A cache
// cannot keep one writer on that shelf, and says so at the lease rather than
// discovering it during a rollout.
func TestBucketStoreRefusesAShelfThatIgnoresConditionalDeletes(t *testing.T) {
	fake, endpoint := serveBucket(t)
	fake.ignoreDeleteConditions = true
	store := openOnBucket(t, endpoint, nil)
	if _, err := store.Lease(t.Context()); err == nil {
		t.Fatal("a lease was granted on a shelf that deletes whatever it is asked to delete")
	} else if !strings.Contains(err.Error(), "conditional delete") {
		t.Errorf("the refusal says %q, and should name the missing capability", err)
	}
}

type shelfHTTPClient func(*http.Request) (*http.Response, error)

func (f shelfHTTPClient) Do(r *http.Request) (*http.Response, error) { return f(r) }

func TestBucketRenewalSurvivesItsOwnLateWrite(t *testing.T) {
	fake := newFakeBucket()
	next := fake.handler()
	key := leaseKey(ingestLeaseName)
	match := func(r *http.Request) bool {
		_, object := splitPath(r.URL.Path)
		return r.Method == http.MethodPut && object == "cache/"+key && r.Header.Get("If-Match") != ""
	}

	firstGate, secondGate := make(chan struct{}), make(chan struct{})
	resumeFirst := sync.OnceFunc(func() { close(firstGate) })
	resumeSecond := sync.OnceFunc(func() { close(secondGate) })
	secondSent := make(chan string, 1)
	putStatus := make(chan int, 3)
	var puts atomic.Int32
	endpoint := serveShelf(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !match(r) {
			next.ServeHTTP(w, r)
			return
		}
		n := puts.Add(1)
		if n > 3 {
			next.ServeHTTP(w, r)
			return
		}
		if n == 2 {
			secondSent <- r.Header.Get("If-Match")
			<-secondGate
		}
		reply := httptest.NewRecorder()
		next.ServeHTTP(reply, r)
		for name, values := range reply.Header() {
			w.Header()[name] = values
		}
		w.WriteHeader(reply.Code)
		w.Write(reply.Body.Bytes())
		putStatus <- reply.Code
	}))
	store := openOnBucket(t, endpoint, nil)
	shelf := store.b.(*bucket)
	shelf.config.LeaseTTL = 3 * time.Second
	options := shelf.client.Options()
	base := options.HTTPClient
	options.Retryer = aws.NopRetryer{}
	timedOut := make(chan error, 1)
	var first atomic.Bool
	options.HTTPClient = shelfHTTPClient(func(r *http.Request) (*http.Response, error) {
		if !match(r) || !first.CompareAndSwap(false, true) {
			return base.Do(r)
		}
		// Expire the response wait, not the lease. The request travels to
		// the same HTTP shelf and can still be applied after this deadline.
		ctx, cancel := context.WithTimeout(r.Context(), 250*time.Millisecond)
		defer cancel()
		resp, err := base.Do(r.WithContext(ctx))
		timedOut <- err
		return resp, err
	})
	shelf.client = s3.New(options)
	held, err := store.Lease(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	defer resumeFirst()
	defer resumeSecond()
	fake.mu.Lock()
	fake.holdPuts = firstGate
	fake.mu.Unlock()

	initial, initialTag, err := shelf.readClaim(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.After(8 * time.Second)
	select {
	case err := <-timedOut:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("the first renewal did not time out: %v", err)
		}
	case <-deadline:
		t.Fatal("the first renewal never timed out")
	}
	select {
	case tag := <-secondSent:
		if tag != initialTag {
			t.Fatalf("the second renewal sent %s before the late write, want %s", tag, initialTag)
		}
	case <-deadline:
		t.Fatal("the second renewal never arrived")
	}
	await := func(want int) {
		t.Helper()
		select {
		case got := <-putStatus:
			if got != want {
				t.Fatalf("the renewal PUT returned HTTP %d, want %d", got, want)
			}
		case <-held.Context().Done():
			t.Fatalf("the renewal conflict cancelled work: %v", context.Cause(held.Context()))
		case <-deadline:
			t.Fatal("the renewal did not reach the shelf")
		}
	}
	resumeFirst()
	await(http.StatusOK)
	late, _, err := shelf.readClaim(t.Context(), key)
	if err != nil || !late.mine(initial.Holder, initial.Acquisition) || !late.Until.After(initial.Until) {
		t.Fatalf("the timed-out write did not renew the original claim: %+v, %v", late, err)
	}
	resumeSecond()
	await(http.StatusPreconditionFailed)
	await(http.StatusOK)
	current, _, err := shelf.readClaim(t.Context(), key)
	if err != nil || !current.mine(initial.Holder, initial.Acquisition) || !current.Until.After(late.Until) {
		t.Errorf("the renewal after the conflict did not extend the same claim: %+v, %v", current, err)
	}
	if err := held.Context().Err(); err != nil {
		t.Errorf("work ended after the shelf kept our acquisition: %v", context.Cause(held.Context()))
	}

	held.Release()
	if raw, found := fake.get("cache/" + key); found {
		t.Errorf("release left the renewed claim on the shelf: %s", raw)
	}
}

func TestBucketStoreKeepsItsLeaseWhileItLives(t *testing.T) {
	_, endpoint := serveBucket(t)
	store := openOnBucket(t, endpoint, nil)
	shelf := store.b.(*bucket)
	// Renew at a rate this test can wait for, and watch the claim's deadline
	// move under a holder that is still here.
	shelf.config.LeaseTTL = 600 * time.Millisecond
	lock, err := store.Lease(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	key := leaseKey("ingest")
	first, _, err := shelf.readClaim(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		held, _, err := shelf.readClaim(context.Background(), key)
		if err != nil {
			t.Fatal(err)
		}
		if held.Until.After(first.Until) {
			return // renewed, which is the promise
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("the lease was never renewed: the shelf still says it expires %s, which it said at once", first.Until)
}

func TestBucketListingWalksAPaginatedShelf(t *testing.T) {
	fake, endpoint := serveBucket(t)
	store := openOnBucket(t, endpoint, nil)
	fake.maxKeys = 2 // every listing of more than two keys arrives in pages
	keys := map[string][]byte{}
	for _, one := range []string{"a", "b", "c", "d", "e"} {
		keys["cache/"+objectsDir+"/"+one+".bin.zz"] = []byte(one)
	}
	for key, raw := range keys {
		fake.put(key, raw)
	}
	got, err := store.b.(*bucket).list(context.Background(), objectsDir+"/")
	if err != nil {
		t.Fatalf("a listing that arrives in pages: %v", err)
	}
	if len(got) != len(keys) {
		t.Errorf("the walk found %d of %d keys: %v", len(got), len(keys), got)
	}
	for _, key := range got {
		if !strings.HasPrefix(key, objectsDir+"/") {
			t.Errorf("the walk returned %q, which is not under the prefix it was given", key)
		}
	}
}

func TestTwoStoresShareOneBucketWithoutReadingEachOther(t *testing.T) {
	fake, endpoint := serveBucket(t)
	// One bucket, two caches, one prefix each: the prefix is the boundary, and
	// a listing that reached across it would put one cache's weather in the
	// other's catalog (DESIGN.md 8.1: a key prefix, so that a bucket can hold
	// more than one shelf).
	configs := map[string]struct {
		prefix  string
		payload []byte
	}{}
	digests := map[string]string{}
	stores := map[string]*Store{}
	for _, name := range []string{"home", "away"} {
		prefix := name + "-cache"
		distinguishing := uint16(4)
		if name == "away" {
			distinguishing = 5
		}
		payload := tinyPayload(t, func(forecast *snapshot.Forecast) {
			forecast.Steps[0].Values = func() ([]uint16, error) {
				return []uint16{0, 1, 2, 3, distinguishing, 65534}, nil
			}
		})
		config := bucketConfig(endpoint)
		config.Prefix = prefix
		store, err := OpenS3(config, nil)
		if err != nil {
			t.Fatalf("the %s store in a shared bucket: %v", name, err)
		}
		if _, err := publish(t, store, payload, time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC), time.Time{}); err != nil {
			t.Fatalf("publishing into the %s store: %v", name, err)
		}
		manifest, _, err := store.Manifest(t.Context(), "knmi", "nl")
		if err != nil {
			t.Fatal(err)
		}
		configs[name] = struct {
			prefix  string
			payload []byte
		}{prefix, payload}
		digests[name] = manifest.Snapshot.SHA256
		stores[name] = store
	}
	if digests["home"] == digests["away"] {
		t.Fatal("the two stores published the same payload; the test proves nothing")
	}
	for name, store := range stores {
		catalog, _, err := store.Catalog()
		if err != nil {
			t.Fatalf("the %s store's catalog: %v", name, err)
		}
		if len(catalog.Forecasts) != 1 {
			t.Errorf("the %s store lists %d regions, and can only have written one", name, len(catalog.Forecasts))
		}
		held, _, err := store.Manifest(t.Context(), "knmi", "nl")
		if err != nil {
			t.Fatalf("the %s store's own pointer: %v", name, err)
		}
		if held.Snapshot.SHA256 != digests[name] {
			t.Errorf("the %s store serves %s, which is the other store's forecast", name, held.Snapshot.SHA256)
		}
		if _, _, err := store.Object(digests[other(name)]); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the %s store served the other store's payload through its address: %v", name, err)
		}
	}
	if len(fake.names("home-cache/")) == 0 || len(fake.names("away-cache/")) == 0 {
		t.Errorf("one of the two stores wrote nothing where it was told to: %v", fake.names(""))
	}
}

func other(name string) string {
	if name == "home" {
		return "away"
	}
	return "home"
}

// TestBothShelvesKeepOneContract runs one scripted session — publications, a
// refusal, a duplicate, a reclamation, a lease, a restart — against both shelves
// and requires the two answers to agree in every observable way. It is what makes
// ADR 0003's claim checkable rather than aspirational: which store a cache stands
// on is not something a client, an operator's script, or a manifest can tell.
func TestBothShelvesKeepOneContract(t *testing.T) {
	// A shelf is made once and opened many times: an opening is a process, and
	// the shelf is the state they share (ADR 0003).
	shelves := []struct {
		name string
		make func(t *testing.T) func(options *Options) *Store
	}{
		{"directory", func(t *testing.T) func(options *Options) *Store {
			root := t.TempDir()
			return func(options *Options) *Store { return mustOpen(Open(root, options)) }
		}},
		{"bucket", func(t *testing.T) func(options *Options) *Store {
			_, endpoint := serveBucket(t)
			return func(options *Options) *Store { return mustOpen(OpenS3(bucketConfig(endpoint), options)) }
		}},
	}
	answers := map[string][]string{}
	for _, shelf := range shelves {
		answers[shelf.name] = scriptShelf(t, shelf.name, shelf.make(t))
	}
	directory, bucket := answers["directory"], answers["bucket"]
	if len(directory) != len(bucket) {
		t.Fatalf("the two shelves answered %d and %d questions", len(directory), len(bucket))
	}
	for i := range directory {
		if directory[i] != bucket[i] {
			t.Errorf("answer %d differs:\n  directory: %s\n  bucket:    %s", i+1, directory[i], bucket[i])
		}
	}
	t.Logf("both shelves answered:\n  %s", strings.Join(directory, "\n  "))
}

func mustOpen(store *Store, err error) *Store {
	if err != nil {
		panic(err)
	}
	return store
}

// scriptShelf is the session: publications, a refusal, a duplicate, a
// reclamation, a lease and a restart, recorded as the answers a caller could
// observe from outside the store.
func scriptShelf(t *testing.T, name string, open func(options *Options) *Store) []string {
	t.Helper()
	var out []string
	record := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	kind := func(err error) string {
		switch {
		case err == nil:
			return "ok"
		case errors.Is(err, ErrNothingPublished):
			return "nothing-published"
		case errors.Is(err, ErrCorrupt):
			return "corrupt"
		case errors.Is(err, ErrNothingNew):
			return "nothing-new"
		case errors.Is(err, ErrLeaseHeld):
			return "lease-held"
		case errors.Is(err, fs.ErrNotExist):
			return "missing"
		default:
			return "failed: " + err.Error()
		}
	}
	now := time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)
	clock := &fakeClock{at: now}
	options := func() *Options { return &Options{Now: clock.now} }
	store := open(options())

	if _, _, err := store.Catalog(); !errors.Is(err, ErrNothingPublished) {
		record("empty catalog: %s", kind(err))
	} else {
		record("empty catalog: nothing-published")
	}

	first := tinyPayload(t, nil)
	if _, err := publish(t, store, first, now, time.Time{}); err != nil {
		t.Fatalf("publish first on a %s store: %v", name, err)
	}
	manifest, firstETag, err := store.Manifest(t.Context(), "knmi", "nl")
	record("first manifest: %s %s %s", kind(err), manifest.Snapshot.SHA256, firstETag)

	reader, size, err := store.Object(digestOf(first))
	if err != nil {
		record("first object: %s", kind(err))
	} else {
		raw, _ := io.ReadAll(reader)
		reader.Close()
		record("first object: %s %d %s", kind(err), size, digestOf(raw))
	}

	clock.at = now.Add(5 * time.Minute)
	second := shiftedPayload(t, 5*time.Minute)
	if _, err := publish(t, store, second, clock.at, time.Time{}); err != nil {
		t.Fatalf("publish second on a %s store: %v", name, err)
	}
	_, secondETag, _ := store.Manifest(t.Context(), "knmi", "nl")
	record("second manifest: %s %s", digestOf(second), secondETag)

	// A late arrival, a duplicate, and a superseded payload that is still
	// readable: the ordering promises, stated as answers rather than as code.
	_, err = publish(t, store, first, clock.at.Add(time.Minute), time.Time{})
	record("late arrival: %s backwards=%v", kind(err), strings.Contains(err.Error(), "backwards"))
	_, err = publish(t, store, second, clock.at.Add(2*time.Minute), time.Time{})
	record("same payload twice: %s", func() string {
		if errors.Is(err, ErrNothingNew) {
			return "nothing-new"
		}
		return kind(err)
	}())
	_, _, err = store.Object(digestOf(first))
	record("superseded object: %s", func() string {
		if err == nil {
			return "readable"
		}
		return kind(err)
	}())

	clock.at = clock.at.Add(ValidityHorizon + time.Hour)
	removed, err := store.Prune(t.Context())
	record("prune: %s %v", kind(err), removed)
	_, _, err = store.Object(digestOf(first))
	record("pruned object: %s", kind(err))
	if _, _, err := store.Object(digestOf(second)); err != nil {
		record("current object after prune: %s", kind(err))
	} else {
		record("current object after prune: ok")
	}

	lock, err := store.Lease(t.Context())
	if err != nil {
		record("lease: %s", kind(err))
	} else {
		_, err := open(options()).Lease(t.Context())
		record("lease: held, second publisher: %s", kind(err))
		lock.Release()
		next, err := open(options()).Lease(t.Context())
		record("lease: released, second publisher: %s", kind(err))
		if err == nil {
			next.Release()
		}
	}

	restarted, restartedETag, err := open(options()).Manifest(t.Context(), "knmi", "nl")
	record("after restart: %s %s %s", kind(err), restarted.Snapshot.SHA256, restartedETag)
	return out
}

// shiftedPayload is tinyPayload moved whole through the day: the reference time
// and every step boundary move together, because a snapshot whose reference time
// disagrees with its own horizon is not a snapshot at all. It is how a test gets
// a second, distinct forecast to order against the first.
func shiftedPayload(t *testing.T, delta time.Duration) []byte {
	t.Helper()
	return tinyPayload(t, func(forecast *snapshot.Forecast) {
		forecast.ReferenceTime = forecast.ReferenceTime.Add(delta)
		for index := range forecast.Steps {
			forecast.Steps[index].From = forecast.Steps[index].From.Add(delta)
			forecast.Steps[index].To = forecast.Steps[index].To.Add(delta)
		}
	})
}

// fakeClock is the store's clock when a test has to move it past a grace period
// rather than wait out one.
type fakeClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

// Credentials that stop being accepted are the most ordinary way a bucket
// becomes unreachable, and the one answer an operator has to go on is this
// sentence: which shelf refused, and the two things that could be wrong about
// what it was given. Implementations disagree on the code they answer with —
// Amazon's AccessDenied, RustFS's and Ceph's Forbidden — so both have to
// arrive at the same advice, and a test pinned to one code would let the
// other drift back into "Forbidden: Forbidden".
func TestCredentialsRefusedAreNamed(t *testing.T) {
	for _, code := range []string{"AccessDenied", "Forbidden", "SignatureDoesNotMatch"} {
		t.Run(code, func(t *testing.T) {
			fake, endpoint := serveBucket(t)
			store := openOnBucket(t, endpoint, nil)
			// The same read, twice: the first time the shelf answers it, and the
			// second time it does not know who is asking. The two failures have
			// to be distinguishable, or this test proves nothing about which
			// trouble an operator is being told about.
			const missing = "0000000000000000000000000000000000000000000000000000000000000000"
			if _, _, err := store.Object(missing); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("an absent object answered %v, want the absence itself", err)
			}

			fake.mu.Lock()
			fake.refuse = code
			fake.mu.Unlock()

			_, _, err := store.Object(missing)
			if err == nil {
				t.Fatalf("a shelf that answers %s let an object be read", code)
			}
			for _, want := range []string{"credentials", "s3://" + testBucket} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the answer %q never says %s", err, want)
				}
			}
		})
	}
}

// TestBucketReleaseLeavesNoClaimBehindIt is the restart case ADR 0003's recovery
// promise rests on: a process letting go of its lease must not leave a claim of
// its own behind, because the next process then waits a lease TTL to discover
// that nobody is holding anything. The test holds the renewal's write in the air
// with the fake's holdPuts, releases underneath it, and waits for the shelf to
// have been written. What is asserted is the contract — the claim is gone — which
// is what a restarting deployment asks; the two defences that keep it (joining the
// renewal goroutine, and reading the shelf again when a delete is refused) are
// each enough on their own here, and the store carries both because neither is
// enough against every ordering.
func TestBucketReleaseLeavesNoClaimBehindIt(t *testing.T) {
	fake, endpoint := serveBucket(t)
	// The arrival channel exists before the store does, so nothing has to happen
	// before a listener is in place to hear it.
	fake.arrivals = make(chan string, 64)
	store := openOnBucket(t, endpoint, nil)
	b := store.b.(*bucket)
	b.config.LeaseTTL = 90 * time.Millisecond // the renewal fires every 30ms

	lock, err := store.Lease(t.Context())
	if err != nil {
		t.Fatalf("Lease: %v", err)
	}
	// Closing is the gate's whole grammar: a handler parked on the channel wakes,
	// and one that arrives later finds an open door rather than a knock to answer.
	// The gate is installed under the fake's lock, because the store's renewal
	// goroutine is reading this field by now, and a test that races the store it
	// is testing has learned nothing about the race.
	writes := make(chan struct{})
	fake.mu.Lock()
	fake.holdPuts = writes
	fake.mu.Unlock()
	key := leaseKey("ingest")
	// Two writes to the claim, not one: the first is the acquisition this test
	// asked for by calling Lease, and only the second is the renewal whose write
	// the release has to wait behind.
	arrived := 0
	for arrived < 2 {
		select {
		case next := <-fake.arrivals:
			if strings.HasPrefix(next, "PUT") && strings.HasSuffix(next, key) {
				arrived++
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d write(s) reached the claim; the renewal is the second and it never came", arrived)
		}
	}
	released := make(chan struct{})
	go func() { lock.Release(); close(released) }()
	close(writes) // the renewal's write may land, at a version nobody has to chase
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("release never finished with the renewal it started")
	}
	if _, there := fake.get("cache/" + key); there {
		t.Fatal("the claim a releasing process renewed is still on the shelf")
	}
	// The reason the claim had to go: a deployment coming up behind this one asks
	// for the lease the moment its pod starts, and every second the answer is
	// "later, and here is the deadline" is a second of service unavailable for no
	// reason but a piece of bookkeeping nobody owns.
	next := openOnBucket(t, endpoint, nil)
	acquired, err := next.Lease(t.Context())
	if err != nil {
		t.Fatalf("the next process was refused a lease nobody holds: %v", err)
	}
	acquired.Release()
}

// TestBucketReleaseAfterReacquireIsIgnored is a process that restarted its
// writer without forgetting its shutdown: it released the writing lock, took it
// again, and then the earlier callback is called once more — by a deferred call
// that was queued before the restart, say. The old callback must not remove
// the claim that the new acquisition wrote.
func TestBucketReleaseAfterReacquireIsIgnored(t *testing.T) {
	_, endpoint := serveBucket(t)
	store := openOnBucket(t, endpoint, nil)
	b := store.b.(*bucket)
	first, err := store.Lease(t.Context())
	if err != nil {
		t.Fatalf("first Lease: %v", err)
	}
	first.Release()
	second, err := store.Lease(t.Context())
	if err != nil {
		t.Fatalf("the lease was not free after being released: %v", err)
	}
	first.Release() // the acquisition this one replaced
	claim, _, err := b.readClaim(context.Background(), leaseKey("ingest"))
	if err != nil {
		t.Fatalf("the claim a live acquisition wrote is not on the shelf: %v", err)
	}
	if claim.Holder != b.who {
		t.Fatalf("the claim on the shelf names %s, not this process", claim.Holder)
	}
	rival := openOnBucket(t, endpoint, nil)
	if _, err := rival.Lease(t.Context()); !errors.Is(err, ErrLeaseHeld) {
		t.Fatalf("a stranger was let in by a release that was not its own to make: %v", err)
	}
	second.Release()
}

// TestBucketReleaseIgnoresAClaimItDidNotWrite pins the meaning a claim carries:
// holder identifies a process, acquisition identifies which of its attempts. A
// shelf that shows this process's name under a different acquisition is a shelf
// this callback must leave alone, whichever of the two wrote it — the case the
// release loop cannot settle by re-reading, because the read keeps agreeing.
func TestBucketReleaseIgnoresAClaimItDidNotWrite(t *testing.T) {
	fake, endpoint := serveBucket(t)
	store := openOnBucket(t, endpoint, nil)
	b := store.b.(*bucket)
	lock, err := store.Lease(t.Context())
	if err != nil {
		t.Fatalf("Lease: %v", err)
	}
	key := leaseKey("ingest")
	// The shelf is rewritten to name this process under somebody else's
	// acquisition, which is what a second publisher wearing this process's name
	// would write, and what a reacquisition of the same name looks like after a
	// deadline has passed.
	foreign := claim{Holder: b.who, Acquisition: b.who + "/999999", At: b.now().UTC()}
	foreign.Until = foreign.At.Add(time.Hour)
	raw, err := json.Marshal(foreign)
	if err != nil {
		t.Fatal(err)
	}
	// The name on the shelf carries the store's own prefix, which the store adds
	// and this test would otherwise have to remember: a test that pokes a name the
	// store never writes asserts about a key that does not exist.
	shelf := "cache/" + key
	fake.put(shelf, append(raw, '\n'))
	lock.Release()
	if _, there := fake.get(shelf); !there {
		t.Fatal("a release removed a claim it had not written")
	}
}
