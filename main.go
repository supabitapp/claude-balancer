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
	title string
	run   func([]string) error
	serve func([]string, front.Server) error
}

var providers = []provider{
	{name: "claude", title: "Claude", run: claude.Run, serve: claude.Serve},
	{name: "codex", title: "Codex", run: codex.Run, serve: codex.Serve},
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
	type side struct {
		provider
		hosts *string
		args  []string
		mount front.Server
	}
	sides := make([]side, len(providers))
	for i, p := range providers {
		sides[i] = side{provider: p, hosts: fs.String(p.name+"-host", "", "comma-separated hostnames the "+p.name+" side answers")}
		fs.String(p.name+"-state", "", p.name+" state database")
		fs.String(p.name+"-log-file", "", p.name+" log file; empty disables file logging")
		fs.String(p.name+"-upstream", "", p.name+" upstream base URL")
	}
	if err := fs.Parse(args); err != nil {
		return err
	}

	fs.Visit(func(f *flag.Flag) {
		if f.Name == "addr" {
			return
		}
		for i := range sides {
			if own, scoped := strings.CutPrefix(f.Name, sides[i].name+"-"); scoped {
				if own != "host" {
					sides[i].args = append(sides[i].args, "-"+own+"="+f.Value.String())
				}
				return
			}
		}
		for i := range sides {
			sides[i].args = append(sides[i].args, "-"+f.Name+"="+f.Value.String())
		}
	})

	shared, err := front.ListenShared(*addr)
	if err != nil {
		return err
	}
	defer shared.Close()
	for i := range sides {
		mount, err := shared.Mount(sides[i].title, strings.Split(*sides[i].hosts, ",")...)
		if err != nil {
			return fmt.Errorf("%s: %w", sides[i].name, err)
		}
		sides[i].mount = mount
	}

	results := make(chan error, len(sides))
	for _, s := range sides {
		go func() {
			err := s.serve(s.args, s.mount)
			if err != nil {
				err = fmt.Errorf("%s: %w", s.name, err)
			}
			results <- err
		}()
	}
	failure := <-results
	shared.Close()
	for range sides[1:] {
		failure = errors.Join(failure, <-results)
	}
	return failure
}
