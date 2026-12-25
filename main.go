package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	claude "github.com/supabitapp/claude-balancer/internal/claude/app"
	codex "github.com/supabitapp/claude-balancer/internal/codex/app"
	"github.com/supabitapp/claude-balancer/internal/front"
)

const usage = `balancer spreads Claude and Codex traffic across several accounts of each.

Usage:
  balancer server [flags]      Serve both providers on one address
  balancer claude <command>    Run a Claude command: server, accounts, keys, settings, admin
  balancer codex <command>     Run a Codex command: server, accounts, keys, settings, admin
  balancer version             Print the version

Run "balancer server -h" or "balancer <provider> <command> -h" for flags.
`

const serverHelp = `Serve the Claude and Codex balancers on one address.

Usage:
  balancer server [flags]

Each request goes to the provider that owns its Host header. Name hosts with
-claude-host and -codex-host. The provider left without hosts answers every
other request. Each provider keeps its own state database, API keys, admin
password and dashboard.

Flags:
`

type provider struct {
	name  string
	run   func([]string) error
	serve func([]string, front.Server) error
}

var providers = []provider{
	{name: "claude", run: claude.Run, serve: claude.Serve},
	{name: "codex", run: codex.Run, serve: codex.Serve},
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintf(os.Stderr, "balancer: %v\n", err)
		}
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return errors.New("no command given")
	}
	switch args[0] {
	case "server":
		return serverCmd(args[1:])
	case "version":
		return claude.Run(args)
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	}
	for _, p := range providers {
		if args[0] == p.name {
			return p.run(args[1:])
		}
	}
	fmt.Fprint(os.Stderr, usage)
	return fmt.Errorf("unknown command %q", args[0])
}

func serverCmd(args []string) error {
	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, serverHelp)
		fs.PrintDefaults()
	}
	addr := fs.String("addr", "127.0.0.1:8317", "address to listen on")
	fs.Bool("json", false, "format logs as JSON")
	fs.Bool("otel", false, "export OpenTelemetry traces using OTLP HTTP environment settings")
	fs.Bool("no-auth", false, "serve without a bearer key; any local process can spend your quota")
	fs.Duration("poll", 10*time.Minute, "how often to refresh account limits; 0 turns it off")
	hosts := map[string]*string{}
	for _, p := range providers {
		hosts[p.name] = fs.String(p.name+"-host", "", "comma-separated hostnames the "+p.name+" side answers")
		fs.String(p.name+"-state", "", p.name+" state database")
		fs.String(p.name+"-log-file", "", p.name+" log file; empty disables file logging")
		fs.String(p.name+"-upstream", "", p.name+" upstream base URL")
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}

	serverArgs := map[string][]string{}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "addr" || strings.HasSuffix(f.Name, "-host") {
			return
		}
		for _, p := range providers {
			if own, ok := strings.CutPrefix(f.Name, p.name+"-"); ok {
				serverArgs[p.name] = append(serverArgs[p.name], "-"+own+"="+f.Value.String())
				return
			}
		}
		for _, p := range providers {
			serverArgs[p.name] = append(serverArgs[p.name], "-"+f.Name+"="+f.Value.String())
		}
	})

	shared, err := front.ListenShared(*addr)
	if err != nil {
		return err
	}
	defer shared.Close()
	mounts := map[string]front.Server{}
	for _, p := range providers {
		mount, err := shared.Mount(strings.Split(*hosts[p.name], ",")...)
		if err != nil {
			return fmt.Errorf("%s: %w", p.name, err)
		}
		mounts[p.name] = mount
	}

	results := make(chan error, len(providers))
	for _, p := range providers {
		go func() {
			err := p.serve(append([]string{"-no-tui"}, serverArgs[p.name]...), mounts[p.name])
			if err != nil {
				err = fmt.Errorf("%s: %w", p.name, err)
			}
			results <- err
		}()
	}
	var failures []error
	for range providers {
		failures = append(failures, <-results)
		shared.Close()
	}
	return errors.Join(failures...)
}
