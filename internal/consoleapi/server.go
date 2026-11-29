// Package consoleapi is the read API the product console (allowra-console)
// calls: OIDC bearer tokens, four roles, and a tenant on every query. It runs
// as its own process (`agentgate console-api`) next to the gateway and reads
// the same database, in read-only transactions. The API is described in
// api/console-v1.yaml; a test keeps the two in step.
package consoleapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ws4charlie/agent-gate/internal/money"
)

// Config is how the API is started.
type Config struct {
	Verifier  *Verifier
	RoleClaim string // default "roles"; Keycloak's realm_access.roles is always a fallback
	// RolePrefix, when set, is the exact prefix a role entry must carry
	// ("console-" → console-operator is Operator); entries without it are
	// ignored. Empty: the bare names admin, operator, approver, viewer.
	RolePrefix  string
	TenantClaim string   // default "org"
	Tenants     Tenants  // tenant id -> account ids
	Origins     []string // console origins allowed by CORS, exact match
	// LowBalance raises an alert for an account whose available balance is
	// below it; 0: no low-balance alert.
	LowBalance money.Nanos
	// VaultConfigured says the gateway signs through QuorumVault (its
	// AG_VAULT_URL is set); VaultCertFile is the client certificate it uses,
	// read only for its expiry. Both are optional.
	VaultConfigured bool
	VaultCertFile   string
	// Wallet is Gate's own wallet, read from the chain (GET /wallet and the
	// overview's low_balance alert); nil: /wallet answers 503 not_configured.
	Wallet *WalletConfig
	// WalletTenants are the tenants that see Gate's wallet (GET /wallet and
	// its overview alert): the platform's own, never a customer. Gate's
	// pooled wallet is the operator's float; its balance and address show
	// every tenant's spend and payees. Empty: no tenant sees it.
	WalletTenants []string
	Log           *slog.Logger
}

type Server struct {
	cfg    Config
	wallet *walletReader // nil without Config.Wallet
	pool   *pgxpool.Pool // read-only transactions: every read
	wpool  *pgxpool.Pool // read-write: used only by the write path (write.go)
	now    func() time.Time
	// requester finds who caused an approval (separation of duties); nil
	// is requesterOf. Tests set it.
	requester requesterFunc
	// afterCommit, when set (tests only), runs after a write's commit
	// succeeds and its error is returned as the commit's.
	afterCommit func() error

	refusedMu   sync.Mutex
	refused     int       // tokens refused since the last summary line
	refusedLast time.Time // when the last summary line was written
}

// refusalSummary is how often a refused-token summary is logged at Info.
const refusalSummary = time.Minute

// noteRefusal logs a refused token: the reason at Debug (never the token),
// and at Info at most one line a minute with the count, so a client
// replaying a bad token cannot flood the log.
func (s *Server) noteRefusal(err error) {
	s.cfg.Log.Debug("console-api: token refused", "reason", err)
	s.refusedMu.Lock()
	defer s.refusedMu.Unlock()
	s.refused++
	now := s.now()
	if now.Sub(s.refusedLast) < refusalSummary {
		return
	}
	s.cfg.Log.Info("console-api: tokens refused", "count", s.refused, "window", refusalSummary.String(), "last_reason", err)
	s.refused, s.refusedLast = 0, now
}

// New takes two pools: pool for reads (read-only sessions, ConfigurePool) and
// wpool for writes (ConfigureWritePool). wpool may be nil: then the write
// endpoints answer 503 and the API is read-only, as before U3a.
func New(cfg Config, pool, wpool *pgxpool.Pool) (*Server, error) {
	if cfg.Verifier == nil {
		return nil, errors.New("console-api: no token verifier")
	}
	if len(cfg.Tenants) == 0 {
		return nil, errors.New("console-api: no tenant is configured")
	}
	for _, o := range cfg.Origins {
		if o == "*" || o == "" || strings.HasSuffix(o, "/") || !(strings.HasPrefix(o, "https://") || isLoopbackHTTP(o+"/")) {
			return nil, errors.New("console-api: an allowed origin must be an exact https origin such as https://console.example.com (http only for localhost), not " + o)
		}
	}
	if cfg.RoleClaim == "" {
		cfg.RoleClaim = "roles"
	}
	if cfg.TenantClaim == "" {
		cfg.TenantClaim = "org"
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	cfg.RolePrefix = strings.TrimSpace(cfg.RolePrefix) // " console- " from an env file; "  " is no prefix
	if err := checkRolePrefix(cfg.RolePrefix); err != nil {
		return nil, err
	}
	// The role mapping in effect, once: a misnamed claim or prefix shows here
	// instead of as every user silently being a Viewer.
	var mapping []string
	for _, r := range knownRoles {
		mapping = append(mapping, cfg.RolePrefix+string(r)+"="+string(r))
	}
	cfg.Log.Info("console-api: role mapping", "claim", cfg.RoleClaim, "fallback_claim", "realm_access.roles",
		"prefix", cfg.RolePrefix, "roles", strings.Join(mapping, " "), "no_known_role", string(RoleViewer))
	seen := map[string]bool{}
	for _, t := range cfg.WalletTenants {
		if _, ok := cfg.Tenants[t]; !ok || seen[t] {
			return nil, errors.New("console-api: wallet tenant " + t + " is not in the tenants file, or is listed twice")
		}
		seen[t] = true
	}
	s := &Server{cfg: cfg, pool: pool, wpool: wpool, now: time.Now}
	if cfg.Wallet != nil {
		wc := *cfg.Wallet
		if err := wc.check(); err != nil {
			return nil, err
		}
		src, err := newRPCChain(wc)
		if err != nil {
			return nil, err
		}
		s.wallet = newWalletReader(wc, src, func() time.Time { return s.now() }, cfg.Log)
	}
	return s, nil
}

// Route is one API endpoint and the query parameters it takes; Routes is
// the list the OpenAPI spec must match. Any other query parameter is a 400.
type Route struct {
	Method, Path string
	Query        []string
}

type endpoint struct {
	Route
	min Role // the role the endpoint needs
	h   func(http.ResponseWriter, *http.Request, Principal)
}

func (s *Server) endpoints() []endpoint {
	get := func(p string, h func(http.ResponseWriter, *http.Request, Principal), query ...string) endpoint {
		return endpoint{Route{http.MethodGet, p, query}, RoleViewer, h}
	}
	// Writes need Operator (Admin also may); Viewer and Approver are refused.
	write := func(method, p string, h func(http.ResponseWriter, *http.Request, Principal)) endpoint {
		return endpoint{Route{method, p, nil}, RoleOperator, s.needWritePool(h)}
	}
	// Decisions need the Approver role; Admin does not imply it (as in Vault).
	decide := func(p string, h func(http.ResponseWriter, *http.Request, Principal)) endpoint {
		return endpoint{Route{http.MethodPost, p, nil}, RoleApprover, s.needWritePool(h)}
	}
	return []endpoint{
		get("/console/v1/me", s.handleMe),
		get("/console/v1/overview", s.handleOverview),
		get("/console/v1/agents", s.handleAgents),
		get("/console/v1/agents/{id}", s.handleAgent),
		get("/console/v1/payments", s.handlePayments, "rail", "outcome", "agent", "from", "to", "limit", "cursor"),
		get("/console/v1/policies", s.handlePolicies, "agent", "account"),
		get("/console/v1/vault/status", s.handleVaultStatus),
		get("/console/v1/wallet", s.handleWallet),
		get("/console/v1/approvals", s.handleApprovals, "status", "cursor"),
		get("/console/v1/approvals/{id}", s.handleApproval),
		write(http.MethodPost, "/console/v1/agents/{id}/kill", s.handleKill),
		write(http.MethodPost, "/console/v1/agents/{id}/resume", s.handleResume),
		write(http.MethodPatch, "/console/v1/agents/{id}", s.handleRename),
		write(http.MethodPut, "/console/v1/policies/agents/{id}", s.handleSetAgentPolicy),
		get("/console/v1/policies/accounts/{id}", s.handleAccountPolicy),
		write(http.MethodPut, "/console/v1/policies/accounts/{id}", s.handleSetAccountPolicy),
		decide("/console/v1/approvals/{id}/allow", s.handleAllow),
		decide("/console/v1/approvals/{id}/deny", s.handleDeny),
	}
}

// Routes lists every API endpoint.
func (s *Server) Routes() []Route {
	var out []Route
	for _, e := range s.endpoints() {
		out = append(out, e.Route)
	}
	return out
}

// Handler serves /healthz, /readyz and the API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /readyz", s.handleReady)
	for _, e := range s.endpoints() {
		mux.Handle(e.Method+" "+e.Path, s.authed(e.min, onlyQuery(e.Query, e.h)))
	}
	mux.HandleFunc("/console/", func(w http.ResponseWriter, r *http.Request) { notFound(w) })
	return s.cors(securityHeaders(mux))
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if err := s.pool.Ping(ctx); err != nil {
		writeErr(w, http.StatusServiceUnavailable, "not_ready", "database unreachable")
		return
	}
	// Never waits for the IdP: Ready only reports whether keys are loaded.
	if err := s.cfg.Verifier.Ready(); err != nil {
		writeErr(w, http.StatusServiceUnavailable, "not_ready", "identity provider keys unavailable")
		return
	}
	w.Write([]byte("ok\n"))
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		h.ServeHTTP(w, r)
	})
}

// cors allows only the configured console origins, by exact match. The API
// uses a bearer header, so no credentials (cookies) are ever allowed.
func (s *Server) cors(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		allowed := origin != "" && slices.Contains(s.cfg.Origins, origin)
		if origin != "" {
			w.Header().Add("Vary", "Origin")
		}
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			if !allowed {
				writeErr(w, http.StatusForbidden, "origin_not_allowed", "this origin may not call the console API")
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, If-Match")
			w.Header().Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if allowed {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Expose-Headers", "ETag, X-Request-Id")
		}
		h.ServeHTTP(w, r)
	})
}

// authed checks the bearer token, maps roles and the tenant, and refuses a
// request without the role or without a known tenant.
func (s *Server) authed(min Role, h func(http.ResponseWriter, *http.Request, Principal)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := bearer(r)
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer`)
			writeErr(w, http.StatusUnauthorized, "unauthorized", "a bearer token is required")
			return
		}
		claims, err := s.cfg.Verifier.Verify(r.Context(), raw)
		if err != nil {
			s.noteRefusal(err)
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			writeErr(w, http.StatusUnauthorized, "invalid_token", "the token is not valid")
			return
		}
		roles, known := rolesFrom(claims, s.cfg.RoleClaim, s.cfg.RolePrefix)
		p := Principal{Subject: claims["sub"].(string), Name: nameFrom(claims), Roles: roles,
			Tenant: tenantFrom(claims, s.cfg.TenantClaim)}
		if !known {
			s.cfg.Log.Debug("console-api: no known role in the token; treated as Viewer", "sub", p.Subject)
		}
		accts, ok := s.cfg.Tenants[p.Tenant]
		if p.Tenant == "" || !ok {
			if min != RoleViewer {
				s.logRefusedWrite(p, writeAction(r), r.PathValue("id"), "unknown_tenant")
			}
			writeErr(w, http.StatusForbidden, "unknown_tenant", "the token names no tenant this API serves")
			return
		}
		p.Accounts = accts
		if !allows(p, min) {
			msg := "your role may not read this"
			if min == RoleApprover {
				msg = "decisions need the Approver role"
				s.logRefusedWrite(p, writeAction(r), r.PathValue("id"), "role")
			} else if min != RoleViewer {
				msg = "changes need the Operator or Admin role"
				s.logRefusedWrite(p, writeAction(r), r.PathValue("id"), "role")
			}
			writeErr(w, http.StatusForbidden, "forbidden", msg)
			return
		}
		h(w, r.WithContext(withPrincipal(r.Context(), p)), p)
	})
}

// notFound is the answer for a route that does not exist, and for one a
// tenant may not know exists (GET /wallet outside WalletTenants).
func notFound(w http.ResponseWriter) {
	writeErr(w, http.StatusNotFound, "not_found", "no such endpoint")
}

// writeAction names a write by its route, for the refusal log line.
func writeAction(r *http.Request) string {
	switch {
	case strings.HasPrefix(r.URL.Path, "/console/v1/approvals/") && strings.HasSuffix(r.URL.Path, "/allow"):
		return "approval_allow"
	case strings.HasPrefix(r.URL.Path, "/console/v1/approvals/") && strings.HasSuffix(r.URL.Path, "/deny"):
		return "approval_deny"
	case strings.HasPrefix(r.URL.Path, "/console/v1/policies/accounts/"):
		return "set_account_policy"
	case strings.HasSuffix(r.URL.Path, "/kill"):
		return "kill"
	case strings.HasSuffix(r.URL.Path, "/resume"):
		return "resume"
	case strings.HasPrefix(r.URL.Path, "/console/v1/policies/"):
		return "set_policy"
	case r.Method == http.MethodPatch:
		return "rename"
	}
	return r.Method + " " + r.URL.Path
}

// onlyQuery refuses a query parameter the endpoint does not take, or one given twice.
func onlyQuery(names []string, h func(http.ResponseWriter, *http.Request, Principal)) func(http.ResponseWriter, *http.Request, Principal) {
	return func(w http.ResponseWriter, r *http.Request, p Principal) {
		for k, v := range r.URL.Query() {
			if !slices.Contains(names, k) {
				writeErr(w, http.StatusBadRequest, "bad_request", "unknown parameter "+k)
				return
			}
			if len(v) > 1 {
				writeErr(w, http.StatusBadRequest, "bad_request", "parameter "+k+" given more than once")
				return
			}
		}
		h(w, r, p)
	}
}

// allows says whether p may use an endpoint that needs min. Viewer is the
// floor every signed-in user has; the others are matched exactly (U3+).
func allows(p Principal, min Role) bool {
	if min == RoleViewer {
		return len(p.Roles) > 0
	}
	return p.Has(min) || (min != RoleApprover && p.Has(RoleAdmin))
}

type apiError struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, apiError{Error: code, Message: msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// usd is a money amount: exact nanos and a display string.
type usd struct {
	Nanos int64  `json:"nanos"`
	USD   string `json:"usd"`
}

func dollars(n int64) usd { return usd{Nanos: n, USD: money.Nanos(n).String()} }

// needWritePool answers 503 when the server has no write pool.
func (s *Server) needWritePool(h func(http.ResponseWriter, *http.Request, Principal)) func(http.ResponseWriter, *http.Request, Principal) {
	return func(w http.ResponseWriter, r *http.Request, p Principal) {
		if s.wpool == nil {
			writeErr(w, http.StatusServiceUnavailable, "read_only", "this console API was started without writes")
			return
		}
		h(w, r, p)
	}
}

// ConfigureWritePool is the write pool's setup: times in UTC, read-write
// sessions, few connections, and a statement timeout.
func ConfigureWritePool(pc *pgxpool.Config) {
	pc.ConnConfig.RuntimeParams["statement_timeout"] = "10000"
	pc.MaxConns = 4
	utcTimes(pc)
}

// ConfigurePool sets what every console API connection needs: read-only
// transactions (the API never writes, and the database refuses it if a bug
// tried) and times decoded in UTC, as the spec promises.
func ConfigurePool(pc *pgxpool.Config) {
	pc.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	utcTimes(pc)
}

func utcTimes(pc *pgxpool.Config) {
	prev := pc.AfterConnect
	pc.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		c.TypeMap().RegisterType(&pgtype.Type{Name: "timestamptz", OID: pgtype.TimestamptzOID,
			Codec: &pgtype.TimestamptzCodec{ScanLocation: time.UTC}})
		if prev != nil {
			return prev(ctx, c)
		}
		return nil
	}
}
