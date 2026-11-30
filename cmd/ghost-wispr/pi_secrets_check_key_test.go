package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeKey saves key as a PKCS #8 PEM file, mode 0600, in dir, and returns its path.
func writeKey(t *testing.T, dir, name string, key crypto.Signer) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestPiSecretsCheckKeyRunsFromTheCommandLine runs ghost-wispr pi-secrets
// check-key as main does, through runPiSecretsCommand, which provision.sh --key
// and --certificate run: exit 0 and nothing printed for a key the Pi can use;
// with --public-key, that key's public key as one PEM PUBLIC KEY block; exit 1
// and one line naming the reason for a key it cannot use; exit 2 for a call
// with no path. The table of every key type and layout is
// internal/pikey's TestCheckKey.
func TestPiSecretsCheckKeyRunsFromTheCommandLine(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	usable := writeKey(t, dir, "usable.pem", ecKey)
	weakKey, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	weak := writeKey(t, dir, "weak.pem", weakKey)
	run := func(args ...string) (int, string) {
		var out bytes.Buffer
		code := runPiSecretsCommand(context.Background(), append([]string{"pi-secrets", "check-key"}, args...), &out, filepath.Join(dir, "no-config.yaml"))
		return code, out.String()
	}

	if code, out := run(usable); code != 0 || out != "" {
		t.Errorf("check-key of a P-256 key: exit %d, output %q; want 0 and nothing", code, out)
	}
	code, out := run("--public-key", usable)
	block, rest := pem.Decode([]byte(out))
	want, err := x509.MarshalPKIXPublicKey(ecKey.Public())
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 || block == nil || block.Type != "PUBLIC KEY" || !bytes.Equal(block.Bytes, want) || len(bytes.TrimSpace(rest)) != 0 {
		t.Errorf("check-key --public-key of a P-256 key: exit %d, output %q; want 0 and the key's PUBLIC KEY block alone", code, out)
	}
	code, out = run(weak)
	if code != 1 || strings.Count(out, "\n") != 1 || !strings.HasPrefix(out, "pi-secrets check-key: ") || !strings.Contains(out, "2048") {
		t.Errorf("check-key of an RSA 1024 key: exit %d, output %q; want 1 and one line that names the 2048 bits it takes", code, out)
	}
	if code, out := run(); code != 2 || strings.Count(out, "\n") != 1 {
		t.Errorf("check-key with no path: exit %d, output %q; want 2 and one line", code, out)
	}
}
