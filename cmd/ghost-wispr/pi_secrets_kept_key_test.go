package main

import (
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// pemBoundary is a PEM boundary line, "-----KIND LABEL-----". It is built
// from its parts, so this file holds no literal private-key boundary for the
// public leak check to stop on.
func pemBoundary(kind, label string) string {
	return "-----" + kind + " " + label + "-----"
}

// piCanUse is whether the Pi can use the key file at path as its identity:
// readPublicKey, with which pi-secrets reads it, reads it, and the private key
// it reads signs a SHA-256 digest, as the sign-in's TLS handshake has it sign.
func piCanUse(path string) error {
	if _, err := readPublicKey(path); err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	// readPublicKey's block: the first that is not EC PARAMETERS.
	block, rest := pem.Decode(data)
	for block != nil && block.Type == "EC PARAMETERS" {
		block, rest = pem.Decode(rest)
	}
	if block == nil {
		return errors.New("no private key")
	}
	var key any
	switch block.Type {
	case "PRIVATE KEY":
		key, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	case "RSA PRIVATE KEY":
		key, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	case "EC PRIVATE KEY":
		key, err = x509.ParseECPrivateKey(block.Bytes)
	default:
		return fmt.Errorf("unsupported PEM block %q", block.Type)
	}
	if err != nil {
		return err
	}
	signer, ok := key.(crypto.Signer)
	if !ok {
		return errors.New("the key does not sign")
	}
	message := []byte("ghost-wispr")
	digest := sha256.Sum256(message)
	if _, ed := signer.(ed25519.PrivateKey); ed {
		_, err = signer.Sign(rand.Reader, message, crypto.Hash(0))
	} else {
		_, err = signer.Sign(rand.Reader, digest[:], crypto.SHA256)
	}
	if err != nil {
		return fmt.Errorf("the key does not sign: %w", err)
	}
	return nil
}

// keptKeyFixture is a key file for the comparison: name says what it is, and
// goAccepts whether piCanUse is expected to pass it. shellRefuses marks a key
// the Pi can use that provision.sh refuses on purpose, and says why.
type keptKeyFixture struct {
	name         string
	data         string
	goAccepts    bool
	shellRefuses string
}

// keyMaker makes the fixtures' keys with openssl, in dir.
type keyMaker struct {
	t       *testing.T
	openssl string
	dir     string
}

// run runs openssl with args and returns its standard output.
func (k keyMaker) run(args ...string) string {
	k.t.Helper()
	cmd := exec.Command(k.openssl, args...)
	cmd.Dir = k.dir
	out, err := cmd.Output()
	if err != nil {
		var stderr string
		if exitErr, ok := err.(*exec.ExitError); ok {
			stderr = string(exitErr.Stderr)
		}
		k.t.Fatalf("openssl %s: %v\n%s", strings.Join(args, " "), err, stderr)
	}
	return string(out)
}

// generate makes a key of algorithm with the -pkeyopt options and returns it as
// PKCS #8 PEM, as openssl genpkey writes it, saved as name.pem in dir.
func (k keyMaker) generate(name, algorithm string, options ...string) string {
	k.t.Helper()
	args := []string{"genpkey", "-algorithm", algorithm, "-out", name + ".pem"}
	for _, option := range options {
		args = append(args, "-pkeyopt", option)
	}
	k.run(args...)
	data, err := os.ReadFile(filepath.Join(k.dir, name+".pem"))
	if err != nil {
		k.t.Fatal(err)
	}
	return string(data)
}

// pemBlock splits a one-block PEM text into its BEGIN line, its base64 lines
// and its END line.
func pemBlock(t *testing.T, text string) (begin string, body []string, end string) {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if len(lines) < 3 || !strings.HasPrefix(lines[0], "-----BEGIN ") || !strings.HasPrefix(lines[len(lines)-1], "-----END ") {
		t.Fatalf("not one PEM block:\n%s", text)
	}
	return lines[0], lines[1 : len(lines)-1], lines[len(lines)-1]
}

// relabel is the one-block PEM text with the label label.
func relabel(t *testing.T, text, label string) string {
	_, body, _ := pemBlock(t, text)
	return pemBoundary("BEGIN", label) + "\n" + strings.Join(body, "\n") + "\n" + pemBoundary("END", label) + "\n"
}

// layouts are the PEM text of one key in each layout a person, an editor or a
// tool can give it, with what readPublicKey makes of each: Go's pem.Decode
// allows spaces and tabs in the base64, spaces, tabs and a carriage return at
// a line's end, text before the block, headers, and white space after it.
func layouts(t *testing.T, name, text string) []keptKeyFixture {
	t.Helper()
	begin, body, end := pemBlock(t, text)
	join := func(lines ...[]string) string {
		var all []string
		for _, part := range lines {
			all = append(all, part...)
		}
		return strings.Join(all, "\n") + "\n"
	}
	each := func(change func(string) string) []string {
		changed := make([]string, len(body))
		for i, line := range body {
			changed[i] = change(line)
		}
		return changed
	}
	spaced := each(func(line string) string {
		var b strings.Builder
		for i, r := range line {
			if i > 0 && i%16 == 0 {
				b.WriteByte(' ')
			}
			b.WriteRune(r)
		}
		return b.String()
	})
	tabbed := each(func(line string) string { return "\t" + line[:len(line)/2] + "\t" + line[len(line)/2:] })
	trailing := each(func(line string) string { return line + "  " })
	one := []string{strings.Join(body, "")}
	gapped := append(append(append([]string{}, body[:1]...), ""), body[1:]...)
	other := strings.Replace(end, "END ", "END OTHER ", 1)
	return []keptKeyFixture{
		{name: name + ", as openssl writes it", data: text, goAccepts: true},
		{name: name + ", with a trailing blank line", data: text + "\n", goAccepts: true},
		{name: name + ", with CRLF line ends", data: strings.ReplaceAll(text, "\n", "\r\n"), goAccepts: true},
		{name: name + ", with spaces inside the base64", data: join([]string{begin}, spaced, []string{end}), goAccepts: true},
		{name: name + ", with tabs inside the base64", data: join([]string{begin}, tabbed, []string{end}), goAccepts: true},
		{name: name + ", with trailing spaces on the base64 lines", data: join([]string{begin}, trailing, []string{end}), goAccepts: true},
		{name: name + ", with trailing spaces on the boundary lines", data: join([]string{begin + "  "}, body, []string{end + " \t"}), goAccepts: true},
		{name: name + ", with no final newline", data: strings.TrimSuffix(text, "\n"), goAccepts: true},
		{name: name + ", after a line of text", data: "The Pi's key, kept by hand.\n" + text, goAccepts: true},
		{name: name + ", after blank lines", data: "\n\n" + text, goAccepts: true},
		{name: name + ", on one base64 line", data: join([]string{begin}, one, []string{end}), goAccepts: true},
		{name: name + ", with a blank line inside the base64", data: join([]string{begin}, gapped, []string{end}), goAccepts: true},
		{name: name + ", with a header line", data: join([]string{begin, "Comment: kept by hand"}, body, []string{end}), goAccepts: true},
		{name: name + ", followed by a no-break space", data: text + "\u00a0\n", goAccepts: true},
		{name: name + ", after a block whose base64 does not decode", data: begin + "\nnot base64!\n" + text, goAccepts: true},
		{name: name + ", followed by text", data: text + "kept by hand\n", goAccepts: false},
		{name: name + ", twice", data: text + text, goAccepts: false},
		{name: name + ", followed by part of a second block", data: text + begin + "\npartial second key\n", goAccepts: false},
		{name: name + ", whose END line names another label", data: join([]string{begin}, body, []string{other}), goAccepts: false},
		{name: name + ", whose END line goes on after its dashes", data: join([]string{begin}, body, []string{end + "x"}), goAccepts: false},
		{name: name + ", with CR line ends alone", data: strings.ReplaceAll(text, "\n", "\r"), goAccepts: false},
	}
}

// keptKeyFixtures makes, in dir, every common key type in each encoding it has,
// one key in each layout, and the files a key file must not be: encrypted keys,
// a key under another encoding's label, an empty file.
func keptKeyFixtures(t *testing.T, openssl, dir string) []keptKeyFixture {
	t.Helper()
	k := keyMaker{t: t, openssl: openssl, dir: dir}
	var fixtures []keptKeyFixture
	add := func(name, data string, goAccepts bool) {
		fixtures = append(fixtures, keptKeyFixture{name: name, data: data, goAccepts: goAccepts})
	}
	traditional := func(name string) string {
		return k.run("pkey", "-in", name+".pem", "-traditional")
	}

	// Each common key type in each encoding it has. Go signs with RSA from 1024
	// bits; provision.sh refuses RSA under 2048 on purpose, as --key never makes
	// RSA and a weak key has no place as the Pi's identity.
	const weakRSA = "an RSA key under 2048 bits, which provision.sh refuses on purpose"
	for _, key := range []struct {
		name, algorithm string
		options         []string
		traditional     bool
		goAccepts       bool
		shellRefuses    string
	}{
		{"RSA 2048", "RSA", []string{"rsa_keygen_bits:2048"}, true, true, ""},
		{"RSA 3072", "RSA", []string{"rsa_keygen_bits:3072"}, true, true, ""},
		{"RSA 2048 of three primes", "RSA", []string{"rsa_keygen_bits:2048", "rsa_keygen_primes:3"}, true, true, ""},
		{"RSA 1024", "RSA", []string{"rsa_keygen_bits:1024"}, true, true, weakRSA},
		{"RSA 512", "RSA", []string{"rsa_keygen_bits:512"}, true, false, weakRSA},
		{"P-224", "EC", []string{"ec_paramgen_curve:P-224"}, true, true, ""},
		{"P-256", "EC", []string{"ec_paramgen_curve:P-256"}, true, true, ""},
		{"P-384", "EC", []string{"ec_paramgen_curve:P-384"}, true, true, ""},
		{"P-521", "EC", []string{"ec_paramgen_curve:P-521"}, true, true, ""},
		{"secp256k1", "EC", []string{"ec_paramgen_curve:secp256k1"}, true, false, ""},
		{"brainpoolP256r1", "EC", []string{"ec_paramgen_curve:brainpoolP256r1"}, true, false, ""},
		{"Ed25519", "ED25519", nil, false, true, ""},
		{"Ed448", "ED448", nil, false, false, ""},
		{"X25519", "X25519", nil, false, false, ""},
		{"X448", "X448", nil, false, false, ""},
		{"RSA-PSS", "RSA-PSS", []string{"rsa_keygen_bits:2048"}, false, false, ""},
	} {
		file := strings.NewReplacer(" ", "", "-", "").Replace(key.name)
		pkcs8 := k.generate(file, key.algorithm, key.options...)
		fixtures = append(fixtures, keptKeyFixture{name: key.name + ", PKCS #8", data: pkcs8, goAccepts: key.goAccepts, shellRefuses: key.shellRefuses})
		if key.traditional {
			encoding := "SEC 1"
			if key.algorithm == "RSA" {
				encoding = "PKCS #1"
			}
			fixtures = append(fixtures, keptKeyFixture{name: key.name + ", " + encoding, data: traditional(file), goAccepts: key.goAccepts, shellRefuses: key.shellRefuses})
		}
	}

	p256 := k.generate("layout", "EC", "ec_paramgen_curve:P-256")
	fixtures = append(fixtures, layouts(t, "P-256, PKCS #8", p256)...)
	fixtures = append(fixtures, layouts(t, "RSA 2048, PKCS #1", traditional("RSA2048"))...)

	// openssl ecparam -genkey writes the curve's EC PARAMETERS block before the
	// key, which readPublicKey passes over; after the key, it is a second block.
	withParameters := k.run("ecparam", "-name", "prime256v1", "-genkey")
	add("P-256, SEC 1, after its EC PARAMETERS block", withParameters, true)
	parameters := k.run("ecparam", "-name", "prime256v1")
	add("P-256, SEC 1, before an EC PARAMETERS block", traditional("P256")+parameters, false)
	// A key with its curve's explicit parameters, not the curve's name.
	explicit := k.run("ec", "-in", "P256.pem", "-param_enc", "explicit")
	add("P-256 with explicit curve parameters, SEC 1", explicit, false)
	if err := os.WriteFile(filepath.Join(dir, "explicit.pem"), []byte(explicit), 0o600); err != nil {
		t.Fatal(err)
	}
	add("P-256 with explicit curve parameters, PKCS #8", k.run("pkcs8", "-topk8", "-nocrypt", "-in", "explicit.pem"), false)
	add("P-256, PKCS #8 encrypted with an empty password", k.run("pkcs8", "-topk8", "-in", "P256.pem", "-passout", "pass:"), false)
	add("P-256, SEC 1 encrypted in the legacy PEM way", k.run("ec", "-in", "P256.pem", "-aes128", "-passout", "pass:secret"), false)
	add("RSA 2048, PKCS #8 under the label RSA PRIVATE KEY", relabel(t, k.run("pkey", "-in", "RSA2048.pem"), "RSA PRIVATE KEY"), false)
	add("RSA 2048, PKCS #1 under the label PRIVATE KEY", relabel(t, traditional("RSA2048"), "PRIVATE KEY"), false)
	add("P-256, SEC 1 under the label PRIVATE KEY", relabel(t, traditional("P256"), "PRIVATE KEY"), false)
	add("P-256, PKCS #8 under the label EC PRIVATE KEY", relabel(t, p256, "EC PRIVATE KEY"), false)
	add("an empty file", "", false)

	// A P-256 key whose stored public point is another key's. readPublicKey
	// derives the public key from the private scalar and reads it; openssl
	// puts the stored point in the certificate request, whose signature then
	// fails, so provision.sh can print no request that names this key, and
	// refuses it.
	der := k.run("ec", "-in", "P256.pem", "-outform", "DER")
	k.generate("other", "EC", "ec_paramgen_curve:P-256")
	otherPublic := k.run("pkey", "-in", "other.pem", "-pubout", "-outform", "DER")
	if len(der) < 65 || len(otherPublic) < 65 || der[len(der)-65] != 4 || otherPublic[len(otherPublic)-65] != 4 {
		t.Fatal("a P-256 key's DER does not end with its uncompressed public point")
	}
	mismatched := der[:len(der)-65] + otherPublic[len(otherPublic)-65:]
	fixtures = append(fixtures, keptKeyFixture{
		name:         "P-256, SEC 1, whose stored public point is another key's",
		data:         string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: []byte(mismatched)})),
		goAccepts:    true,
		shellRefuses: "the certificate request openssl makes with it carries the stored point and does not verify",
	})
	return fixtures
}

// TestProvisionKeepsExactlyTheKeysThePiCanUse holds that provision.sh
// --key keeps exactly the key files the Pi can use (piCanUse): those that
// readPublicKey, with which pi-secrets reads the Pi's key, reads, and whose key
// signs, as the sign-in has it. It runs provision.sh's usable_private_key and
// piCanUse over every common key type in each of its encodings, and one key in
// each PEM layout that Go's reader allows or refuses. A key the shell keeps but
// the Pi cannot use would be an identity reported as kept that fails
// (GPT-6.1 Sol's review of #212, round 5); a key the Pi can use that the shell
// refuses would have the operator replace it. The differences by design are
// named in their fixtures, so any other fails. Each fixture's Go result is held
// too, so a fixture that does not make the file it names fails here rather than
// passing as a pair of refusals.
func TestProvisionKeepsExactlyTheKeysThePiCanUse(t *testing.T) {
	t.Parallel()
	openssl, err := exec.LookPath("openssl")
	if err != nil {
		t.Fatalf("the comparison makes its keys with openssl: %v", err)
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("the comparison runs provision.sh's rule with bash: %v", err)
	}
	provision, err := filepath.Abs(filepath.Join("..", "..", "deploy", "pi", "provision.sh"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	fixtures := keptKeyFixtures(t, openssl, dir)
	usable, unusable := 0, 0
	for i, fixture := range fixtures {
		path := filepath.Join(dir, fmt.Sprintf("fixture-%03d.pem", i))
		if err := os.WriteFile(path, []byte(fixture.data), 0o600); err != nil {
			t.Fatal(err)
		}
		goErr := piCanUse(path)
		goAccepts := goErr == nil
		out, shellErr := exec.Command(bash, "-c", `source "$1" && usable_private_key "$2"`, "bash", provision, path).CombinedOutput()
		shellAccepts := shellErr == nil
		goSays := "can use it"
		if goErr != nil {
			goSays = "cannot use it: " + goErr.Error()
		}
		if goAccepts != fixture.goAccepts {
			t.Errorf("%s: the Pi %s, where the fixture expects the other: the fixture is not the file it names, or the reader changed", fixture.name, goSays)
			continue
		}
		if goAccepts {
			usable++
		} else {
			unusable++
		}
		if wantShell := goAccepts && fixture.shellRefuses == ""; shellAccepts != wantShell {
			shellSays := "keeps it"
			if !shellAccepts {
				shellSays = "refuses it: " + strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0]
			}
			t.Errorf("%s: the Pi %s; provision.sh %s", fixture.name, goSays, shellSays)
		}
	}
	if usable == 0 || unusable == 0 {
		t.Fatalf("the Pi can use %d fixtures and cannot use %d: a comparison that does not see both has not compared", usable, unusable)
	}
	t.Logf("%d fixtures: the Pi can use %d and cannot use %d", len(fixtures), usable, unusable)
}
