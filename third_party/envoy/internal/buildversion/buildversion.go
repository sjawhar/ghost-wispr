package buildversion

import (
	"regexp"
	"runtime/debug"
)

var tag string

var commit string

var fullCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)

func ConnectionBuild() string {
	if fullCommit.MatchString(commit) {
		return "legion@" + commit
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	var revision, modified string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			revision = s.Value
		case "vcs.modified":
			modified = s.Value
		}
	}
	if modified != "false" || !fullCommit.MatchString(revision) {
		return ""
	}
	return "legion@" + revision
}

type Build struct {
	Tag      string
	Commit   string
	Revision string
	Modified bool
}

func Current() Build {
	b := Build{Tag: tag, Commit: commit}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return b
	}
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			b.Revision = s.Value
		case "vcs.modified":
			b.Modified = s.Value == "true"
		}
	}
	return b
}

func String() string {
	b := Current()
	switch {
	case b.Tag != "":
		return b.Tag
	case b.Revision == "":
		return "devel"
	case b.Modified:
		return "devel (" + b.Revision + ", modified)"
	}
	return "devel (" + b.Revision + ")"
}
