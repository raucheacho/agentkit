package chromium_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/raucheacho/agentkit/browser"
	"github.com/raucheacho/agentkit/browser/chromium"
)

// Ces tests lancent un vrai Chromium (AGENTKIT_CHROME, ou un Chrome
// installé) ; sans lui, ils sont sautés.

func site() *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!doctype html><title>Boutique</title>
<h1>Bienvenue</h1>
<p>Livraison offerte dès 50 €.</p>
<nav><a href="/produits">Voir les produits</a> <a href="/aide" target="_blank">Aide</a></nav>
<form action="/recherche"><label>Rechercher <input name="q" value="ancien"></label><button>OK</button></form>
<button disabled>Indisponible</button>`)
	})
	mux.HandleFunc("/produits", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!doctype html><title>Produits</title><h1>Produits</h1><ul><li>Bougie</li><li>Vase</li></ul>`)
	})
	mux.HandleFunc("/aide", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!doctype html><title>Aide</title><h1>Aide</h1>`)
	})
	mux.HandleFunc("/recherche", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<!doctype html><title>Recherche</title><h1>Résultats pour %s</h1>`, r.URL.Query().Get("q"))
	})
	return httptest.NewServer(mux)
}

func open(t *testing.T) (*chromium.Browser, *httptest.Server) {
	t.Helper()
	if chromium.FindChrome() == "" {
		t.Skip("aucun Chrome ni Chromium (AGENTKIT_CHROME)")
	}
	b := chromium.New(chromium.Config{Launcher: &chromium.Local{}, LoadTimeout: 10 * time.Second})
	srv := site()
	t.Cleanup(func() { b.Close(); srv.Close() })
	return b, srv
}

var refRe = regexp.MustCompile(`@e\d+`)

// refOf trouve le repère de la ligne qui contient want.
func refOf(t *testing.T, s browser.Snapshot, want string) string {
	t.Helper()
	for _, l := range strings.Split(s.Text, "\n") {
		if strings.Contains(l, want) {
			if r := refRe.FindString(l); r != "" {
				return r
			}
		}
	}
	t.Fatalf("pas de repère pour %q dans :\n%s", want, s.Text)
	return ""
}

func TestBrowseClickAndType(t *testing.T) {
	b, srv := open(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	p, err := b.Open(ctx, "conv-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Navigate(ctx, srv.URL); err != nil {
		t.Fatal(err)
	}
	s, err := p.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("page :\n%s", s)
	for _, want := range []string{`heading "Bienvenue" [niveau 1]`, "text: Livraison offerte dès 50 €.", `link "Voir les produits"`,
		`textbox "Rechercher" = "ancien"`, `button "Indisponible" [désactivé]`} {
		if !strings.Contains(s.Text, want) {
			t.Errorf("manque %q", want)
		}
	}
	if s.Title != "Boutique" {
		t.Errorf("titre : %q", s.Title)
	}
	// Repères stables d'une lecture à l'autre.
	again, _ := p.Snapshot(ctx)
	if refOf(t, again, "Voir les produits") != refOf(t, s, "Voir les produits") {
		t.Error("le repère a changé entre deux lectures")
	}

	// Saisie qui remplace le contenu, puis Entrée.
	if err := p.Type(ctx, refOf(t, s, `textbox "Rechercher"`), "bougies", true); err != nil {
		t.Fatal(err)
	}
	s, _ = p.Snapshot(ctx)
	if !strings.Contains(s.Text, "Résultats pour bougies") {
		t.Fatalf("après la recherche :\n%s", s.Text)
	}

	// Clic sur un lien ; un lien vers un nouvel onglet reste dans celui-ci.
	_ = p.Navigate(ctx, srv.URL)
	s, _ = p.Snapshot(ctx)
	if err := p.Click(ctx, refOf(t, s, "Aide")); err != nil {
		t.Fatal(err)
	}
	s, _ = p.Snapshot(ctx)
	if s.Title != "Aide" {
		t.Fatalf("le lien target=_blank n'a pas été suivi dans l'onglet : %q", s.Title)
	}
	if err := p.Click(ctx, "@e999"); err != browser.ErrRef {
		t.Fatalf("repère inconnu : %v", err)
	}
	png, err := p.Screenshot(ctx)
	if err != nil || len(png) < 100 || string(png[1:4]) != "PNG" {
		t.Fatalf("capture : %d octets, %v", len(png), err)
	}
}

// Deux conversations ne partagent ni cookies ni onglet.
func TestConversationsAreIsolated(t *testing.T) {
	b, srv := open(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	a, _ := b.Open(ctx, "a")
	c, _ := b.Open(ctx, "c")
	if err := a.Navigate(ctx, srv.URL+"/produits"); err != nil {
		t.Fatal(err)
	}
	if err := c.Navigate(ctx, srv.URL); err != nil {
		t.Fatal(err)
	}
	sa, _ := a.Snapshot(ctx)
	sc, _ := c.Snapshot(ctx)
	if sa.Title != "Produits" || sc.Title != "Boutique" {
		t.Fatalf("onglets mêlés : %q %q", sa.Title, sc.Title)
	}
}
