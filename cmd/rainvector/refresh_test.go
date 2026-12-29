// SPDX-License-Identifier: MIT

package main

// The weather comes from a cache, or it does not come: `refresh` has no way to
// ask the provider, no key to ask it with, and no authority to choose a cache
// the traveler never named, nor to spend a credential on a cache it did not
// name beside it (issue #52). These tests are that rule at the one seam the
// whole tool has — argv in, stdout and an error out — and the cache paths they
// lean on are covered by cache_test.go and cache_server_test.go.

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
)

const (
	decemberForecastFile     = "RAD_NL25_RAC_FM_202612130600.h5"
	decemberAccumulationFile = "RAD_NL25_RAC_RT_202612130600.h5"
)

// TestRefreshRefusesToChooseACache: a machine that has never been pointed at a
// cache is told what the two choices are, and nothing is contacted. A provider
// key in the environment or in the conventional file is not a third choice, and
// does not become one (issue #52; issue #28 keeps the hosted default to an
// explicit confirmation of its own).
func TestRefreshRefusesToChooseACache(t *testing.T) {
	dir := t.TempDir()
	config := t.TempDir()
	t.Setenv("KNMI_OPEN_DATA_API_KEY", "a-key-with-no-business-here")
	t.Setenv("XDG_CONFIG_HOME", config)
	if err := os.MkdirAll(filepath.Join(config, "rainvector"), 0o700); err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(config, "rainvector", "knmi-open-data-api-key")
	if err := os.WriteFile(keyFile, []byte("a-key-in-the-conventional-place\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	err := run([]string{"refresh", "--dir", dir}, &stdout)
	if err == nil {
		t.Fatalf("a refresh with no cache selected answered:\n%s", stdout.String())
	}
	if stdout.Len() > 0 {
		t.Errorf("a refused refresh printed an answer:\n%s", stdout.String())
	}
	// Actionable is the requirement: the option to name, and both kinds of
	// cache it can name, in the words the documentation uses for them.
	for _, wanted := range []string{"--cache", "hosted", "self-hosted"} {
		if !strings.Contains(err.Error(), wanted) {
			t.Errorf("the refusal never says %q: %v", wanted, err)
		}
	}
	if !strings.Contains(err.Error(), "--snapshot") {
		t.Errorf("the refusal does not say that offline evaluation still works: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, cacheclient.StateName)); !os.IsNotExist(err) {
		t.Errorf("a refresh that chose nothing wrote a record anyway: %v", err)
	}
}

// TestRefreshBindsACredentialToTheCacheItNames: --auth-file on its own names a
// password whose destination is whatever this directory last remembered, which is
// no binding at all. The rule bites where the credential is read rather than where
// a request would be made, so the remembered cache is never asked (DESIGN.md 4.3;
// issue #52 criterion 2).
func TestRefreshBindsACredentialToTheCacheItNames(t *testing.T) {
	cache := serveForecastPair(t, decemberForecastFile, decemberAccumulationFile)
	defer cache.close()
	dir := t.TempDir()
	auth := filepath.Join(t.TempDir(), "cache-credential")
	if err := os.WriteFile(auth, []byte("cyclist:rain-gates\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &out); err != nil {
		t.Fatalf("installing from a named cache: %v\n%s", err, out.String())
	}
	cache.requests.reset()

	out.Reset()
	err := run([]string{"refresh", "--dir", dir, "--auth-file", auth}, &out)
	if err == nil {
		t.Fatalf("a credential with no cache named refreshed anyway:\n%s", out.String())
	}
	if !strings.Contains(err.Error(), "--cache") {
		t.Errorf("the refusal does not name the option that has to come with it: %v", err)
	}
	if asked := cache.requests.all(); len(asked) != 0 {
		t.Errorf("the refused refresh asked the remembered cache %d things", len(asked))
	}
}

// TestRefreshAsksTheCacheItRemembers: an address named once is a source
// selected, so a later bare refresh asks that cache and says out loud that it
// is the one it dialled — the address is the one thing a traveler cannot read
// off the weather. The directory's own record is the only place it is looked
// for (issue #52; issue #1 story 40).
func TestRefreshAsksTheCacheItRemembers(t *testing.T) {
	cache := serveForecastPair(t, decemberForecastFile, decemberAccumulationFile)
	defer cache.close()
	dir := t.TempDir()
	t.Setenv("KNMI_OPEN_DATA_API_KEY", "")

	var out bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &out); err != nil {
		t.Fatalf("refreshing from a named cache: %v\n%s", err, out.String())
	}
	cache.requests.reset()
	cache.offer(correctedPayload(t))
	out.Reset()
	if err := run([]string{"refresh", "--dir", dir}, &out); err != nil {
		t.Fatalf("refreshing without a flag on a machine that knows one cache: %v\n%s", err, out.String())
	}
	note := "note: refreshing from the cache this directory remembers: " + cache.address()
	if !strings.Contains(out.String(), note) {
		t.Fatalf("the answer does not say which cache it dialled:\n%s", out.String())
	}
	// Named before the request, not reported after it: who is about to be
	// asked is the fact the traveler cannot see in the weather that answers
	// (issue #52).
	if strings.Index(out.String(), note) > strings.Index(out.String(), "refreshed ") {
		t.Errorf("the remembered cache was named only after it was asked:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "refreshed ") {
		t.Errorf("the remembered cache was not refreshed from:\n%s", out.String())
	}
	if asked := cache.requests.all(); len(asked) == 0 {
		t.Error("the remembered cache received no request")
	}
}

// TestRefreshHasNoWayToAskTheProvider: the options that used to aim a refresh
// at the provider are gone from the grammar rather than refused at runtime, a
// provider address named as a cache is refused before it is dialled under any
// spelling, and none of these commands asks the cache beside them either
// (issue #52).
func TestRefreshHasNoWayToAskTheProvider(t *testing.T) {
	cache := serveForecastPair(t, decemberForecastFile, decemberAccumulationFile)
	defer cache.close()
	dir := t.TempDir()
	t.Setenv("KNMI_OPEN_DATA_API_KEY", "a-key-that-buys-nothing")

	for _, args := range [][]string{
		{"refresh", "--api-url", "https://api.dataplatform.knmi.nl", "--dir", dir},
		{"refresh", "--key-file", filepath.Join(t.TempDir(), "key"), "--dir", dir},
		{"refresh", "--cache", cache.address(), "--api-url", "https://api.dataplatform.knmi.nl", "--dir", dir},
		{"refresh", "--cache", cache.address(), "--key-file", filepath.Join(t.TempDir(), "key"), "--dir", dir},
		{"refresh", "--cache", "https://api.dataplatform.knmi.nl", "--dir", dir},
		{"refresh", "--cache", "https://API.dataplatform.knmi.nl:443/knmi", "--dir", dir},
	} {
		var stdout bytes.Buffer
		if err := run(args, &stdout); err == nil {
			t.Errorf("%v was accepted:\n%s", args, stdout.String())
			continue
		} else if strings.Contains(err.Error(), "KNMI Open Data API key") {
			t.Errorf("%v fell through to asking for a key: %v", args, err)
		}
	}
	if asked := cache.requests.all(); len(asked) != 0 {
		for _, line := range asked {
			t.Errorf("a command that was refused still asked the cache: %s %s", line.method, line.path)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, cacheclient.StateName)); !os.IsNotExist(err) {
		t.Errorf("a refused refresh installed something anyway: %v", err)
	}
}
