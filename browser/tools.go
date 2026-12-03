package browser

import (
	"context"
	"errors"

	"github.com/raucheacho/agentkit/tool"
)

// ToolsConfig règle les outils.
type ToolsConfig struct {
	// ActEffect : effet de browser_click et browser_type pour la porte de
	// confiance (défaut Write ; Sensitive fait valider chaque action).
	ActEffect tool.Effect
}

type openIn struct {
	URL string `json:"url" desc:"adresse à ouvrir (https://…)"`
}

type clickIn struct {
	Ref string `json:"ref" desc:"repère de l'élément, recopié de la page lue (@e suivi de son numéro)"`
}

type typeIn struct {
	Ref    string `json:"ref" desc:"repère du champ, recopié de la page lue (@e suivi de son numéro)"`
	Text   string `json:"text" desc:"texte à écrire ; remplace le contenu du champ"`
	Submit bool   `json:"submit,omitempty" desc:"appuyer sur Entrée ensuite (envoyer une recherche, un formulaire)"`
}

type snapshotIn struct{}

// Tools renvoie browser_open, browser_snapshot, browser_click et
// browser_type, qui agissent dans l'onglet de la conversation appelante.
// Chaque outil renvoie la page telle qu'elle est après l'action.
func Tools(b Browser, cfg ToolsConfig) []tool.Tool {
	if cfg.ActEffect == tool.Read {
		cfg.ActEffect = tool.Write // un clic peut toujours changer quelque chose
	}
	page := func(ctx context.Context) (Page, error) {
		conv, _ := tool.ConversationFrom(ctx)
		if conv.Session == "" {
			return nil, errors.New("conversation inconnue")
		}
		return b.Open(ctx, conv.Session)
	}
	// show relit la page après une action : l'agent voit l'effet de son geste.
	show := func(ctx context.Context, p Page, err error) (tool.Result, error) {
		if err != nil {
			if ctx.Err() != nil {
				return tool.Result{}, ctx.Err()
			}
			msg := "Erreur : " + err.Error()
			// Un repère faux : la page actuelle, avec ses vrais repères, pour se corriger.
			if p != nil && errors.Is(err, ErrRef) {
				if s, serr := p.Snapshot(ctx); serr == nil {
					return tool.External(msg + "\nLes repères valides sont ceux de la page ci-dessous.\n\n" + s.String()), nil
				}
			}
			return tool.Text(msg), nil
		}
		s, err := p.Snapshot(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return tool.Result{}, ctx.Err()
			}
			return tool.Text("Erreur de lecture de la page : " + err.Error()), nil
		}
		return tool.External(s.String()), nil
	}
	return []tool.Tool{
		tool.New("browser_open", "Ouvre une adresse dans ton navigateur et renvoie la page : chaque lien, bouton "+
			"ou champ y porte un repère (@e et un numéro) à recopier dans browser_click ou browser_type.",
			func(ctx context.Context, in openIn) (tool.Result, error) {
				u, err := CheckURL(in.URL)
				if err != nil {
					return tool.Text("Erreur : " + err.Error()), nil
				}
				p, err := page(ctx)
				if err == nil {
					err = p.Navigate(ctx, u)
				}
				return show(ctx, p, err)
			}),

		tool.New("browser_snapshot", "Relit la page ouverte dans ton navigateur (avec ses repères).",
			func(ctx context.Context, _ snapshotIn) (tool.Result, error) {
				p, err := page(ctx)
				return show(ctx, p, err)
			}),

		tool.New("browser_click", "Clique sur un élément de la page par son repère, recopié de la dernière page lue ; renvoie la nouvelle page.",
			func(ctx context.Context, in clickIn) (tool.Result, error) {
				p, err := page(ctx)
				if err == nil {
					err = p.Click(ctx, Ref(in.Ref))
				}
				return show(ctx, p, err)
			}, tool.WithEffect(cfg.ActEffect)),

		tool.New("browser_type", "Écrit dans un champ de la page par son repère, recopié de la dernière page lue, en "+
			"remplaçant son contenu ; submit appuie ensuite sur Entrée. Renvoie la nouvelle page.",
			func(ctx context.Context, in typeIn) (tool.Result, error) {
				p, err := page(ctx)
				if err == nil {
					err = p.Type(ctx, Ref(in.Ref), in.Text, in.Submit)
				}
				return show(ctx, p, err)
			}, tool.WithEffect(cfg.ActEffect)),
	}
}
