// Package httpapi exposes the service over HTTP and JSON.
//
// Every route is a thin wrapper around one tool of the allowlist: the
// handler builds the arguments and calls core.Service.Call. No route has
// logic of its own, so the API cannot do anything the allowlist forbids.
package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/doctum-consilium/dbaas-agent/internal/core"
)

// Caller is the part of core.Service the API needs.
type Caller interface {
	Tools() []core.ToolSpec
	Call(ctx context.Context, tool string, args map[string]any) (*core.Result, error)
}

// Route maps an HTTP method and path to a tool. Path values and, for GET,
// query values become arguments.
type Route struct {
	Pattern string
	Tool    string
}

const instancePath = "/v1/teams/{team}/instances/{instance}"

// Routes is the REST face of the allowlist.
var Routes = []Route{
	{"GET /v1/teams/{team}/quota", "get_quota"},
	{"GET /v1/teams/{team}/instances", "list_instances"},
	{"POST /v1/teams/{team}/instances", "create_instance"},
	{"GET " + instancePath, "get_instance"},
	{"PATCH " + instancePath, "resize_instance"},
	{"DELETE " + instancePath, "delete_instance"},
	{"POST " + instancePath + "/users", "create_user"},
	{"DELETE " + instancePath + "/users/{user}", "delete_user"},
	{"POST " + instancePath + "/databases", "create_database"},
	{"DELETE " + instancePath + "/databases/{database}", "delete_database"},
	{"GET " + instancePath + "/backups", "list_backups"},
	{"POST " + instancePath + "/backups", "backup_instance"},
	{"POST /v1/teams/{team}/restores", "restore_instance"},
	{"GET /v1/audit", "read_audit_log"},
	{"POST /v1/confirm", core.ConfirmTool},
}

// Options configures the handler.
type Options struct {
	// Token, when set, is required as "Authorization: Bearer <token>" on
	// every route except /healthz, /readyz, /version and /metrics.
	Token string
	// Identity says where the user of a request is read.
	Identity Identity
	// MaxBodyBytes bounds the body of a request. Default: 64 KiB.
	MaxBodyBytes int64
	// RatePerMinute and RateBurst bound the requests of one user on /v1
	// and /mcp. RatePerMinute = 0: no limit.
	RatePerMinute int
	RateBurst     int
	// Ready tells whether the service can work: /readyz answers 503 when
	// it returns an error. Optional: always ready.
	Ready func(context.Context) error
	// Build is what /version answers.
	Build Build
	// Log receives one line per request. Optional.
	Log *slog.Logger
	// Observer receives the measures. Optional.
	Observer Observer
	// Metrics serves /metrics. Optional.
	Metrics http.Handler
	// MCP serves /mcp. Optional.
	MCP http.Handler
	// Teams lists the teams a user may act for: what /v1/me answers, and
	// what the web console offers. Optional: no team listed.
	Teams func(user string) []string
}

// New builds the HTTP handler of the service.
func New(svc Caller, opts Options) http.Handler {
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = 64 << 10
	}
	if opts.Observer == nil {
		opts.Observer = noObserver{}
	}
	mux := http.NewServeMux()
	// Alive: the process answers. Nothing else is checked, so that a
	// cluster in trouble does not get the pod restarted in a loop.
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	// Ready: the Kubernetes API answers and serves CloudNativePG.
	ready := &readiness{check: opts.Ready, ttl: 10 * time.Second}
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if opts.Ready != nil {
			if err := ready.get(r.Context()); err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "indisponible", "reason": err.Error()})
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, opts.Build)
	})
	if opts.Metrics != nil {
		mux.Handle("GET /metrics", opts.Metrics)
	}

	specs := map[string]core.ToolSpec{}
	for _, t := range svc.Tools() {
		specs[t.Name] = t
	}

	api := http.NewServeMux()
	api.HandleFunc("GET /v1/tools", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"tools": svc.Tools()})
	})
	// The generic route: any tool of the allowlist, by name.
	api.HandleFunc("POST /v1/tools/{tool}", func(w http.ResponseWriter, r *http.Request) {
		args, err := readBody(r)
		if err != nil {
			writeError(w, err)
			return
		}
		respond(w, r, svc, r.PathValue("tool"), args)
	})
	for _, route := range Routes {
		spec, ok := specs[route.Tool]
		if !ok {
			// A route to a tool outside the allowlist is a programming
			// error: fail at start, not at the first request.
			panic("httpapi: route vers un outil hors liste blanche : " + route.Tool)
		}
		api.HandleFunc(route.Pattern, func(w http.ResponseWriter, r *http.Request) {
			args := map[string]any{}
			if r.Method == http.MethodGet {
				for name, values := range r.URL.Query() {
					args[name] = queryValue(spec, name, values[0])
				}
			} else if r.Method != http.MethodDelete {
				var err error
				if args, err = readBody(r); err != nil {
					writeError(w, err)
					return
				}
			}
			for _, name := range pathNames(route.Pattern) {
				args[name] = r.PathValue(name)
			}
			respond(w, r, svc, spec.Name, args)
		})
	}
	if opts.MCP != nil {
		api.Handle("/mcp", opts.MCP)
	}
	// Who the service takes the caller for, and the teams it would accept
	// from them. A convenience for a client: the check stays in Call.
	api.HandleFunc("GET /v1/me", func(w http.ResponseWriter, r *http.Request) {
		user, teams := core.ActorOf(r.Context()), []string{}
		if opts.Teams != nil {
			teams = opts.Teams(user)
		}
		writeJSON(w, http.StatusOK, map[string]any{"user": user, "teams": teams})
	})
	// The web console: static files behind the same guards as the API.
	mountConsole(api)
	// Outermost first: size, shared token, identity, then the rate of
	// that identity. A request refused early costs nothing behind.
	guarded := limited(opts.RatePerMinute, opts.RateBurst, opts.Observer, api)
	guarded = identify(opts.Identity, guarded)
	guarded = authenticate(opts.Token, guarded)
	mux.Handle("/", sized(opts.MaxBodyBytes, guarded))
	return logged(opts.Log, opts.Observer, mux)
}

var pathName = regexp.MustCompile(`\{([a-z_]+)\}`)

func pathNames(pattern string) []string {
	var names []string
	for _, m := range pathName.FindAllStringSubmatch(pattern, -1) {
		names = append(names, m[1])
	}
	return names
}

// queryValue converts a query string to the type the tool expects.
func queryValue(spec core.ToolSpec, name, value string) any {
	for _, p := range spec.Params {
		if p.Name == name && p.Type == "integer" {
			if n, err := strconv.Atoi(value); err == nil {
				return float64(n)
			}
		}
	}
	return value
}

func readBody(r *http.Request) (map[string]any, error) {
	// The body is already bounded by the sized middleware.
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, &core.Error{Code: CodeTooLarge, Message: "corps de requête trop gros (" + strconv.FormatInt(tooLarge.Limit, 10) + " octets au plus)"}
		}
		return nil, &core.Error{Code: core.CodeInvalidArguments, Message: "corps de requête illisible"}
	}
	args := map[string]any{}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return args, nil
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, &core.Error{Code: core.CodeInvalidArguments, Message: "le corps doit être un objet JSON"}
	}
	return args, nil
}

func respond(w http.ResponseWriter, r *http.Request, svc Caller, tool string, args map[string]any) {
	// The identity middleware has put the user in the context.
	res, err := svc.Call(r.Context(), tool, args)
	if err != nil {
		writeError(w, err)
		return
	}
	status := http.StatusOK
	if res.Status == core.StatusConfirmationRequired {
		status = http.StatusAccepted
	}
	writeJSON(w, status, res)
}

// statusOf maps a refusal code to an HTTP status.
var statusOf = map[string]int{
	core.CodeUnknownTool:      http.StatusNotFound,
	core.CodeInvalidArguments: http.StatusBadRequest,
	core.CodeUnknownTeam:      http.StatusForbidden,
	core.CodeQuotaExceeded:    http.StatusForbidden,
	core.CodeNotFound:         http.StatusNotFound,
	core.CodeAlreadyExists:    http.StatusConflict,
	core.CodeInUse:            http.StatusConflict,
	core.CodeNotManaged:       http.StatusForbidden,
	core.CodeUnsupported:      http.StatusNotImplemented,
	core.CodeNotConfigured:    http.StatusNotImplemented,
	core.CodeLimitExceeded:    http.StatusForbidden,
	core.CodeForbiddenTeam:    http.StatusForbidden,
	// The namespace is not ready: for the administrator to fix, not the caller.
	core.CodeNamespaceNotReady: http.StatusConflict,
	core.CodeTokenInvalid:      http.StatusForbidden,
	core.CodeTokenExpired:      http.StatusGone,
	core.CodeClusterRefused:    http.StatusUnprocessableEntity,
	core.CodeInternal:          http.StatusInternalServerError,
	CodeTooLarge:               http.StatusRequestEntityTooLarge,
}

func writeError(w http.ResponseWriter, err error) {
	var e *core.Error
	if !errors.As(err, &e) {
		e = &core.Error{Code: core.CodeInternal, Message: err.Error()}
	}
	status, ok := statusOf[e.Code]
	if !ok {
		status = http.StatusInternalServerError
	}
	writeJSON(w, status, map[string]any{"error": e})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(body)
}

func authenticate(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := []byte(r.Header.Get("Authorization"))
		if subtle.ConstantTimeCompare(got, want) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": core.Error{Code: CodeUnauthenticated, Message: "jeton d'API absent ou invalide"}})
			return
		}
		next.ServeHTTP(w, r)
	})
}
