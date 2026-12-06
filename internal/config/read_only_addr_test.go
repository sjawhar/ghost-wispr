package config

import (
	"strings"
	"testing"
)

// readOnlyAddrWarnings are the warnings about read_only_addr.
func readOnlyAddrWarnings(warnings []string) []string {
	var kept []string
	for _, w := range warnings {
		if strings.Contains(w, "read_only_addr") {
			kept = append(kept, w)
		}
	}
	return kept
}

// TestTheReadOnlyAddressMustBeLoopback fails if Load keeps a read_only_addr
// that is not 127.0.0.1 or ::1 with a port, or refuses it with no warning
// that names it: the read-only listener has no authorization of its own, so
// off the loopback any device that reaches the Pi would reach it without
// Tailscale Serve. A refused address is left empty, so no read-only listener
// starts and the recorder records on. Its controls: both loopback addresses,
// and no setting, load as written with no warning.
func TestTheReadOnlyAddressMustBeLoopback(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:8090", "[::1]:8090", ""} {
		t.Run("control: "+addr, func(t *testing.T) {
			clearVoiceEnv(t)
			cfg, warnings, err := Load(writeConfig(t, "read_only_addr: \""+addr+"\"\n"))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ReadOnlyAddr != addr || len(readOnlyAddrWarnings(warnings)) != 0 {
				t.Errorf("read_only_addr %q loaded as %q with warnings %q, want it kept with none", addr, cfg.ReadOnlyAddr, readOnlyAddrWarnings(warnings))
			}
		})
	}
	for _, addr := range []string{
		"0.0.0.0:8090",            // every interface
		":8090",                   // every interface
		"[::]:8090",               // every interface
		"192.168.1.20:8090",       // the office network
		"100.101.102.103:8090",    // a tailnet address, reached without Serve
		"localhost:8090",          // a name the system resolves
		"127.0.0.2:8090",          // loopback, but not the address Serve's line names
		"[::ffff:127.0.0.1]:8090", // an IPv4-mapped address
		"127.0.0.1",               // no port
		"127.0.0.1:0",             // a port the system picks
		"127.0.0.1:http",          // a service name
		"127.0.0.1:+8090",         // not a plain number
		"127.0.0.1:65536",         // past the last port
	} {
		t.Run(addr, func(t *testing.T) {
			clearVoiceEnv(t)
			cfg, warnings, err := Load(writeConfig(t, "read_only_addr: \""+addr+"\"\n"))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ReadOnlyAddr != "" {
				t.Errorf("read_only_addr %q loaded as %q, want it refused and empty", addr, cfg.ReadOnlyAddr)
			}
			got := readOnlyAddrWarnings(warnings)
			if len(got) != 1 || !strings.Contains(got[0], `"`+addr+`"`) {
				t.Errorf("read_only_addr %q warned %q, want one warning that names it", addr, got)
			}
		})
	}
}
