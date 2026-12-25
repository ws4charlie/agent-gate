package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	ecommon "github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ws4charlie/agent-gate/internal/consoleapi"
	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/vaultsign"
	"github.com/ws4charlie/agent-gate/internal/x402"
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
	EnvConsoleAPIIssuerCA    = "AG_CONSOLE_API_ISSUER_CA"   // PEM bundle trusted for the IdP only, besides the system roots
	EnvConsoleAPIRolePrefix  = "AG_CONSOLE_API_ROLE_PREFIX" // e.g. console-: only console-<role> entries count

	// Gate's own wallet on chain (GET /console/v1/wallet). The address is
	// AG_VAULT_WALLET_ADDRESS and the node AG_RPC_URL, as the gateway's.
	EnvConsoleAPIWalletNetwork = "AG_CONSOLE_API_WALLET_NETWORK"     // anvil | base-sepolia | base (needs AG_ALLOW_MAINNET=1); empty: off
	EnvConsoleAPIWalletUSDC    = "AG_CONSOLE_API_WALLET_USDC"        // the token address; anvil only (base-sepolia, base: Circle's)
	EnvConsoleAPIWalletTTL     = "AG_CONSOLE_API_WALLET_TTL"         // Go duration; default 30s
	EnvConsoleAPIWalletMinUSD  = "AG_CONSOLE_API_WALLET_MIN_USD"     // alert below; default 1; 0: off
	EnvConsoleAPIWalletMinGas  = "AG_CONSOLE_API_WALLET_MIN_GAS_ETH" // alert below; empty or 0: off
	EnvConsoleAPIWalletTenants = "AG_CONSOLE_API_WALLET_TENANTS"     // tenant ids that see the wallet; empty: none
)

// walletTenants parses the comma-separated tenant ids that see Gate's
// wallet: each trimmed, none empty, none twice. Empty: no tenant.
func walletTenants(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []string
	for _, t := range strings.Split(raw, ",") {
		t = strings.TrimSpace(t)
		if t == "" {
			return nil, fmt.Errorf("console-api: %s: an empty tenant id in %q", EnvConsoleAPIWalletTenants, raw)
		}
		if slices.Contains(out, t) {
			return nil, fmt.Errorf("console-api: %s: tenant %s is listed twice", EnvConsoleAPIWalletTenants, t)
		}
		out = append(out, t)
	}
	return out, nil
}

// walletConfig reads Gate's wallet settings; nil when the network is empty.
func walletConfig(network, usdc, ttl, minUSD, minGas string) (*consoleapi.WalletConfig, error) {
	network = strings.TrimSpace(network)
	if network == "" {
		return nil, nil
	}
	var c consoleapi.WalletConfig
	usdc = strings.TrimSpace(usdc)
	switch network {
	case x402.NetworkAnvil:
		c.ChainID = x402.AnvilChainID
		if !ecommon.IsHexAddress(usdc) {
			return nil, fmt.Errorf("console-api: %s: anvil needs the USDC token address (e.g. QuorumVault's onboarding usdc_address)", EnvConsoleAPIWalletUSDC)
		}
	case "base-sepolia":
		c.ChainID = x402.BaseSepoliaChainID
		if usdc != "" && !strings.EqualFold(usdc, x402.USDCBaseSepolia) {
			return nil, fmt.Errorf("console-api: %s: on base-sepolia the token is Circle's USDC %s; leave it empty", EnvConsoleAPIWalletUSDC, x402.USDCBaseSepolia)
		}
		usdc = x402.USDCBaseSepolia
	case x402.NameBase:
		if err := x402.CheckMainnetAllowed(); err != nil {
			return nil, fmt.Errorf("console-api: %s: %w", EnvConsoleAPIWalletNetwork, err)
		}
		c.ChainID, c.AllowMainnet = x402.BaseChainID, true
		if usdc != "" && !strings.EqualFold(usdc, x402.USDCBase) {
			return nil, fmt.Errorf("console-api: %s: on base the token is Circle's USDC %s; leave it empty", EnvConsoleAPIWalletUSDC, x402.USDCBase)
		}
		usdc = x402.USDCBase
	default:
		return nil, fmt.Errorf("console-api: %s=%q: want anvil or base-sepolia, or base with %s=1 (or empty: off)", EnvConsoleAPIWalletNetwork, network, x402.EnvAllowMainnet)
	}
	c.USDC = ecommon.HexToAddress(usdc)
	addr := strings.TrimSpace(os.Getenv(EnvVaultWalletAddress))
	if !ecommon.IsHexAddress(addr) {
		return nil, fmt.Errorf("console-api: wallet: %s must be Gate's 0x wallet address", EnvVaultWalletAddress)
	}
	c.Address = ecommon.HexToAddress(addr)
	if c.RPCURL = strings.TrimSpace(os.Getenv("AG_RPC_URL")); c.RPCURL == "" {
		return nil, errors.New("console-api: wallet: AG_RPC_URL is required")
	}
	if s := strings.TrimSpace(ttl); s != "" {
		d, err := time.ParseDuration(s)
		if err != nil || d < time.Second || d > time.Hour {
			return nil, fmt.Errorf("console-api: %s=%q: want a duration from 1s to 1h", EnvConsoleAPIWalletTTL, s)
		}
		c.TTL = d
	}
	if s := strings.TrimSpace(minUSD); s == "" {
		c.MinUSDC = money.Nanos(1e9) // $1
	} else {
		n, err := money.FromUSD(strings.TrimPrefix(s, "$"))
		if err != nil || n < 0 {
			return nil, fmt.Errorf("console-api: %s=%q: want a USD amount", EnvConsoleAPIWalletMinUSD, s)
		}
		c.MinUSDC = n
	}
	if s := strings.TrimSpace(minGas); s != "" {
		w, err := consoleapi.ParseEther(s)
		if err != nil {
			return nil, fmt.Errorf("console-api: %s: %w", EnvConsoleAPIWalletMinGas, err)
		}
		c.MinGasWei = w
	}
	return &c, nil
}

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
	issuerCA := c.fs.String("issuer-ca", os.Getenv(EnvConsoleAPIIssuerCA), "PEM file of CA certificates the IdP's TLS is checked against, besides the system roots (default $"+EnvConsoleAPIIssuerCA+"; empty: system roots only)")
	rolePrefix := c.fs.String("role-prefix", os.Getenv(EnvConsoleAPIRolePrefix), "only role entries with this exact prefix count, e.g. console- (default $"+EnvConsoleAPIRolePrefix+"; empty: bare role names)")
	jwksHosts := c.fs.String("jwks-hosts", os.Getenv(EnvConsoleAPIJWKSHosts), "hosts besides the issuer's that its jwks_uri may name, comma-separated (default $"+EnvConsoleAPIJWKSHosts+"; empty: the issuer's host only)")
	walletNet := c.fs.String("wallet-network", os.Getenv(EnvConsoleAPIWalletNetwork), "chain of Gate's wallet for /wallet: anvil, base-sepolia, or base with $"+x402.EnvAllowMainnet+"=1 (default $"+EnvConsoleAPIWalletNetwork+"; empty: off)")
	walletUSDC := c.fs.String("wallet-usdc", os.Getenv(EnvConsoleAPIWalletUSDC), "anvil: the USDC token address (default $"+EnvConsoleAPIWalletUSDC+")")
	walletTTL := c.fs.String("wallet-ttl", os.Getenv(EnvConsoleAPIWalletTTL), "how long a wallet read is cached (default $"+EnvConsoleAPIWalletTTL+", 30s)")
	walletMinUSD := c.fs.String("wallet-min-usd", os.Getenv(EnvConsoleAPIWalletMinUSD), "low_balance alert when the wallet's USDC is below this (default $"+EnvConsoleAPIWalletMinUSD+", 1; 0: off)")
	walletMinGas := c.fs.String("wallet-min-gas-eth", os.Getenv(EnvConsoleAPIWalletMinGas), "low_balance alert when the wallet's gas is below this many ETH (default $"+EnvConsoleAPIWalletMinGas+"; empty: off)")
	walletTen := c.fs.String("wallet-tenants", os.Getenv(EnvConsoleAPIWalletTenants), "tenant ids that see Gate's wallet, comma-separated: the platform's own (default $"+EnvConsoleAPIWalletTenants+"; empty: none)")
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
	idpClient, err := consoleapi.IssuerClient(strings.TrimSpace(*issuerCA))
	if err != nil {
		return err
	}
	ver, err := consoleapi.NewVerifier(strings.TrimSpace(*issuer), strings.TrimSpace(*audience), idpClient, csv(*jwksHosts)...)
	if err != nil {
		return err
	}
	var low money.Nanos
	if v := strings.TrimSpace(*lowBalance); v != "" {
		if low, err = money.FromUSD(strings.TrimPrefix(v, "$")); err != nil {
			return fmt.Errorf("console-api: --low-balance-usd: %w", err)
		}
	}
	wallet, err := walletConfig(*walletNet, *walletUSDC, *walletTTL, *walletMinUSD, *walletMinGas)
	if err != nil {
		return err
	}
	wten, err := walletTenants(*walletTen)
	if err != nil {
		return err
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
	srv, err := consoleapi.New(consoleapi.Config{Verifier: ver, RoleClaim: *roleClaim, RolePrefix: *rolePrefix, TenantClaim: *tenantClaim,
		Tenants: tenants, Origins: csv(*origins), LowBalance: low, Log: log, Wallet: wallet, WalletTenants: wten,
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
	if wallet != nil { // the address and chain only: never the RPC URL
		mode += fmt.Sprintf(", wallet %s on eip155:%d", wallet.Address.Hex(), wallet.ChainID)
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
