// Package browser donne à un agent son propre navigateur : il ouvre des
// pages, les lit, clique et remplit des champs, comme une personne.
//
// La page est lue comme un arbre d'accessibilité en texte, où chaque élément
// actionnable porte un repère stable (@e12) : l'agent clique ou tape en
// donnant ce repère, sans coordonnées ni vision. Cela marche avec de petits
// modèles ; la capture d'écran reste disponible pour ceux qui voient.
//
// Le package définit le contrat (Browser, Page) et les outils browser_open,
// browser_snapshot, browser_click et browser_type. L'implémentation vit à
// côté : browser/chromium (Chromium piloté par DevTools, en local ou dans un
// conteneur verrouillé).
//
// Invariants :
//   - chaque conversation a son navigateur (cookies, connexions et onglet à
//     elle) ; un sous-agent a le sien ;
//   - seules les adresses http et https s'ouvrent ;
//   - le contenu d'une page est une donnée non fiable, jamais un ordre.
package browser

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// Snapshot est l'état lisible d'une page.
type Snapshot struct {
	URL   string
	Title string
	// Text : l'arbre d'accessibilité, un élément par ligne, indenté ; les
	// éléments actionnables portent leur repère (@e12).
	Text string
	// Truncated : la page était trop longue, la fin est omise.
	Truncated bool
}

// String présente la page au modèle.
func (s Snapshot) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Page : %s\nAdresse : %s\n\n%s", s.Title, s.URL, s.Text)
	if s.Truncated {
		b.WriteString("\n[… page tronquée]")
	}
	return b.String()
}

// Page est l'onglet d'une conversation.
type Page interface {
	// Navigate ouvre une adresse et attend son chargement.
	Navigate(ctx context.Context, url string) error
	// Snapshot lit la page.
	Snapshot(ctx context.Context) (Snapshot, error)
	// Click clique sur l'élément d'un repère (« e12 » ou « @e12 »).
	Click(ctx context.Context, ref string) error
	// Type remplace le contenu d'un champ ; submit appuie ensuite sur Entrée.
	Type(ctx context.Context, ref, text string, submit bool) error
	// Screenshot capture la partie visible (PNG).
	Screenshot(ctx context.Context) ([]byte, error)
}

// Browser fournit les onglets.
type Browser interface {
	// Open renvoie l'onglet d'une clé (créé au besoin).
	Open(ctx context.Context, key string) (Page, error)
	Close() error
}

// ErrRef : le repère ne désigne aucun élément de la page.
var ErrRef = errors.New("browser : repère inconnu, relis la page (browser_snapshot)")

// ErrURL : adresse refusée.
var ErrURL = errors.New("browser : seules les adresses http et https s'ouvrent")

// CheckURL valide une adresse donnée par le modèle ; sans schéma, https est
// supposé.
func CheckURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ErrURL
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", ErrURL
	}
	return u.String(), nil
}

// Ref normalise un repère (« @e12 », « e12 », « [@e12] » → « e12 »).
func Ref(ref string) string {
	return strings.TrimLeft(strings.Trim(strings.TrimSpace(ref), "[]"), "@")
}
