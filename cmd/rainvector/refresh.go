// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"fmt"
	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
	"github.com/Jasper-Ben/RainVector/internal/protocol"

	"os"
	"path/filepath"
)

// refreshCmd asks one RainVector cache for a newer forecast and installs what
// it proves. It is the one command that reaches the network, and it reaches one
// endpoint: the cache named by --cache, or the cache this directory was last
// refreshed from. No route, GPS position or travel schedule leaves this machine
// here, and no weather provider credential is read, sent or needed (DESIGN.md
// 4.3; issue #52): credentials belong to the cache that runs ingestion, not to
// the machines that read its weather.
//
// What it leaves behind are ordinary files that trip and compare evaluate fully
// offline, one immutable payload and the record that names it (ADR 0005).
type refreshCmd struct {
	Dir      string `help:"Directory the refreshed forecast is installed into. Defaults to rainvector/knmi inside the OS cache directory." type:"path"`
	Cache    string `help:"Cache to refresh from: HTTPS, with an optional port and the path prefix it is mounted under, and a credential in --auth-file if its front door asks for one. Either RainVector's hosted cache or a RainVector-compatible cache you or someone else runs. Omit it to refresh from the cache whose snapshot this directory last installed; a machine that has never named a cache is asked to name one."`
	AuthFile string `name:"auth-file" type:"path" help:"File holding user:password for a cache whose reverse proxy asks for Basic Auth, readable by nobody but its owner. A cache credential belongs to the cache named by --cache and is never offered to another cache."`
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
	// The cache comes first, and from one of exactly two places: named now, or
	// named by the last refresh that installed something here. Neither of them
	// is a guess, and neither of them is a default — a machine that has never
	// been pointed at a cache is told so rather than quietly sent to whoever
	// runs the hosted service (issue #52; issue #28 keeps the hosted default to
	// an explicit confirmation of its own).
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
	result, err := cacheclient.Refresh(context.Background(), client, dir)
	if result.Verb != "" {
		printCacheAnswer(result.Verb, host.stdout, dir, result.State)
	}
	printNotes(host.stdout, result.Notes)
	return err
}

// cacheToRefresh is the address a refresh asks, and whether it was remembered
// rather than named.
func (cmd *refreshCmd) cacheToRefresh(dir string) (address string, remembered bool, err error) {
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
	return errors.New("no cache is selected, so nothing is contacted: refresh does not ask KNMI with a key of yours, and it will not pick a cache for you. Name one with --cache — either RainVector's hosted cache or a self-hosted RainVector-compatible cache — and `rainvector cache test --cache <https-address>` asks that endpoint whether it can serve a forecast before you rely on it. Offline evaluation is unaffected: `--snapshot <file>` reads a payload already on this machine.")
}
