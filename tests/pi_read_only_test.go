package tests

import (
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestThePiServesTheReadOnlyListenerAtItsServeTarget fails unless the office
// Pi's release config starts the read-only listener on the loopback, at the
// host and port of serve.conf's 8443 line, which the nightly update publishes:
// with another address, Serve would publish a port the recorder does not
// listen on, or one another process holds. It fails too unless the 8443
// target differs from the 443 one, the main listener's, which serves writes.
func TestThePiServesTheReadOnlyListenerAtItsServeTarget(t *testing.T) {
	cfg := loadPiConfig(t)
	host, _, err := net.SplitHostPort(cfg.ReadOnlyAddr)
	if err != nil || (host != "127.0.0.1" && host != "::1") {
		t.Fatalf("read_only_addr is %q, want a loopback address with a port (%v)", cfg.ReadOnlyAddr, err)
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(piConfigFile(t)), "serve.conf"))
	if err != nil {
		t.Fatal(err)
	}
	targets := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		if len(fields) != 2 {
			t.Fatalf("serve.conf line %q is not <port> <target>", line)
		}
		targets[fields[0]] = fields[1]
	}
	target, err := url.Parse(targets["8443"])
	if err != nil || target.Scheme != "http" || target.Host == "" || (target.Path != "" && target.Path != "/") {
		t.Fatalf("serve.conf's 8443 target is %q, want http://<host>:<port> (%v)", targets["8443"], err)
	}
	if target.Host != cfg.ReadOnlyAddr {
		t.Errorf("serve.conf publishes %s at 8443, but read_only_addr is %s", target.Host, cfg.ReadOnlyAddr)
	}
	if targets["8443"] == targets["443"] {
		t.Errorf("serve.conf publishes the main listener %s at 8443 too", targets["443"])
	}
}
