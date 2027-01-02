package cipherclient

import (
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/sjawhar/envoy/internal/redact"
)

const (
	PersonVar     = "AGENT_SECRETS_PERSON"
	SignInCommand = "agent-secrets login"
)

var ErrNoSignIn = errors.New("nobody is signed in on this machine; " + Hint(FailureNoSignIn))

const SignInStoreName = "the sign-in store (" + SignInDirVar + ", or $XDG_STATE_HOME/agent-secrets/signins where it is unset)"

type SignInRecord struct {
	Person       string    `json:"person"`
	Issuer       string    `json:"issuer"`
	ClientID     string    `json:"client_id"`
	RefreshToken string    `json:"refresh_token"`
	BoxKey       string    `json:"box_key"`
	Thumbprint   string    `json:"thumbprint"`
	EnrollmentID string    `json:"enrollment_id,omitempty"`
	SignedInAt   time.Time `json:"signed_in_at"`

	binding  SignInBinding
	fileName string
	fields   map[string]json.RawMessage
}

// SignInBinding identifies a selected record and the fields that survive an enrollment renewal.
type SignInBinding struct {
	Revision   string `json:"revision"`
	Lineage    string `json:"lineage"`
	Enrollment string `json:"enrollment"`
}

// Binding returns the fingerprints of a record read from the sign-in store.
func (r SignInRecord) Binding() SignInBinding {
	return r.binding
}

func signInDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (r *SignInRecord) bind(directoryID, fileID string, modified time.Time, raw []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	for field := range fields {
		if strings.EqualFold(field, "enrollment_id") {
			delete(fields, field)
		}
	}
	lineage, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	var enrollmentDigest string
	if r.EnrollmentID != "" {
		enrollmentDigest = signInDigest([]byte(r.EnrollmentID))
	}
	r.fields = fields
	r.binding = SignInBinding{
		Revision:   signInDigest(fmt.Appendf(nil, "%q:%q:%s:%d:%s", directoryID, r.fileName, fileID, modified.UnixNano(), signInDigest(raw))),
		Lineage:    signInDigest(fmt.Appendf(nil, "%q:%q:%s", directoryID, r.fileName, lineage)),
		Enrollment: enrollmentDigest,
	}
	return nil
}

var errSignInChanged = errors.New("the selected sign-in changed while registering its session")

func (r SignInRecord) Key() (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(r.BoxKey))
	if block == nil {
		return nil, fmt.Errorf("%s's sign-in holds no PEM box key", r.Person)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s's box key is not a PKCS#8 private key", r.Person)
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s's box key is not an ECDSA private key", r.Person)
	}
	return key, nil
}

type SignInStore struct {
	Dir string
}

func signInFileName(person string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(person))))
	return hex.EncodeToString(sum[:]) + ".json"
}

func (s SignInStore) Path(person string) string {
	return filepath.Join(s.Dir, signInFileName(person))
}

// PathOf returns the location of a record, preserving its filename when read from this store.
func (s SignInStore) PathOf(record SignInRecord) string {
	if record.fileName == "" {
		return s.Path(record.Person)
	}
	return filepath.Join(s.Dir, record.fileName)
}

func (s SignInStore) RenewalDir(person string) string {
	return strings.TrimSuffix(s.Path(person), ".json") + ".renewal"
}

type signInDirectory struct {
	root *os.Root
	id   string
}

func openSignInDirectory(root *os.Root) (signInDirectory, error) {
	file, err := root.Open(".")
	if err != nil {
		return signInDirectory{}, fmt.Errorf("open %s to identify it: %w", SignInStoreName, redact.File(err))
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return signInDirectory{}, fmt.Errorf("stat %s to identify it: %w", SignInStoreName, redact.File(err))
	}
	id, err := signInFileID(file, info)
	if err != nil {
		return signInDirectory{}, fmt.Errorf("identify %s: %w", SignInStoreName, redact.File(err))
	}
	return signInDirectory{root: root, id: id}, nil
}

func (s SignInStore) whileWriteLocked(write func(signInDirectory) error) error {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return fmt.Errorf("make %s: %w", SignInStoreName, redact.File(err))
	}
	root, err := os.OpenRoot(s.Dir)
	if err != nil {
		return fmt.Errorf("open %s: %w", SignInStoreName, redact.File(err))
	}
	defer root.Close()
	if err := root.Chmod(".", 0o700); err != nil {
		return fmt.Errorf("hold %s to this person's own user: %w", SignInStoreName, redact.File(err))
	}
	lock, err := root.OpenFile(".record-write-lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("open the write lock in %s: %w", SignInStoreName, redact.File(err))
	}
	defer lock.Close()
	if err := lockSignInFile(lock); err != nil {
		return fmt.Errorf("lock %s for a write: %w", SignInStoreName, redact.File(err))
	}
	dir, err := openSignInDirectory(root)
	if err != nil {
		return err
	}
	return write(dir)
}

func (s SignInStore) Write(record SignInRecord) error {
	_, err := s.Replace(record)
	return err
}

// Replace saves a fresh login and returns the key thumbprints of the sign-ins it supersedes.
func (s SignInStore) Replace(record SignInRecord) ([]string, error) {
	var earlierKeys []string
	err := s.whileWriteLocked(func(dir signInDirectory) error {
		name := signInFileName(record.Person)
		records, err := dir.list(name)
		if err != nil {
			return err
		}
		if existing, err := dir.read(name); err == nil {
			if signInFileName(existing.Person) != name {
				return fmt.Errorf("the sign-in file in %s belongs to another person", SignInStoreName)
			}
			records = append(records, existing)
		}
		if err := dir.write(name, record.Person, record); err != nil {
			return err
		}
		for _, earlier := range records {
			if signInFileName(earlier.Person) != name {
				continue
			}
			if earlier.fileName != name {
				if err := dir.root.Remove(earlier.fileName); err != nil && !errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("remove a superseded sign-in from %s: %w", SignInStoreName, redact.File(err))
				}
			}
			if earlier.Thumbprint != "" && !slices.Contains(earlierKeys, earlier.Thumbprint) {
				earlierKeys = append(earlierKeys, earlier.Thumbprint)
			}
		}
		return nil
	})
	return earlierKeys, err
}

// UpdateEnrollment stores a renewed enrollment only while the same login still holds.
func (s SignInStore) UpdateEnrollment(prior SignInRecord, enrollment string) (SignInRecord, error) {
	return s.updateEnrollment(prior, enrollment, false)
}

// UpdateBoundEnrollment stores an enrollment while the exact selected record still holds.
func (s SignInStore) UpdateBoundEnrollment(prior SignInRecord, enrollment string) (SignInRecord, error) {
	return s.updateEnrollment(prior, enrollment, true)
}

func (s SignInStore) updateEnrollment(prior SignInRecord, enrollment string, bound bool) (SignInRecord, error) {
	if prior.binding.Lineage == "" || enrollment == "" {
		return SignInRecord{}, errSignInChanged
	}
	var renewed SignInRecord
	err := s.whileWriteLocked(func(dir signInDirectory) error {
		records, err := dir.list("")
		if err != nil {
			return err
		}
		current, err := chooseSignIn(records, prior.Person)
		if err != nil {
			return err
		}
		if prior.binding.Lineage != current.binding.Lineage || (bound && prior.binding.Revision != current.binding.Revision) {
			return errSignInChanged
		}
		value, _ := json.Marshal(enrollment)
		current.fields["enrollment_id"] = value
		if err := dir.write(current.fileName, current.Person, current.fields); err != nil {
			return err
		}
		renewed, err = dir.read(current.fileName)
		return err
	})
	return renewed, err
}

func (s signInDirectory) write(name, person string, content any) error {
	raw, err := json.MarshalIndent(content, "", "  ")
	if err != nil {
		return err
	}
	if err := s.writeFileAtomic(name, append(raw, '\n')); err != nil {
		return fmt.Errorf("keep %s's sign-in in %s: %w", person, SignInStoreName, redact.File(err))
	}
	return nil
}

func (s SignInStore) Read(path string) (SignInRecord, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return SignInRecord{}, fmt.Errorf("locate a sign-in in %s: %w", SignInStoreName, redact.File(err))
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return SignInRecord{}, fmt.Errorf("open the directory of a sign-in in %s: %w", SignInStoreName, redact.File(err))
	}
	defer root.Close()
	dir, err := openSignInDirectory(root)
	if err != nil {
		return SignInRecord{}, err
	}
	return dir.read(filepath.Base(path))
}

func (s signInDirectory) read(name string) (SignInRecord, error) {
	file, err := s.root.Open(name)
	if err != nil {
		return SignInRecord{}, fmt.Errorf("open a sign-in in %s: %w", SignInStoreName, redact.File(err))
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return SignInRecord{}, fmt.Errorf("stat a sign-in in %s: %w", SignInStoreName, redact.File(err))
	}
	if !info.Mode().IsRegular() {
		return SignInRecord{}, fmt.Errorf("a sign-in in %s is not a regular file", SignInStoreName)
	}
	raw, err := io.ReadAll(file)
	if err != nil {
		return SignInRecord{}, fmt.Errorf("read a sign-in in %s: %w", SignInStoreName, redact.File(err))
	}
	named, err := s.root.Stat(name)
	if err != nil {
		return SignInRecord{}, fmt.Errorf("stat the selected sign-in in %s: %w", SignInStoreName, redact.File(err))
	}
	if !os.SameFile(info, named) || info.Size() != named.Size() || !info.ModTime().Equal(named.ModTime()) {
		return SignInRecord{}, errors.New("the selected sign-in changed while it was read")
	}
	var record SignInRecord
	if json.Unmarshal(raw, &record) != nil {
		return SignInRecord{}, WithHint(fmt.Errorf("a sign-in in %s is not a sign-in record", SignInStoreName), FailureNoSignIn)
	}
	if record.Person == "" || record.RefreshToken == "" || record.BoxKey == "" {
		return SignInRecord{}, WithHint(fmt.Errorf("a sign-in in %s names no person, no refresh token or no box key", SignInStoreName), FailureNoSignIn)
	}
	id, err := signInFileID(file, info)
	if err != nil {
		return SignInRecord{}, fmt.Errorf("identify a sign-in in %s: %w", SignInStoreName, redact.File(err))
	}
	record.fileName = name
	if err := record.bind(s.id, id, info.ModTime(), raw); err != nil {
		return SignInRecord{}, fmt.Errorf("could not identify a sign-in record in %s", SignInStoreName)
	}
	return record, nil
}

func (s SignInStore) List() ([]SignInRecord, error) {
	root, err := os.OpenRoot(s.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", SignInStoreName, redact.File(err))
	}
	defer root.Close()
	dir, err := openSignInDirectory(root)
	if err != nil {
		return nil, err
	}
	return dir.list("")
}

func (s signInDirectory) list(except string) ([]SignInRecord, error) {
	entries, err := fs.ReadDir(s.root.FS(), ".")
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", SignInStoreName, redact.File(err))
	}
	var records []SignInRecord
	for _, entry := range entries {
		if entry.Name() == except || entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		record, err := s.read(entry.Name())
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	slices.SortFunc(records, func(a, b SignInRecord) int { return strings.Compare(a.Person, b.Person) })
	return records, nil
}

func (s SignInStore) Choose(person string) (SignInRecord, error) {
	records, err := s.List()
	if err != nil {
		return SignInRecord{}, err
	}
	return chooseSignIn(records, person)
}

func chooseSignIn(records []SignInRecord, person string) (SignInRecord, error) {
	person = strings.ToLower(strings.TrimSpace(person))
	switch {
	case len(records) == 0:
		return SignInRecord{}, ErrNoSignIn
	case person != "":
		var match SignInRecord
		for _, record := range records {
			if strings.EqualFold(record.Person, person) {
				if match.Person != "" {
					return SignInRecord{}, fmt.Errorf("more than one record matches the selected person in %s", SignInStoreName)
				}
				match = record
			}
		}
		if match.Person != "" {
			return match, nil
		}
		return SignInRecord{}, WithHint(fmt.Errorf("%s names nobody signed in on this machine; signed in here: %s",
			PersonVar, namesOf(records)), FailureNoSignIn)
	case len(records) == 1:
		return records[0], nil
	default:
		return SignInRecord{}, fmt.Errorf("%d people are signed in on this machine (%s), so this session must say which one it acts for: set %s to one of them",
			len(records), namesOf(records), PersonVar)
	}
}

func namesOf(records []SignInRecord) string {
	names := make([]string, len(records))
	for i, record := range records {
		names[i] = record.Person
	}
	return strings.Join(names, ", ")
}

func (s signInDirectory) writeFileAtomic(name string, data []byte) error {
	tmp, tmpName, err := s.createTemp(name)
	if err != nil {
		return err
	}
	defer s.root.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return s.root.Rename(tmpName, name)
}

func (s signInDirectory) createTemp(name string) (*os.File, string, error) {
	for range 10 {
		tmpName := "." + name + "." + rand.Text()
		tmp, err := s.root.OpenFile(tmpName, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if !errors.Is(err, os.ErrExist) {
			return tmp, tmpName, err
		}
	}
	return nil, "", os.ErrExist
}
