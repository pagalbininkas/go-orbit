package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/app"
	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/auth"
)

const adminOAuthClientUsage = `Usage: orbit admin oauth-client <command> [flags]

  list
      List every OAuth client (static, dynamic and metadata document).

  create --name NAME --redirect-uri URI [--redirect-uri URI …] [--scopes a,b]
         [--client-uri URL] [--confidential | --auth-method METHOD]
      Create a static client. --scopes defaults to every scope in
      mcp.oauth.scopes and must include items.read. --confidential gives the
      client a secret (client_secret_basic; --auth-method client_secret_post
      to send it in the form body instead). The client id and the secret are
      printed once; Orbit keeps only a hash of the secret.

  update --id ID [--name NAME] [--client-uri URL] [--redirect-uri URI …] [--scopes a,b]
      Change a static client. Given --redirect-uri flags replace the list.

  rotate-secret --id ID
      Issue a new secret for a confidential static client and print it once.
      The old secret stops working at once.

  delete --id ID
      Delete a client with all its connections and tokens.
`

// cmdAdminOAuthClient manages OAuth clients without the API.
func cmdAdminOAuthClient(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || isHelp(args[0]) {
		if len(args) == 0 {
			fmt.Fprint(stderr, adminOAuthClientUsage)
			return errors.New("admin oauth-client: expected list, create, update, rotate-secret or delete")
		}
		fmt.Fprint(stdout, adminOAuthClientUsage)
		return nil
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list", "create", "update", "rotate-secret", "delete":
	default:
		return fmt.Errorf("admin oauth-client: unknown command %q", sub)
	}
	c := newCommon("admin oauth-client "+sub, stderr)
	id := c.fs.String("id", "", "client id, ocl_… (update, rotate-secret, delete)")
	name := c.fs.String("name", "", "display name (create, update)")
	clientURI := c.fs.String("client-uri", "", "the app's home page (create, update)")
	var redirects multiFlag
	c.fs.Var(&redirects, "redirect-uri", "redirect URI, matched exactly (repeatable; create, update)")
	scopes := c.fs.String("scopes", "", "comma-separated permissions the client may be granted (create, update)")
	confidential := c.fs.Bool("confidential", false, "give the client a secret, sent with HTTP Basic (create)")
	method := c.fs.String("auth-method", "", "none, client_secret_basic or client_secret_post (create)")
	if err := c.fs.Parse(rest); err != nil {
		return err
	}
	if c.fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", c.fs.Arg(0))
	}
	set := map[string]bool{}
	c.fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if sub != "list" && sub != "create" && *id == "" {
		return errors.New("--id is required")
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
	case "list":
		list, err := a.Auth.ListOAuthClients(ctx)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tKIND\tNAME\tAUTH\tSCOPES\tLAST USED")
		for _, cl := range list {
			used := "never"
			if cl.LastUsedAt != nil {
				used = cl.LastUsedAt.Format(time.RFC3339)
			}
			sc := "(allowlist)"
			if cl.Scopes != nil {
				sc = joinPerms(cl.Scopes)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", cl.ID, cl.Kind, cl.Name, cl.AuthMethod, sc, used)
		}
		return tw.Flush()
	case "create":
		in := auth.OAuthClientInput{Kind: auth.OAuthKindStatic, Name: *name, ClientURI: *clientURI, RedirectURIs: redirects,
			Scopes: splitPerms(*scopes), AuthMethod: *method}
		if *confidential {
			if *method == auth.OAuthAuthNone {
				return errors.New("--confidential conflicts with --auth-method none")
			}
			if *method == "" {
				in.AuthMethod = auth.OAuthAuthSecretBasic
			}
		}
		cl, secret, err := a.Auth.CreateOAuthClient(ctx, in)
		if err != nil {
			return err
		}
		fmt.Fprintf(stderr, "created %s client %q (%s) with %s\n", publicOrConfidential(cl), cl.Name, cl.ID, joinPerms(cl.Scopes))
		fmt.Fprintf(stdout, "client_id=%s\n", cl.ClientID)
		if secret != "" {
			fmt.Fprintln(stderr, "the client secret is shown only once:")
			fmt.Fprintf(stdout, "client_secret=%s\n", secret)
		}
		return nil
	case "update":
		var up auth.OAuthClientUpdate
		if set["name"] {
			up.Name = name
		}
		if set["client-uri"] {
			up.ClientURI = clientURI
		}
		if set["redirect-uri"] {
			up.RedirectURIs = redirects
		}
		if set["scopes"] {
			up.Scopes = splitPerms(*scopes)
			if up.Scopes == nil {
				up.Scopes = []auth.Permission{}
			}
		}
		if set["confidential"] || set["auth-method"] {
			return errors.New("whether a client is confidential cannot change; create a new client")
		}
		cl, err := a.Auth.UpdateOAuthClient(ctx, *id, up)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "updated %q (%s), revision %d\n", cl.Name, cl.ID, cl.Revision)
		return nil
	case "rotate-secret":
		cl, secret, err := a.Auth.RotateOAuthClientSecret(ctx, *id, 0)
		if err != nil {
			return err
		}
		fmt.Fprintf(stderr, "new secret for %q (%s); the old one no longer works. It is shown only once:\n", cl.Name, cl.ID)
		fmt.Fprintf(stdout, "client_secret=%s\n", secret)
		return nil
	default: // delete
		if err := a.Auth.DeleteOAuthClient(ctx, *id); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "deleted %s with its connections\n", *id)
		return nil
	}
}

func splitPerms(s string) []auth.Permission {
	var out []auth.Permission
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, auth.Permission(p))
		}
	}
	return out
}

func joinPerms(ps []auth.Permission) string {
	parts := make([]string, len(ps))
	for i, p := range ps {
		parts[i] = string(p)
	}
	return strings.Join(parts, ",")
}

func publicOrConfidential(c *auth.OAuthClient) string {
	if c.Confidential() {
		return "confidential"
	}
	return "public"
}
