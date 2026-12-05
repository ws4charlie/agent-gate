package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVaultCertCSRCommand(t *testing.T) {
	dir := t.TempDir()
	kf, cf := filepath.Join(dir, "k"), filepath.Join(dir, "c.csr")
	var out bytes.Buffer
	if err := vaultCmd([]string{"cert", "csr", "--key", kf, "--csr", cf}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "CERTIFICATE REQUEST") || strings.Contains(out.String(), "PRIVATE") {
		t.Fatalf("stdout: %q", out.String())
	}
	if err := vaultCmd([]string{"cert", "csr", "--key", kf, "--csr", cf}, &out); err == nil {
		t.Fatal("second run overwrote the key")
	}
	if err := vaultCmd([]string{"cert", "csr", "--key", kf, "--csr", cf, "--force"}, &out); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(kf); fi.Mode().Perm() != 0o600 {
		t.Fatal("mode")
	}
}

func TestVaultCertInstallRefusesWithoutCA(t *testing.T) {
	t.Setenv("AG_VAULT_CA", "")
	dir := t.TempDir()
	kf := filepath.Join(dir, "k")
	vaultCmd([]string{"cert", "csr", "--key", kf, "--csr", filepath.Join(dir, "c")}, &bytes.Buffer{})
	os.WriteFile(filepath.Join(dir, "in"), []byte("x"), 0o644)
	err := vaultCmd([]string{"cert", "install", "--key", kf, "--cert-in", filepath.Join(dir, "in"), "--cert", filepath.Join(dir, "out")}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("got %v", err)
	}
	if _, e := os.Stat(filepath.Join(dir, "out")); e == nil {
		t.Fatal("wrote")
	}
}
