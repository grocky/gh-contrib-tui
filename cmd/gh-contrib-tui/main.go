// Command gh-contrib-tui is a terminal browser for a GitHub user's
// contribution activity: summary totals, a contribution heatmap, and the pull
// requests they authored or reviewed. With --web it serves the same views to
// the browser instead.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/grocky/gh-contrib-tui/internal/directorycache"
	"github.com/grocky/gh-contrib-tui/internal/ghapi"
	"github.com/grocky/gh-contrib-tui/internal/logging"
	"github.com/grocky/gh-contrib-tui/internal/platform"
	"github.com/grocky/gh-contrib-tui/internal/reportcache"
	"github.com/grocky/gh-contrib-tui/internal/teamconfig"
	"github.com/grocky/gh-contrib-tui/internal/ui"
	"github.com/grocky/gh-contrib-tui/internal/version"
	"github.com/grocky/gh-contrib-tui/internal/web"
)

// webAddr is where --web listens: loopback only, on whatever port is free.
const webAddr = "127.0.0.1:0"

// buildVersion is stamped in by release builds:
// -ldflags "-X main.buildVersion=v0.1.0".
var buildVersion string

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	if err != nil {
		fmt.Fprintf(os.Stderr, "gh-contrib-tui: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("gh-contrib-tui", flag.ContinueOnError)
	flags.SetOutput(stderr)
	showVersion := flags.Bool("version", false, "print the version and exit")
	serveWeb := flags.Bool("web", false, "serve the dashboard to your browser instead of the terminal")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *showVersion {
		info, _ := debug.ReadBuildInfo()
		fmt.Fprintln(stdout, "gh-contrib-tui", version.String(buildVersion, info))
		return nil
	}

	if *serveWeb {
		return runWeb(ctx, os.Getenv("GH_USER"), stdout, stderr)
	}

	app := ui.New(ui.WithDefaultUser(os.Getenv("GH_USER")))
	client := ghapi.New(ghapi.WithLogger(app.Logf))
	host := client.Config().Host

	app.SetService(client)
	app.SetHost(host)

	// Each store is scoped to the host: a login on github.com and the same
	// login on an Enterprise deployment are different accounts, and their teams
	// and reports must not be shared.
	app.SetDirectoryCache(directorycache.Open(host))
	app.SetTeamStore(teamconfig.Open(host))
	app.SetReportCache(reportcache.Open(host))
	return app.Run()
}

// runWeb serves the browser front end until interrupted, and opens it in the
// default browser once the server is accepting connections. Naming a user
// opens on their details, as it does in the terminal.
func runWeb(ctx context.Context, user string, stdout, stderr io.Writer) error {
	logf := logging.Notable(stderr)
	client := ghapi.New(ghapi.WithLogger(logf))
	host := client.Config().Host

	server := web.NewServer(client, teamconfig.Open(host), reportcache.Open(host), directorycache.Open(host), host, logf)
	defer server.Close()
	return web.ListenAndServe(ctx, webAddr, server.Handler(), func(base string) {
		page := base
		if user = strings.TrimSpace(user); user != "" {
			page += "people/" + url.PathEscape(user)
		}
		fmt.Fprintf(stdout, "Serving %s on %s (ctrl+c to stop)\n", host, page)
		if err := platform.OpenURL(page); err != nil {
			fmt.Fprintf(stderr, "could not open a browser (%v); open the address above yourself\n", err)
		}
	})
}
