// Command dbaas-agent serves self-service PostgreSQL databases on
// Kubernetes, through an HTTP API, MCP tools and a planning agent.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/doctum-consilium/dbaas-agent/internal/agent"
	"github.com/doctum-consilium/dbaas-agent/internal/cluster"
	"github.com/doctum-consilium/dbaas-agent/internal/config"
	"github.com/doctum-consilium/dbaas-agent/internal/core"
	"github.com/doctum-consilium/dbaas-agent/internal/guard"
	"github.com/doctum-consilium/dbaas-agent/internal/httpapi"
	"github.com/doctum-consilium/dbaas-agent/internal/mcpserver"
	"github.com/doctum-consilium/dbaas-agent/internal/metrics"
	"github.com/doctum-consilium/dbaas-agent/internal/quota"
)

// version, commit and date are set at build time:
// -ldflags "-X main.version=... -X main.commit=... -X main.date=...".
var (
	version = "dev"
	commit  = "inconnu"
	date    = "inconnue"
)

const usage = `dbaas-agent : des bases PostgreSQL en libre-service sur Kubernetes.

Commandes :
  serve   lance l'API HTTP et le serveur MCP (--transport http|stdio)
  ask     transforme une demande en plan, puis demande votre accord (--yes : accord donné d'avance)
  demo    joue un scénario complet sur un faux cluster, sans rien installer
  teams   écrit le manifeste que l'administrateur applique pour chaque équipe :
          namespace, RoleBinding, ResourceQuota et LimitRange dérivés des quotas
  version affiche la version, le commit et la date de construction

Exemples :
  dbaas-agent demo
  dbaas-agent ask "une base Postgres de 5 Go pour l'équipe paiement avec un utilisateur app"
  dbaas-agent ask --yes "supprime l'instance paiement-db de l'équipe paiement"
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(ctx, os.Args[2:])
	case "ask":
		err = ask(ctx, os.Args[2:])
	case "demo":
		err = demo(ctx, os.Stdout)
	case "teams":
		err = teams(os.Args[2:], os.Stdout)
	case "version":
		fmt.Printf("%s (commit %s, construit le %s)\n", version, commit, date)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "erreur :", err)
		os.Exit(1)
	}
}

// build assembles the service from the configuration.
func build(cfg *config.Config) (*core.Service, *metrics.Metrics, error) {
	quotas, err := quota.Load(cfg.QuotasFile)
	if err != nil {
		return nil, nil, err
	}
	var gw cluster.Gateway
	if cfg.KubeMode == "fake" {
		gw = cluster.NewFake()
	} else if gw, err = cluster.NewReal(cfg.Kube); err != nil {
		return nil, nil, err
	}
	// The audit log always goes to stderr, where the cluster's log
	// collector picks it up. A file is optional.
	outs := []io.Writer{os.Stderr}
	if cfg.AuditPath != "" {
		f, err := os.OpenFile(cfg.AuditPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, nil, fmt.Errorf("journal d'audit : %w", err)
		}
		outs = append(outs, f)
	}
	m := metrics.New()
	svc, err := core.New(gw, core.Options{
		Quotas:          quotas,
		Audit:           guard.NewAudit(nil, outs...),
		DryRun:          cfg.DryRun,
		ConfirmationTTL: cfg.TTL,
		Backup: core.BackupConfig{
			DestinationPath:   cfg.BackupDestinationPath,
			EndpointURL:       cfg.BackupEndpointURL,
			CredentialsSecret: cfg.BackupCredentialsSecret,
		},
		PostgresImage: cfg.PostgresImage,
		Platform:      cfg.Platform,
		Observer:      m,
	})
	if err != nil {
		return nil, nil, err
	}
	m.Watch(svc)
	m.SetBuild(version, commit)
	return svc, m, nil
}

// teams writes the manifest of every team: what the administrator of the
// platform applies, since the service has no right to create a namespace
// nor to write a ResourceQuota.
func teams(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("teams", flag.ContinueOnError)
	serviceNamespace := fs.String("service-namespace", "dbaas-agent", "namespace où tourne le service")
	only := fs.String("team", "", "ne rendre que cette équipe")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	quotas, err := quota.Load(cfg.QuotasFile)
	if err != nil {
		return err
	}
	names := quotas.TeamNames()
	if *only != "" {
		names = []string{*only}
	}
	return core.WriteTeamManifest(out, quotas, cfg.Platform, names, *serviceNamespace)
}

func serve(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	transport := fs.String("transport", "http", "http (API + /mcp) ou stdio (MCP seul)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	svc, m, err := build(cfg)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if quotas := svc.Restricted(); quotas && cfg.TrustedUserHeader == "" {
		log.Warn("team_members est posé sans TRUSTED_USER_HEADER : l'identité est déclarée par X-Actor, pas prouvée")
	}

	if *transport == "stdio" {
		server := mcpserver.New(svc, mcpserver.Options{Version: version, Actor: "client-mcp", ExposeConfirm: cfg.MCPExposeConfirm})
		return mcpserver.ServeStdio(ctx, server)
	}
	if *transport != "http" {
		return fmt.Errorf("transport inconnu : %s", *transport)
	}

	mcpHandler := mcpserver.HTTPHandler(svc, mcpserver.Options{Version: version, Actor: "client-mcp", ExposeConfirm: cfg.MCPExposeConfirm})
	handler := httpapi.New(svc, httpapi.Options{
		Token:         cfg.APIToken,
		Identity:      httpapi.Identity{TrustedHeader: cfg.TrustedUserHeader, Required: cfg.RequireUser},
		MaxBodyBytes:  cfg.MaxRequestBytes,
		RatePerMinute: cfg.RatePerMinute,
		RateBurst:     cfg.RateBurst,
		Ready:         svc.Ready,
		Build:         httpapi.Build{Version: version, Commit: commit, Date: date},
		Log:           log,
		Observer:      m,
		Metrics:       m.Handler(),
		MCP:           mcpHandler,
		Teams:         svc.TeamsOf,
	})
	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}
	log.Info("service démarré", "addr", listener.Addr().String(), "kube_mode", cfg.KubeMode, "dry_run", cfg.DryRun,
		"backups", svc.BackupsEnabled(), "tools", len(svc.Tools()), "version", version, "commit", commit,
		"trusted_user_header", cfg.TrustedUserHeader, "require_user", cfg.RequireUser)
	return run(ctx, listener, handler, cfg.ShutdownGrace, log)
}

// run serves until the context ends (SIGTERM, Ctrl-C), then stops cleanly:
// no new connection, and the requests in flight get grace to finish.
func run(ctx context.Context, listener net.Listener, handler http.Handler, grace time.Duration, log *slog.Logger) error {
	server := &http.Server{
		Handler: handler,
		// Bounds on a connection: a slow or silent client cannot hold one.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      90 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	stopped := make(chan error, 1)
	go func() {
		<-ctx.Done()
		log.Info("arrêt demandé : les requêtes en cours se terminent", "grace_seconds", grace.Seconds())
		shutdown, cancel := context.WithTimeout(context.Background(), grace)
		defer cancel()
		stopped <- server.Shutdown(shutdown)
	}()
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	if err := <-stopped; err != nil {
		log.Warn("arrêt forcé : des requêtes n'ont pas fini à temps", "error", err.Error())
		return server.Close()
	}
	log.Info("service arrêté proprement")
	return nil
}

func planner(cfg *config.Config) agent.Planner {
	if cfg.LLMMode == "live" {
		return agent.LLM{BaseURL: cfg.LLMBaseURL, Model: cfg.LLMModel, APIKey: cfg.LLMAPIKey}
	}
	return agent.Mock{}
}

func ask(ctx context.Context, args []string) error {
	url := os.Getenv("DBAAS_URL")
	if url == "" {
		url = "http://localhost:18081"
	}
	actor := "cli"
	yes := false
	var words []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--yes" || a == "-y":
			yes = true
		case strings.HasPrefix(a, "--url="):
			url = strings.TrimPrefix(a, "--url=")
		case strings.HasPrefix(a, "--actor="):
			actor = strings.TrimPrefix(a, "--actor=")
		case (a == "--url" || a == "--actor") && i+1 < len(args):
			i++
			if a == "--url" {
				url = args[i]
			} else {
				actor = args[i]
			}
		case strings.HasPrefix(a, "-"):
			return fmt.Errorf("option inconnue : %s (options : --yes, --url, --actor)", a)
		default:
			words = append(words, a)
		}
	}
	request := strings.TrimSpace(strings.Join(words, " "))
	if request == "" {
		return errors.New(`donnez une demande, par exemple : dbaas-agent ask "quel est le quota de l'équipe paiement ?"`)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	runner := agent.Runner{
		Backend: agent.Remote{BaseURL: url, Actor: actor, Token: cfg.APIToken},
		Planner: planner(cfg),
		Out:     os.Stdout,
		Approve: approver(yes, os.Stdin, os.Stdout),
	}
	_, err = runner.Run(ctx, request)
	return err
}

// approver returns the function that asks the human. With --yes every
// question is answered yes. Otherwise the answer is read from in: "o" or
// "oui" means yes, anything else, or no input at all, means no.
func approver(yes bool, in io.Reader, out io.Writer) func(string) bool {
	reader := bufio.NewReader(in)
	return func(question string) bool {
		if yes {
			return true
		}
		fmt.Fprintf(out, "%s [o/N] ", question)
		line, _ := reader.ReadString('\n')
		answer := strings.ToLower(strings.TrimSpace(line))
		if !strings.HasSuffix(line, "\n") {
			// No terminal or end of input: finish the prompt line.
			fmt.Fprintln(out)
		}
		return answer == "o" || answer == "oui" || answer == "y" || answer == "yes"
	}
}
