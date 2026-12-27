// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
	"github.com/Jasper-Ben/RainVector/internal/direct"
	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi/opendata"
)

// refreshCmd asks KNMI directly for a newer forecast with the user's own
// Open Data key. It is the one command that reaches the network, and it
// reaches exactly one endpoint: no route, GPS position or travel schedule
// leaves this machine here, and no RainVector service is contacted or
// required (DESIGN.md 4.3, GLOSSARY "Direct access"). What it leaves behind
// are ordinary files that trip and compare evaluate fully offline. The
// rules of what a direct refresh does — the candidate loop, the pairing
// evidence, the normalization and the install record — are the shared
// internal/direct module's, because the Android binding refreshes the same
// weather by the same rules (DESIGN.md 9, issue #18).
type refreshCmd struct {
	Dir      string `help:"Directory the refreshed forecast is installed into. Defaults to rainvector/knmi inside the OS cache directory." type:"path"`
	APIURL   string `name:"api-url" default:"https://api.dataplatform.knmi.nl" help:"KNMI Open Data API endpoint. Reachable over HTTPS only, except a loopback URL for tests."`
	KeyFile  string `help:"File holding the personal KNMI Open Data API key, readable by nobody but its owner. Defaults to rainvector/knmi-open-data-api-key inside the OS configuration directory; KNMI_OPEN_DATA_API_KEY is honoured when no file is configured." type:"path"`
	Cache    string `help:"Refresh from a RainVector cache at this HTTPS address instead of from KNMI directly: one anonymous fetch of a forecast somebody else already verified and published (ADR 0003). Takes the place of the endpoint and the key, never in addition to them."`
	AuthFile string `name:"auth-file" type:"path" help:"File holding user:password for a cache whose reverse proxy asks for Basic Auth, readable by nobody but its owner. A cache credential belongs to the cache named by --cache and is never offered to KNMI or to another cache."`
}

// directAPIURL is the endpoint above spelled as a value, so the two ways of
// running this command can tell whether an endpoint was merely defaulted or
// actually named alongside --cache.
const directAPIURL = "https://api.dataplatform.knmi.nl"

const (
	// directStateFileName names the record the shared direct module keeps
	// of what a direct refresh installed; the answers above print it.
	directStateFileName = direct.RecordName

	maxSecretFileBytes = 4096
	defaultKeyFileName = "knmi-open-data-api-key"
)

func (cmd *refreshCmd) Run(host runContext) error {
	dir := cmd.Dir
	if dir == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return fmt.Errorf("no default directory for refreshed weather: pass --dir (%w)", err)
		}
		dir = filepath.Join(cache, "rainvector", "knmi")
	}
	ctx := context.Background()
	if cmd.Cache != "" {
		// A cache needs no provider key, so asking for one here would be a
		// needless secret in a path that does not need it — and naming a KNMI
		// endpoint beside --cache is a contradiction rather than a preference.
		if cmd.APIURL != directAPIURL || cmd.KeyFile != "" {
			return errors.New("--cache replaces direct access: name either a cache or a KNMI endpoint and key, not both")
		}
		credential, err := cacheCredential(cmd.AuthFile)
		if err != nil {
			return err
		}
		client, err := protocol.NewClient(cmd.Cache, credential)
		if err != nil {
			return err
		}
		// The phone and the CLI keep direct records, and a cache refresh
		// must not prune payload bytes one of them still names. Check it
		// while cacheclient holds the lock.
		result, err := cacheclient.Refresh(ctx, client, dir, direct.ProtectPayloads(dir))
		if result.Verb != "" {
			printCacheAnswer(result.Verb, host.stdout, dir, result.State)
		}
		if result.Reported {
			printNotes(host.stdout, result.Notes)
		}
		return err
	}
	// A personal key is only ever offered to KNMI itself (or to a loopback
	// fake in the tests); an override that names any other endpoint is a
	// misconfiguration, not a feature (DESIGN.md 4.3).
	if err := opendata.EndpointAllowed(cmd.APIURL); err != nil {
		return err
	}
	key, err := providerKey(cmd.KeyFile)
	if err != nil {
		return err
	}
	client := &opendata.Client{BaseURL: cmd.APIURL, APIKey: key}
	result, err := direct.Refresh(ctx, client, dir)
	if err != nil {
		return err
	}
	printAnswer(result.Verb, host.stdout, dir, result.Snapshot, result.Forecast, result.Accumulation)
	printNotes(host.stdout, result.Notes)
	return nil
}

func printAnswer(verb string, out io.Writer, dir string, payload direct.Snapshot, forecast, mask string) {
	fmt.Fprintf(out, "%s snapshot reference=%s age=%s\n", verb, formatTime(payload.Reference), wallClock().Sub(payload.Reference).Truncate(time.Second))
	fmt.Fprintf(out, "snapshot=%s\n", filepath.Join(dir, payload.File))
	fmt.Fprintf(out, "sources=%s %s\n", forecast, mask)
	fmt.Fprintf(out, "record=%s\n", filepath.Join(dir, directStateFileName))
}

func printNotes(out io.Writer, notes []string) {
	for _, note := range notes {
		fmt.Fprintf(out, "note: %s\n", note)
	}
}

// providerKey resolves the personal key from protected local configuration:
// an explicit file, the conventional file in the user configuration
// directory, or the environment (DESIGN.md 4.3: CLI users may use an
// environment variable or a protected credential file — never an embedded
// or shared credential).
func providerKey(keyFile string) (string, error) {
	if keyFile == "" {
		if config, err := os.UserConfigDir(); err == nil {
			candidate := filepath.Join(config, "rainvector", defaultKeyFileName)
			if _, err := os.Stat(candidate); err == nil {
				keyFile = candidate
			}
		}
	}
	if keyFile != "" {
		// A key is one token, so the whitespace a hand-edited file tends to carry at
		// its ends is stripped here rather than in the reader, which also serves
		// credentials whose spaces are part of the secret.
		key, err := readSecretFile(keyFile)
		if err != nil {
			return "", err
		}
		if key = strings.TrimSpace(key); key == "" {
			return "", fmt.Errorf("%s holds no key", keyFile)
		}
		return key, nil
	}
	if key := strings.TrimSpace(os.Getenv("KNMI_OPEN_DATA_API_KEY")); key != "" {
		return key, nil
	}
	return "", fmt.Errorf("no KNMI Open Data API key: set KNMI_OPEN_DATA_API_KEY, write the key to $XDG_CONFIG_HOME/rainvector/%s readable only by you, or pass --key-file", defaultKeyFileName)
}
