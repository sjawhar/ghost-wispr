package main

import (
	"maps"

	"github.com/sjawhar/ghost-wispr/internal/config"
)

// callfaultAuth is the table the Pi's callfault build serves in place of
// cfg (fault_callfault.go): cfg with every call row of each account that has
// the call preference dropped, so /call admits the test pool's bridge alone,
// and no real meeting's bridge reaches a test build (spec, "The bridge's
// identity"). Each such account is barred too (config.Auth.Barred): with no
// row it would be an account the table does not name, which observe mode
// serves on the API, where the release refuses it from the start (R17).
// Every api row stays, and so does every call row of an account without the
// preference: the test pool's.
//
// The accounts are told apart by the preference, not by their emails,
// because the call pool's account is the one account the table gives the
// preference (it takes /call from the test pool's), and the code names no
// account: the table in the release's ghost-wispr.yaml does. A table whose
// call pool's account moves keeps this rule. The preference is read by the
// rule the release's authorizer reads (config.Auth.CallPreferred), so the
// account a release prefers is the one this table keeps out, also when it
// has a second call row without the flag.
//
// It is in both builds, so the release build's tests check it too; cfg is
// left as it was.
func callfaultAuth(cfg config.Auth) config.Auth {
	preferred := cfg.CallPreferred()
	rows := make([]config.AuthRow, 0, len(cfg.Rows))
	for _, row := range cfg.Rows {
		if row.Kind == config.PrincipalAccount && row.Routes == config.RoutesCall && preferred[row.Email] {
			continue
		}
		rows = append(rows, row)
	}
	cfg.Rows = rows
	barred := maps.Clone(cfg.Barred)
	if barred == nil {
		barred = map[string]bool{}
	}
	maps.Copy(barred, preferred)
	cfg.Barred = barred
	return cfg
}
