package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/doctum-consilium/dbaas-agent/internal/core"
)

// Observer receives what the HTTP layer measures.
type Observer interface {
	HTTPRequest(status int, duration time.Duration)
	RateLimited()
}

type noObserver struct{}

func (noObserver) HTTPRequest(int, time.Duration) {}
func (noObserver) RateLimited()                   {}

// Build is what /version answers. The values come from the linker.
type Build struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Date    string `json:"date"`
}

// trace is what the request log learns while the request runs.
type trace struct {
	user string
}

type traceKey struct{}

// status records the status code of an answer.
type status struct {
	http.ResponseWriter
	code  int
	bytes int
}

func (s *status) WriteHeader(code int) {
	if s.code == 0 {
		s.code = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *status) Write(b []byte) (int, error) {
	if s.code == 0 {
		s.code = http.StatusOK
	}
	n, err := s.ResponseWriter.Write(b)
	s.bytes += n
	return n, err
}

// Flush lets the MCP handler stream.
func (s *status) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *status) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// quiet lists the paths asked every few seconds by the kubelet and by
// Prometheus: they are counted, not logged.
var quiet = map[string]bool{"/healthz": true, "/readyz": true, "/metrics": true}

// logged writes one JSON line per request: method, path, status, duration
// and user. Never a header, a query string or a body: this is where a
// token or a password would be.
func logged(log *slog.Logger, obs Observer, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		tr := &trace{}
		rec := &status{ResponseWriter: w}
		next.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), traceKey{}, tr)))
		if rec.code == 0 {
			rec.code = http.StatusOK
		}
		elapsed := time.Since(start)
		obs.HTTPRequest(rec.code, elapsed)
		if log == nil || quiet[r.URL.Path] {
			return
		}
		log.Info("requête",
			"method", r.Method, "path", r.URL.Path, "status", rec.code,
			"duration_ms", elapsed.Milliseconds(), "bytes", rec.bytes, "user", tr.user)
	})
}

func clean(value string) string {
	out := strings.Map(func(c rune) rune {
		if c < 0x20 || c == 0x7f {
			return -1
		}
		return c
	}, strings.TrimSpace(value))
	if len(out) > 128 {
		out = out[:128]
	}
	return out
}

// Identity says who calls. With a trusted header (set by an authenticating
// proxy in front of the service), the user is what the proxy says, and
// X-Actor is ignored: a caller cannot rename itself. Without one, X-Actor
// is taken as a declaration, which proves nothing.
type Identity struct {
	// TrustedHeader is the header the proxy sets, for example
	// X-Auth-Request-Email.
	TrustedHeader string
	// Required refuses a request without identity.
	Required bool
}

// Of returns the user of a request, "" when it carries none.
func (i Identity) Of(r *http.Request) string {
	if i.TrustedHeader != "" {
		return clean(r.Header.Get(i.TrustedHeader))
	}
	return clean(r.Header.Get("X-Actor"))
}

// identify puts the user in the context, for the audit log and for the
// check of team membership. With Required, no identity means 401.
func identify(id Identity, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := id.Of(r)
		if user == "" {
			if id.Required {
				header := id.TrustedHeader
				if header == "" {
					header = "X-Actor"
				}
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": core.Error{Code: CodeUnauthenticated, Message: "identité absente : l'en-tête " + header + " est exigé"}})
				return
			}
			user = core.Anonymous
		}
		if tr, ok := r.Context().Value(traceKey{}).(*trace); ok {
			tr.user = user
		}
		next.ServeHTTP(w, r.WithContext(core.WithActor(r.Context(), user)))
	})
}

// Codes of the refusals decided before the core is reached.
const (
	CodeUnauthenticated = "non_authentifie"
	CodeTooManyRequests = "trop_de_requetes"
	CodeTooLarge        = "requete_trop_grosse"
)

// limiter holds one token bucket per user.
type limiter struct {
	mu      sync.Mutex
	perSec  rate.Limit
	burst   int
	buckets map[string]*rate.Limiter
}

// maxBuckets bounds the memory of the limiter: past it, the buckets are
// dropped and refilled. A flood of invented names cannot grow the map.
const maxBuckets = 10000

func (l *limiter) allow(user string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[user]
	if !ok {
		if len(l.buckets) >= maxBuckets {
			l.buckets = map[string]*rate.Limiter{}
		}
		b = rate.NewLimiter(l.perSec, l.burst)
		l.buckets[user] = b
	}
	return b.Allow()
}

// limited refuses with 429 a user who sends more than perMinute requests
// per minute, after a burst. perMinute = 0 turns the limit off.
func limited(perMinute, burst int, obs Observer, next http.Handler) http.Handler {
	if perMinute <= 0 {
		return next
	}
	if burst < 1 {
		burst = 1
	}
	l := &limiter{perSec: rate.Limit(float64(perMinute) / 60), burst: burst, buckets: map[string]*rate.Limiter{}}
	wait := strconv.Itoa(60/perMinute + 1)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !l.allow(core.ActorOf(r.Context())) {
			obs.RateLimited()
			w.Header().Set("Retry-After", wait)
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": core.Error{Code: CodeTooManyRequests, Message: "trop de requêtes : réessayez dans quelques secondes"}})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// sized bounds the body of every request, whatever reads it.
func sized(max int64, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > max {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": core.Error{Code: CodeTooLarge, Message: "corps de requête trop gros (" + strconv.FormatInt(max, 10) + " octets au plus)"}})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, max)
		next.ServeHTTP(w, r)
	})
}

// readiness caches the answer of a check: the kubelet asks every few
// seconds, and each real check is a call to the Kubernetes API.
type readiness struct {
	mu    sync.Mutex
	check func(context.Context) error
	ttl   time.Duration
	at    time.Time
	err   error
}

func (r *readiness) get(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.at.IsZero() || time.Since(r.at) > r.ttl {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		r.err, r.at = r.check(ctx), time.Now()
	}
	return r.err
}
