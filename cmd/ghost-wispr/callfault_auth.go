package main

import "github.com/sjawhar/ghost-wispr/internal/config"

// callfaultAuth is the table the Pi's callfault build serves in place of
// cfg (fault_callfault.go): cfg with its call rows that hold the call
// preference dropped, so /call admits the test pool's bridge alone, and no
// real meeting's bridge reaches a test build (spec, "The bridge's
// identity"). Every api row stays, and so does every call row without the
// preference: the test pool's.
//
// The rows are told apart by the preference, not by the accounts' emails,
// because the call pool's account is the one account the table gives the
// preference (it takes /call from the test pool's), and the code names no
// account: the table in the release's ghost-wispr.yaml does. A table whose
// call pool's account moves keeps this rule.
//
// It is in both builds, so the release build's tests check it too; cfg is
// left as it was.
func callfaultAuth(cfg config.Auth) config.Auth {
	rows := make([]config.AuthRow, 0, len(cfg.Rows))
	for _, row := range cfg.Rows {
		if row.Routes == config.RoutesCall && row.CallPreference {
			continue
		}
		rows = append(rows, row)
	}
	cfg.Rows = rows
	return cfg
}
