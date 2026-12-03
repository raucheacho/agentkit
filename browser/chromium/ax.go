package chromium

import (
	"fmt"
	"strings"
)

// La page lue par le modèle : l'arbre d'accessibilité de Chromium, réduit à
// ce qui compte (titres, textes, liens, boutons, champs), un élément par
// ligne, indenté. Les éléments actionnables portent leur repère :
//
//	- heading "Résultats" [niveau 1]
//	- link "Suivant" [@e7]
//	- textbox "Rechercher" = "chaussures" [@e3]
//	- text: Livraison offerte dès 50 €

type axValue struct {
	Value any `json:"value"`
}

type axNode struct {
	ID         string   `json:"nodeId"`
	Ignored    bool     `json:"ignored"`
	Role       *axValue `json:"role"`
	Name       *axValue `json:"name"`
	Value      *axValue `json:"value"`
	Properties []struct {
		Name  string  `json:"name"`
		Value axValue `json:"value"`
	} `json:"properties"`
	Children []string `json:"childIds"`
	Parent   string   `json:"parentId"`
	Node     int64    `json:"backendDOMNodeId"`
}

// actionable : rôles qui reçoivent un repère.
var actionable = map[string]bool{
	"link": true, "button": true, "textbox": true, "searchbox": true, "combobox": true, "checkbox": true,
	"radio": true, "switch": true, "menuitem": true, "menuitemcheckbox": true, "menuitemradio": true,
	"tab": true, "option": true, "slider": true, "spinbutton": true, "listbox": true, "treeitem": true,
}

// leaf : rôles dont le nom dit tout ; leurs enfants ne sont pas affichés.
var leaf = map[string]bool{
	"link": true, "button": true, "heading": true, "textbox": true, "searchbox": true, "combobox": true,
	"checkbox": true, "radio": true, "switch": true, "menuitem": true, "menuitemcheckbox": true,
	"menuitemradio": true, "tab": true, "option": true, "slider": true, "spinbutton": true, "image": true,
	"img": true, "treeitem": true,
}

// shown : conteneurs gardés comme une ligne, pour la structure.
var shown = map[string]bool{
	"navigation": true, "main": true, "form": true, "search": true, "dialog": true, "alertdialog": true,
	"alert": true, "table": true, "row": true, "columnheader": true, "rowheader": true, "article": true, "banner": true, "contentinfo": true,
	"complementary": true, "region": true, "tablist": true, "menu": true, "menubar": true, "tree": true,
	"listbox": true, "radiogroup": true,
}

func (n *axNode) role() string {
	if n.Role == nil {
		return ""
	}
	s, _ := n.Role.Value.(string)
	return s
}

func str(v *axValue) string {
	if v == nil || v.Value == nil {
		return ""
	}
	switch x := v.Value.(type) {
	case string:
		return x
	case float64:
		return fmt.Sprint(x)
	case bool:
		return fmt.Sprint(x)
	}
	return ""
}

func clean(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		s = string(r[:max]) + "…"
	}
	return s
}

func (n *axNode) prop(name string) string {
	for _, p := range n.Properties {
		if p.Name == name {
			return str(&p.Value)
		}
	}
	return ""
}

// render écrit l'arbre ; ref donne le repère d'un nœud DOM.
func render(nodes []axNode, ref func(int64) string, max int) (string, bool) {
	byID := make(map[string]*axNode, len(nodes))
	for i := range nodes {
		byID[nodes[i].ID] = &nodes[i]
	}
	var root *axNode
	for i := range nodes {
		if nodes[i].Parent == "" {
			root = &nodes[i]
			break
		}
	}
	if root == nil {
		return "(page vide)", false
	}
	var b strings.Builder
	truncated := false
	var walk func(n *axNode, depth int)
	line := func(depth int, s string) {
		if truncated {
			return
		}
		if b.Len()+len(s) > max {
			truncated = true
			return
		}
		b.WriteString(strings.Repeat("  ", depth))
		b.WriteString(s)
		b.WriteByte('\n')
	}
	children := func(n *axNode, depth int) {
		for _, id := range n.Children {
			if c := byID[id]; c != nil {
				walk(c, depth)
			}
		}
	}
	walk = func(n *axNode, depth int) {
		if truncated {
			return
		}
		role, name := n.role(), clean(str(n.Name), 200)
		switch {
		case n.Ignored, role == "RootWebArea", role == "WebArea":
			children(n, depth)
			return
		case role == "InlineTextBox", role == "LineBreak":
			return
		case role == "StaticText":
			if name != "" {
				line(depth, "- text: "+name)
			}
			return
		}
		if role == "img" || role == "image" {
			if name != "" {
				line(depth, fmt.Sprintf("- image %q", name))
			}
			return
		}
		if !leaf[role] && !shown[role] && !(name != "" && role != "generic" && role != "paragraph" && role != "none") {
			children(n, depth) // conteneur sans intérêt : ses enfants remontent
			return
		}
		s := "- " + role
		if name != "" {
			s += fmt.Sprintf(" %q", name)
		}
		if v := clean(str(n.Value), 200); v != "" && role != "link" {
			s += fmt.Sprintf(" = %q", v)
		}
		var attrs []string
		if l := n.prop("level"); l != "" && role == "heading" {
			attrs = append(attrs, "niveau "+l)
		}
		switch n.prop("checked") {
		case "true":
			attrs = append(attrs, "coché")
		case "mixed":
			attrs = append(attrs, "partiel")
		}
		if n.prop("selected") == "true" {
			attrs = append(attrs, "sélectionné")
		}
		if e := n.prop("expanded"); e != "" {
			attrs = append(attrs, map[string]string{"true": "ouvert", "false": "fermé"}[e])
		}
		if n.prop("disabled") == "true" {
			attrs = append(attrs, "désactivé")
		}
		if actionable[role] && n.Node > 0 && n.prop("disabled") != "true" {
			attrs = append(attrs, "@"+ref(n.Node))
		}
		if len(attrs) > 0 {
			s += " [" + strings.Join(attrs, ", ") + "]"
		}
		line(depth, s)
		if !leaf[role] {
			children(n, depth+1)
		}
	}
	walk(root, 0)
	out := strings.TrimRight(b.String(), "\n")
	if out == "" {
		out = "(page vide)"
	}
	return out, truncated
}
