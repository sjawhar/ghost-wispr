// Command control is the tailnet of the Pi update rehearsal (deploy/pi/rehearse.sh, check
// c-update-boundary of dispatch://INFRA-8157): tailscale's own test control server, a DERP server
// and a STUN server, in one process, on loopback, so that the real tailscaled and tailscale CLI of
// the release the office Pi runs log in, get a certificate domain and serve Tailscale Serve on a CI
// runner without the company tailnet.
//
// The control server is tailscale.com/tstest/integration/testcontrol at the module's tailscale
// release (go.mod), imported as it is: neither copied nor patched (the architect's decision D1,
// dispatch://INFRA-8157/comment/9e2555db-0c75-45f8-afc4-86c40bb7d670). It gives the node the name
// and the certificate domain <hostname>.<MagicDNSDomain> only while its DNSConfig is not nil
// (testcontrol.go:1097-1099 and :1666-1668 at v1.104.6), so a node that logs in with
// --hostname=ghost-wispr gets ghost-wispr.example-tailnet.ts.net, the domain of the certificate
// that rehearse.sh places in tailscaled's own store.
//
// A nil DERPMap would send tailscaled to tailscale's production DERP servers (testcontrol.go:58),
// and tailscale's own helper for a local one, integration.RunDERPAndSTUN, needs a testing.TB
// (integration.go:342). So this program starts tailscale's DERP server package and STUN server
// package itself, as that helper does, and hands their map to the control server. The DERP server
// speaks TLS with httptest's certificate, which the node accepts because the map marks it
// InsecureForTests, as the helper's map does.
//
// It listens on loopback alone, refuses any other address, writes the control server's URL to the
// file -url-file names once each server answers, and runs until it is stopped (SIGTERM or SIGINT).
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"tailscale.com/derp/derpserver"
	"tailscale.com/net/stunserver"
	"tailscale.com/tailcfg"
	"tailscale.com/tstest/integration/testcontrol"
	"tailscale.com/types/key"
)

// magicDNSDomain is the rehearsal tailnet's domain. It is not the office tailnet's, so no name
// of the rehearsal can be taken for the Pi's.
const magicDNSDomain = "example-tailnet.ts.net"

func main() {
	listen := flag.String("listen", "127.0.0.1:0", "the loopback address the control server listens on")
	urlFile := flag.String("url-file", "", "the file to write the control server's URL to, once every server answers")
	flag.Parse()
	if *urlFile == "" || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: control -url-file FILE [-listen 127.0.0.1:PORT]")
		os.Exit(2)
	}
	log.SetPrefix("rehearsal control: ")
	if err := run(*listen, *urlFile); err != nil {
		log.Printf("%v", err)
		os.Exit(1)
	}
}

func run(listen, urlFile string) error {
	if err := requireLoopback(listen); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	stun := stunserver.New(ctx)
	if err := stun.Listen("127.0.0.1:0"); err != nil {
		return fmt.Errorf("STUN server: %w", err)
	}
	go func() {
		if err := stun.Serve(); err != nil {
			log.Printf("STUN server: %v", err)
		}
	}()

	derpListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("DERP server: %w", err)
	}
	derp := derpserver.New(key.NewNode(), log.Printf)
	defer derp.Close()
	derpHTTP := httptest.NewUnstartedServer(derpserver.Handler(derp))
	derpHTTP.Listener.Close()
	derpHTTP.Listener = derpListener
	derpHTTP.Config.ErrorLog = log.Default()
	// DERP upgrades an HTTP/1.1 connection; with HTTP/2 offered, the client's upgrade never comes.
	derpHTTP.Config.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){}
	derpHTTP.StartTLS()
	defer derpHTTP.Close()

	derpMap := &tailcfg.DERPMap{
		// The local server alone: no region of tailscale's own DERP map.
		OmitDefaultRegions: true,
		Regions: map[tailcfg.DERPRegionID]*tailcfg.DERPRegion{
			1: {
				RegionID:   1,
				RegionCode: "rehearsal",
				Nodes: []*tailcfg.DERPNode{{
					Name:             "rehearsal1",
					RegionID:         1,
					HostName:         "127.0.0.1",
					IPv4:             "127.0.0.1",
					IPv6:             "none",
					STUNPort:         stun.LocalAddr().(*net.UDPAddr).Port,
					DERPPort:         derpListener.Addr().(*net.TCPAddr).Port,
					InsecureForTests: true,
					STUNTestIP:       "127.0.0.1",
				}},
			},
		},
	}

	controlListener, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("control server: %w", err)
	}
	baseURL := "http://" + controlListener.Addr().String()
	control := &testcontrol.Server{
		Logf:    log.Printf,
		DERPMap: derpMap,
		// An empty DNS config: no resolver and no search domain, which the node's
		// --accept-dns=false keeps out of the runner's own DNS anyway. Not nil, so that the
		// control server sends the node its certificate domain.
		DNSConfig:       &tailcfg.DNSConfig{},
		MagicDNSDomain:  magicDNSDomain,
		ExplicitBaseURL: baseURL,
	}
	controlHTTP := &http.Server{Handler: control, ErrorLog: log.Default()}
	serveErr := make(chan error, 1)
	go func() { serveErr <- controlHTTP.Serve(controlListener) }()
	defer controlHTTP.Close()

	if err := answers(baseURL+"/generate_204", http.StatusNoContent, http.DefaultClient); err != nil {
		return fmt.Errorf("control server: %w", err)
	}
	if err := answers(derpHTTP.URL+"/derp/probe", http.StatusOK, derpHTTP.Client()); err != nil {
		return fmt.Errorf("DERP server: %w", err)
	}
	if err := writeFileAtomically(urlFile, baseURL+"\n"); err != nil {
		return fmt.Errorf("write the control server's URL: %w", err)
	}
	log.Printf("control server at %s, DERP server at %s, STUN server at %s", baseURL, derpListener.Addr(), stun.LocalAddr())

	select {
	case <-ctx.Done():
		log.Printf("stopped")
		return nil
	case err := <-serveErr:
		return fmt.Errorf("control server: %w", err)
	}
}

// requireLoopback refuses a listen address whose host is not a loopback IP: the control server
// admits any node that asks, so it must not answer anything but this runner.
func requireLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("-listen %q: %w", addr, err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("-listen %q: the host must be a loopback IP address, such as 127.0.0.1", addr)
	}
	return nil
}

// answers fails unless a GET of url answers status.
func answers(url string, status int, client *http.Client) error {
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != status {
		return fmt.Errorf("GET %s answered %d, not %d", url, resp.StatusCode, status)
	}
	return nil
}

// writeFileAtomically writes content to a temporary file beside path and renames it over path, so
// a reader that waits for path never reads half a URL.
func writeFileAtomically(path, content string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	_, writeErr := tmp.WriteString(content)
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}
