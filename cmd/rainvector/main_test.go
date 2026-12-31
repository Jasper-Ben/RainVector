// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"github.com/Jasper-Ben/RainVector/mobile"
	"go/parser"
	"go/token"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testdata = "../../testdata/knmi/"

// The certificate every cache in this package answers with, and the file that tells
// the operating system to vouch for it. A cache is reached over TLS and nowhere else,
// so a test cache has to be verifiable by the ordinary verifier rather than by
// anything this program arranges — and Go reads the trust store once per process,
// which is why it is settled here, before any test has made a request, rather than
// inside a test that happens to run first.
//
// A child process re-executing this binary inherits the authority through testCAEnv.
// The one run that has to meet a certificate nothing vouches for says so with
// untrustedEnv, which is honoured right here, where the trust store is decided, rather
// than by a test that would find the roots already loaded.
const (
	testCAEnv    = "RAINVECTOR_TEST_CA"
	untrustedEnv = "RAINVECTOR_TEST_UNTRUSTED"
)

// theAuthority is filled in by TestMain in the process that starts the tests; a child
// needs no key, only the file its parent pointed at.
var theAuthority *certificateAuthority

func TestMain(m *testing.M) {
	if file := os.Getenv(testCAEnv); file != "" {
		switch os.Getenv(untrustedEnv) {
		case "":
			os.Setenv("SSL_CERT_FILE", file)
		default:
			os.Unsetenv("SSL_CERT_FILE")
		}
		os.Exit(m.Run())
	}
	authority, err := newCertificateAuthority()
	if err != nil {
		fmt.Fprintln(os.Stderr, "no test certificate authority:", err)
		os.Exit(1)
	}
	theAuthority = authority
	os.Setenv(testCAEnv, authority.file)
	os.Setenv("SSL_CERT_FILE", authority.file)
	code := m.Run()
	os.RemoveAll(authority.directory)
	os.Exit(code)
}

// certificateAuthority is the one throwaway authority this package's caches answer
// with: a self-signed certificate that is its own trust anchor, valid for this
// machine's own address, and the PEM file the operating system is told to trust in the
// ordinary way — one file, read by the standard verifier, with no code of ours
// involved. Verification against a name rather than a number is the other end of this
// same code path: "the certificate is for somewhere else" in
// internal/protocol/failure_test.go is the standard verifier refusing a name that does
// not match.
type certificateAuthority struct {
	certificate tls.Certificate
	file        string
	directory   string
}

func TestPickedDepartureMatchesMobileBinding(t *testing.T) {
	answerTime := "2026-12-13T06:00:00Z"
	departure := "2026-12-13T06:01:00Z"
	cache := servePublished(t, t.TempDir(), publication{
		payload: payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5"),
		at:      time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC),
	})
	dir := t.TempDir()

	refreshRequest, err := json.Marshal(map[string]string{"base": cache.address(), "dir": dir})
	if err != nil {
		t.Fatal(err)
	}
	refreshed, err := mobile.RefreshFromCache(string(refreshRequest))
	if err != nil {
		t.Fatalf("mobile refresh: %v", err)
	}
	var refreshAnswer struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(refreshed), &refreshAnswer); err != nil {
		t.Fatalf("decode mobile refresh: %v", err)
	}
	if refreshAnswer.Status != "ok" {
		t.Fatalf("mobile refresh status = %q, want ok: %s", refreshAnswer.Status, refreshed)
	}

	gpxPath := writeStraightGPX(t)
	gpx, err := os.ReadFile(gpxPath)
	if err != nil {
		t.Fatal(err)
	}
	timedRoute, err := mobile.BuildTimedRoute(gpx, 1, 15, false)
	if err != nil {
		t.Fatalf("mobile route timing: %v", err)
	}
	evaluationRequest, err := json.Marshal(struct {
		TimedRoute json.RawMessage `json:"timedRoute"`
		Dir        string          `json:"dir"`
		Base       string          `json:"base"`
		Departure  string          `json:"departure"`
		Now        string          `json:"now"`
	}{
		TimedRoute: json.RawMessage(timedRoute),
		Dir:        dir,
		Base:       cache.address(),
		Departure:  departure,
		Now:        answerTime,
	})
	if err != nil {
		t.Fatal(err)
	}
	bindingOutput, err := mobile.EvaluateTrip(string(evaluationRequest))
	if err != nil {
		t.Fatalf("mobile evaluation: %v", err)
	}
	var answer map[string]any
	if err := json.Unmarshal([]byte(bindingOutput), &answer); err != nil {
		t.Fatalf("decode mobile evaluation: %v", err)
	}

	var cliOutput bytes.Buffer
	if err := run([]string{
		"trip",
		"--gpx", gpxPath,
		"--speed", "15",
		"--depart", departure,
		"--now", answerTime,
		"--dir", dir,
	}, &cliOutput); err != nil {
		t.Fatalf("CLI trip: %v\n%s", err, cliOutput.String())
	}
	rain, hasRain := answer["rainMM"].(float64)
	peak, hasPeak := answer["peakMMPerHour"].(float64)
	if !hasRain || !hasPeak || answer["complete"] != true {
		t.Fatalf("binding did not produce the worked estimate: %v", answer)
	}
	for _, want := range []string{
		"departure=" + departure,
		fmt.Sprintf("rain=%.2fmm", rain),
		fmt.Sprintf("peak=%.1fmm/h", peak),
		"coverage=100.0%",
		"complete",
	} {
		if !strings.Contains(cliOutput.String(), want) {
			t.Errorf("CLI answer does not match binding field %q:\n%s", want, cliOutput.String())
		}
	}
}

func newCertificateAuthority() (*certificateAuthority, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(20261222),
		Subject:               pkix.Name{CommonName: "RainVector test cache"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	directory, err := os.MkdirTemp("", "rainvector-test-authority")
	if err != nil {
		return nil, err
	}
	file := filepath.Join(directory, "cache-authority.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		return nil, err
	}
	return &certificateAuthority{
		certificate: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		file:        file,
		directory:   directory,
	}, nil
}

// serveTrusted is a cache server the operating system's own verifier will vouch for.
// The address it hands out is HTTPS on this machine, which is the only shape a cache
// address may have (docs/protocol.md: Addresses), so every test that points a command
// at a cache points it at one of these.
func serveTrusted(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{theAuthority.certificate}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func TestTripEndToEnd(t *testing.T) {
	gpx := writeStraightGPX(t)
	var stdout bytes.Buffer
	err := run([]string{
		"trip",
		"--gpx", gpx,
		"--speed", "15",
		"--depart", "2026-12-13T06:00:00Z",
		"--now", "2026-12-13T06:00:00Z",
		"--snapshot", publishedPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5"),
	}, &stdout)
	if err != nil {
		t.Fatalf("trip: %v\n%s", err, stdout.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"departure=2026-12-13T06:00:00Z",
		"rain=", "wet=", "peak=",
		"coverage=100.0%", "complete",
		"reference=2026-12-13T06:00:00Z", "age=0s",
		"valid=2026-12-13T06:00:00Z..2026-12-13T08:00:00Z",
		"measured=2026-12-13T05:55:00Z..2026-12-13T06:00:00Z",
		"RAD_NL25_RAC_FM_202612130600.h5",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output misses %q:\n%s", want, out)
		}
	}
}

// TestTripDepartureRidesOnTheAnswerTime: --now names the answer time, which is
// the instant the default `now` departure is measured from just as much as the
// instant the forecast is aged against (issue #41, GLOSSARY "Answer time"). An
// answer replayed against a named instant therefore prints the departure it
// printed the first time, whatever the clock reads at the replay; where the
// traveler leaves is still their own, and the default only says "with this answer".
func TestTripDepartureRidesOnTheAnswerTime(t *testing.T) {
	var stdout bytes.Buffer
	err := run([]string{
		"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
		"--now", "2026-12-13T06:00:00Z",
		"--snapshot", publishedPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5"),
	}, &stdout)
	if err != nil {
		t.Fatalf("trip: %v\n%s", err, stdout.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "departure=2026-12-13T06:00:00Z") {
		t.Errorf("--depart now named something other than the answer time the answer was given at:\n%s", out)
	}
	if !strings.Contains(out, "age=0s") {
		t.Errorf("--now stopped ageing the forecast:\n%s", out)
	}
}

// The mask and the revisions the provider path needed as flags are inside
// the payload now: ADR 0008's mask and ADR 0005's provenance are properties
// of the snapshot, refused at Open when absent (issue #9) rather than asked
// for on the command line — so those demands are tested against the reader,
// not the flags. TestProviderFilesAreNotAnEvaluationInput pins the CLI side.

// TestTripReportsNoEstimateWithoutCoverage: a trip entirely outside the
// forecast's horizon must read as "no estimate", never as dry.
func TestTripReportsNoEstimateWithoutCoverage(t *testing.T) {
	var stdout bytes.Buffer
	if err := run([]string{
		"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
		"--depart", "2026-12-14T06:00:00Z",
		"--snapshot", publishedPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5"),
	}, &stdout); err != nil {
		t.Fatalf("trip: %v", err)
	}
	out := stdout.String()
	if !strings.Contains(out, "no-estimate") {
		t.Errorf("output has no no-estimate verdict:\n%s", out)
	}
	if strings.Contains(out, "complete") {
		t.Errorf("an uncovered trip reported as complete:\n%s", out)
	}
}

// TestTripRefusesInvalidOptions: explicit nonsense must not quietly fall
// back to defaults that change the answer.
func TestTripRefusesInvalidOptions(t *testing.T) {
	cases := [][]string{
		{"--sample-interval", "0s"},
		{"--wet-threshold", "nan"},
		{"--wet-threshold", "-1"},
		{"--wet-threshold", "+Inf"},
	}
	for _, option := range cases {
		args := []string{"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
			"--depart", "2026-12-13T06:00:00Z",
			"--snapshot", publishedPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5"),
			option[0], option[1]}
		var stdout bytes.Buffer
		if err := run(args, &stdout); err == nil {
			t.Errorf("%v was accepted", option)
		}
	}
}

// TestTripRefusesTrailingGPX: two documents glued together are not one route.
func TestTripRefusesTrailingGPX(t *testing.T) {
	path := filepath.Join(t.TempDir(), "glued.gpx")
	if err := os.WriteFile(path, []byte(writeStraightGPXContent+writeStraightGPXContent), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	err := run([]string{"trip", "--gpx", path, "--speed", "15",
		"--depart", "2026-12-13T06:00:00Z",
		"--snapshot", publishedPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5"),
	}, &stdout)
	if err == nil || !strings.Contains(err.Error(), "more than one document") {
		t.Fatalf("err = %v, want the glued file refused", err)
	}
}

// TestRefusedPayloadsLeakNoDescriptor: reading a payload takes its bytes and
// gives the file back, so a command that refuses eight files in a row holds no
// descriptor from any of them. Were a decoder ever to keep a file open and read
// from it lazily again, this is where the creeping count would show up.
func TestRefusedPayloadsLeakNoDescriptor(t *testing.T) {
	before := openDescriptors(t)
	junk := filepath.Join(t.TempDir(), "snapshot-"+strings.Repeat("0", 64)+".bin.zz")
	if err := os.WriteFile(junk, []byte("bytes that are not a payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 8 {
		var stdout bytes.Buffer
		err := run([]string{"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
			"--depart", "2026-12-13T06:00:00Z", "--snapshot", junk}, &stdout)
		if err == nil || !strings.Contains(err.Error(), "snapshot") {
			t.Fatalf("err = %v, want the payload refused", err)
		}
	}
	if after := openDescriptors(t); after != before {
		t.Errorf("descriptors went from %d to %d across refusals", before, after)
	}
}

func openDescriptors(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("this system offers no /proc/self/fd: %v", err)
	}
	return len(entries)
}

// TestEvaluationPackagesNeverImportNet backs the offline promise with an
// import scan: the whole evaluation path — route, core, weather adapter,
// decoder, projection — must not reach for net/* at all.
func TestEvaluationPackagesNeverImportNet(t *testing.T) {
	directories := []string{
		".", "../../internal/route", "../../internal/forecast", "../../internal/weather",
		"../../internal/geo", "../../internal/provider/knmi",
		// A snapshot is the offline artifact a cache hands over: reading one has
		// to be as network-free as reading a provider file (issue #9).
		"../../internal/snapshot",
	}
	fset := token.NewFileSet()
	for _, dir := range directories {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				continue
			}
			file, err := parser.ParseFile(fset, filepath.Join(dir, entry.Name()), nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, spec := range file.Imports {
				path, _ := strconv.Unquote(spec.Path.Value)
				if strings.HasPrefix(path, "net/") {
					t.Errorf("%s imports %s", entry.Name(), path)
				}
			}
		}
	}
}

const writeStraightGPXContent = `<?xml version="1.0"?>
<gpx version="1.1" creator="test">
  <trk><trkseg>
    <trkpt lat="52.10" lon="5.18"/><trkpt lat="52.10" lon="5.22"/>
  </trkseg></trk>
</gpx>`

func writeStraightGPX(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "straight.gpx")
	if err := os.WriteFile(path, []byte(writeStraightGPXContent), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
