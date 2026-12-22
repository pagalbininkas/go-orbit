package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/aurimasniekis/go-orbit/internal/app"
	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/auth"
)

func init() {
	extraCommands["admin"] = cmdAdmin
	extraCommands["openapi"] = func(_ []string, stdout, _ io.Writer) error {
		b, err := app.OpenAPI("v1")
		if err != nil {
			return err
		}
		_, err = stdout.Write(b)
		return err
	}
}

const adminUsage = `Usage: orbit admin <command> [flags]

  bootstrap --username NAME [--display-name TEXT]
      Create the first administrator. The password is read from
      ORBIT_ADMIN_PASSWORD, from standard input, or prompted on a terminal.
      Refuses if any user exists.

  token create --username NAME --name LABEL (--root | --grants a,b) [--expires 90d]
      Create an API token without the web UI and print it once.
      A root token holds every administrative permission.

  set-password --username NAME
      Reset a user's password (ends their sessions). Password input as above.

  oauth-client list|create|update|rotate-secret|delete [flags]
      Manage OAuth clients for MCP apps; see orbit admin oauth-client --help.

Admin commands create a new database but never upgrade an existing one: after
moving to a new version, start the server or run orbit migrate first.

Common flags (--config, --set, …) are accepted by every admin command.
`

func cmdAdmin(args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 && isHelp(args[0]) {
		fmt.Fprint(stdout, adminUsage)
		return nil
	}
	if len(args) == 0 {
		fmt.Fprint(stderr, adminUsage)
		return errors.New("admin: expected a subcommand")
	}
	sub, rest := args[0], args[1:]
	if sub == "oauth-client" {
		return cmdAdminOAuthClient(rest, stdout, stderr)
	}
	if sub == "token" {
		if len(rest) == 0 || rest[0] != "create" {
			return errors.New("admin token: expected create")
		}
		sub, rest = "token-create", rest[1:]
	}
	c := newCommon("admin "+sub, stderr)
	username := c.fs.String("username", "", "username")
	display := c.fs.String("display-name", "", "display name (bootstrap)")
	name := c.fs.String("name", "", "token name (token create)")
	root := c.fs.Bool("root", false, "create a root token with every permission (token create)")
	grants := c.fs.String("grants", "", "comma-separated permissions (token create)")
	expires := c.fs.String("expires", "", "token lifetime such as 90d or 720h (token create; default: never)")
	if err := c.fs.Parse(rest); err != nil {
		return err
	}
	if *username == "" {
		return errors.New("--username is required")
	}
	l, err := c.load(io.Discard)
	if err != nil {
		return err
	}
	ctx := audit.WithVia(auth.WithPrincipal(context.Background(), auth.System), "cli")
	a, err := app.New(ctx, l.cfg, adminOptions(l))
	if err != nil {
		return err
	}
	defer a.Close()
	switch sub {
	case "bootstrap":
		has, err := a.Auth.HasUsers(ctx)
		if err != nil {
			return err
		}
		if has {
			return errors.New("users already exist; bootstrap only creates the first administrator")
		}
		pw, err := readSecret("Password for "+*username+": ", "ORBIT_ADMIN_PASSWORD", stderr)
		if err != nil {
			return err
		}
		u, err := a.Auth.CreateUser(ctx, auth.CreateUserInput{Username: *username, DisplayName: *display, Role: auth.RoleAdmin, Password: pw})
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "created administrator %s (%s); sign in at %s/sign-in\n", u.Username, u.ID, strings.TrimSuffix(l.cfg.HTTP.PublicURL, "/"))
		return nil
	case "token-create":
		u, err := findUser(ctx, a.Auth, *username)
		if err != nil {
			return err
		}
		in := auth.CreateTokenInput{Name: *name, Root: *root, OwnerID: u.ID}
		if !*root {
			for g := range strings.SplitSeq(*grants, ",") {
				if g = strings.TrimSpace(g); g != "" {
					in.Grants = append(in.Grants, auth.Permission(g))
				}
			}
		}
		if *expires != "" {
			d, err := parseLifetime(*expires)
			if err != nil {
				return err
			}
			t := time.Now().Add(d).UTC()
			in.ExpiresAt = &t
		}
		raw, t, err := a.Auth.CreateToken(ctx, in)
		if err != nil {
			return err
		}
		fmt.Fprintf(stderr, "created token %s (%s) for %s with %s; it is shown only once:\n", t.Name, t.ID, u.Username, grantSummary(t))
		fmt.Fprintln(stdout, raw)
		return nil
	case "set-password":
		u, err := findUser(ctx, a.Auth, *username)
		if err != nil {
			return err
		}
		pw, err := readSecret("New password for "+u.Username+": ", "ORBIT_ADMIN_PASSWORD", stderr)
		if err != nil {
			return err
		}
		if err := a.Auth.SetPassword(ctx, u.ID, pw); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "password updated for %s; their sessions were ended\n", u.Username)
		return nil
	}
	return fmt.Errorf("admin: unknown subcommand %q", sub)
}

// adminOptions are for the admin commands, which run beside a server: they
// never upgrade its database.
func adminOptions(l *loaded) app.Options {
	o := appOptions(l)
	o.NoUpgrade = true
	return o
}

func grantSummary(t *auth.Token) string {
	if t.Root {
		return "root (every permission)"
	}
	parts := make([]string, len(t.Grants))
	for i, g := range t.Grants {
		parts[i] = string(g)
	}
	return strings.Join(parts, ", ")
}

func findUser(ctx context.Context, s *auth.Service, username string) (*auth.User, error) {
	users, err := s.ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	for _, u := range users {
		if strings.EqualFold(u.Username, username) {
			return &u, nil
		}
	}
	return nil, fmt.Errorf("no user named %q", username)
}

func parseLifetime(s string) (time.Duration, error) {
	if d, ok := strings.CutSuffix(s, "d"); ok {
		var n int
		if _, err := fmt.Sscanf(d, "%d", &n); err != nil || n <= 0 {
			return 0, fmt.Errorf("invalid --expires %q", s)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	dur, err := time.ParseDuration(s)
	if err != nil || dur <= 0 {
		return 0, fmt.Errorf("invalid --expires %q (use 90d or 720h)", s)
	}
	return dur, nil
}

// readSecret reads a secret from an environment variable, a terminal prompt
// without echo, or the first line of standard input. Never from argv.
func readSecret(prompt, env string, stderr io.Writer) (string, error) {
	if v, ok := os.LookupEnv(env); ok && v != "" {
		return v, nil
	}
	fd := int(os.Stdin.Fd()) //nolint:gosec // file descriptors fit in int
	if term.IsTerminal(fd) {
		fmt.Fprint(stderr, prompt)
		b, err := term.ReadPassword(fd)
		fmt.Fprintln(stderr)
		if err != nil {
			return "", err
		}
		fmt.Fprint(stderr, "Repeat: ")
		b2, err := term.ReadPassword(fd)
		fmt.Fprintln(stderr)
		if err != nil {
			return "", err
		}
		if string(b) != string(b2) {
			return "", errors.New("passwords do not match")
		}
		return string(b), nil
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return "", fmt.Errorf("no password given (set %s or pipe it on standard input)", env)
	}
	return line, nil
}

var breakGlassAdmin string

func serveFlagsAdmin(fs *flag.FlagSet) {
	fs.StringVar(&breakGlassAdmin, "break-glass-admin", "", "re-enable password sign-in for this administrator while auth.password_login is false (identity provider outage)")
}
