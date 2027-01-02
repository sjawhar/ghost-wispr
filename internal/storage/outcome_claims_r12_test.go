package storage

// A write made under a claim lands only for the attempt that holds the
// row's number, and only once. These tests find every claim-taking write by
// reflection, so a new one is covered without a new test. What differs
// between trees (claim types, starts) is in outcome_claims_seams_test.go.

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const ownedClaimSession = "20261120080131"

// claimWriters are the *SQLiteStore methods with a claim parameter.
func claimWriters(t *testing.T) []reflect.Method {
	t.Helper()
	types := seamClaimTypes()
	st := reflect.TypeOf(&SQLiteStore{})
	var out []reflect.Method
	for i := range st.NumMethod() {
		m := st.Method(i)
		for j := 1; j < m.Type.NumIn(); j++ {
			if slices.Contains(types, m.Type.In(j)) {
				out = append(out, m)
				break
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("UNKNOWN: no method takes a claim, so these tests check nothing")
	}
	return out
}

// claimType is the claim parameter's type of writer m.
func claimType(m *reflect.Method) reflect.Type {
	types := seamClaimTypes()
	for j := 1; j < m.Type.NumIn(); j++ {
		if slices.Contains(types, m.Type.In(j)) {
			return m.Type.In(j)
		}
	}
	return nil
}

// callWriter calls writer m on session id with claim, the session id as the
// first string, word as every other string, and zero values elsewhere.
func callWriter(s *SQLiteStore, m *reflect.Method, id string, claim reflect.Value, word string) {
	args := []reflect.Value{reflect.ValueOf(s)}
	idSet := false
	for j := 1; j < m.Type.NumIn(); j++ {
		in := m.Type.In(j)
		switch {
		case in == claim.Type():
			args = append(args, claim)
		case in.Kind() == reflect.String && !idSet:
			args = append(args, reflect.ValueOf(id))
			idSet = true
		case in.Kind() == reflect.String:
			args = append(args, reflect.ValueOf(word))
		default:
			args = append(args, reflect.Zero(in))
		}
	}
	m.Func.Call(args)
}

// claimRow is the row's outcome and delivery columns (seamRowColumns).
func claimRow(t *testing.T, s *SQLiteStore, id string) string {
	t.Helper()
	var out string
	err := s.db.QueryRow(`SELECT `+strings.Join(seamRowColumns(), " || '|' || ")+` FROM sessions WHERE id = ?`, id).Scan(&out)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func openClaimStore(t *testing.T) *SQLiteStore {
	t.Helper()
	s, err := NewSQLiteStore(filepath.Join(t.TempDir(), "claims.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	seamEndedSession(t, s, ownedClaimSession)
	return s
}

// TestEveryClaimWriteRefusesAStaleOrZeroClaim: a write under the claim of a
// superseded start, or under the zero claim (which no start makes), changes
// nothing. Its control is the same write under the current claim, which must
// change the row, or this test could not see a write at all.
func TestEveryClaimWriteRefusesAStaleOrZeroClaim(t *testing.T) {
	runParallel(t)
	for _, m := range claimWriters(t) {
		typ := claimType(&m)
		t.Run(m.Name+"/stale", func(t *testing.T) {
			s := openClaimStore(t)
			stale := seamStart(t, s, ownedClaimSession, typ)
			seamStart(t, s, ownedClaimSession, typ)
			before := claimRow(t, s, ownedClaimSession)
			callWriter(s, &m, ownedClaimSession, stale, "stale")
			if after := claimRow(t, s, ownedClaimSession); after != before {
				t.Errorf("%s under a superseded claim changed the row: %q -> %q", m.Name, before, after)
			}
		})
		t.Run(m.Name+"/zero", func(t *testing.T) {
			s := openClaimStore(t)
			before := claimRow(t, s, ownedClaimSession)
			callWriter(s, &m, ownedClaimSession, reflect.Zero(typ), "zero")
			if after := claimRow(t, s, ownedClaimSession); after != before {
				t.Errorf("%s under the zero claim changed the row: %q -> %q", m.Name, before, after)
			}
		})
		t.Run(m.Name+"/control-current-claim-writes", func(t *testing.T) {
			s := openClaimStore(t)
			current := seamStart(t, s, ownedClaimSession, typ)
			before := claimRow(t, s, ownedClaimSession)
			callWriter(s, &m, ownedClaimSession, current, "completed")
			if after := claimRow(t, s, ownedClaimSession); after == before {
				t.Errorf("UNKNOWN: %s under the current claim changed nothing (%q), so the stale and zero cases cannot show a refusal", m.Name, before)
			}
		})
	}
}

// TestAClaimWritesOnce: a second write under the same claim changes no
// outcome column and no delivery column.
func TestAClaimWritesOnce(t *testing.T) {
	runParallel(t)
	for _, m := range claimWriters(t) {
		typ := claimType(&m)
		t.Run(m.Name, func(t *testing.T) {
			s := openClaimStore(t)
			claim := seamStart(t, s, ownedClaimSession, typ)
			before := claimRow(t, s, ownedClaimSession)
			callWriter(s, &m, ownedClaimSession, claim, "completed")
			first := claimRow(t, s, ownedClaimSession)
			if first == before {
				t.Fatalf("UNKNOWN: %s under its claim changed nothing (%q), so a second write cannot show", m.Name, first)
			}
			callWriter(s, &m, ownedClaimSession, claim, "second")
			if second := claimRow(t, s, ownedClaimSession); second != first {
				t.Errorf("%s wrote twice under one claim: %q -> %q", m.Name, first, second)
			}
		})
	}
}

// TestAnOwnerNumberDecreaseRaises: the order test's check that a number never
// goes down is a normal trigger on its database file; a TEMP trigger would
// bind only the one pooled connection that made it. Every pooled connection
// must refuse a decrease.
func TestAnOwnerNumberDecreaseRaises(t *testing.T) {
	runParallel(t)
	s := openClaimStore(t)
	for _, number := range seamOwnerNumbers() {
		if _, err := s.db.Exec(`CREATE TRIGGER ` + number + `_never_decreases BEFORE UPDATE OF ` + number + ` ON sessions
			WHEN NEW.` + number + ` < OLD.` + number + ` BEGIN SELECT RAISE(ABORT, 'an owner number decreased'); END`); err != nil {
			t.Fatal(err)
		}
	}
	for _, typ := range seamClaimTypes() {
		seamStart(t, s, ownedClaimSession, typ)
	}
	s.db.SetMaxOpenConns(4)
	for _, number := range seamOwnerNumbers() {
		var held []*sql.Conn
		for i := range 4 {
			c, err := s.db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			held = append(held, c)
			if _, err := c.ExecContext(t.Context(), `UPDATE sessions SET `+number+` = `+number+` - 1 WHERE id = ?`, ownedClaimSession); err == nil {
				t.Errorf("connection %d: a decrease of %s passed the trigger", i, number)
			}
		}
		for _, c := range held {
			_ = c.Close()
		}
	}
}
