// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// refreshCmd asks one RainVector cache for a newer forecast and installs what
// it proves. It is the one command that reaches the network, and it reaches one
// endpoint: the explicitly selected hosted cache, the cache named by --cache,
// or the cache this directory was last refreshed from. No route, GPS position
// or travel schedule leaves this machine
// here, and no weather provider credential is read, sent or needed (DESIGN.md
// 4.3; issue #52): credentials belong to the cache that runs ingestion, not to
// the machines that read its weather.
//
// What it leaves behind are ordinary files that trip and compare evaluate fully
// offline, one immutable payload and the record that names it (ADR 0005).
type refreshCmd struct {
	Dir      string `help:"Directory the refreshed forecast is installed into. Defaults to rainvector/knmi inside the OS cache directory." type:"path"`
	Cache    string `xor:"source" help:"HTTPS address of a cache to refresh from. Omit it to use the last cache whose forecast this directory accepted; keeping an older or failed response does not switch sources."`
	Hosted   bool   `xor:"source" help:"Explicitly select RainVector's hosted cache."`
	AuthFile string `name:"auth-file" type:"path" help:"File holding user:password for the private cache named by --cache, readable by nobody but its owner."`
}

func (cmd *refreshCmd) Run(host runContext) error {
	dir := cmd.Dir
	if dir == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return fmt.Errorf("no default directory for refreshed weather: pass --dir (%w)", err)
		}
		dir = filepath.Join(cache, "rainvector", "knmi")
	}
	// A cache is selected now, or remembered from an earlier refresh. A machine
	// that has never been pointed at one is not sent to the hosted service
	// without an explicit --hosted choice.
	address, remembered, err := cmd.cacheToRefresh(dir)
	if err != nil {
		return err
	}
	// A credential belongs to the address it was given beside, so a file of one
	// may not ride along to whichever cache this directory happens to remember:
	// the two have to be named in the same breath or not at all, which is the
	// CLI form of the rule the app enforces by storing a credential under the
	// address it was typed for (DESIGN.md 4.3; issue #52 criterion 2).
	if cmd.AuthFile != "" && cmd.Cache == "" {
		return fmt.Errorf("--auth-file holds the credential of one cache, so name that cache too: pass --cache beside it, rather than letting a password go to whichever address this directory last remembered")
	}
	credential, err := cacheCredential(cmd.AuthFile)
	if err != nil {
		return err
	}
	client, err := protocol.NewClient(address, credential)
	if err != nil {
		return err
	}
	if cacheclient.NamesProviderAPI(client.Base) {
		// The provider's API does not speak the cache protocol, and the address
		// a machine names for weather is not somewhere a cache password may be
		// carried (DESIGN.md 4.3; issue #52).
		return fmt.Errorf("%s is the KNMI Open Data API, not a RainVector cache: refresh asks a cache, and needs no key of yours to do it", client.Base)
	}
	if remembered {
		// The address a refresh dials without being told is the one fact a
		// traveler cannot see in the weather it answers with, and saying it
		// after the request would be reporting a destination rather than naming
		// one: this line comes first so that who is asked is known before
		// anything is asked of them (issue #52).
		printNotes(host.stdout, []string{
			fmt.Sprintf("refreshing from the cache this directory remembers: %s", client.Base),
		})
	}
	// One attempt per product, from the one cache this machine named: both
	// products live behind the same address, and a refresh that fetched only the
	// first would leave the combined answer with nothing to say past two hours —
	// while a refresh that let one broken product stop the other would make a
	// provider's bad hour into no weather at all (issue #49 criteria 3 and 4).
	attempts := make([]cacheclient.Attempt, 0, len(snapshot.Products))
	for _, product := range snapshot.Products {
		attempts = append(attempts, cacheclient.Attempt{Product: product, Client: client})
	}
	outcomes := cacheclient.RefreshAll(context.Background(), dir, attempts)
	var failed []error
	for _, outcome := range outcomes {
		if outcome.Result.Verb != "" {
			printCacheAnswer(outcome.Result.Verb, outcome.Product.Name, host.stdout, dir, outcome.Result.State)
			if outcome.Result.State.Base != "" {
				fmt.Fprintf(host.stdout, "snapshot-record-cache=%s\n", outcome.Result.State.Base)
			}
		}
		printNotes(host.stdout, outcome.Result.Notes)
		if outcome.Err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", outcome.Product.Name, outcome.Err))
		}
	}
	fmt.Fprintf(host.stdout, "cache-selected=%s\n", client.Base)
	fmt.Fprintf(host.stdout, "cache=%s\n", filepath.Join(dir, cacheclient.StateName))
	return errors.Join(failed...)
}

// cacheToRefresh is the address a refresh asks, and whether it was remembered
// rather than named.
func (cmd *refreshCmd) cacheToRefresh(dir string) (address string, remembered bool, err error) {
	if cmd.Hosted && cmd.Cache != "" {
		return "", false, errors.New("choose either --hosted or --cache, not both")
	}
	if cmd.Hosted {
		return cacheclient.HostedBase(), false, nil
	}
	if cmd.Cache != "" {
		return cmd.Cache, false, nil
	}
	// The book's active address names a cache this machine was pointed at by
	// hand and successfully refreshed from; it is never a provider endpoint,
	// because only a cache refresh ever wrote it.
	book, _ := cacheclient.ReadBook(dir)
	if book.Active != "" {
		return book.Active, true, nil
	}
	return "", false, noCacheSelected()
}

// noCacheSelected is the refusal, with the two ways out of it spelled out.
func noCacheSelected() error {
	return errors.New("no cache is selected, so nothing is contacted: choose RainVector's hosted cache with --hosted, or a self-hosted RainVector-compatible cache with --cache <https-address>. `rainvector cache test --hosted` or `rainvector cache test --cache <https-address>` asks whether it can serve a forecast. Offline evaluation is unaffected: `--snapshot <file>` reads a payload already on this machine.")
}
