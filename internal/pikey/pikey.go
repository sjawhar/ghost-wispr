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
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"strings"
	"time"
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
	return parsePrivateKey(data)
}

// parsePrivateKey is the private key in the PEM file data, as ReadPublicKey
// describes.
func parsePrivateKey(data []byte) (crypto.Signer, error) {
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

// The Pi uses its key in one place: the TLS client certificate with which it
// exchanges its certificate for a token at Google's token service, the
// token_url https://sts.mtls.googleapis.com/v1/token of the credential file
// provision.sh writes. cloud.google.com/go/auth v0.23.3 loads the certificate
// and key with tls.LoadX509KeyPair (internal/transport/cert/workload_cert.go:120)
// and gives them to tls.Config{GetClientCertificate: …}
// (credentials/internal/externalaccount/x509_provider.go:247), with Go's
// default versions, TLS 1.2 to 1.3; the service negotiates TLS 1.3. Nothing
// else signs with the key.

// tokenServiceSchemes are the signature schemes Google's token service,
// sts.mtls.googleapis.com, asks a client certificate to sign with in TLS 1.3:
// its CertificateRequest's signature_algorithms, in its order, as
// `openssl s_client -connect sts.mtls.googleapis.com:443 -tls1_3 -trace` printed
// them on 2026-11-30. The PKCS #1 schemes are TLS 1.2's, with which TLS 1.3
// signs nothing. So the Pi signs in with ECDSA on P-256 or P-384, or with RSA:
// not with P-521 or Ed25519, whose schemes the service does not offer, nor with
// P-224, for which TLS 1.3 has none. A Go client with a throwaway certificate
// of each kind met the service the same day: P-256, P-384 and RSA 2048
// completed TLS 1.3; P-224, P-521 and Ed25519 did not.
var tokenServiceSchemes = []tls.SignatureScheme{
	tls.ECDSAWithP256AndSHA256, tls.PSSWithSHA256, tls.PKCS1WithSHA256,
	tls.ECDSAWithP384AndSHA384, tls.PSSWithSHA384, tls.PKCS1WithSHA384,
	tls.PSSWithSHA512, tls.PKCS1WithSHA512, tls.PKCS1WithSHA1,
}

// tlsSchemes is every signature scheme crypto/tls defines. crypto/tls keeps
// those of them that TLS 1.3 signs with.
var tlsSchemes = []tls.SignatureScheme{
	tls.PSSWithSHA256, tls.PSSWithSHA384, tls.PSSWithSHA512,
	tls.ECDSAWithP256AndSHA256, tls.ECDSAWithP384AndSHA384, tls.ECDSAWithP521AndSHA512,
	tls.Ed25519,
	tls.PKCS1WithSHA256, tls.PKCS1WithSHA384, tls.PKCS1WithSHA512, tls.PKCS1WithSHA1, tls.ECDSAWithSHA1,
}

// checkHost is the name of the server of Check's TLS 1.3 handshake, which runs
// in memory.
const checkHost = "check-key.invalid"

// Check returns the public key of the private key at path when the Pi can use
// it as its identity, and otherwise why not. ReadPublicKey must read it, as
// pi-secrets does, and it must not be an RSA key under MinimumRSABits. The rest
// follows the sign-in: the key and a certificate for its public key become the
// client certificate as tls.LoadX509KeyPair makes it (tls.X509KeyPair), which
// crypto/tls must be able to sign with in TLS 1.3, by a scheme Google's token
// service offers (tokenServiceSchemes), the choice the Go client makes; and
// it must complete a TLS 1.3 client authentication, in memory, with a server
// that verifies its signature. Go derives an EC or Ed25519 key's public key from
// its private part, so a key whose stored public point is another key's passes
// here; provision.sh refuses it when openssl's certificate request, which
// carries the stored point, does not verify.
func Check(path string) (crypto.PublicKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	key, err := parsePrivateKey(data)
	if err != nil {
		return nil, err
	}
	public := key.Public()
	if rsaKey, ok := public.(*rsa.PublicKey); ok && rsaKey.N.BitLen() < MinimumRSABits {
		return nil, fmt.Errorf("an RSA key of %d bits: the Pi takes RSA of %d bits or more", rsaKey.N.BitLen(), MinimumRSABits)
	}
	server, client, roots, err := handshakeCertificates(public, data)
	if err != nil {
		return nil, err
	}
	name := keyName(public)
	if err := (&tls.CertificateRequestInfo{Version: tls.VersionTLS13, SignatureSchemes: tlsSchemes}).SupportsCertificate(&client); err != nil {
		return nil, fmt.Errorf("%s has no TLS 1.3 signature scheme, so the Pi cannot sign in with this key", name)
	}
	if err := (&tls.CertificateRequestInfo{Version: tls.VersionTLS13, SignatureSchemes: tokenServiceSchemes}).SupportsCertificate(&client); err != nil {
		return nil, fmt.Errorf("the Pi's token service, Google's sts.mtls.googleapis.com, offers no TLS 1.3 signature scheme for %s, so the Pi cannot sign in with this key", name)
	}
	if err := authenticateClient(&server, &client, roots); err != nil {
		return nil, fmt.Errorf("a TLS 1.3 client authentication with it fails: %w", err)
	}
	return public, nil
}

// keyName names the kind of public: its curve, Ed25519, or RSA and its size.
func keyName(public crypto.PublicKey) string {
	switch public := public.(type) {
	case *ecdsa.PublicKey:
		return public.Curve.Params().Name
	case ed25519.PublicKey:
		return "Ed25519"
	case *rsa.PublicKey:
		return fmt.Sprintf("RSA of %d bits", public.N.BitLen())
	}
	return fmt.Sprintf("a %T key", public)
}

// handshakeCertificates makes the two certificates of Check's handshake, both
// signed by one throwaway P-256 key, so that the key at hand signs nothing but
// the handshake: the server's, for checkHost, with the pool that trusts it, and
// the client's, a certificate for public with keyFile, the PEM file of its
// private key, put together as tls.LoadX509KeyPair puts the Pi's together.
func handshakeCertificates(public crypto.PublicKey, keyFile []byte) (server, client tls.Certificate, roots *x509.CertPool, err error) {
	issuer, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return server, client, nil, err
	}
	now := time.Now()
	serverTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: checkHost},
		DNSNames:              []string{checkHost},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTemplate, serverTemplate, issuer.Public(), issuer)
	if err != nil {
		return server, client, nil, err
	}
	serverCertificate, err := x509.ParseCertificate(serverDER)
	if err != nil {
		return server, client, nil, err
	}
	clientDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "ghost-wispr"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, serverCertificate, public, issuer)
	if err != nil {
		return server, client, nil, err
	}
	client, err = tls.X509KeyPair(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: clientDER}), keyFile)
	if err != nil {
		return server, client, nil, fmt.Errorf("crypto/tls does not take it as a client certificate's key: %w", err)
	}
	roots = x509.NewCertPool()
	roots.AddCert(serverCertificate)
	return tls.Certificate{Certificate: [][]byte{serverDER}, PrivateKey: issuer, Leaf: serverCertificate}, client, roots, nil
}

// authenticateClient runs a TLS 1.3 handshake in memory, in which a server
// with the certificate server asks for a client certificate and verifies its
// signature, and a client configured as the Pi's credential library configures
// it, through GetClientCertificate, presents client. It returns the client's
// error, or else the server's.
func authenticateClient(server, client *tls.Certificate, roots *x509.CertPool) error {
	clientConn, serverConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()
	defer func() { _ = serverConn.Close() }()
	deadline := time.Now().Add(10 * time.Second)
	_ = clientConn.SetDeadline(deadline)
	_ = serverConn.SetDeadline(deadline)
	serverResult := make(chan error, 1)
	go func() {
		serverResult <- tls.Server(serverConn, &tls.Config{
			Certificates:           []tls.Certificate{*server},
			ClientAuth:             tls.RequireAnyClientCert,
			MinVersion:             tls.VersionTLS13,
			SessionTicketsDisabled: true,
		}).Handshake()
	}()
	clientErr := tls.Client(clientConn, &tls.Config{
		RootCAs:    roots,
		ServerName: checkHost,
		MinVersion: tls.VersionTLS13,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return client, nil
		},
	}).Handshake()
	if clientErr != nil {
		_ = clientConn.Close()
	}
	serverErr := <-serverResult
	if clientErr != nil {
		return clientErr
	}
	return serverErr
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
