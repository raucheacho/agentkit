// Package chromium est un browser.Browser : Chromium piloté par le
// protocole DevTools, sans SDK (un petit client WebSocket de la
// bibliothèque standard).
//
// Un seul Chromium sert toutes les conversations : chacune a son contexte de
// navigation (cookies, stockage et onglet à elle, comme une fenêtre de
// navigation privée), au plus MaxPages à la fois ; le moins récemment utilisé
// est fermé au-delà, et un onglet inactif depuis IdleTimeout aussi.
//
// Chromium se lance en local (Local : développement et tests) ou dans un
// conteneur verrouillé (Docker : recommandé), ou se rejoint à une adresse
// DevTools (Endpoint).
package chromium

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/raucheacho/agentkit/browser"
)

// Launcher démarre et arrête un Chromium.
type Launcher interface {
	// Start lance Chromium et renvoie son adresse DevTools (http://hôte:port).
	Start(ctx context.Context) (string, error)
	Stop(ctx context.Context) error
}

// Config configure le navigateur.
type Config struct {
	// Endpoint : adresse DevTools d'un Chromium déjà lancé
	// (http://127.0.0.1:9222). Vide : Launcher le lance au premier Open.
	Endpoint string
	Launcher Launcher
	// MaxPages : onglets ouverts à la fois (défaut 4).
	MaxPages int
	// IdleTimeout ferme un onglet inutilisé (défaut 15 min).
	IdleTimeout time.Duration
	// LoadTimeout borne l'attente d'un chargement (défaut 30 s).
	LoadTimeout time.Duration
	// MaxChars borne la page montrée au modèle (défaut 20 000 caractères).
	MaxChars int
	// Width et Height de la fenêtre (défaut 1280 × 900).
	Width, Height int
}

// Browser est un browser.Browser Chromium.
type Browser struct {
	cfg Config

	mu       sync.Mutex
	conn     *cdp
	endpoint string
	started  bool // Chromium lancé par le Launcher
	pages    map[string]*page
}

var _ browser.Browser = (*Browser)(nil)

// New prépare le navigateur ; Chromium est rejoint (ou lancé) au premier Open.
func New(cfg Config) *Browser {
	if cfg.MaxPages <= 0 {
		cfg.MaxPages = 4
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = 15 * time.Minute
	}
	if cfg.LoadTimeout <= 0 {
		cfg.LoadTimeout = 30 * time.Second
	}
	if cfg.MaxChars <= 0 {
		cfg.MaxChars = 20000
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		cfg.Width, cfg.Height = 1280, 900
	}
	return &Browser{cfg: cfg, pages: map[string]*page{}}
}

// ensure relie le navigateur (le lance au besoin) ; b.mu est tenu.
func (b *Browser) ensure(ctx context.Context) error {
	if b.conn != nil && b.conn.alive() {
		return nil
	}
	if b.conn != nil { // liaison perdue : les onglets avec
		_ = b.conn.close()
		b.conn, b.pages = nil, map[string]*page{}
	}
	if b.endpoint == "" {
		b.endpoint = b.cfg.Endpoint
	}
	if b.endpoint == "" {
		if b.cfg.Launcher == nil {
			return errors.New("chromium : ni Endpoint ni Launcher")
		}
		ep, err := b.cfg.Launcher.Start(ctx)
		if err != nil {
			return err
		}
		b.endpoint, b.started = ep, true
	}
	c, err := connect(ctx, b.endpoint)
	if err != nil && b.started {
		// Chromium a pu s'arrêter : on le relance une fois.
		_ = b.cfg.Launcher.Stop(ctx)
		ep, serr := b.cfg.Launcher.Start(ctx)
		if serr != nil {
			return serr
		}
		b.endpoint = ep
		c, err = connect(ctx, b.endpoint)
	}
	if err != nil {
		return err
	}
	b.conn = c
	return nil
}

// Open renvoie l'onglet d'une conversation.
func (b *Browser) Open(ctx context.Context, key string) (browser.Page, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.ensure(ctx); err != nil {
		return nil, err
	}
	now := time.Now()
	for k, p := range b.pages {
		if k != key && now.Sub(p.lastUsed()) > b.cfg.IdleTimeout {
			b.drop(ctx, k)
		}
	}
	if p, ok := b.pages[key]; ok {
		p.touch()
		return p, nil
	}
	for len(b.pages) >= b.cfg.MaxPages {
		oldest, at := "", now
		for k, p := range b.pages {
			if t := p.lastUsed(); !t.After(at) {
				oldest, at = k, t
			}
		}
		b.drop(ctx, oldest)
	}
	p, err := b.newPage(ctx, key)
	if err != nil {
		return nil, err
	}
	b.pages[key] = p
	return p, nil
}

func (b *Browser) newPage(ctx context.Context, key string) (*page, error) {
	c := b.conn
	var bc struct {
		ID string `json:"browserContextId"`
	}
	if err := c.call(ctx, "", "Target.createBrowserContext", map[string]any{"disposeOnDetach": true}, &bc); err != nil {
		return nil, err
	}
	p := &page{b: b, key: key, context: bc.ID, refs: map[int64]string{}, nodes: map[string]int64{}, used: time.Now()}
	fail := func(err error) (*page, error) {
		_ = c.call(context.WithoutCancel(ctx), "", "Target.disposeBrowserContext", map[string]any{"browserContextId": bc.ID}, nil)
		return nil, err
	}
	// Pas de téléchargement : un fichier n'entre pas par le navigateur.
	_ = c.call(ctx, "", "Browser.setDownloadBehavior", map[string]any{"behavior": "deny", "browserContextId": bc.ID}, nil)
	var t struct {
		ID string `json:"targetId"`
	}
	if err := c.call(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank", "browserContextId": bc.ID}, &t); err != nil {
		return fail(err)
	}
	var s struct {
		ID string `json:"sessionId"`
	}
	if err := c.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": t.ID, "flatten": true}, &s); err != nil {
		return fail(err)
	}
	p.target, p.session = t.ID, s.ID
	for _, m := range []string{"Page.enable", "DOM.enable", "Accessibility.enable", "Runtime.enable"} {
		if err := c.call(ctx, s.ID, m, nil, nil); err != nil {
			return fail(err)
		}
	}
	if err := c.call(ctx, s.ID, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width": b.cfg.Width, "height": b.cfg.Height, "deviceScaleFactor": 1, "mobile": false}, nil); err != nil {
		return fail(err)
	}
	return p, nil
}

// drop ferme l'onglet d'une clé ; b.mu est tenu.
func (b *Browser) drop(ctx context.Context, key string) {
	p := b.pages[key]
	delete(b.pages, key)
	if p != nil && b.conn != nil {
		_ = b.conn.call(context.WithoutCancel(ctx), "", "Target.disposeBrowserContext", map[string]any{"browserContextId": p.context}, nil)
	}
}

// CloseKey ferme l'onglet d'une conversation (fin de conversation).
func (b *Browser) CloseKey(ctx context.Context, key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.drop(ctx, key)
}

// Close ferme les onglets, la liaison et le Chromium lancé.
func (b *Browser) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for k := range b.pages {
		b.drop(ctx, k)
	}
	if b.conn != nil {
		_ = b.conn.close()
		b.conn = nil
	}
	if b.started {
		b.started, b.endpoint = false, ""
		return b.cfg.Launcher.Stop(ctx)
	}
	return nil
}

// page est l'onglet d'une conversation ; une action à la fois.
type page struct {
	b       *Browser
	key     string
	context string
	target  string
	session string

	mu      sync.Mutex
	refs    map[int64]string // nœud DOM → repère
	nodes   map[string]int64 // repère → nœud DOM
	nextRef int
	url     string // adresse de la dernière lecture (sans ancre)

	umu  sync.Mutex
	used time.Time
}

func (p *page) touch() { p.umu.Lock(); p.used = time.Now(); p.umu.Unlock() }
func (p *page) lastUsed() time.Time {
	p.umu.Lock()
	defer p.umu.Unlock()
	return p.used
}

func (p *page) call(ctx context.Context, method string, params, out any) error {
	return p.b.conn.call(ctx, p.session, method, params, out)
}

// eval évalue une expression et décode sa valeur.
func (p *page) eval(ctx context.Context, expr string, out any) error {
	var r struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		Exception *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := p.call(ctx, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true}, &r); err != nil {
		return err
	}
	if r.Exception != nil {
		return errors.New(r.Exception.Text)
	}
	if out != nil && len(r.Result.Value) > 0 {
		return json.Unmarshal(r.Result.Value, out)
	}
	return nil
}

// settle attend que la page ait fini de charger après une action.
func (p *page) settle(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, p.b.cfg.LoadTimeout)
	defer cancel()
	wait := func(d time.Duration) error {
		select {
		case <-time.After(d):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := wait(300 * time.Millisecond); err != nil {
		return err
	}
	for {
		var state string
		if err := p.eval(ctx, "document.readyState", &state); err == nil && state == "complete" {
			return wait(200 * time.Millisecond) // le temps aux scripts d'afficher
		}
		if err := wait(150 * time.Millisecond); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return nil // page lente : on lit ce qui est là
			}
			return err
		}
	}
}

func (p *page) Navigate(ctx context.Context, url string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.touch()
	var r struct {
		ErrorText string `json:"errorText"`
	}
	if err := p.call(ctx, "Page.navigate", map[string]any{"url": url}, &r); err != nil {
		return err
	}
	if r.ErrorText != "" {
		return fmt.Errorf("page inaccessible (%s)", r.ErrorText)
	}
	p.resetRefs()
	return p.settle(ctx)
}

func (p *page) resetRefs() {
	p.refs, p.nodes, p.nextRef = map[int64]string{}, map[string]int64{}, 0
}

// ref donne le repère d'un nœud DOM (le même tant que la page reste la même).
func (p *page) ref(node int64) string {
	if r, ok := p.refs[node]; ok {
		return r
	}
	p.nextRef++
	r := fmt.Sprintf("e%d", p.nextRef)
	p.refs[node], p.nodes[r] = r, node
	return r
}

func (p *page) node(ref string) (int64, error) {
	n, ok := p.nodes[browser.Ref(ref)]
	if !ok {
		return 0, browser.ErrRef
	}
	return n, nil
}

// object renvoie l'objet JavaScript d'un nœud DOM.
func (p *page) object(ctx context.Context, node int64) (string, error) {
	var r struct {
		Object struct {
			ID string `json:"objectId"`
		} `json:"object"`
	}
	if err := p.call(ctx, "DOM.resolveNode", map[string]any{"backendNodeId": node}, &r); err != nil {
		return "", browser.ErrRef // nœud disparu (la page a changé)
	}
	return r.Object.ID, nil
}

func (p *page) callOn(ctx context.Context, object, fn string) error {
	return p.call(ctx, "Runtime.callFunctionOn", map[string]any{"objectId": object, "functionDeclaration": fn}, nil)
}

func (p *page) Click(ctx context.Context, ref string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.touch()
	node, err := p.node(ref)
	if err != nil {
		return err
	}
	obj, err := p.object(ctx, node)
	if err != nil {
		return err
	}
	// Un lien qui ouvrirait un nouvel onglet s'ouvre dans celui-ci.
	_ = p.callOn(ctx, obj, `function(){ const a = this.closest && this.closest('a[target]'); if (a) a.target = '_self'; }`)
	_ = p.call(ctx, "DOM.scrollIntoViewIfNeeded", map[string]any{"backendNodeId": node}, nil)
	var q struct {
		Quads [][]float64 `json:"quads"`
	}
	if err := p.call(ctx, "DOM.getContentQuads", map[string]any{"backendNodeId": node}, &q); err != nil || len(q.Quads) == 0 || len(q.Quads[0]) < 8 {
		return errors.New("élément invisible : impossible de cliquer dessus")
	}
	x := (q.Quads[0][0] + q.Quads[0][2] + q.Quads[0][4] + q.Quads[0][6]) / 4
	y := (q.Quads[0][1] + q.Quads[0][3] + q.Quads[0][5] + q.Quads[0][7]) / 4
	for _, ev := range []map[string]any{
		{"type": "mouseMoved", "x": x, "y": y},
		{"type": "mousePressed", "x": x, "y": y, "button": "left", "clickCount": 1},
		{"type": "mouseReleased", "x": x, "y": y, "button": "left", "clickCount": 1},
	} {
		if err := p.call(ctx, "Input.dispatchMouseEvent", ev, nil); err != nil {
			return err
		}
	}
	return p.settle(ctx)
}

func (p *page) Type(ctx context.Context, ref, text string, submit bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.touch()
	node, err := p.node(ref)
	if err != nil {
		return err
	}
	obj, err := p.object(ctx, node)
	if err != nil {
		return err
	}
	// Focus et sélection du contenu : le texte tapé le remplace.
	if err := p.callOn(ctx, obj, `function(){
		this.scrollIntoView({block: 'center'}); this.focus();
		if (this.isContentEditable) { document.execCommand('selectAll'); }
		else if (typeof this.select === 'function') { this.select(); }
	}`); err != nil {
		return err
	}
	if text == "" {
		if err := p.press(ctx, "Backspace", "Backspace", 8, ""); err != nil {
			return err
		}
	} else if err := p.call(ctx, "Input.insertText", map[string]any{"text": text}, nil); err != nil {
		return err
	}
	if submit {
		if err := p.press(ctx, "Enter", "Enter", 13, "\r"); err != nil {
			return err
		}
	}
	return p.settle(ctx)
}

func (p *page) press(ctx context.Context, key, code string, vk int, text string) error {
	down := map[string]any{"type": "keyDown", "key": key, "code": code, "windowsVirtualKeyCode": vk, "nativeVirtualKeyCode": vk}
	if text != "" {
		down["text"] = text
	}
	if err := p.call(ctx, "Input.dispatchKeyEvent", down, nil); err != nil {
		return err
	}
	return p.call(ctx, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": key, "code": code,
		"windowsVirtualKeyCode": vk, "nativeVirtualKeyCode": vk}, nil)
}

func (p *page) Screenshot(ctx context.Context) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.touch()
	var r struct {
		Data string `json:"data"`
	}
	if err := p.call(ctx, "Page.captureScreenshot", map[string]any{"format": "png"}, &r); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(r.Data)
}

func (p *page) Snapshot(ctx context.Context) (browser.Snapshot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.touch()
	var meta []string
	if err := p.eval(ctx, "[document.title, location.href]", &meta); err != nil || len(meta) != 2 {
		return browser.Snapshot{}, fmt.Errorf("page illisible : %v", err)
	}
	if u := strings.SplitN(meta[1], "#", 2)[0]; u != p.url {
		p.url = u
		p.resetRefs() // autre page : nouveaux repères
	}
	var tree struct {
		Nodes []axNode `json:"nodes"`
	}
	if err := p.call(ctx, "Accessibility.getFullAXTree", nil, &tree); err != nil {
		return browser.Snapshot{}, err
	}
	text, truncated := render(tree.Nodes, p.ref, p.b.cfg.MaxChars)
	return browser.Snapshot{URL: meta[1], Title: meta[0], Text: text, Truncated: truncated}, nil
}
