package browser_test

import (
	"context"
	"strings"
	"testing"

	"github.com/raucheacho/agentkit/browser"
	"github.com/raucheacho/agentkit/tool"
)

// fakePage enregistre les gestes reçus.
type fakePage struct {
	url string
	log []string
}

func (p *fakePage) Navigate(_ context.Context, u string) error {
	p.url = u
	p.log = append(p.log, "open "+u)
	return nil
}
func (p *fakePage) Snapshot(context.Context) (browser.Snapshot, error) {
	return browser.Snapshot{URL: p.url, Title: "Titre", Text: `- link "Suivant" [@e1]`}, nil
}
func (p *fakePage) Click(_ context.Context, ref string) error {
	if ref != "e1" {
		return browser.ErrRef
	}
	p.log = append(p.log, "click "+ref)
	return nil
}
func (p *fakePage) Type(_ context.Context, ref, text string, submit bool) error {
	p.log = append(p.log, "type "+ref+" "+text+map[bool]string{true: " ⏎"}[submit])
	return nil
}
func (p *fakePage) Screenshot(context.Context) ([]byte, error) { return nil, nil }

type fakeBrowser struct{ pages map[string]*fakePage }

func (b *fakeBrowser) Open(_ context.Context, key string) (browser.Page, error) {
	if b.pages[key] == nil {
		b.pages[key] = &fakePage{}
	}
	return b.pages[key], nil
}
func (b *fakeBrowser) Close() error { return nil }

func TestTools(t *testing.T) {
	b := &fakeBrowser{pages: map[string]*fakePage{}}
	tools := map[string]tool.Tool{}
	for _, tl := range browser.Tools(b, browser.ToolsConfig{}) {
		tools[tl.Spec().Name] = tl
	}
	if tools["browser_open"].Spec().Effect != tool.Read || tools["browser_click"].Spec().Effect != tool.Write ||
		tools["browser_type"].Spec().Effect != tool.Write {
		t.Fatal("effets")
	}
	run := func(session, name, args string) tool.Result {
		t.Helper()
		ctx := tool.WithConversation(context.Background(), tool.Conversation{Session: session})
		res, err := tools[name].Run(ctx, tool.Call{Raw: []byte(args)})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	r := run("web:a", "browser_open", `{"url":"exemple.fr/catalogue"}`)
	if !r.Untrusted || !strings.Contains(r.Content, "Adresse : https://exemple.fr/catalogue") || !strings.Contains(r.Content, "@e1") {
		t.Fatalf("la page est renvoyée comme une donnée non fiable : %+v", r)
	}
	for _, bad := range []string{"file:///etc/passwd", "javascript:alert(1)", "chrome://settings", ""} {
		if r := run("web:a", "browser_open", `{"url":"`+bad+`"}`); !strings.HasPrefix(r.Content, "Erreur") {
			t.Fatalf("%q devrait être refusée : %s", bad, r.Content)
		}
	}
	run("web:a", "browser_click", `{"ref":"@e1"}`)
	run("web:a", "browser_type", `{"ref":"[@e4]","text":"bougies","submit":true}`)
	if r := run("web:a", "browser_click", `{"ref":"@e9"}`); !strings.Contains(r.Content, "repère inconnu") {
		t.Fatalf("repère inconnu : %s", r.Content)
	}
	if got := strings.Join(b.pages["web:a"].log, " | "); got != "open https://exemple.fr/catalogue | click e1 | type e4 bougies ⏎" {
		t.Fatalf("gestes : %s", got)
	}
	// Chaque conversation a son onglet.
	run("web:b", "browser_snapshot", `{}`)
	if len(b.pages) != 2 || len(b.pages["web:b"].log) != 0 {
		t.Fatalf("onglets : %d", len(b.pages))
	}

	// Actions validées une à une si on le demande.
	for _, tl := range browser.Tools(b, browser.ToolsConfig{ActEffect: tool.Sensitive}) {
		if n := tl.Spec().Name; (n == "browser_click" || n == "browser_type") && tl.Spec().Effect != tool.Sensitive {
			t.Fatalf("%s : %v", n, tl.Spec().Effect)
		}
	}
}
