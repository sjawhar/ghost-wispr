package config

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// deployPi is the directory of the Pi's deploy scripts.
var deployPi = filepath.Join("..", "..", "deploy", "pi")

// shellList reads the one list file assigns to name, a bash array
// (`name=(a b c)` or `readonly name=(…)`, over lines) or a quoted string of
// names joined by "|" (`name='a|b|c'`), and gives its words sorted. It fails
// the test, never passes it, when the file holds no such assignment, more
// than one, or an empty one: a list it cannot see is not a list that agrees.
func shellList(t *testing.T, file, name string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(deployPi, file))
	if err != nil {
		t.Fatal(err)
	}
	q := regexp.QuoteMeta(name)
	array := regexp.MustCompile(`(?m)^(?:readonly )?`+q+`=\(([^)]*)\)`).FindAllSubmatch(data, -1)
	joined := regexp.MustCompile(`(?m)^(?:readonly )?`+q+`='([^']*)'`).FindAllSubmatch(data, -1)
	var words []string
	switch {
	case len(array) == 1 && len(joined) == 0:
		words = strings.Fields(string(array[0][1]))
	case len(joined) == 1 && len(array) == 0:
		words = strings.Split(string(joined[0][1]), "|")
	default:
		t.Fatalf("UNKNOWN: %s assigns %s %d times as an array and %d as a string; want one assignment", file, name, len(array), len(joined))
	}
	if len(words) == 0 || slices.Contains(words, "") {
		t.Fatalf("UNKNOWN: %s's %s is empty or holds an empty name: %q", file, name, words)
	}
	slices.Sort(words)
	return words
}

// sortedWith is names, each with prefix, sorted.
func sortedWith(prefix string, names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = prefix + n
	}
	slices.Sort(out)
	return out
}

// TestTheDeployScriptsListTheRemovedSettings fails if a deploy script's copy
// of the removed settings (removedSettings, and the old names of
// movedSettings, which a template must not set either) or of their variables
// (removedEnvironment) lacks one, or holds one the config no longer warns
// about. The scripts refuse a template that still sets a removed setting
// (accept-slice2.sh, provision_models_test.sh), and the nightly update drops
// each removed variable from the Pi's .env (pi-lib.sh, checked by
// update_test.sh); each loops over its own copy, so an entry one copy drops
// would pass the script's own tests unseen. pi-lib.sh and update_test.sh also
// drop ENVOY_WEBHOOK_SECRET, which the config warns about apart
// (leftoverEnvoyWebhookSecretWarning).
func TestTheDeployScriptsListTheRemovedSettings(t *testing.T) {
	var paths, names []string
	for _, s := range removedSettings {
		paths = append(paths, s.path)
	}
	for _, m := range movedSettings {
		paths = append(paths, m.from)
	}
	for _, e := range removedEnvironment {
		names = append(names, e.name)
	}
	const webhook = "ENVOY_WEBHOOK_SECRET"
	if !strings.HasPrefix(leftoverEnvoyWebhookSecretWarning, EnvPrefix+webhook+" ") {
		t.Fatalf("leftoverEnvoyWebhookSecretWarning no longer names %s%s: %q", EnvPrefix, webhook, leftoverEnvoyWebhookSecretWarning)
	}
	withWebhook := append(slices.Clone(names), webhook)
	for _, c := range []struct {
		file, list string
		want       []string
	}{
		{"accept-slice2.sh", "removed_settings", sortedWith("", paths)},
		{"provision_models_test.sh", "removed_settings", sortedWith("", paths)},
		{"accept-slice2.sh", "removed_variables", sortedWith(EnvPrefix, names)},
		{"pi-lib.sh", "PI_LIB_REMOVED_ENV_VARIABLES", sortedWith("", withWebhook)},
		{"update_test.sh", "removed_variables", sortedWith("", withWebhook)},
	} {
		got := shellList(t, c.file, c.list)
		for _, w := range c.want {
			if _, found := slices.BinarySearch(got, w); !found {
				t.Errorf("%s's %s lacks %s", c.file, c.list, w)
			}
		}
		for _, g := range got {
			if _, found := slices.BinarySearch(c.want, g); !found {
				t.Errorf("%s's %s holds %s, which the config does not remove", c.file, c.list, g)
			}
		}
	}
}
