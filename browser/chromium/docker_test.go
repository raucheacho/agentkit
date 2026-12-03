package chromium_test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/raucheacho/agentkit/browser/chromium"
)

// Ces tests demandent un démon Docker ; ils sont sautés sinon (et avec -short).
// AGENTKIT_REQUIRE_DOCKER=1 (la CI) fait échouer au lieu de sauter.
func needDocker(t *testing.T) {
	required := os.Getenv("AGENTKIT_REQUIRE_DOCKER") != ""
	if testing.Short() && !required {
		t.Skip("-short")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		if required {
			t.Fatal("Docker indisponible : ", err)
		}
		t.Skip("Docker indisponible")
	}
}

// hostSite sert une page sur toutes les interfaces de l'hôte : le conteneur
// la joint par host.docker.internal, une adresse privée.
func hostSite(t *testing.T) string {
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!doctype html><title>Réseau local</title><h1>Secret du réseau local</h1>`)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return fmt.Sprintf("http://host.docker.internal:%d/", ln.Addr().(*net.TCPAddr).Port)
}

func TestDockerBrowserStaysOffPrivateNetworks(t *testing.T) {
	needDocker(t)
	local := hostSite(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute) // première construction de l'image
	defer cancel()
	start := func(network string) (*chromium.Browser, func(string) (bool, error)) {
		b := chromium.New(chromium.Config{Launcher: &chromium.Docker{Name: "agentkit-test-browser-" + network, Network: network},
			LoadTimeout: 15 * time.Second})
		t.Cleanup(func() { b.Close() })
		p, err := b.Open(ctx, "conv")
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Navigate(ctx, "data:text/html,<title>Ok</title><h1>Bonjour du conteneur</h1>"); err != nil {
			t.Fatal(err)
		}
		if s, err := p.Snapshot(ctx); err != nil || !strings.Contains(s.Text, "Bonjour du conteneur") {
			t.Fatalf("%s : page dans le conteneur : %v\n%s", network, err, s.Text)
		}
		reach := func(u string) (bool, error) {
			err := p.Navigate(ctx, u)
			s, _ := p.Snapshot(ctx)
			return err == nil && strings.Contains(s.Text, "Secret du réseau local"), err
		}
		return b, reach
	}

	// Réseau ouvert : l'hôte est joignable ; on note son adresse IP privée.
	_, reachOpen := start("open")
	if ok, err := reachOpen(local); !ok {
		t.Fatalf("réseau ouvert : l'hôte devrait être joignable (%v)", err)
	}
	out, err := exec.Command("docker", "exec", "agentkit-test-browser-open", "getent", "ahostsv4", "host.docker.internal").Output()
	ip := strings.Fields(string(out))
	if err != nil || len(ip) == 0 {
		t.Fatalf("adresse de l'hôte : %v", err)
	}
	byIP := strings.Replace(local, "host.docker.internal", ip[0], 1)

	// Réseau public : ni par son nom ni par son adresse IP (le pare-feu, pas le DNS).
	_, reachPublic := start("public")
	for _, u := range []string{local, byIP} {
		ok, err := reachPublic(u)
		t.Logf("public : %s joint = %v (%v)", u, ok, err)
		if ok {
			t.Fatalf("réseau public : le navigateur a joint le réseau local (%s)", u)
		}
	}
}
