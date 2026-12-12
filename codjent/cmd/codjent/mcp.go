package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/config"
	"github.com/ijaidev/gojent/codjent/internal/mcpcfg"
	"github.com/ijaidev/gojent/codjent/internal/store/sqlite"
)

type mcpCLIOptions struct {
	loginFunc   func(ctx context.Context, store mcpcfg.Store, cfg mcpcfg.ServerConfig, present func(context.Context, string) error) error
	openBrowser func(rawURL string) error
}

type stringListFlag []string

func (f *stringListFlag) String() string {
	return strings.Join(*f, ",")
}

func (f *stringListFlag) Set(value string) error {
	*f = append(*f, value)
	return nil
}

func runMCP(args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runMCPCommand(ctx, args, os.Stdout, os.Stderr, mcpCLIOptions{})
}

func runMCPCommand(ctx context.Context, args []string, stdout, stderr io.Writer, opts mcpCLIOptions) error {
	if len(args) == 0 {
		printMCPUsage(stderr)
		return errors.New("mcp: subcommand is required (list, add, edit, enable, disable, delete, trust, login, logout)")
	}
	sub := strings.TrimSpace(args[0])
	rest := args[1:]
	switch sub {
	case "-h", "--help", "help":
		printMCPUsage(stdout)
		return nil
	case "list":
		return runMCPList(ctx, rest, stdout, stderr)
	case "add":
		return runMCPUpsert(ctx, rest, stdout, stderr, false)
	case "edit":
		return runMCPUpsert(ctx, rest, stdout, stderr, true)
	case "enable":
		return runMCPSetDisabled(ctx, rest, stdout, stderr, false)
	case "disable":
		return runMCPSetDisabled(ctx, rest, stdout, stderr, true)
	case "delete":
		return runMCPDelete(ctx, rest, stdout, stderr)
	case "trust":
		return runMCPTrust(ctx, rest, stdout, stderr)
	case "login":
		return runMCPLogin(ctx, rest, stdout, stderr, opts)
	case "logout":
		return runMCPLogout(ctx, rest, stdout, stderr)
	default:
		printMCPUsage(stderr)
		return fmt.Errorf("mcp: unknown subcommand %q", sub)
	}
}

func printMCPUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, `Usage: codjent mcp <subcommand> [flags]

Subcommands:
  list     List configured user MCP servers (secret values are never printed)
  add      Add a user-level MCP server (stdio or http)
  edit     Edit an existing user-level MCP server
  enable   Enable a user-level MCP server
  disable  Disable a user-level MCP server
  delete   Delete a user-level MCP server
  trust    Trust (or --revoke) workspace .mcp.json servers for the current repo
  login    Authenticate with an OAuth 2.1 HTTP MCP server via loopback callback
  logout   Remove stored OAuth 2.1 tokens for an HTTP MCP server`)
}

func openMCPStore(ctx context.Context, dataDir string) (*sqlite.Store, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(dataDir) != "" {
		cfg.DataDir = strings.TrimSpace(dataDir)
	}
	return sqlite.New(ctx, cfg.DatabasePath())
}

func runMCPList(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("codjent mcp list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		dataDir   string
		workspace string
		asJSON    bool
	)
	fs.StringVar(&dataDir, "data-dir", "", "directory for the SQLite database")
	fs.StringVar(&workspace, "workspace", "", "optional workspace root to include project .mcp.json trust status")
	fs.BoolVar(&asJSON, "json", false, "output secret-free JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	store, err := openMCPStore(ctx, dataDir)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	servers, err := store.ListMCPServers(ctx)
	if err != nil {
		return err
	}
	public := make([]mcpcfg.PublicServer, 0, len(servers))
	for i := range servers {
		srv := servers[i]
		auth := false
		if srv.Type == mcpcfg.TransportHTTP && srv.URL != "" {
			auth, _ = store.HasMCPOAuthState(ctx, mcpcfg.OAuthKey(srv.Name, srv.URL))
		}
		public = append(public, srv.Public(auth))
	}

	type projectEntry struct {
		Server  mcpcfg.PublicServer `json:"server"`
		Trusted bool                `json:"trusted"`
	}
	var projectEntries []projectEntry
	if strings.TrimSpace(workspace) != "" {
		if resolvedRoot, err := mcpcfg.ResolveWorkspaceRoot(workspace); err == nil {
			projServers, _ := mcpcfg.LoadProjectFile(resolvedRoot, nil)
			for i := range projServers {
				srv := projServers[i]
				trust, trustErr := store.GetMCPTrust(ctx, resolvedRoot, srv.Name)
				trusted := trustErr == nil && trust != nil && trust.ConfigHash == srv.ConfigHash
				auth := false
				if srv.Type == mcpcfg.TransportHTTP && srv.URL != "" {
					auth, _ = store.HasMCPOAuthState(ctx, mcpcfg.OAuthKey(srv.Name, srv.URL))
				}
				projectEntries = append(projectEntries, projectEntry{
					Server:  srv.Public(auth),
					Trusted: trusted,
				})
			}
		}
	}

	if asJSON {
		payload := map[string]any{"servers": public}
		if len(projectEntries) > 0 {
			payload["project_servers"] = projectEntries
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(payload)
	}

	if len(public) == 0 {
		_, _ = fmt.Fprintln(stdout, "No user MCP servers configured.")
	} else {
		for i := range public {
			p := public[i]
			state := "enabled"
			if p.Disabled {
				state = "disabled"
			}
			target := p.Command
			if p.Type == mcpcfg.TransportHTTP {
				target = p.URL
			}
			authStr := ""
			if p.OAuthAuthenticated {
				authStr = " [oauth: signed in]"
			}
			_, _ = fmt.Fprintf(stdout, "%s\t%s\t%s\t%s%s\n", p.Name, p.Type, state, target, authStr)
		}
	}
	for i := range projectEntries {
		p := projectEntries[i]
		trustLabel := "untrusted"
		if p.Trusted {
			trustLabel = "trusted"
		}
		_, _ = fmt.Fprintf(stdout, "%s\t%s\tproject:%s\n", p.Server.Name, p.Server.Type, trustLabel)
	}
	return nil
}

func runMCPUpsert(ctx context.Context, args []string, stdout, stderr io.Writer, isEdit bool) error {
	cmdName := "codjent mcp add"
	if isEdit {
		cmdName = "codjent mcp edit"
	}
	fs := flag.NewFlagSet(cmdName, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		dataDir           string
		name              string
		transport         string
		command           string
		cmdArgs           stringListFlag
		envPairs          stringListFlag
		clearEnv          bool
		endpointURL       string
		headerPairs       stringListFlag
		clearHeaders      bool
		oauthClientID     string
		oauthClientSecret string
		oauthScopes       stringListFlag
		disabledFlag      string
		asJSON            bool
	)
	fs.StringVar(&dataDir, "data-dir", "", "directory for the SQLite database")
	fs.StringVar(&name, "name", "", "unique MCP server name")
	fs.StringVar(&transport, "type", "", "transport type: stdio or http")
	fs.StringVar(&command, "command", "", "stdio executable command")
	fs.Var(&cmdArgs, "arg", "stdio argument (repeatable)")
	fs.Var(&envPairs, "env", "stdio KEY=VALUE environment entry (repeatable, write-only)")
	fs.BoolVar(&clearEnv, "clear-env", false, "clear stored stdio environment variables on edit")
	fs.StringVar(&endpointURL, "url", "", "Streamable HTTP MCP endpoint URL")
	fs.Var(&headerPairs, "header", "HTTP Name:Value or Name=Value header (repeatable, write-only)")
	fs.BoolVar(&clearHeaders, "clear-headers", false, "clear stored HTTP headers on edit")
	fs.StringVar(&oauthClientID, "oauth-client-id", "", "optional OAuth 2.1 pre-registered client ID")
	fs.StringVar(&oauthClientSecret, "oauth-client-secret", "", "optional OAuth 2.1 client secret (write-only)")
	fs.Var(&oauthScopes, "oauth-scope", "optional OAuth 2.1 scope (repeatable)")
	fs.StringVar(&disabledFlag, "disabled", "", "set disabled state (true or false)")
	fs.BoolVar(&asJSON, "json", false, "output secret-free JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	name = strings.TrimSpace(name)
	if name == "" && fs.NArg() > 0 {
		name = strings.TrimSpace(fs.Arg(0))
	}
	if name == "" {
		return fmt.Errorf("%s: --name is required", cmdName)
	}

	store, err := openMCPStore(ctx, dataDir)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	var cfg mcpcfg.ServerConfig
	if isEdit {
		existing, err := store.GetMCPServer(ctx, name)
		if err != nil {
			return err
		}
		cfg = *existing
	} else {
		cfg.Name = name
		cfg.Source = mcpcfg.SourceUser
	}

	if t := strings.ToLower(strings.TrimSpace(transport)); t != "" {
		if t == "streamable-http" {
			t = string(mcpcfg.TransportHTTP)
		}
		cfg.Type = mcpcfg.TransportType(t)
	} else if !isEdit {
		switch {
		case strings.TrimSpace(endpointURL) != "" && strings.TrimSpace(command) == "":
			cfg.Type = mcpcfg.TransportHTTP
		case strings.TrimSpace(command) != "" && strings.TrimSpace(endpointURL) == "":
			cfg.Type = mcpcfg.TransportStdio
		default:
			return fmt.Errorf("%s: --type (stdio or http) is required", cmdName)
		}
	}

	if disabledFlag != "" {
		switch strings.ToLower(strings.TrimSpace(disabledFlag)) {
		case "true", "1", "yes":
			cfg.Disabled = true
		case "false", "0", "no":
			cfg.Disabled = false
		default:
			return fmt.Errorf("%s: invalid --disabled value %q", cmdName, disabledFlag)
		}
	}

	switch cfg.Type {
	case mcpcfg.TransportStdio:
		if strings.TrimSpace(command) != "" {
			cfg.Command = strings.TrimSpace(command)
		}
		if strings.TrimSpace(cfg.Command) == "" {
			return fmt.Errorf("%s: --command is required for stdio server", cmdName)
		}
		if len(cmdArgs) > 0 {
			cfg.Args = slices.Clone(cmdArgs)
		}
		if clearEnv {
			cfg.Env = nil
		}
		if len(envPairs) > 0 {
			if cfg.Env == nil {
				cfg.Env = make(map[string]string, len(envPairs))
			}
			for _, pair := range envPairs {
				k, v, ok := strings.Cut(pair, "=")
				k = strings.TrimSpace(k)
				if !ok || k == "" || strings.Contains(k, "=") {
					return fmt.Errorf("%s: --env entries must be KEY=VALUE", cmdName)
				}
				cfg.Env[k] = v
			}
		}
		cfg.URL = ""
		cfg.Headers = nil
		cfg.OAuth = nil
	case mcpcfg.TransportHTTP:
		if strings.TrimSpace(endpointURL) != "" {
			cfg.URL = strings.TrimSpace(endpointURL)
		}
		parsedURL, err := url.Parse(cfg.URL)
		if err != nil || parsedURL.Scheme == "" || parsedURL.Host == "" {
			return fmt.Errorf("%s: --url must be an absolute URL for http server", cmdName)
		}
		if clearHeaders {
			cfg.Headers = nil
		}
		if len(headerPairs) > 0 {
			if cfg.Headers == nil {
				cfg.Headers = make(map[string]string, len(headerPairs))
			}
			for _, pair := range headerPairs {
				k, v, ok := splitHeaderPair(pair)
				if !ok {
					return fmt.Errorf("%s: --header entries must be Name:Value or Name=Value", cmdName)
				}
				cfg.Headers[k] = v
			}
		}
		if strings.TrimSpace(oauthClientID) != "" || strings.TrimSpace(oauthClientSecret) != "" || len(oauthScopes) > 0 {
			if cfg.OAuth == nil {
				cfg.OAuth = &mcpcfg.OAuthSettings{}
			}
			if strings.TrimSpace(oauthClientID) != "" {
				cfg.OAuth.ClientID = strings.TrimSpace(oauthClientID)
			}
			if strings.TrimSpace(oauthClientSecret) != "" {
				cfg.OAuth.ClientSecret = strings.TrimSpace(oauthClientSecret)
			}
			if len(oauthScopes) > 0 {
				cfg.OAuth.Scopes = slices.Clone(oauthScopes)
			}
		}
		cfg.Command = ""
		cfg.Args = nil
		cfg.Env = nil
	default:
		return fmt.Errorf("%s: unsupported transport type %q", cmdName, cfg.Type)
	}

	if err := store.UpsertMCPServer(ctx, cfg); err != nil {
		return err
	}
	auth := false
	if cfg.Type == mcpcfg.TransportHTTP {
		auth, _ = store.HasMCPOAuthState(ctx, mcpcfg.OAuthKey(cfg.Name, cfg.URL))
	}
	pub := cfg.Public(auth)
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(pub)
	}
	action := "Added"
	if isEdit {
		action = "Updated"
	}
	_, _ = fmt.Fprintf(stdout, "%s MCP server %q (%s).\n", action, pub.Name, pub.Type)
	return nil
}

func splitHeaderPair(raw string) (key, value string, ok bool) {
	idx := strings.IndexAny(raw, ":=")
	if idx <= 0 {
		return "", "", false
	}
	key = strings.TrimSpace(raw[:idx])
	if key == "" || strings.ContainsAny(key, " \t\r\n") {
		return "", "", false
	}
	val := raw[idx+1:]
	if raw[idx] == ':' {
		val = strings.TrimSpace(val)
	}
	return key, val, true
}

func runMCPSetDisabled(ctx context.Context, args []string, stdout, stderr io.Writer, disabled bool) error {
	cmdName := "codjent mcp enable"
	if disabled {
		cmdName = "codjent mcp disable"
	}
	fs := flag.NewFlagSet(cmdName, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var dataDir string
	fs.StringVar(&dataDir, "data-dir", "", "directory for the SQLite database")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	name := strings.TrimSpace(fs.Arg(0))
	if name == "" {
		return fmt.Errorf("%s: server name is required", cmdName)
	}
	store, err := openMCPStore(ctx, dataDir)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	if err := store.SetMCPServerDisabled(ctx, name, disabled); err != nil {
		return err
	}
	if disabled {
		_, _ = fmt.Fprintf(stdout, "Disabled MCP server %q.\n", name)
	} else {
		_, _ = fmt.Fprintf(stdout, "Enabled MCP server %q.\n", name)
	}
	return nil
}

func runMCPDelete(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("codjent mcp delete", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var dataDir string
	fs.StringVar(&dataDir, "data-dir", "", "directory for the SQLite database")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	name := strings.TrimSpace(fs.Arg(0))
	if name == "" {
		return errors.New("codjent mcp delete: server name is required")
	}
	store, err := openMCPStore(ctx, dataDir)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	if existing, err := store.GetMCPServer(ctx, name); err == nil && existing.Type == mcpcfg.TransportHTTP && existing.URL != "" {
		_ = store.DeleteMCPOAuthState(ctx, mcpcfg.OAuthKey(existing.Name, existing.URL))
	}
	if err := store.DeleteMCPServer(ctx, name); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "Deleted MCP server %q.\n", name)
	return nil
}

func runMCPTrust(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("codjent mcp trust", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		dataDir   string
		workspace string
		revoke    bool
	)
	fs.StringVar(&dataDir, "data-dir", "", "directory for the SQLite database")
	fs.StringVar(&workspace, "workspace", "", "workspace root containing .mcp.json (defaults to current directory)")
	fs.BoolVar(&revoke, "revoke", false, "revoke trust instead of approving")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if strings.TrimSpace(workspace) == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		workspace = cwd
	}
	resolvedRoot, err := mcpcfg.ResolveWorkspaceRoot(workspace)
	if err != nil {
		return err
	}
	targetName := strings.TrimSpace(fs.Arg(0))

	store, err := openMCPStore(ctx, dataDir)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	if revoke {
		if targetName != "" {
			if err := store.DeleteMCPTrust(ctx, resolvedRoot, targetName); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(stdout, "Revoked trust for project MCP server %q.\n", targetName)
			return nil
		}
		trusts, err := store.ListMCPTrusts(ctx, resolvedRoot)
		if err != nil {
			return err
		}
		for _, rec := range trusts {
			if err := store.DeleteMCPTrust(ctx, resolvedRoot, rec.ServerName); err != nil {
				return err
			}
		}
		_, _ = fmt.Fprintf(stdout, "Revoked trust for %d project MCP server(s).\n", len(trusts))
		return nil
	}

	servers, warnings := mcpcfg.LoadProjectFile(resolvedRoot, nil)
	for _, w := range warnings {
		_, _ = fmt.Fprintf(stderr, "warning: %s\n", w.Message)
	}
	if len(servers) == 0 {
		return errors.New("codjent mcp trust: no valid servers found in workspace .mcp.json")
	}

	trustedCount := 0
	for i := range servers {
		srv := servers[i]
		if targetName != "" && srv.Name != targetName {
			continue
		}
		if err := store.SetMCPTrust(ctx, mcpcfg.TrustRecord{
			WorkspaceRoot: resolvedRoot,
			ServerName:    srv.Name,
			ConfigHash:    srv.ConfigHash,
		}); err != nil {
			return err
		}
		trustedCount++
		_, _ = fmt.Fprintf(stdout, "Trusted project MCP server %q.\n", srv.Name)
	}
	if targetName != "" && trustedCount == 0 {
		return fmt.Errorf("codjent mcp trust: server %q not found in workspace .mcp.json", targetName)
	}
	return nil
}

func runMCPLogin(ctx context.Context, args []string, stdout, stderr io.Writer, opts mcpCLIOptions) error {
	fs := flag.NewFlagSet("codjent mcp login", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		dataDir   string
		workspace string
		noBrowser bool
	)
	fs.StringVar(&dataDir, "data-dir", "", "directory for the SQLite database")
	fs.StringVar(&workspace, "workspace", "", "workspace root for project .mcp.json lookup")
	fs.BoolVar(&noBrowser, "no-browser", false, "print the authorization URL instead of opening a browser")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	name := strings.TrimSpace(fs.Arg(0))
	if name == "" {
		return errors.New("codjent mcp login: server name is required")
	}

	store, err := openMCPStore(ctx, dataDir)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	srv, resolvedWorkspace, err := resolveMCPServerByName(ctx, store, workspace, name)
	if err != nil {
		return err
	}
	if srv.Type != mcpcfg.TransportHTTP {
		return fmt.Errorf("codjent mcp login: server %q uses %s transport; OAuth login requires http", srv.Name, srv.Type)
	}
	if srv.Source == mcpcfg.SourceProject {
		trust, trustErr := store.GetMCPTrust(ctx, resolvedWorkspace, srv.Name)
		if trustErr != nil || trust == nil || srv.ConfigHash == "" || trust.ConfigHash != srv.ConfigHash {
			return fmt.Errorf("codjent mcp login: project MCP server %q is not trusted (run 'codjent mcp trust %s' first)", srv.Name, srv.Name)
		}
	}

	openFn := opts.openBrowser
	if openFn == nil {
		openFn = openSystemBrowser
	}
	present := func(_ context.Context, authURL string) error {
		_, _ = fmt.Fprintf(stderr, "Open this URL to sign in to MCP server %q:\n%s\n", srv.Name, authURL)
		if !noBrowser {
			_ = openFn(authURL)
		}
		return nil
	}

	loginFn := opts.loginFunc
	if loginFn == nil {
		loginFn = func(loginCtx context.Context, s mcpcfg.Store, cfg mcpcfg.ServerConfig, p func(context.Context, string) error) error {
			return mcpcfg.LoginServer(loginCtx, s, cfg, mcpcfg.DefaultOAuthTimeout, &http.Client{Timeout: 30 * time.Second}, p)
		}
	}
	if err := loginFn(ctx, store, srv, present); err != nil {
		return fmt.Errorf("codjent mcp login: %w", err)
	}
	_, _ = fmt.Fprintf(stdout, "Authenticated MCP server %q.\n", srv.Name)
	return nil
}

func runMCPLogout(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("codjent mcp logout", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		dataDir   string
		workspace string
	)
	fs.StringVar(&dataDir, "data-dir", "", "directory for the SQLite database")
	fs.StringVar(&workspace, "workspace", "", "workspace root for project .mcp.json lookup")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	name := strings.TrimSpace(fs.Arg(0))
	if name == "" {
		return errors.New("codjent mcp logout: server name is required")
	}

	store, err := openMCPStore(ctx, dataDir)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	srv, _, err := resolveMCPServerByName(ctx, store, workspace, name)
	if err != nil {
		return err
	}
	if srv.Type != mcpcfg.TransportHTTP {
		return fmt.Errorf("codjent mcp logout: server %q is not an http server", srv.Name)
	}
	if err := store.DeleteMCPOAuthState(ctx, mcpcfg.OAuthKey(srv.Name, srv.URL)); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "Removed stored OAuth credentials for MCP server %q.\n", srv.Name)
	return nil
}

func resolveMCPServerByName(ctx context.Context, store mcpcfg.Store, workspace, name string) (mcpcfg.ServerConfig, string, error) {
	if srv, err := store.GetMCPServer(ctx, name); err == nil {
		return *srv, "", nil
	} else if !errors.Is(err, mcpcfg.ErrNotFound) {
		return mcpcfg.ServerConfig{}, "", err
	}

	if strings.TrimSpace(workspace) == "" {
		if cwd, err := os.Getwd(); err == nil {
			workspace = cwd
		}
	}
	if strings.TrimSpace(workspace) != "" {
		resolvedRoot, err := mcpcfg.ResolveWorkspaceRoot(workspace)
		if err == nil {
			projServers, _ := mcpcfg.LoadProjectFile(resolvedRoot, nil)
			for i := range projServers {
				if projServers[i].Name == name {
					return projServers[i], resolvedRoot, nil
				}
			}
		}
	}
	return mcpcfg.ServerConfig{}, "", fmt.Errorf("mcp server %q not found", name)
}

func openSystemBrowser(rawURL string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", rawURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL)
	default:
		cmd = exec.Command("xdg-open", rawURL)
	}
	return cmd.Start()
}
