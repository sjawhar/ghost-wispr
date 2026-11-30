// Package pikey reads the Pi's private key, as ghost-wispr pi-secrets and the
// sign-in use it, and checks that the Pi can use a key as its identity:
// ghost-wispr pi-secrets check-key, which provision.sh --key and --certificate
// run, so that provisioning reads the key with the one reader pi-secrets uses.
package pikey

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

// MinimumRSABits is the smallest RSA key check-key takes. Go signs with RSA
// from 1024 bits, but provision.sh --key never makes RSA, and a weak key has
// no place as the Pi's identity.
const MinimumRSABits = 2048

// ReadPublicKey reads the public key of the private key in the PEM file at
// path: one PKCS #8, PKCS #1 or SEC 1 key block, after any EC PARAMETERS
// blocks, which openssl ecparam writes before a key unless told -noout. These
// are the files tls.LoadX509KeyPair, and so the sign-in, reads.
func ReadPublicKey(path string) (crypto.PublicKey, error) {
	key, err := readPrivateKey(path)
	if err != nil {
		return nil, err
	}
	return key.Public(), nil
}

// readPrivateKey reads the private key in the PEM file at path, as
// ReadPublicKey describes.
func readPrivateKey(path string) (crypto.Signer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	rest := data
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			return nil, errors.New("no private key")
		}
		if block.Type == "EC PARAMETERS" {
			continue
		}
		if len(bytes.TrimSpace(rest)) != 0 {
			return nil, errors.New("more than one private key")
		}
		return privateKey(block)
	}
}

// privateKey is the private key in block.
func privateKey(block *pem.Block) (crypto.Signer, error) {
	switch block.Type {
	case "PRIVATE KEY":
		key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		signer, ok := key.(crypto.Signer)
		if !ok {
			return nil, errors.New("unsupported private key")
		}
		return signer, nil
	case "RSA PRIVATE KEY":
		key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		return key, nil
	case "EC PRIVATE KEY":
		key, err := x509.ParseECPrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		return key, nil
	}
	return nil, fmt.Errorf("unsupported PEM block %q", block.Type)
}

// checkMessage is what Check has a key sign.
var checkMessage = []byte("ghost-wispr pi-secrets check-key")

// Check returns the public key of the private key at path when the Pi can use
// it as its identity: ReadPublicKey reads it, as pi-secrets does; it is not an
// RSA key under MinimumRSABits; it signs a SHA-256 digest, as the sign-in's TLS
// handshake has it sign; and the public key ReadPublicKey reads verifies that
// signature. Go derives an EC or Ed25519 key's public key from its private
// part, so a key whose stored public point is another key's passes here;
// provision.sh refuses it when openssl's certificate request, which carries the
// stored point, does not verify.
func Check(path string) (crypto.PublicKey, error) {
	key, err := readPrivateKey(path)
	if err != nil {
		return nil, err
	}
	public := key.Public()
	digest := sha256.Sum256(checkMessage)
	var signature []byte
	switch public := public.(type) {
	case *rsa.PublicKey:
		if bits := public.N.BitLen(); bits < MinimumRSABits {
			return nil, fmt.Errorf("an RSA key of %d bits: the Pi takes RSA of %d bits or more", bits, MinimumRSABits)
		}
		if signature, err = key.Sign(rand.Reader, digest[:], crypto.SHA256); err != nil {
			return nil, fmt.Errorf("the key does not sign: %w", err)
		}
		err = rsa.VerifyPKCS1v15(public, crypto.SHA256, digest[:], signature)
	case *ecdsa.PublicKey:
		if signature, err = key.Sign(rand.Reader, digest[:], crypto.SHA256); err != nil {
			return nil, fmt.Errorf("the key does not sign: %w", err)
		}
		if !ecdsa.VerifyASN1(public, digest[:], signature) {
			err = errors.New("verification failed")
		}
	case ed25519.PublicKey:
		if signature, err = key.Sign(rand.Reader, checkMessage, crypto.Hash(0)); err != nil {
			return nil, fmt.Errorf("the key does not sign: %w", err)
		}
		if !ed25519.Verify(public, checkMessage, signature) {
			err = errors.New("verification failed")
		}
	default:
		return nil, fmt.Errorf("a %T key, which the Pi does not sign with", public)
	}
	if err != nil {
		return nil, fmt.Errorf("its public key does not verify its signature: %w", err)
	}
	return public, nil
}

// RunCheckKey is ghost-wispr pi-secrets check-key [--public-key] PATH, with
// args the arguments after check-key: exit 0 when the Pi can use the private
// key at PATH as its identity (Check), printing nothing, or with --public-key
// the key's public key as one PEM PUBLIC KEY block; exit 1 and one line that
// names why when it cannot; exit 2 for wrong arguments. It prints on stdout, as
// pi-secrets does, and never prints the private key or a part of it.
func RunCheckKey(args []string, stdout io.Writer) int {
	flags := flag.NewFlagSet("check-key", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	printPublic := flags.Bool("public-key", false, "print the key's public key")
	if err := flags.Parse(args); err != nil || flags.NArg() != 1 {
		_, _ = fmt.Fprintln(stdout, "pi-secrets check-key: usage: ghost-wispr pi-secrets check-key [--public-key] PATH")
		return 2
	}
	path := flags.Arg(0)
	public, err := Check(path)
	if err != nil {
		why := strings.Join(strings.Fields(err.Error()), " ")
		_, _ = fmt.Fprintf(stdout, "pi-secrets check-key: %s is no key the Pi can use: %s\n", path, why)
		return 1
	}
	if *printPublic {
		der, err := x509.MarshalPKIXPublicKey(public)
		if err != nil {
			_, _ = fmt.Fprintf(stdout, "pi-secrets check-key: cannot write the public key of %s: %v\n", path, err)
			return 1
		}
		if err := pem.Encode(stdout, &pem.Block{Type: "PUBLIC KEY", Bytes: der}); err != nil {
			return 1
		}
	}
	return 0
}
