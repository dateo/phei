// Package cli is the phei command: the server (MCP over streamable HTTP for
// many sessions and users, or stdio for one, the web inbox, the channel
// drivers), the terminal inbox and the token helper.
package cli

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/dateo/phei/drivers/webpush"
	"github.com/dateo/phei/internal/broker"
	"github.com/dateo/phei/internal/config"
	"github.com/dateo/phei/internal/drivers"
	"github.com/dateo/phei/internal/hooks"
	"github.com/dateo/phei/internal/mcpserver"
	"github.com/dateo/phei/internal/plugins"
	"github.com/dateo/phei/internal/settings"
	"github.com/dateo/phei/internal/store"
	"github.com/dateo/phei/internal/teams"
	"github.com/dateo/phei/internal/tokens"
	"github.com/dateo/phei/internal/tui"
	"github.com/dateo/phei/internal/usage"
	"github.com/dateo/phei/internal/web"
	"github.com/dateo/phei/pkg/driver"
)

// Version is set at build time:
//
//	go build -ldflags "-X github.com/dateo/phei/internal/cli.Version=1.2.3"
var Version = "dev"

// Main runs the phei command with os.Args and exits on failure.
func Main() {
	root := &cobra.Command{Use: "phei", Short: "Lets agents report progress to and ask questions of their humans", SilenceUsage: true}
	root.AddCommand(serveCmd(), tuiCmd(), settingsCmd(), usageCmd(), hookCmd(), mcpHeadersCmd(), teamCmd(), tokenCmd(), versionCmd())
	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}

// clientFlags are how the commands that talk to a running phei (tui,
// settings) find it and authenticate.
type clientFlags struct {
	url, tokenFile, envFile string
}

func (f *clientFlags) add(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.url, "url", "http://127.0.0.1:7777", "the phei server")
	cmd.Flags().StringVar(&f.tokenFile, "token-file", "", "file holding your access token")
	cmd.Flags().StringVar(&f.envFile, "env-file", ".env", "the .env holding PHEI_TOKEN and PHEI_URL, as `phei token` writes it")
}

// resolve returns the server and token: --url, else $PHEI_URL or the env
// file; --token-file, else $PHEI_TOKEN or the env file.
func (f *clientFlags) resolve(cmd *cobra.Command) (url, token string, err error) {
	env := cmp.Or(f.envFile, ".env")
	url = f.url
	if !cmd.Flags().Changed("url") {
		url = cmp.Or(os.Getenv(envURL), readEnv(env, envURL), url)
	}
	token = cleanToken(cmp.Or(os.Getenv(envToken), readEnv(env, envToken)))
	if f.tokenFile != "" {
		b, err := os.ReadFile(f.tokenFile)
		if err != nil {
			return "", "", err
		}
		token = cleanToken(string(b))
	}
	if token == "" {
		return "", "", errors.New("set PHEI_TOKEN (or put it in ./.env, as `phei token` does) or pass --token-file")
	}
	return url, token, nil
}

func tuiCmd() *cobra.Command {
	var f clientFlags
	cmd := &cobra.Command{
		Use:   "tui",
		Short: "Answer questions and follow your agents in the terminal",
		Long: "Connects to a phei server as the user of the token in $PHEI_TOKEN, ./.env or --token-file.\n" +
			"The server is --url, else $PHEI_URL or the one in ./.env.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			url, token, err := f.resolve(cmd)
			if err != nil {
				return err
			}
			return tui.Run(cmd.Context(), url, token)
		},
	}
	f.add(cmd)
	return cmd
}

func settingsCmd() *cobra.Command {
	var f clientFlags
	cmd := &cobra.Command{
		Use:   "settings [question-mode mirror|phei|local]",
		Short: "Show or change your settings on a phei server",
		Long: "Without arguments, shows your settings. `question-mode` sets how your agents' questions reach you:\n" +
			"  mirror  ask in the agent's own UI and through phei; the first answer wins (default)\n" +
			"  phei    ask only through phei, e.g. for work nobody watches locally\n" +
			"  local   ask only in the agent's own UI; phei gets progress reports\n" +
			"A new mode applies to agent sessions started after the change.",
		Args: cobra.RangeArgs(0, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			url, token, err := f.resolve(cmd)
			if err != nil {
				return err
			}
			c := &tui.Client{BaseURL: strings.TrimSuffix(url, "/"), Token: token, HTTP: &http.Client{Timeout: 15 * time.Second}}
			switch {
			case len(args) == 0:
			case len(args) == 2 && args[0] == "question-mode":
				if err := c.SetQuestionMode(cmd.Context(), args[1]); err != nil {
					return err
				}
			default:
				return errors.New("usage: phei settings [question-mode mirror|phei|local]")
			}
			me, err := c.Me(cmd.Context())
			if err != nil {
				return err
			}
			fmt.Printf("user:          %s\nquestion-mode: %s\n", me.ID, me.QuestionMode)
			return nil
		},
	}
	f.add(cmd)
	return cmd
}

func versionCmd() *cobra.Command {
	return &cobra.Command{Use: "version", Short: "Print the version", Run: func(*cobra.Command, []string) {
		fmt.Println(Version)
	}}
}

func tokenCmd() *cobra.Command {
	var cfgPath, user string
	var printOnly, noEnv bool
	cmd := &cobra.Command{
		Use:   "token",
		Short: "Make a new access token and add its hash to the config",
		Long: "Makes a new token for agents, the TUI and scripts, and adds its hash under the user's\n" +
			"token_sha256 in the config (-c), creating the file or the user if needed. Without --user,\n" +
			"the config's only user gets it (for a new file: $USER). The server reads the config at\n" +
			"start. Users can also make tokens themselves in the web inbox.",
		RunE: func(*cobra.Command, []string) error {
			tok := tokens.NewSecret()
			hash := tokens.Hash(tok)
			if printOnly {
				fmt.Printf("token:        %s\ntoken_sha256: %s\n", tok, hash)
				return nil
			}
			if _, err := os.Stat(cfgPath); errors.Is(err, os.ErrNotExist) && user == "" {
				user = cmp.Or(os.Getenv("USER"), "me")
			}
			edit, err := config.AddTokenHash(cfgPath, user, hash)
			if err != nil {
				return err
			}
			switch {
			case edit.Created:
				fmt.Printf("wrote %s with user %q\n", cfgPath, edit.User)
			case edit.NewUser:
				fmt.Printf("added user %q to %s\n", edit.User, cfgPath)
			default:
				fmt.Printf("added the token to user %q in %s\n", edit.User, cfgPath)
			}
			fmt.Printf("\ntoken: %s\n", tok)
			if !noEnv {
				if err := writeEnv(cfgPath, tok); err != nil {
					return err
				}
			}
			if err := keepOutOfGit(cfgPath); err != nil {
				return err
			}
			fmt.Printf("\n(Re)start `phei serve -c %s` to use it.\n", cfgPath)
			return nil
		},
	}
	cmd.Flags().StringVarP(&cfgPath, "config", "c", "phei.yaml", "config file to add the token to")
	cmd.Flags().StringVarP(&user, "user", "u", "", "user the token is for")
	cmd.Flags().BoolVar(&printOnly, "print", false, "only print the token and its hash")
	cmd.Flags().BoolVar(&noEnv, "no-env", false, "do not write the token to .env next to the config")
	var checkPath string
	check := &cobra.Command{
		Use:   "check",
		Short: "Tell which user of a config the token in $PHEI_TOKEN belongs to",
		RunE: func(*cobra.Command, []string) error {
			cfg, err := config.Load(checkPath)
			if err != nil {
				return err
			}
			tok := cleanToken(cmp.Or(os.Getenv(envToken), readEnv(".env", envToken)))
			if tok == "" {
				return errors.New("put the token in PHEI_TOKEN")
			}
			sum := sha256.Sum256([]byte(tok))
			if u := cfg.UserByToken(tok); u != nil {
				fmt.Printf("%s: the token belongs to user %q\n", checkPath, u.ID)
				return nil
			}
			return fmt.Errorf("%s: no user has this token; add token_sha256: %s under a user and restart the server", checkPath, hex.EncodeToString(sum[:]))
		},
	}
	check.Flags().StringVarP(&checkPath, "config", "c", "phei.yaml", "config file")
	cmd.AddCommand(check)
	return cmd
}

// cleanToken takes a token from wherever a person pasted it from: with
// spaces and newlines, or as the whole output of `phei token`.
func cleanToken(s string) string {
	for _, f := range strings.Fields(s) {
		if strings.HasPrefix(f, "phei_") {
			return f
		}
	}
	return strings.TrimSpace(s)
}

func serveCmd() *cobra.Command {
	var cfgPath, user, listen string
	var stdio bool
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run phei",
		Long: "Without --stdio phei serves MCP on <listen>/mcp for any number of sessions; each agent connects with its user's\n" +
			"bearer token. With --stdio it serves one session on stdin/stdout for --user, and the inbox on <listen> if free.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return serve(cmd.Context(), cfgPath, stdio, user, listen)
		},
	}
	cmd.Flags().StringVarP(&cfgPath, "config", "c", "phei.yaml", "config file")
	cmd.Flags().StringVar(&listen, "listen", "", "the address to listen on, instead of the config's (e.g. :7777, 127.0.0.1:7777)")
	cmd.Flags().BoolVar(&stdio, "stdio", false, "serve one MCP session on stdin/stdout")
	cmd.Flags().StringVar(&user, "user", "", "the user of the stdio session (default: the only configured user)")
	return cmd
}

func serve(ctx context.Context, cfgPath string, stdio bool, user, listen string) error {
	// stdout is the MCP transport in stdio mode: log to stderr, always.
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if listen != "" {
		cfg.SetListen(listen)
	}
	if stdio && user == "" {
		if len(cfg.Users) != 1 {
			return errors.New("--stdio needs --user when more than one user is configured")
		}
		user = cfg.Users[0].ID
	}
	if stdio && cfg.User(user) == nil {
		return fmt.Errorf("unknown user %q", user)
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The broker needs the drivers and the answer links; the plugin host
	// needs the broker to hand answers to. Close the loop through b.
	var b *broker.Broker
	host := plugins.New(cfg, log, func(ctx context.Context, name string, a driver.Answer) driver.AnswerResult {
		return b.AnswerResult(ctx, name, a)
	})
	defer host.Close()
	st, err := openState(cfg, stdio, log)
	if err != nil {
		return err
	}
	var tokenStore tokens.Store
	if st != nil {
		tokenStore = st
	}
	tok, err := tokens.New(tokenStore, log)
	if err != nil {
		return err
	}
	var settingsStore settings.Store
	if st != nil {
		settingsStore = st
	}
	set, err := settings.New(settingsStore)
	if err != nil {
		return err
	}
	var usageStore usage.Store
	if st != nil {
		usageStore = st
	}
	use, err := usage.New(usageStore)
	if err != nil {
		return err
	}
	httpSrv := web.New(cfg, host, tok, log)
	httpSrv.SetSettings(set)
	httpSrv.SetUsage(use)
	b = broker.New(cfg, host, httpSrv.Link, log)
	httpSrv.SetBroker(b)
	var teamStore teams.Store
	if st != nil {
		teamStore = st
	}
	tm, err := teams.New(b, teamStore, log)
	if err != nil {
		return err
	}
	b.OnSessionClose(tm.SessionClosed)
	b.SetTeamSessions(tm.InTeam)
	if sp := cfg.Spawner; sp != nil {
		tm.Spawner = teams.HTTPSpawner(sp.URL, sp.Token, &http.Client{Timeout: time.Minute})
	}
	httpSrv.SetTeams(tm)
	cc := hooks.NewClaudeCode(b, set, log)
	cc.SetTeams(tm)
	httpSrv.SetHooks(cc)
	cx := hooks.NewCodex(b, set, log)
	cx.SetTeams(tm)
	httpSrv.SetCodexHooks(cx)

	// Web push keeps its key pair next to the state file, which is
	// writable where the config may not be (a container), else next to
	// the config.
	var pushStore webpush.Store
	pushDir := filepath.Dir(cfgPath)
	if st != nil {
		pushStore = st
		pushDir = filepath.Dir(cfg.StateFile)
	}
	push, err := webpush.New(webpush.Options{Dir: pushDir, PublicURL: cfg.PublicURL, Store: pushStore, Log: log.With("driver", webpush.Name)})
	if err != nil {
		return err
	}
	httpSrv.SetWebPush(push)

	for _, d := range []driver.Driver{drivers.Inbox{}, drivers.Log{Logger: log.With("driver", "log")}, push} {
		if err := host.Register(ctx, d); err != nil {
			return err
		}
	}
	if err := host.Start(ctx); err != nil {
		return fmt.Errorf("plugins: %w", err)
	}
	if st != nil {
		if err := b.Restore(st); err != nil {
			st.Close()
			return err
		}
		if n := tm.CancelOrphanedApprovals(ctx); n > 0 {
			log.Info("withdrew spawn approvals left open by the restart", "count", n)
		}
	}
	defer b.Close()

	// Each user's sessions get the instructions of their question mode.
	mcpSrv := mcpserver.New(b, Version, user, func(u string) string { return set.Get(u).QuestionMode })
	mcpSrv.SetUsage(use)
	mcpSrv.SetTeams(tm)
	if st != nil {
		// Agents keep their MCP sessions across phei restarts.
		mcpSrv.OnReviveError(func(err error) { log.Warn("mcp session not revived", "err", err) })
		httpSrv.SetMCPWrap(func(h http.Handler) http.Handler { return mcpSrv.Revive(h, st) })
		if n, err := st.PruneSessions(time.Now().Add(-30 * 24 * time.Hour)); err == nil && n > 0 {
			log.Info("forgot old mcp sessions", "count", n)
		}
	}
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           httpSrv.Handler(mcpSrv.HTTPFactory()),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errc := make(chan error, 1)
	go func() {
		log.Info("phei listening", "addr", cfg.Listen, "public_url", cfg.PublicURL, "version", Version)
		if !config.LoopbackOnly(cfg.Listen) && strings.HasPrefix(cfg.PublicURL, "http://") {
			log.Warn("phei is reachable from the network over plain HTTP: tokens and answers cross it unencrypted. " +
				"Put a TLS proxy in front and set public_url to it, or listen on 127.0.0.1 only.")
		}
		for _, u := range cfg.Users {
			if len(u.AdminSHA256) == 0 {
				log.Warn("user has no admin_sha256: every token of theirs counts as them, so any of their agents can answer "+
					"questions and send prompts in their name; set admin_sha256 to the token of the inbox or UI they use", "user", u.ID)
			}
		}
		errc <- srv.ListenAndServe()
	}()
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()

	if stdio {
		go func() {
			if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
				// Another phei holds the port: this session still works,
				// but answers must come through a channel, not this inbox.
				log.Warn("inbox not served", "err", err)
			}
		}()
		return mcpSrv.MCP().Run(ctx, &mcp.StdioTransport{})
	}
	select {
	case <-ctx.Done():
		return nil
	case err := <-errc:
		return err
	}
}

// openState opens the state file, or returns nil to keep state in memory:
// without a state_file, or for a stdio phei whose file another phei holds.
func openState(cfg *config.Config, stdio bool, log *slog.Logger) (*store.Bolt, error) {
	if cfg.StateFile == "" {
		log.Warn("no state_file: open questions, runs and user tokens are lost on restart")
		return nil, nil
	}
	st, err := store.Open(cfg.StateFile)
	if stdio && errors.Is(err, store.ErrLocked) {
		log.Warn("state kept in memory only: another phei holds the state file (run one `phei serve` for several agents)", "file", cfg.StateFile)
		return nil, nil
	}
	return st, err
}

// writeEnv puts the token, and the server's URL, in the .env next to the
// config, and keeps that file out of git.
func writeEnv(cfgPath, tok string) error {
	envPath := filepath.Join(filepath.Dir(cfgPath), ".env")
	set := map[string]string{envToken: tok}
	if cfg, err := config.Load(cfgPath); err == nil {
		set[envURL] = cfg.PublicURL
	}
	replaced, err := updateEnv(envPath, set)
	if err != nil {
		return fmt.Errorf("%s: %w", envPath, err)
	}
	if replaced {
		fmt.Printf("replaced PHEI_TOKEN in %s (the old token still works until removed from the config)\n", envPath)
	} else {
		fmt.Printf("wrote PHEI_TOKEN to %s\n", envPath)
	}
	return keepOutOfGit(envPath)
}

// keepOutOfGit has git ignore path, and for a config also its state file
// next to it: the config holds the secret, the state file token hashes.
func keepOutOfGit(path string) error {
	paths := []string{path}
	if cfg, err := config.Load(path); err == nil && cfg.StateFile != "" && filepath.Dir(cfg.StateFile) == filepath.Dir(path) {
		paths = append(paths, cfg.StateFile)
	}
	for _, p := range paths {
		did, err := ignoreInGit(p)
		if err != nil {
			return fmt.Errorf("keeping %s out of git: %w", p, err)
		}
		if did != "" {
			fmt.Println(did)
		}
	}
	return nil
}
