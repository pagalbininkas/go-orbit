// Command orbit runs the Orbit personal life-capture server and its
// administrative commands.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/aurimasniekis/go-x/cli"

	"github.com/aurimasniekis/go-orbit/internal/app"
	"github.com/aurimasniekis/go-orbit/internal/config"
	"github.com/aurimasniekis/go-orbit/internal/obs"
	"github.com/aurimasniekis/go-orbit/internal/ops"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

var version = "dev"

const usage = `Usage: orbit <command> [flags]

Commands:
  serve                    Run the server (API, web UI, background jobs).
  config check             Validate configuration and exit.
  config env               List every environment variable with its default and description.
  config example [--env]   Print the example YAML (or .env) file.
  migrate                  Apply pending database migrations and exit.
  backup <file>            Write a consistent online snapshot of the database to <file>, the generated
                           secret key to <file>.secret-key and the attachment files to <file>.blobs/.
  restore <file>           Replace the database, secret key and attachment files with a backup
                           (server must be stopped; the replaced files are moved aside, not deleted).
  healthcheck [--url URL]  Probe /readyz (for container health checks).
  admin <command>          Create the first administrator, reset a password, create an API token
                           ("orbit admin --help").
  mcp stdio | tools        Serve MCP over standard input/output, or print the tool reference
                           ("orbit mcp --help").
  demo                     Run an offline instance with a demo user and sample data ("orbit demo --help").
  openapi                  Print the OpenAPI document.
  version                  Print the version.

Common flags (serve, config check, migrate, backup, restore):
  --config FILE            YAML configuration file (or ORBIT_CONFIG; default orbit.yaml if present).
  --set key=value          Override one configuration key (repeatable; highest precedence).
  --listen ADDR            Shortcut for --set http.listen=ADDR.
  --log-level LEVEL        Shortcut for --set log.level=LEVEL.
  --log-format FORMAT      Shortcut for --set log.format=FORMAT.
`

func main() {
	// cli installs no signal handling: serve and "mcp stdio" have their own,
	// and the other commands keep the default, so Ctrl-C ends a password prompt.
	cli.Main(orbit, cli.WithName("orbit"), cli.WithSignals())
}

// run is main without the process exit, for tests.
func run(args []string, stdout, stderr io.Writer) int {
	return cli.Execute(context.Background(), orbit, args, stdout, stderr, cli.WithName("orbit"))
}

// exitConfig is the exit status for an invalid configuration (EX_CONFIG).
const exitConfig = 78

func orbit(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return &cli.ExitError{Code: cli.ExitUsage}
	}
	var err error
	switch args[0] {
	case "serve":
		err = cmdServe(args[1:], stderr)
	case "config":
		err = cmdConfig(args[1:], stdout, stderr)
	case "migrate":
		err = cmdMigrate(args[1:], stdout, stderr)
	case "backup":
		err = cmdBackup(args[1:], stdout, stderr)
	case "restore":
		err = cmdRestore(args[1:], stdout, stderr)
	case "healthcheck":
		return cli.HealthcheckCommand("http://127.0.0.1:9090/readyz").Run(ctx, args[1:], stdout, stderr)
	case "version", "--version", "-v":
		fmt.Fprintln(stdout, version)
	case "help", "--help", "-h":
		fmt.Fprint(stdout, usage)
	default:
		return runExtra(args, stdout, stderr)
	}
	var ce *config.Error
	if errors.As(err, &ce) {
		// A configuration error is printed as it is, without the program name.
		fmt.Fprintln(stderr, err)
		return &cli.ExitError{Code: exitConfig}
	}
	return err
}

// extraCommands lets feature files register more top-level commands.
var extraCommands = map[string]func(args []string, stdout, stderr io.Writer) error{}

func runExtra(args []string, stdout, stderr io.Writer) error {
	f, ok := extraCommands[args[0]]
	if !ok {
		fmt.Fprintf(stderr, "orbit: unknown command %q\n\n%s", args[0], usage)
		return &cli.ExitError{Code: cli.ExitUsage}
	}
	err := f(args[1:], stdout, stderr)
	var ce *config.Error
	if errors.As(err, &ce) {
		return &cli.ExitError{Code: exitConfig, Err: err}
	}
	return err
}

// isHelp reports whether arg asks for a command's usage text.
func isHelp(arg string) bool { return arg == "help" || arg == "--help" || arg == "-h" }

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// common holds the flags shared by commands that load configuration.
type common struct {
	fs        *flag.FlagSet
	path      string
	sets      multiFlag
	listen    string
	logLevel  string
	logFormat string
}

func newCommon(name string, stderr io.Writer) *common {
	c := &common{fs: flag.NewFlagSet(name, flag.ContinueOnError)}
	c.fs.SetOutput(stderr)
	c.fs.StringVar(&c.path, "config", "", "YAML configuration file")
	c.fs.Var(&c.sets, "set", "override a configuration key (key=value, repeatable)")
	c.fs.StringVar(&c.listen, "listen", "", "main listener address")
	c.fs.StringVar(&c.logLevel, "log-level", "", "log level")
	c.fs.StringVar(&c.logFormat, "log-format", "", "log format (json or text)")
	return c
}

// loaded is configuration plus the logger built from it.
type loaded struct {
	cfg    config.Config
	log    *slog.Logger
	envSet []string
	envSrc string
	file   string
}

// load reads .env (before anything else), then the configuration.
func (c *common) load(stderr io.Writer) (*loaded, error) {
	envFile, envSet, err := config.LoadDotenv(os.LookupEnv, os.Setenv)
	if err != nil {
		return nil, err
	}
	overrides := map[string]string{}
	for _, s := range c.sets {
		k, v, ok := strings.Cut(s, "=")
		if !ok {
			return nil, &config.Error{Problems: []string{fmt.Sprintf("--set %q: expected key=value", s)}}
		}
		overrides[strings.TrimSpace(k)] = v
	}
	for k, v := range map[string]string{"http.listen": c.listen, "log.level": c.logLevel, "log.format": c.logFormat} {
		if v != "" {
			overrides[k] = v
		}
	}
	path, optional := c.path, false
	if path == "" {
		if v, ok := os.LookupEnv(config.EnvPrefix + "CONFIG"); ok && v != "" {
			path = v
		} else {
			path, optional = "orbit.yaml", true
		}
	}
	l, err := config.Load(config.Options{Path: path, PathOptional: optional, Overrides: overrides})
	if err != nil {
		return nil, err
	}
	log := obs.NewLogger(stderr, obs.ParseLevel(l.Config.Log.Level), l.Config.Log.Format)
	if envFile != "" {
		// Names only, never values.
		log.Info("config.dotenv", "file", envFile, "variables", envSet)
	}
	if l.File != "" {
		log.Debug("config.file", "file", l.File)
	}
	return &loaded{cfg: l.Config, log: log, envSet: envSet, envSrc: envFile, file: l.File}, nil
}

func cmdServe(args []string, stderr io.Writer) error {
	c := newCommon("serve", stderr)
	serveFlags(c.fs)
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	l, err := c.load(stderr)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	release, err := store.Lock(l.cfg.Database.Path)
	if err != nil {
		return err
	}
	defer func() { _ = release() }() // after a.Close: deferred calls run last in, first out
	if err := waitUnused(ctx, l.cfg.Database.Path, serveUpgradeWait, l.log); err != nil {
		return err
	}
	a, err := app.New(ctx, l.cfg, appOptions(l))
	if err != nil {
		return err
	}
	defer a.Close()
	l.log.Info("orbit.start", "version", version, "db", l.cfg.Database.Path)
	return a.Run(ctx)
}

func cmdConfig(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("config: expected check, env or example")
	}
	switch args[0] {
	case "check":
		c := newCommon("config check", stderr)
		if err := c.fs.Parse(args[1:]); err != nil {
			return err
		}
		l, err := c.load(io.Discard)
		if err != nil {
			return err
		}
		src := "defaults and environment"
		if l.file != "" {
			src = l.file + ", environment and defaults"
		}
		fmt.Fprintf(stdout, "configuration is valid (%s)\n", src)
		if l.envSrc != "" {
			fmt.Fprintf(stdout, "loaded %d variable(s) from %s: %s\n", len(l.envSet), l.envSrc, strings.Join(l.envSet, ", "))
		}
		return nil
	case "env":
		return config.WriteEnvTable(stdout)
	case "example":
		if len(args) > 1 && args[1] == "--env" {
			return config.WriteDotenvExample(stdout)
		}
		return config.WriteExampleYAML(stdout)
	}
	return fmt.Errorf("config: unknown subcommand %q", args[0])
}

func cmdMigrate(args []string, stdout, stderr io.Writer) error {
	c := newCommon("migrate", stderr)
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	l, err := c.load(stderr)
	if err != nil {
		return err
	}
	release, err := store.Lock(l.cfg.Database.Path)
	if err != nil {
		return err
	}
	defer func() { _ = release() }()
	if err := waitUnused(context.Background(), l.cfg.Database.Path, 0, l.log); err != nil {
		return err
	}
	a, err := app.New(context.Background(), l.cfg, appOptions(l))
	if err != nil {
		return err
	}
	defer a.Close()
	v, err := a.DB.SchemaVersion(context.Background())
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "database %s is at schema version %d\n", l.cfg.Database.Path, v)
	return nil
}

func cmdBackup(args []string, stdout, stderr io.Writer) error {
	c := newCommon("backup", stderr)
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	if c.fs.NArg() != 1 {
		return errors.New("backup: expected exactly one destination file")
	}
	l, err := c.load(stderr)
	if err != nil {
		return err
	}
	dst := c.fs.Arg(0)
	m, err := ops.BackupAll(context.Background(), l.cfg.Database.Path, dst, ops.BackupOptions{ServerVersion: version,
		BlobDir: l.cfg.Storage.Path, SecretKeyFile: secretKeyFile(l.cfg), ExternalKey: l.cfg.Secrets.Key != ""})
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "backup written to %s (schema %d, %d bytes, sha256 %s)\n", dst, m.SchemaVersion, m.Bytes, m.SHA256)
	switch m.SecretKey {
	case ops.KeyIncluded:
		fmt.Fprintf(stdout, "secret key copied to %s (keep it as private as the database)\n", ops.SecretKeyPath(dst))
	case ops.KeyExternal:
		fmt.Fprintln(stdout, "NOTE: the secret key comes from secrets.key or secrets.key_file and is NOT in this backup; back it up "+
			"separately, or webhook secrets, calendar credentials and the web push key cannot be read after a restore")
	}
	if m.Blobs != nil {
		fmt.Fprintf(stdout, "attachments: %d files (%d bytes) copied to %s\n", m.Blobs.Count, m.Blobs.Bytes, ops.BlobsPath(dst))
		if len(m.Blobs.Missing) > 0 {
			fmt.Fprintf(stdout, "warning: %d referenced attachment files were missing\n", len(m.Blobs.Missing))
		}
	}
	return nil
}

// secretKeyFile is the generated key's path beside the database.
func secretKeyFile(cfg config.Config) string {
	return filepath.Join(filepath.Dir(cfg.Database.Path), app.SecretKeyFile)
}

func cmdRestore(args []string, stdout, stderr io.Writer) error {
	c := newCommon("restore", stderr)
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	if c.fs.NArg() != 1 {
		return errors.New("restore: expected exactly one backup file")
	}
	l, err := c.load(stderr)
	if err != nil {
		return err
	}
	res, err := ops.RestoreAll(context.Background(), c.fs.Arg(0), l.cfg.Database.Path, ops.RestoreOptions{BlobDir: l.cfg.Storage.Path,
		SecretKeyFile: secretKeyFile(l.cfg), ExternalKey: l.cfg.Secrets.Key != ""})
	if res != nil {
		for _, m := range []struct{ what, path string }{{"database", res.MovedDatabase}, {"attachment files", res.MovedBlobs},
			{"secret key", res.MovedKey}} {
			if m.path != "" {
				fmt.Fprintf(stdout, "previous %s moved to %s\n", m.what, m.path)
			}
		}
	}
	if err != nil {
		return err
	}
	if res.KeyRestored {
		fmt.Fprintf(stdout, "secret key restored to %s\n", secretKeyFile(l.cfg))
	}
	if res.BlobsRestored {
		fmt.Fprintf(stdout, "attachment files restored to %s\n", l.cfg.Storage.Path)
	}
	for _, n := range res.Notes {
		fmt.Fprintln(stdout, "NOTE: "+n)
	}
	fmt.Fprintf(stdout, "restored %s from %s; start the server to apply any newer migrations\n", l.cfg.Database.Path, c.fs.Arg(0))
	return nil
}
