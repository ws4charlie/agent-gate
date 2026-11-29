package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ws4charlie/agent-gate/internal/consoleapi"
	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/vaultsign"
)

// Settings of `agentgate console-api`.
const (
	EnvConsoleAPIListen      = "AG_CONSOLE_API_LISTEN"
	EnvConsoleAPIIssuer      = "AG_CONSOLE_API_ISSUER"
	EnvConsoleAPIAudience    = "AG_CONSOLE_API_AUDIENCE"
	EnvConsoleAPIRoleClaim   = "AG_CONSOLE_API_ROLE_CLAIM"
	EnvConsoleAPITenantClaim = "AG_CONSOLE_API_TENANT_CLAIM"
	EnvConsoleAPITenants     = "AG_CONSOLE_API_TENANTS"
	EnvConsoleAPIOrigins     = "AG_CONSOLE_API_ORIGINS"
	EnvConsoleAPILowBalance  = "AG_CONSOLE_API_LOW_BALANCE_USD"
	EnvConsoleAPIJWKSHosts   = "AG_CONSOLE_API_JWKS_HOSTS"
	EnvConsoleAPIReadOnly    = "AG_CONSOLE_API_READ_ONLY"
)

// consoleAPICmd is `agentgate console-api`: the product console's read API.
// It reads the gateway's database in read-only transactions and never runs
// migrations (the gateway does).
func consoleAPICmd(ctx context.Context, args []string, stdout io.Writer) error {
	c := newCommon("console-api")
	listen := c.fs.String("listen", envOr(EnvConsoleAPIListen, "127.0.0.1:18096"), "address to listen on (default $"+EnvConsoleAPIListen+")")
	issuer := c.fs.String("issuer", os.Getenv(EnvConsoleAPIIssuer), "OIDC issuer URL whose tokens are accepted (required; default $"+EnvConsoleAPIIssuer+")")
	audience := c.fs.String("audience", os.Getenv(EnvConsoleAPIAudience), "audience the tokens must name (required; default $"+EnvConsoleAPIAudience+")")
	roleClaim := c.fs.String("role-claim", envOr(EnvConsoleAPIRoleClaim, "roles"), "claim with the user's roles, a name or a dotted path (default $"+EnvConsoleAPIRoleClaim+", roles)")
	tenantClaim := c.fs.String("tenant-claim", envOr(EnvConsoleAPITenantClaim, "org"), "claim naming the user's tenant (default $"+EnvConsoleAPITenantClaim+", org)")
	tenantsPath := c.fs.String("tenants", os.Getenv(EnvConsoleAPITenants), "JSON file mapping tenant ids to Gate account ids (required; default $"+EnvConsoleAPITenants+")")
	origins := c.fs.String("origins", os.Getenv(EnvConsoleAPIOrigins), "console origins allowed by CORS, comma-separated, exact (default $"+EnvConsoleAPIOrigins+")")
	lowBalance := c.fs.String("low-balance-usd", os.Getenv(EnvConsoleAPILowBalance), "alert when an account's available balance is below this (default $"+EnvConsoleAPILowBalance+"; empty: off)")
	jwksHosts := c.fs.String("jwks-hosts", os.Getenv(EnvConsoleAPIJWKSHosts), "hosts besides the issuer's that its jwks_uri may name, comma-separated (default $"+EnvConsoleAPIJWKSHosts+"; empty: the issuer's host only)")
	readOnly := c.fs.Bool("read-only", envBool(EnvConsoleAPIReadOnly), "serve reads only: no write endpoints, no read-write database session (default $"+EnvConsoleAPIReadOnly+")")
	logFormat := c.fs.String("log-format", envOr("AG_LOG_FORMAT", "text"), "log format on stderr: text or json")
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	log, err := newLogger(os.Stderr, *logFormat)
	if err != nil {
		return err
	}
	if *tenantsPath == "" {
		return fmt.Errorf("console-api: --tenants (or $%s) is required", EnvConsoleAPITenants)
	}
	tenants, err := consoleapi.LoadTenants(*tenantsPath)
	if err != nil {
		return err
	}
	ver, err := consoleapi.NewVerifier(strings.TrimSpace(*issuer), strings.TrimSpace(*audience), nil, csv(*jwksHosts)...)
	if err != nil {
		return err
	}
	var low money.Nanos
	if v := strings.TrimSpace(*lowBalance); v != "" {
		if low, err = money.FromUSD(strings.TrimPrefix(v, "$")); err != nil {
			return fmt.Errorf("console-api: --low-balance-usd: %w", err)
		}
	}
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return errors.New("console-api: DATABASE_URL is required")
	}
	pool, err := openPool(ctx, dbURL, consoleapi.ConfigurePool)
	if err != nil {
		return err
	}
	defer pool.Close()
	// Writes get their own pool, used by one reviewed code path (consoleapi
	// write.go); reads stay on read-only sessions.
	var wpool *pgxpool.Pool
	if !*readOnly {
		if wpool, err = openPool(ctx, dbURL, consoleapi.ConfigureWritePool); err != nil {
			return err
		}
		defer wpool.Close()
	}
	srv, err := consoleapi.New(consoleapi.Config{Verifier: ver, RoleClaim: *roleClaim, TenantClaim: *tenantClaim,
		Tenants: tenants, Origins: csv(*origins), LowBalance: low, Log: log,
		// Gate's own Vault settings, if this process has them: only whether
		// the signer is configured and the client certificate's expiry.
		VaultConfigured: os.Getenv(vaultsign.EnvURL) != "", VaultCertFile: os.Getenv(vaultsign.EnvCert)}, pool, wpool)
	if err != nil {
		return err
	}
	hs := &http.Server{Addr: *listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, MaxHeaderBytes: 64 << 10}
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		sc, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = hs.Shutdown(sc)
	}()
	mode := "reads and writes"
	if *readOnly {
		mode = "read only"
	}
	fmt.Fprintf(stdout, "agentgate console-api listening on %s (issuer %s, %d tenants, %s)\n", *listen, *issuer, len(tenants), mode)
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-done
	return nil
}

// openPool opens a pool set up by configure (read-only for reads, read-write
// for the write path).
func openPool(ctx context.Context, url string, configure func(*pgxpool.Config)) (*pgxpool.Pool, error) {
	pc, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("console-api: DATABASE_URL: %w", err)
	}
	pc.MaxConns = 8
	configure(pc)
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, err
	}
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pool.Ping(pctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("console-api: database: %w", err)
	}
	return pool, nil
}
