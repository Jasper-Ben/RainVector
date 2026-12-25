// SPDX-License-Identifier: MIT

package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alecthomas/kong"
)

// A cache can be deployed on either shelf, so every command has to be able to say
// which one it means, and say it once. These two cases are what the flags are for:
// a command that could not decide would otherwise publish into a directory nobody
// chose while an operator believed the forecasts were in a bucket, which is a
// silently empty cache rather than a failed deployment (ADR 0003).
func TestACommandNamesExactlyOneStore(t *testing.T) {
	cases := []struct {
		name  string
		flags storeFlags
		says  string
	}{
		{"naming neither", storeFlags{}, "no store"},
		{"naming both", storeFlags{Root: t.TempDir(), S3Bucket: "weather-cache"}, "one store at a time"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := testCase.flags.open(nil)
			if err == nil {
				t.Fatal("a command chose a store nobody named")
			}
			if !strings.Contains(err.Error(), testCase.says) {
				t.Errorf("the answer was %q, want it to say %q", err, testCase.says)
			}
			for _, flag := range []string{"--root", "--s3-bucket"} {
				if !strings.Contains(err.Error(), flag) {
					t.Errorf("the answer %q never names %s, which is the flag to change", err, flag)
				}
			}
		})
	}
}

// The flags have to arrive at the S3 shelf rather than be parsed and dropped, and
// the way to see that from here is a request: the endpoint below answers nothing at
// all, so the only way the command can know what it says about a bucket is to have
// tried the bucket.
func TestABucketIsReachedAtTheEndpointItWasGiven(t *testing.T) {
	// The SDK finds credentials before it signs a request, and a test host has no
	// instance metadata service to ask. Telling it who it is here keeps the
	// question from being what the test waits on; the real deployments supply
	// credentials through their environment, which is what `publish`, `ingest`
	// and `serve` are documented to do (deploy/README.md).
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_CONFIG_FILE", "/dev/null")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/dev/null")

	reached := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached <- r.Host + r.URL.Path
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	flags := storeFlags{S3Bucket: "weather-cache", S3Endpoint: server.URL, S3Prefix: "prod", S3AllowInsecureHTTP: true}
	if _, err := flags.open(nil); err == nil {
		t.Fatal("a store opened on a shelf that answered nothing")
	}
	select {
	case path := <-reached:
		if !strings.Contains(path, "weather-cache") {
			t.Errorf("the shelf was asked about %q, which is not the bucket it was given", path)
		}
	default:
		t.Error("the bucket was never asked about at all, so the flags went nowhere")
	}
}

// deploy/compose carries both stores in one file, spelling every store flag on
// both commands and leaving the ones for the store that was not chosen empty.
// That only works if an empty value means "not this store" — and kong's path
// mapper reads `--root ”` as the working directory, which would have the cache
// keeping its shelf wherever the container happened to start, in the volume
// nobody pointed it at, while the operator read about a bucket in the .env.
func TestAnEmptyStoreFlagNamesNoStore(t *testing.T) {
	for _, args := range [][]string{
		{"prune", "--root", "", "--s3-bucket", "weather-cache", "--s3-endpoint", "http://rustfs:9000",
			"--s3-region", "us-east-1", "--s3-prefix", "", "--s3-path-style=true", "--s3-allow-insecure-http=false"},
		{"prune", "--root", "/var/lib/rainvector", "--s3-bucket", "", "--s3-endpoint", "",
			"--s3-region", "us-east-1", "--s3-prefix", "", "--s3-path-style=true", "--s3-allow-insecure-http=false"},
	} {
		cli := &cacheCLI{}
		parser, err := kong.New(cli)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parser.Parse(args); err != nil {
			t.Fatalf("%s: %v", strings.Join(args, " "), err)
		}
		// Exactly one of the two has to have survived the parse: a value that
		// an empty flag turns into a path is the bug this case exists for.
		if got := cli.Prune.Store; (got.Root == "") == (got.S3Bucket == "") {
			t.Errorf("%s: one store at a time was the deal, got root %q and bucket %q",
				strings.Join(args, " "), got.Root, got.S3Bucket)
		}
	}
}

// What the flags are called is part of the deployment documentation, so this is a
// test rather than a matter of taste: the chart and compose files set these names,
// and a renamed flag is a silently broken rollout of the store configuration.
func TestTheStoreFlagsAreNamedAsTheDeploymentsExpect(t *testing.T) {
	named := []string{
		"--s3-bucket", "weather-cache",
		"--s3-endpoint", "http://rustfs:9000",
		"--s3-prefix", "prod",
		"--s3-path-style",
		"--s3-allow-insecure-http",
	}
	// One of publish's own guards is that a file it is pointed at exists, so the
	// file has to be real; nothing is read from it, because parsing is all this
	// test does.
	forecast := filepath.Join(t.TempDir(), "x.h5")
	if err := os.WriteFile(forecast, []byte("not read"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		command string
		rest    []string
		flags   func(cli *cacheCLI) *storeFlags
	}{
		{"publish", []string{"--forecast", forecast, "--accumulation", forecast, "--revisions", forecast, "--published-at", "2026-12-13T06:05:00Z"}, func(cli *cacheCLI) *storeFlags { return &cli.Publish.Store }},
		{"serve", []string{"--base-url", "https://cache.example/knmi"}, func(cli *cacheCLI) *storeFlags { return &cli.Serve.Store }},
		{"ingest", []string{"--api-url", "http://127.0.0.1:1"}, func(cli *cacheCLI) *storeFlags { return &cli.Ingest.Store }},
		{"prune", nil, func(cli *cacheCLI) *storeFlags { return &cli.Prune.Store }},
	}
	for _, testCase := range cases {
		cli := &cacheCLI{}
		parser, err := kong.New(cli)
		if err != nil {
			t.Fatal(err)
		}
		args := append([]string{testCase.command}, named...)
		args = append(args, testCase.rest...)
		if _, err := parser.Parse(args); err != nil && strings.Contains(err.Error(), "unknown flag") {
			t.Errorf("%s does not accept the bucket flags: %v", testCase.command, err)
			continue
		} else if err != nil {
			t.Errorf("%s: %v", testCase.command, err)
			continue
		}
		flags := testCase.flags(cli)
		if flags.S3Bucket != "weather-cache" || flags.S3Endpoint != "http://rustfs:9000" ||
			flags.S3Prefix != "prod" || !flags.S3PathStyle || !flags.S3AllowInsecureHTTP {
			t.Errorf("%s parsed the bucket flags into %+v", testCase.command, *flags)
		}
	}
}
