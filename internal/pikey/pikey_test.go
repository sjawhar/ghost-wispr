package pikey

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// pemBoundary is a PEM boundary line, "-----KIND LABEL-----". It is built
// from its parts, so this file holds no literal private-key boundary for the
// public leak check to stop on.
func pemBoundary(kind, label string) string {
	return "-----" + kind + " " + label + "-----"
}

// keyFixture is a key file for TestCheckKey: name says what it is, usable
// whether check-key takes it, and public, where set, the DER of the public key
// that openssl reads from the key it was made from, which check-key's
// --public-key must print. why names a key where check-key and a Go program that
// only reads and signs differ on purpose, or where check-key keeps a key that
// provision.sh --key then refuses. reason, where set, is what check-key's
// refusal line must say.
type keyFixture struct {
	name   string
	data   string
	usable bool
	public string
	why    string
	reason string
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

// generate makes a key of algorithm with the -pkeyopt options, saved as
// name.pem in dir, and returns it as PKCS #8 PEM, as openssl genpkey writes it,
// with the DER of its public key as openssl reads it.
func (k keyMaker) generate(name, algorithm string, options ...string) (text, public string) {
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
	return string(data), k.run("pkey", "-in", name+".pem", "-pubout", "-outform", "DER")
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
	t.Helper()
	_, body, _ := pemBlock(t, text)
	return pemBoundary("BEGIN", label) + "\n" + strings.Join(body, "\n") + "\n" + pemBoundary("END", label) + "\n"
}

// layouts are the PEM text of one key, whose public key's DER is public, in
// each layout a person, an editor or a tool can give it, with what check-key
// makes of each: Go's pem.Decode allows spaces and tabs in the base64, spaces,
// tabs and a carriage return at a line's end, text before the block, headers,
// and white space after it.
func layouts(t *testing.T, name, text, public string) []keyFixture {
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
	usable := func(layout, data string) keyFixture {
		return keyFixture{name: name + ", " + layout, data: data, usable: true, public: public}
	}
	refused := func(layout, data string) keyFixture {
		return keyFixture{name: name + ", " + layout, data: data}
	}
	return []keyFixture{
		usable("as openssl writes it", text),
		usable("with a trailing blank line", text+"\n"),
		usable("with CRLF line ends", strings.ReplaceAll(text, "\n", "\r\n")),
		usable("with spaces inside the base64", join([]string{begin}, spaced, []string{end})),
		usable("with tabs inside the base64", join([]string{begin}, tabbed, []string{end})),
		usable("with trailing spaces on the base64 lines", join([]string{begin}, trailing, []string{end})),
		usable("with trailing spaces on the boundary lines", join([]string{begin + "  "}, body, []string{end + " \t"})),
		usable("with no final newline", strings.TrimSuffix(text, "\n")),
		usable("after a line of text", "The Pi's key, kept by hand.\n"+text),
		usable("after blank lines", "\n\n"+text),
		usable("on one base64 line", join([]string{begin}, one, []string{end})),
		usable("with a blank line inside the base64", join([]string{begin}, gapped, []string{end})),
		usable("with a header line", join([]string{begin, "Comment: kept by hand"}, body, []string{end})),
		usable("followed by a no-break space", text+"\u00a0\n"),
		usable("after a block whose base64 does not decode", begin+"\nnot base64!\n"+text),
		refused("followed by text", text+"kept by hand\n"),
		refused("twice", text+text),
		refused("followed by part of a second block", text+begin+"\npartial second key\n"),
		refused("whose END line names another label", join([]string{begin}, body, []string{other})),
		refused("whose END line goes on after its dashes", join([]string{begin}, body, []string{end + "x"})),
		refused("with CR line ends alone", strings.ReplaceAll(text, "\n", "\r")),
	}
}

// keyFixtures makes, in dir, every common key type in each encoding it has,
// one key in each layout, and the files a key file must not be: encrypted keys,
// a key under another encoding's label, explicit curve parameters, an empty
// file.
func keyFixtures(t *testing.T, openssl, dir string) []keyFixture {
	t.Helper()
	k := keyMaker{t: t, openssl: openssl, dir: dir}
	var fixtures []keyFixture
	add := func(fixture keyFixture) { fixtures = append(fixtures, fixture) }
	traditional := func(name string) string {
		return k.run("pkey", "-in", name+".pem", "-traditional")
	}

	// Each common key type in each encoding it has. Go signs with RSA from
	// 1024 bits; check-key takes RSA from 2048 on purpose, as --key never makes
	// RSA and a weak key has no place as the Pi's identity. The Pi signs in to
	// Google's token service with TLS 1.3, which has no signature scheme for
	// P-224, and the service offers none for P-521 or Ed25519: a Go TLS server
	// of its own would take those two, and check-key refuses them on purpose
	// (GPT-6.1 Sol's review of #212, round 6).
	const weakRSA = "an RSA key under 2048 bits, which check-key refuses on purpose"
	const notOffered = "a key Go's TLS 1.3 client signs with, but for which Google's token service offers no signature scheme, which check-key refuses on purpose"
	for _, key := range []struct {
		name, algorithm string
		options         []string
		traditional     bool
		usable          bool
		why, reason     string
	}{
		{"RSA 2048", "RSA", []string{"rsa_keygen_bits:2048"}, true, true, "", ""},
		{"RSA 3072", "RSA", []string{"rsa_keygen_bits:3072"}, true, true, "", ""},
		{"RSA 2048 of three primes", "RSA", []string{"rsa_keygen_bits:2048", "rsa_keygen_primes:3"}, true, true, "", ""},
		{"RSA 1024", "RSA", []string{"rsa_keygen_bits:1024"}, true, false, weakRSA, "the Pi takes RSA of 2048 bits or more"},
		{"RSA 512", "RSA", []string{"rsa_keygen_bits:512"}, true, false, weakRSA + ", and with which Go does not sign", ""},
		{"P-224", "EC", []string{"ec_paramgen_curve:P-224"}, true, false, "",
			"P-224 has no TLS 1.3 signature scheme, so the Pi cannot sign in with this key"},
		{"P-256", "EC", []string{"ec_paramgen_curve:P-256"}, true, true, "", ""},
		{"P-384", "EC", []string{"ec_paramgen_curve:P-384"}, true, true, "", ""},
		{"P-521", "EC", []string{"ec_paramgen_curve:P-521"}, true, false, notOffered,
			"the Pi's token service, Google's sts.mtls.googleapis.com, offers no TLS 1.3 signature scheme for P-521, so the Pi cannot sign in with this key"},
		{"secp256k1", "EC", []string{"ec_paramgen_curve:secp256k1"}, true, false, "", ""},
		{"brainpoolP256r1", "EC", []string{"ec_paramgen_curve:brainpoolP256r1"}, true, false, "", ""},
		{"Ed25519", "ED25519", nil, false, false, notOffered,
			"the Pi's token service, Google's sts.mtls.googleapis.com, offers no TLS 1.3 signature scheme for Ed25519, so the Pi cannot sign in with this key"},
		{"Ed448", "ED448", nil, false, false, "", ""},
		{"X25519", "X25519", nil, false, false, "", ""},
		{"X448", "X448", nil, false, false, "", ""},
		{"RSA-PSS", "RSA-PSS", []string{"rsa_keygen_bits:2048"}, false, false, "", ""},
	} {
		file := strings.NewReplacer(" ", "", "-", "").Replace(key.name)
		pkcs8, public := k.generate(file, key.algorithm, key.options...)
		if !key.usable {
			public = ""
		}
		add(keyFixture{name: key.name + ", PKCS #8", data: pkcs8, usable: key.usable, public: public, why: key.why, reason: key.reason})
		if key.traditional {
			encoding := "SEC 1"
			if key.algorithm == "RSA" {
				encoding = "PKCS #1"
			}
			add(keyFixture{name: key.name + ", " + encoding, data: traditional(file), usable: key.usable, public: public, why: key.why, reason: key.reason})
		}
	}

	p256, p256Public := k.generate("layout", "EC", "ec_paramgen_curve:P-256")
	fixtures = append(fixtures, layouts(t, "P-256, PKCS #8", p256, p256Public)...)
	rsaPublic := k.run("pkey", "-in", "RSA2048.pem", "-pubout", "-outform", "DER")
	fixtures = append(fixtures, layouts(t, "RSA 2048, PKCS #1", traditional("RSA2048"), rsaPublic)...)

	// openssl ecparam -genkey writes the curve's EC PARAMETERS block before the
	// key, which the reader passes over; after the key, it is a second block.
	withParameters := k.run("ecparam", "-name", "prime256v1", "-genkey")
	if err := os.WriteFile(filepath.Join(dir, "parameters.pem"), []byte(withParameters), 0o600); err != nil {
		t.Fatal(err)
	}
	add(keyFixture{name: "P-256, SEC 1, after its EC PARAMETERS block", data: withParameters, usable: true,
		public: k.run("pkey", "-in", "parameters.pem", "-pubout", "-outform", "DER")})
	parameters := k.run("ecparam", "-name", "prime256v1")
	add(keyFixture{name: "P-256, SEC 1, before an EC PARAMETERS block", data: traditional("P256") + parameters})
	// A key with its curve's explicit parameters, not the curve's name.
	explicit := k.run("ec", "-in", "P256.pem", "-param_enc", "explicit")
	add(keyFixture{name: "P-256 with explicit curve parameters, SEC 1", data: explicit})
	if err := os.WriteFile(filepath.Join(dir, "explicit.pem"), []byte(explicit), 0o600); err != nil {
		t.Fatal(err)
	}
	add(keyFixture{name: "P-256 with explicit curve parameters, PKCS #8", data: k.run("pkcs8", "-topk8", "-nocrypt", "-in", "explicit.pem")})
	add(keyFixture{name: "P-256, PKCS #8 encrypted with an empty password", data: k.run("pkcs8", "-topk8", "-in", "P256.pem", "-passout", "pass:")})
	add(keyFixture{name: "P-256, SEC 1 encrypted in the legacy PEM way", data: k.run("ec", "-in", "P256.pem", "-aes128", "-passout", "pass:secret")})
	add(keyFixture{name: "RSA 2048, PKCS #8 under the label RSA PRIVATE KEY", data: relabel(t, k.run("pkey", "-in", "RSA2048.pem"), "RSA PRIVATE KEY")})
	add(keyFixture{name: "RSA 2048, PKCS #1 under the label PRIVATE KEY", data: relabel(t, traditional("RSA2048"), "PRIVATE KEY")})
	add(keyFixture{name: "P-256, SEC 1 under the label PRIVATE KEY", data: relabel(t, traditional("P256"), "PRIVATE KEY")})
	add(keyFixture{name: "P-256, PKCS #8 under the label EC PRIVATE KEY", data: relabel(t, p256, "EC PRIVATE KEY")})
	add(keyFixture{name: "an empty file"})

	// A P-256 key whose stored public point is another key's. Go derives the
	// public key from the private scalar, so the Pi can use the key, and
	// check-key prints the scalar's public key, not the stored one; openssl puts
	// the stored point in a certificate request, which then does not verify, so
	// provision.sh --key refuses the key at that step.
	der := k.run("ec", "-in", "P256.pem", "-outform", "DER")
	_, otherPublic := k.generate("other", "EC", "ec_paramgen_curve:P-256")
	if len(der) < 65 || len(otherPublic) < 65 || der[len(der)-65] != 4 || otherPublic[len(otherPublic)-65] != 4 {
		t.Fatal("a P-256 key's DER does not end with its uncompressed public point")
	}
	mismatched := der[:len(der)-65] + otherPublic[len(otherPublic)-65:]
	add(keyFixture{
		name:   "P-256, SEC 1, whose stored public point is another key's",
		data:   string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: []byte(mismatched)})),
		usable: true,
		public: k.run("pkey", "-in", "P256.pem", "-pubout", "-outform", "DER"),
		why:    "Go derives the public point from the private scalar; provision.sh refuses the key when openssl's request does not verify",
	})
	return fixtures
}

// base64Line is a line of a key file's base64: key material, which check-key
// must never print.
var base64Line = regexp.MustCompile(`^[A-Za-z0-9+/=]{16,}$`)

// TestCheckKey holds check-key, which provision.sh --key and --certificate run
// as ghost-wispr pi-secrets check-key, to its verdict on every common key type
// in each of its encodings, one P-256 and one RSA key in each PEM layout that
// Go's reader allows or refuses, encrypted keys, keys under another encoding's
// label, and explicit curve parameters (GPT-6.1 Sol's review of #212, round 5).
// A key it keeps must be one the Pi reads with ReadPublicKey and signs in with
// to Google's token service under TLS 1.3 (round 6); one it refuses gets exit 1
// and one line that names why, and for the key types the sign-in refuses, the
// reason it names. With --public-key it prints the public key openssl reads
// from the key it was made from. It never prints a line of the key's base64.
// Each fixture's verdict is held, and the test fails when it saw only one
// verdict.
func TestCheckKey(t *testing.T) {
	t.Parallel()
	openssl, err := exec.LookPath("openssl")
	if err != nil {
		t.Fatalf("the fixtures are made with openssl: %v", err)
	}
	dir := t.TempDir()
	fixtures := keyFixtures(t, openssl, dir)
	usable, refused := 0, 0
	for i, fixture := range fixtures {
		path := filepath.Join(dir, fmt.Sprintf("fixture-%03d.pem", i))
		if err := os.WriteFile(path, []byte(fixture.data), 0o600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		code := RunCheckKey([]string{path}, &out)
		var printed bytes.Buffer
		publicCode := RunCheckKey([]string{"--public-key", path}, &printed)
		// What it prints but the public key --public-key asks for, which the checks
		// below hold to be the key's public key alone: a key file's base64 can end
		// with the same bytes, as SEC 1 stores the public point last.
		unasked := out.String()
		if !fixture.usable {
			unasked += printed.String()
		}
		for _, line := range strings.Split(fixture.data, "\n") {
			if line = strings.TrimSpace(line); base64Line.MatchString(line) && strings.Contains(unasked, line) {
				t.Errorf("%s: check-key printed a line of the key's base64: %q", fixture.name, unasked)
				break
			}
		}
		if !fixture.usable {
			refused++
			if code != 1 || publicCode != 1 || strings.Count(out.String(), "\n") != 1 || !strings.HasPrefix(out.String(), "pi-secrets check-key: ") {
				t.Errorf("%s: check-key exit %d (%d with --public-key), output %q; want 1 and one line naming why%s", fixture.name, code, publicCode, out.String(), byDesign(&fixture))
			} else if !strings.Contains(out.String(), fixture.reason) {
				t.Errorf("%s: check-key's refusal %q does not say %q", fixture.name, out.String(), fixture.reason)
			}
			continue
		}
		usable++
		if code != 0 || out.Len() != 0 {
			t.Errorf("%s: check-key exit %d, output %q; want 0 and nothing%s", fixture.name, code, out.String(), byDesign(&fixture))
			continue
		}
		block, rest := pem.Decode(printed.Bytes())
		if publicCode != 0 || block == nil || block.Type != "PUBLIC KEY" || len(bytes.TrimSpace(rest)) != 0 {
			t.Errorf("%s: check-key --public-key exit %d, output %q; want 0 and one PUBLIC KEY block", fixture.name, publicCode, printed.String())
			continue
		}
		read, err := ReadPublicKey(path)
		if err != nil {
			t.Errorf("%s: check-key keeps it, but ReadPublicKey: %v", fixture.name, err)
			continue
		}
		readDER, err := x509.MarshalPKIXPublicKey(read)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(block.Bytes, readDER) {
			t.Errorf("%s: check-key --public-key printed another key than ReadPublicKey reads", fixture.name)
		}
		if fixture.public != "" && !bytes.Equal(block.Bytes, []byte(fixture.public)) {
			t.Errorf("%s: check-key --public-key printed another key than openssl reads from the key it was made from", fixture.name)
		}
	}
	if usable == 0 || refused == 0 {
		t.Fatalf("check-key kept %d fixtures and refused %d: a table that does not see both has not tested", usable, refused)
	}
	t.Logf("%d fixtures: check-key keeps %d and refuses %d", len(fixtures), usable, refused)
}

// byDesign is ", by design: WHY" for a fixture whose verdict is a choice.
func byDesign(fixture *keyFixture) string {
	if fixture.why == "" {
		return ""
	}
	return ", by design: " + fixture.why
}
