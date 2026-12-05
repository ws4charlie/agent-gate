package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/ws4charlie/agent-gate/internal/vaultsign"
)

// vaultCmd: vault cert csr | install — a Gate's own QuorumVault client
// certificate (see docs/payments.md, "Renewing the Vault certificate").
func vaultCmd(args []string, stdout io.Writer) error {
	if len(args) < 2 || args[0] != "cert" {
		return errors.New("vault: need cert csr --key P --csr P | cert install --key P --cert-in F --cert P")
	}
	switch args[1] {
	case "csr":
		return vaultCertCSR(args[2:], stdout)
	case "install":
		return vaultCertInstall(args[2:], stdout)
	}
	return fmt.Errorf("vault cert: unknown subcommand %q (csr | install)", args[1])
}

func vaultCertCSR(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("vault cert csr", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	key := fs.String("key", "", "where to write the new ECDSA P-256 key (mode 0600)")
	csr := fs.String("csr", "", "where to write the CSR")
	force := fs.Bool("force", false, "overwrite an existing key")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("vault cert csr: %w", err)
	}
	if fs.NArg() > 0 || *key == "" || *csr == "" {
		return errors.New("vault cert csr: need --key and --csr")
	}
	out, err := vaultsign.NewKeyAndCSR(*key, *csr, *force)
	if err != nil {
		return fmt.Errorf("vault cert csr: %w", err)
	}
	_, err = stdout.Write(out)
	return err
}

func vaultCertInstall(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("vault cert install", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	key := fs.String("key", "", "the key `csr` made")
	certIn := fs.String("cert-in", "", "the issued certificate")
	chainIn := fs.String("chain-in", "", "CA chain (trusted only when no CA is set)")
	ca := fs.String("ca", os.Getenv(vaultsign.EnvCA), "CA the certificate must chain to (default $"+vaultsign.EnvCA+")")
	cert := fs.String("cert", os.Getenv(vaultsign.EnvCert), "where Gate reads the certificate (default $"+vaultsign.EnvCert+")")
	keyOut := fs.String("key-out", os.Getenv(vaultsign.EnvKey), "where Gate reads the key (default $"+vaultsign.EnvKey+"; empty: leave the key where it is)")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("vault cert install: %w", err)
	}
	if fs.NArg() > 0 || *key == "" || *certIn == "" || *cert == "" {
		return errors.New("vault cert install: need --key, --cert-in and --cert (or $" + vaultsign.EnvCert + ")")
	}
	res, err := vaultsign.InstallCert(vaultsign.InstallOpts{KeyIn: *key, CertIn: *certIn, ChainIn: *chainIn,
		CAFile: strings.TrimSpace(*ca), CertOut: *cert, KeyOut: *keyOut})
	if err != nil {
		return fmt.Errorf("vault cert install: %w (nothing was changed)", err)
	}
	kind := "per-Gate identity"
	if res.Legacy {
		kind = "legacy shared identity"
	}
	fmt.Fprintf(stdout, "vault cert install: %s (%s), valid until %s\n", res.SPIFFE, kind, res.NotAfter.UTC().Format("2006-01-02 15:04Z"))
	return nil
}
