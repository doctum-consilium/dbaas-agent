// Package core is the heart of the service. The HTTP API, the MCP server
// and the agent all end up in Service.Call, so every guardrail lives here
// and nowhere else.
package core

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/doctum-consilium/dbaas-agent/internal/cluster"
	"github.com/doctum-consilium/dbaas-agent/internal/guard"
	"github.com/doctum-consilium/dbaas-agent/internal/quota"
)

// Refusal codes. They are stable: clients and tests rely on them.
const (
	CodeUnknownTool      = "outil_inconnu"
	CodeInvalidArguments = "arguments_invalides"
	CodeUnknownTeam      = "equipe_inconnue"
	CodeQuotaExceeded    = "quota_depasse"
	CodeNotFound         = "introuvable"
	CodeAlreadyExists    = "existe_deja"
	CodeNotManaged       = "non_gere"
	CodeInUse            = "encore_utilise"
	CodeUnsupported      = "non_disponible"
	// CodeNotConfigured: the tool exists but this installation was set up
	// without what it needs (an object store for backups).
	CodeNotConfigured = "non_configure"
	// CodeLimitExceeded: over the limits of one instance, set by the
	// administrator of the platform.
	CodeLimitExceeded = "plafond_depasse"
	// CodeNamespaceNotReady: the team namespace has no ResourceQuota.
	CodeNamespaceNotReady = "namespace_non_prepare"
	// CodeForbiddenTeam: the user is not a member of the team.
	CodeForbiddenTeam  = "equipe_interdite"
	CodeTokenInvalid   = "jeton_invalide"
	CodeTokenExpired   = "jeton_expire"
	CodeClusterRefused = "refus_du_cluster"
	CodeInternal       = "erreur_interne"
)

// Error is a refusal with a stable code and a message for a human.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return "[" + e.Code + "] " + e.Message }

func refuse(code, format string, a ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, a...)}
}

// Statuses of a Result.
const (
	StatusOK                   = "ok"
	StatusConfirmationRequired = "confirmation_requise"
	StatusDryRun               = "dry_run"
)

// Result is the answer to a tool call.
type Result struct {
	Tool    string         `json:"tool"`
	Status  string         `json:"status"`
	Message string         `json:"message"`
	Data    map[string]any `json:"data,omitempty"`
	Plan    *Plan          `json:"plan,omitempty"`
	AuditID string         `json:"audit_id"`
}

// Plan describes an action that has not been executed yet.
type Plan struct {
	Summary  string         `json:"summary"`
	Before   map[string]any `json:"before,omitempty"`
	After    map[string]any `json:"after,omitempty"`
	Warnings []string       `json:"warnings,omitempty"`
	// DryRun tells how the plan was checked against the cluster.
	DryRun      string `json:"dry_run"`
	Fingerprint string `json:"fingerprint"`
	// Token releases the action through confirm_action.
	Token            string `json:"token"`
	ExpiresInSeconds int    `json:"expires_in_seconds"`
}

// action is what a write tool prepares: everything is read and checked,
// nothing is written. apply does the writes; with dryRun it asks the API
// server to validate them without persisting anything.
type action struct {
	team string
	// intent says what will be done, summary what has been done.
	intent   string
	summary  string
	before   map[string]any
	after    map[string]any
	warnings []string
	// confirm is true when the action is destructive or irreversible.
	confirm bool
	apply   func(ctx context.Context, dryRun bool) (map[string]any, error)
}

// Observer receives the events that become metrics.
type Observer interface {
	ToolCall(tool, outcome string)
	QuotaRefusal(team, resource string)
}

type noObserver struct{}

func (noObserver) ToolCall(string, string)     {}
func (noObserver) QuotaRefusal(string, string) {}

// BackupConfig describes the object store that receives backups.
// The credentials stay in a Secret that the service never reads: it only
// writes the Secret's name in the Cluster, and the operator reads it.
type BackupConfig struct {
	// DestinationPath is the bucket, for example s3://dbaas-backups.
	DestinationPath string
	// EndpointURL is set for an S3-compatible store such as MinIO.
	EndpointURL string
	// CredentialsSecret is the name of a Secret present in every team
	// namespace, with the keys ACCESS_KEY_ID and ACCESS_SECRET_KEY.
	CredentialsSecret string
}

// Enabled tells whether backups can be taken.
func (b BackupConfig) Enabled() bool {
	return b.DestinationPath != "" && b.CredentialsSecret != ""
}

// Options configures a Service.
type Options struct {
	Quotas *quota.Config
	Audit  *guard.Audit
	// DryRun blocks every write, even a confirmed one.
	DryRun bool
	// ConfirmationTTL is the lifetime of a token. Default: 5 minutes.
	ConfirmationTTL time.Duration
	Backup          BackupConfig
	// PostgresImage overrides the operator's default image when set.
	PostgresImage string
	// Platform is where instances run and how big they may get.
	Platform Platform
	Observer Observer
	Now      func() time.Time
}

// Service runs tools against a cluster, behind the guardrails.
type Service struct {
	gw       cluster.Gateway
	opts     Options
	tools    []tool
	byName   map[string]tool
	confirms *guard.Confirmations
	audit    *guard.Audit
	observer Observer
	now      func() time.Time
	// writes serialises the writes: between the quota check and the
	// creation, no other request can take the same room.
	writes sync.Mutex
}

// New builds a Service.
func New(gw cluster.Gateway, opts Options) (*Service, error) {
	if opts.Quotas == nil {
		return nil, errors.New("des quotas sont obligatoires : ils déclarent les équipes servies")
	}
	if opts.ConfirmationTTL <= 0 {
		opts.ConfirmationTTL = 5 * time.Minute
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Audit == nil {
		opts.Audit = guard.NewAudit(opts.Now)
	}
	if opts.Observer == nil {
		opts.Observer = noObserver{}
	}
	opts.Platform = opts.Platform.withDefaults()
	if err := opts.Platform.Validate(); err != nil {
		return nil, err
	}
	s := &Service{
		gw:       gw,
		opts:     opts,
		tools:    registry(),
		byName:   map[string]tool{},
		confirms: guard.NewConfirmations(opts.ConfirmationTTL, opts.Now),
		audit:    opts.Audit,
		observer: opts.Observer,
		now:      opts.Now,
	}
	for _, t := range s.tools {
		s.byName[t.Name] = t
	}
	return s, nil
}

// NotConfigured is what a backup tool answers on an installation without
// an object store.
const NotConfigured = "non configuré sur cette installation"

// Tools returns the allowlist, in a stable order. A tool this installation
// cannot serve stays in the list, marked: a client sees why it is refused.
func (s *Service) Tools() []ToolSpec {
	out := make([]ToolSpec, 0, len(s.tools))
	for _, t := range s.tools {
		spec := t.ToolSpec
		if t.needsBackups && !s.opts.Backup.Enabled() {
			spec.Unavailable = NotConfigured + " : aucun stockage objet"
			spec.Description = "[" + NotConfigured + "] " + spec.Description
		}
		out = append(out, spec)
	}
	return out
}

// Restricted tells whether users are bound to teams by team_members.
func (s *Service) Restricted() bool { return s.opts.Quotas.Restricted() }

// TeamsOf returns the declared teams the user may act for, sorted. It is
// what Call would accept as "team" for that user: without team_members,
// every declared team.
func (s *Service) TeamsOf(user string) []string {
	out := []string{}
	for _, team := range s.opts.Quotas.TeamNames() {
		if s.opts.Quotas.Allows(user, team) {
			out = append(out, team)
		}
	}
	return out
}

// BackupsEnabled tells whether an object store is configured.
func (s *Service) BackupsEnabled() bool { return s.opts.Backup.Enabled() }

// Ready tells whether the service can do its work: the Kubernetes API
// answers and serves the CloudNativePG resources.
func (s *Service) Ready(ctx context.Context) error {
	ok, err := s.gw.Supports(ctx, cluster.KindCluster)
	if err != nil {
		return fmt.Errorf("API Kubernetes injoignable : %w", err)
	}
	if !ok {
		return errors.New("les CRD de CloudNativePG ne sont pas installées")
	}
	return nil
}

// Limits returns the limits of each declared team, for the metrics.
func (s *Service) Limits() []TeamUsage {
	var out []TeamUsage
	for _, team := range s.opts.Quotas.TeamNames() {
		if l, err := s.opts.Quotas.LimitsOf(team); err == nil {
			out = append(out, TeamUsage{team, l})
		}
	}
	return out
}

// PendingConfirmations returns the number of plans waiting for a human.
func (s *Service) PendingConfirmations() int { return s.confirms.Count() }

// DryRun tells whether the service is in dry-run mode.
func (s *Service) DryRun() bool { return s.opts.DryRun }

type actorKey struct{}

// WithActor records who is calling. The value ends up in the audit log.
func WithActor(ctx context.Context, actor string) context.Context {
	return context.WithValue(ctx, actorKey{}, actor)
}

// Anonymous is the name of a caller who gave none.
const Anonymous = "anonyme"

// ActorOf returns who is calling, Anonymous when nobody said.
func ActorOf(ctx context.Context) string { return actorOf(ctx) }

func actorOf(ctx context.Context) string {
	if a, ok := ctx.Value(actorKey{}).(string); ok && a != "" {
		return a
	}
	return Anonymous
}

// Call runs one tool. It is the only entry point: allowlist, validation,
// team check, quota, dry run, confirmation and audit all happen here.
func (s *Service) Call(ctx context.Context, name string, raw map[string]any) (*Result, error) {
	start := s.now()
	entry := guard.Entry{Actor: actorOf(ctx), Tool: name, Args: raw}
	if team, ok := raw["team"].(string); ok {
		entry.Team = team
	}

	res, err := s.dispatch(ctx, name, raw, &entry)

	entry.DurationMs = s.now().Sub(start).Milliseconds()
	if err != nil {
		e := asError(err)
		entry.Outcome = guard.OutcomeRefused
		if e.Code == CodeInternal || e.Code == CodeClusterRefused {
			entry.Outcome = guard.OutcomeError
		}
		entry.Code, entry.Error = e.Code, e.Message
		var exceeded *quota.Exceeded
		if errors.As(err, &exceeded) {
			s.observer.QuotaRefusal(exceeded.Team, exceeded.Resource)
		}
		s.audit.Record(entry)
		s.observer.ToolCall(entry.Tool, entry.Outcome)
		return nil, e
	}
	res.AuditID = s.audit.Record(entry)
	s.observer.ToolCall(entry.Tool, entry.Outcome)
	return res, nil
}

func (s *Service) dispatch(ctx context.Context, name string, raw map[string]any, entry *guard.Entry) (*Result, error) {
	// Guardrail 1: the allowlist.
	t, ok := s.byName[name]
	if !ok {
		return nil, refuse(CodeUnknownTool, "l'outil « %s » n'est pas dans la liste blanche", name)
	}
	args, err := ValidateArgs(t.ToolSpec, raw)
	if err != nil {
		return nil, err
	}

	confirmed := false
	if name == ConfirmTool {
		// Guardrail 3: the token gives back the action stored by the
		// server. What the caller says now is ignored.
		pending, err := s.confirms.Redeem(args.String("token"))
		switch {
		case errors.Is(err, guard.ErrTokenExpired):
			return nil, refuse(CodeTokenExpired, "ce jeton a expiré : redemandez un plan")
		case err != nil:
			return nil, refuse(CodeTokenInvalid, "jeton inconnu ou déjà utilisé")
		}
		t = s.byName[pending.Tool]
		args = Args(pending.Args)
		confirmed = true
		entry.Tool, entry.Args, entry.Confirmed = pending.Tool, pending.Args, true
		entry.Fingerprint = pending.Fingerprint
		entry.Team = args.String("team")
	}

	team := args.String("team")
	if team != "" && !s.opts.Quotas.Has(team) {
		return nil, refuse(CodeUnknownTeam, "l'équipe « %s » n'est pas déclarée dans les quotas", team)
	}
	// A user acts only for their teams. A confirmation is checked against
	// the team of the stored action, not against what the caller says.
	if q := s.opts.Quotas; q.Restricted() {
		actor := actorOf(ctx)
		switch {
		case team != "" && !q.Allows(actor, team):
			return nil, refuse(CodeForbiddenTeam, "« %s » n'est pas membre de l'équipe « %s »", actor, team)
		case team == "" && !q.Allows(actor, quota.AllTeams):
			return nil, refuse(CodeForbiddenTeam, "« %s » n'agit que pour ses équipes : précisez « team »", actor)
		}
	}
	if t.needsBackups {
		if err := s.requireBackups(); err != nil {
			return nil, err
		}
	}

	if t.read != nil {
		data, err := t.read(ctx, s, args)
		if err != nil {
			return nil, err
		}
		entry.Outcome = guard.OutcomeOK
		return &Result{Tool: t.Name, Status: StatusOK, Message: "Lecture faite.", Data: data}, nil
	}

	s.writes.Lock()
	defer s.writes.Unlock()

	// A write. First read and check everything, without writing.
	act, err := t.prepare(ctx, s, args)
	if err != nil {
		return nil, err
	}
	entry.Before = act.before

	// Guardrail 5a: the API server validates the change with dryRun=All.
	if _, err := act.apply(ctx, true); err != nil {
		e := asError(err)
		e.Message = "essai à blanc refusé par Kubernetes : " + e.Message
		return nil, e
	}

	// Guardrail 3: a destructive action stops here until a human confirms.
	if act.confirm && !confirmed {
		token, pending, err := s.confirms.Issue(t.Name, args, actorOf(ctx))
		if err != nil {
			return nil, refuse(CodeInternal, "impossible de créer un jeton : %s", err.Error())
		}
		entry.Outcome = guard.OutcomePlan
		entry.Fingerprint = pending.Fingerprint
		return &Result{
			Tool:    t.Name,
			Status:  StatusConfirmationRequired,
			Message: "Rien n'a été modifié. Cette action demande une confirmation : relisez le plan, puis appelez confirm_action avec le jeton.",
			Plan: &Plan{
				Summary:          act.intent,
				Before:           act.before,
				After:            act.after,
				Warnings:         act.warnings,
				DryRun:           "accepté par Kubernetes (dryRun=All)",
				Fingerprint:      pending.Fingerprint,
				Token:            token,
				ExpiresInSeconds: int(s.confirms.TTL().Seconds()),
			},
		}, nil
	}

	// Guardrail 5b: in dry-run mode nothing is written, even confirmed.
	if s.opts.DryRun {
		entry.Outcome = guard.OutcomeDryRun
		return &Result{
			Tool:    t.Name,
			Status:  StatusDryRun,
			Message: "Mode dry-run : l'action a été validée par Kubernetes mais rien n'a été écrit. Action prévue : " + act.intent,
			Data:    map[string]any{"before": act.before, "after": act.after},
		}, nil
	}

	data, err := act.apply(ctx, false)
	if err != nil {
		return nil, err
	}
	entry.Outcome = guard.OutcomeOK
	return &Result{Tool: t.Name, Status: StatusOK, Message: act.summary, Data: data}, nil
}

// asError turns any error into a coded refusal.
func asError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return &Error{Code: e.Code, Message: e.Message}
	}
	var exceeded *quota.Exceeded
	switch {
	case errors.As(err, &exceeded):
		return &Error{Code: CodeQuotaExceeded, Message: exceeded.Error()}
	case errors.Is(err, cluster.ErrNotFound):
		return &Error{Code: CodeNotFound, Message: err.Error()}
	case errors.Is(err, cluster.ErrAlreadyExists):
		return &Error{Code: CodeAlreadyExists, Message: err.Error()}
	case errors.Is(err, cluster.ErrForbidden), errors.Is(err, cluster.ErrInvalid), errors.Is(err, cluster.ErrConflict):
		return &Error{Code: CodeClusterRefused, Message: err.Error()}
	}
	return &Error{Code: CodeInternal, Message: err.Error()}
}
