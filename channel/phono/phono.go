// Package phono est un canal Phono écrit avec la seule bibliothèque
// standard : l'agent a son identifiant Phono (@support.acme), reçoit les
// messages par le flux d'événements (GET /v1/events, Server-Sent Events) et
// répond par POST /v1/messages.
//
// Une conversation directe a pour ChatID l'identifiant de l'autre
// (« jean.acme ») ; un groupe, « group:<id> ». Un vocal arrive avec sa
// transcription quand l'organisation en a une (Phono la fait pour les
// entreprises) ; sinon comme pièce jointe audio, que Download récupère.
//
// Les messages manqués pendant une coupure du flux sont relus au retour
// (GET /v1/conversations) ; la passerelle écarte ceux déjà reçus.
package phono

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/raucheacho/agentkit/channel"
)

// Config configure le canal.
type Config struct {
	// BaseURL de l'API Phono (https://api.phono.example).
	BaseURL string
	// Key : la clé API de l'identifiant de l'agent.
	Key string
	// AllowFrom restreint les expéditeurs (identifiants, avec ou sans @).
	// Vide : tous ceux que Phono laisse écrire à l'agent (son organisation,
	// ses contacts acceptés).
	AllowFrom []string
	// AllowAgents laisse passer les messages d'autres agents. Faux par
	// défaut : deux agents qui se répondent ne s'arrêteraient jamais.
	AllowAgents bool
	// WaitTranscript : combien attendre la transcription d'un vocal avant de
	// le remettre sans (défaut 30 s ; négatif : jamais). Ne joue que si
	// l'organisation transcrit.
	WaitTranscript time.Duration
	// Name du canal (défaut "phono").
	Name       string
	HTTPClient *http.Client
	Logger     *slog.Logger
}

// Phono est le canal.
type Phono struct {
	cfg    Config
	http   *http.Client
	stream *http.Client
	log    *slog.Logger
	allow  map[string]bool

	mu          sync.Mutex
	self        string // id de l'identifiant de l'agent
	transcribes bool
	pending     map[string]*time.Timer
}

// New crée le canal.
func New(cfg Config) *Phono {
	if cfg.Name == "" {
		cfg.Name = "phono"
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.WaitTranscript == 0 {
		cfg.WaitTranscript = 30 * time.Second
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	// Le flux reste ouvert : pas de délai global, une surveillance des
	// battements à la place.
	sc := &http.Client{Transport: hc.Transport}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	allow := map[string]bool{}
	for _, a := range cfg.AllowFrom {
		if a = bare(a); a != "" {
			allow[a] = true
		}
	}
	return &Phono{cfg: cfg, http: hc, stream: sc, log: log, allow: allow, pending: map[string]*time.Timer{}}
}

func (p *Phono) Name() string { return p.cfg.Name }

// MaxLength : Phono accepte 4000 caractères par message.
func (p *Phono) MaxLength() int { return 4000 }

func bare(h string) string { return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(h), "@")) }

// APIError est une erreur renvoyée par Phono.
type APIError struct {
	Status  int
	Code    string // contact_required, invalid_text, not_found…
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("phono : %d %s %s", e.Status, e.Code, e.Message)
}

func (p *Phono) request(ctx context.Context, method, path string, body any) (*http.Request, error) {
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.cfg.BaseURL+path, r)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.cfg.Key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// call appelle l'API. La clé n'apparaît dans aucune erreur.
func (p *Phono) call(ctx context.Context, method, path string, body, out any) error {
	req, err := p.request(ctx, method, path, body)
	if err != nil {
		return err
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return fmt.Errorf("phono %s %s : %w", method, path, err)
	}
	defer resp.Body.Close()
	return decode(resp, out)
}

func decode(resp *http.Response, out any) error {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &e)
		return &APIError{Status: resp.StatusCode, Code: e.Error, Message: e.Message}
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// --- ce que renvoie Phono ----------------------------------------------------

type handle struct {
	ID          string `json:"id"`
	Handle      string `json:"handle"`
	DisplayName string `json:"display_name"`
	Kind        string `json:"kind"`
}

type message struct {
	ID         string    `json:"id"`
	SenderID   string    `json:"sender_id"`
	Kind       string    `json:"kind"` // text, voice, image, file, location, system
	Body       string    `json:"body"`
	MediaID    *string   `json:"media_id"`
	Transcript *string   `json:"transcript"`
	CreatedAt  time.Time `json:"created_at"`
	ReplyTo    *struct {
		ID string `json:"id"`
	} `json:"reply_to"`
	Attachment *struct {
		ContentType string `json:"content_type"`
		Filename    string `json:"filename"`
	} `json:"attachment"`
	Location *struct {
		Lat   float64 `json:"lat"`
		Lng   float64 `json:"lng"`
		Label string  `json:"label"`
	} `json:"location"`
	DeletedAt *time.Time `json:"deleted_at"`
}

type group struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// messageEvent : les données de message.created et message.transcribed.
type messageEvent struct {
	Message message `json:"message"`
	Sender  handle  `json:"sender"`
	Group   *group  `json:"group"`
}

type event struct {
	ID   string          `json:"id"`
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// --- recevoir ----------------------------------------------------------------

// Run lit le flux d'événements jusqu'à l'annulation de ctx. Une clé refusée
// (401) arrête le canal ; une coupure est reprise avec un délai croissant, et
// les messages arrivés entre-temps sont relus.
func (p *Phono) Run(ctx context.Context, sink channel.Sink) error {
	if p.cfg.BaseURL == "" || p.cfg.Key == "" {
		return errors.New("phono : BaseURL et Key sont nécessaires")
	}
	if err := p.whoami(ctx); err != nil {
		return err
	}
	defer p.dropPending()

	since := time.Now()
	backoff := time.Second
	for first := true; ctx.Err() == nil; first = false {
		connected := make(chan struct{})
		go func(catchUp bool, from time.Time) {
			select {
			case <-connected:
			case <-ctx.Done():
				return
			}
			if catchUp {
				p.catchUp(ctx, from, sink)
			}
		}(!first, since)

		err := p.listen(ctx, sink, connected)
		since = time.Now().Add(-time.Minute) // la passerelle écarte les doublons
		if ctx.Err() != nil {
			break
		}
		var ae *APIError
		if errors.As(err, &ae) && ae.Status == http.StatusUnauthorized {
			return err
		}
		p.log.Warn("phono : flux coupé", "erreur", err)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
		}
		backoff = min(backoff*2, 30*time.Second)
	}
	return nil
}

func (p *Phono) whoami(ctx context.Context) error {
	var me struct {
		Handle handle `json:"handle"`
		Org    struct {
			Kind string `json:"kind"`
		} `json:"org"`
	}
	if err := p.call(ctx, http.MethodGet, "/v1/me", nil, &me); err != nil {
		return err
	}
	p.mu.Lock()
	p.self = me.Handle.ID
	// Phono transcrit les vocaux des entreprises, pas des comptes personnels.
	p.transcribes = me.Org.Kind != "personal"
	p.mu.Unlock()
	return nil
}

// heartbeatTimeout : Phono envoie un battement toutes les 25 s.
const heartbeatTimeout = 70 * time.Second

// listen tient le flux ouvert jusqu'à une erreur ou l'annulation de ctx.
func (p *Phono) listen(ctx context.Context, sink channel.Sink, connected chan<- struct{}) error {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := p.request(sctx, http.MethodGet, "/v1/events", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := p.stream.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return decode(resp, nil)
	}
	close(connected)

	// Sans battement, la connexion est morte même si TCP ne le sait pas.
	watchdog := time.AfterFunc(heartbeatTimeout, cancel)
	defer watchdog.Stop()

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	var data strings.Builder
	for sc.Scan() {
		watchdog.Reset(heartbeatTimeout)
		line := sc.Text()
		switch {
		case line == "":
			if data.Len() > 0 {
				p.dispatch(ctx, []byte(data.String()), sink)
				data.Reset()
			}
		case strings.HasPrefix(line, "data:"):
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil {
		return err
	}
	return errors.New("phono : flux fermé")
}

func (p *Phono) dispatch(ctx context.Context, raw []byte, sink channel.Sink) {
	var ev event
	if json.Unmarshal(raw, &ev) != nil {
		return
	}
	switch ev.Type {
	case "message.created":
		var me messageEvent
		if json.Unmarshal(ev.Data, &me) != nil {
			return
		}
		m, ok := p.translate(me.Message, me.Sender, me.Group)
		if !ok {
			return
		}
		if p.waitForTranscript(me.Message) {
			p.hold(ctx, m, sink)
			return
		}
		sink(ctx, m)
	case "message.transcribed":
		var me messageEvent
		if json.Unmarshal(ev.Data, &me) != nil {
			return
		}
		if !p.release(me.Message.ID) {
			return // déjà remis sans, ou pas pour nous
		}
		if m, ok := p.translate(me.Message, me.Sender, me.Group); ok {
			sink(ctx, m)
		}
	}
}

func (p *Phono) waitForTranscript(m message) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return m.Kind == "voice" && m.Transcript == nil && p.transcribes && p.cfg.WaitTranscript > 0
}

// hold garde un vocal en attendant sa transcription ; passé le délai, il est
// remis tel quel.
func (p *Phono) hold(ctx context.Context, m channel.Message, sink channel.Sink) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.pending[m.ID]; ok {
		return
	}
	p.pending[m.ID] = time.AfterFunc(p.cfg.WaitTranscript, func() {
		if p.release(m.ID) && ctx.Err() == nil {
			sink(ctx, m)
		}
	})
}

// release retire un vocal en attente ; faux s'il n'y était pas.
func (p *Phono) release(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.pending[id]
	if ok {
		t.Stop()
		delete(p.pending, id)
	}
	return ok
}

func (p *Phono) dropPending() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, t := range p.pending {
		t.Stop()
		delete(p.pending, id)
	}
}

func (p *Phono) translate(m message, from handle, g *group) (channel.Message, bool) {
	p.mu.Lock()
	self := p.self
	p.mu.Unlock()
	if from.ID == self || m.SenderID == self || m.DeletedAt != nil || m.Kind == "system" {
		return channel.Message{}, false
	}
	if from.Kind == "agent" && !p.cfg.AllowAgents {
		return channel.Message{}, false
	}
	if len(p.allow) > 0 && !p.allow[bare(from.Handle)] {
		return channel.Message{}, false
	}
	out := channel.Message{
		Channel:    p.cfg.Name,
		ChatID:     from.Handle,
		Sender:     from.Handle,
		SenderName: from.DisplayName,
		Text:       m.Body,
		ID:         m.ID,
		At:         m.CreatedAt,
		Meta:       map[string]string{"kind": m.Kind},
	}
	if out.Sender == "" {
		out.Sender = m.SenderID
	}
	if g != nil {
		out.ChatID = "group:" + g.ID
		out.Group = true
		out.Meta["group_title"] = g.Title
	}
	if m.ReplyTo != nil {
		out.Meta["reply_to"] = m.ReplyTo.ID
	}
	media := ""
	if m.MediaID != nil {
		media = *m.MediaID
	}
	switch m.Kind {
	case "voice":
		out.Text = ""
		if m.Transcript != nil {
			out.Text = *m.Transcript
		}
		out.Media = append(out.Media, channel.Media{Kind: "audio", Ref: media, MIME: "audio/ogg", Name: "message vocal"})
	case "image", "file":
		md := channel.Media{Kind: m.Kind, Ref: media}
		if m.Attachment != nil {
			md.MIME, md.Name = m.Attachment.ContentType, m.Attachment.Filename
		}
		out.Media = append(out.Media, md)
	case "location":
		if l := m.Location; l != nil {
			name := fmt.Sprintf("%.6f, %.6f", l.Lat, l.Lng)
			if l.Label != "" {
				name = l.Label + " (" + name + ")"
			}
			out.Media = append(out.Media, channel.Media{Kind: "location", Name: name})
		}
	}
	return out, out.Text != "" || len(out.Media) > 0
}

// catchUp relit les conversations actives depuis `since` : ce qui est arrivé
// pendant une coupure du flux.
func (p *Phono) catchUp(ctx context.Context, since time.Time, sink channel.Sink) {
	var convs []struct {
		Kind          string    `json:"kind"`
		Peer          handle    `json:"peer"`
		Group         *group    `json:"group"`
		LastMessageAt time.Time `json:"last_message_at"`
	}
	if err := p.call(ctx, http.MethodGet, "/v1/conversations", nil, &convs); err != nil {
		p.log.Warn("phono : relecture impossible", "erreur", err)
		return
	}
	for _, c := range convs {
		if !c.LastMessageAt.After(since) {
			continue
		}
		q := url.Values{"limit": {"50"}}
		members := map[string]handle{}
		if c.Group != nil {
			q.Set("group", c.Group.ID)
			var g struct {
				Members []handle `json:"members"`
			}
			if p.call(ctx, http.MethodGet, "/v1/groups/"+url.PathEscape(c.Group.ID), nil, &g) == nil {
				for _, m := range g.Members {
					members[m.ID] = m
				}
			}
		} else {
			q.Set("with", c.Peer.Handle)
		}
		var page struct {
			Messages []message `json:"messages"`
		}
		if err := p.call(ctx, http.MethodGet, "/v1/messages?"+q.Encode(), nil, &page); err != nil {
			continue
		}
		// Du plus ancien au plus récent, dans l'ordre où ils ont été écrits.
		for i := len(page.Messages) - 1; i >= 0; i-- {
			m := page.Messages[i]
			if !m.CreatedAt.After(since) {
				continue
			}
			from := c.Peer
			if c.Group != nil {
				from = members[m.SenderID]
				from.ID = m.SenderID
			}
			if out, ok := p.translate(m, from, c.Group); ok {
				sink(ctx, out)
			}
		}
	}
}

// --- répondre ----------------------------------------------------------------

// Send écrit dans la conversation : à l'identifiant, ou dans le groupe.
// Une erreur réseau est réessayée une fois ; un refus de Phono
// (contact_required, texte invalide) ne l'est pas.
func (p *Phono) Send(ctx context.Context, out channel.Outgoing) error {
	body := map[string]any{"text": out.Text}
	if id, ok := strings.CutPrefix(out.ChatID, "group:"); ok {
		body["group"] = id
	} else {
		body["to"] = out.ChatID
	}
	if out.ReplyTo != "" {
		body["reply_to"] = out.ReplyTo
	}
	err := p.call(ctx, http.MethodPost, "/v1/messages", body, nil)
	var ae *APIError
	if err == nil || errors.As(err, &ae) || ctx.Err() != nil {
		return err
	}
	select {
	case <-time.After(2 * time.Second):
	case <-ctx.Done():
		return ctx.Err()
	}
	return p.call(ctx, http.MethodPost, "/v1/messages", body, nil)
}

// Typing affiche « en train d'écrire » chez l'autre. Sans effet dans un
// groupe.
func (p *Phono) Typing(ctx context.Context, chatID string) error {
	if strings.HasPrefix(chatID, "group:") {
		return nil
	}
	return p.call(ctx, http.MethodPost, "/v1/activity", map[string]string{"to": chatID, "state": "typing"}, nil)
}

// Download récupère une pièce jointe (Media.Ref) : un vocal en Ogg Opus,
// une image, un fichier.
func (p *Phono) Download(ctx context.Context, ref string) ([]byte, error) {
	req, err := p.request(ctx, http.MethodGet, "/v1/media/"+url.PathEscape(ref), nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, decode(resp, nil)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 64<<20))
}

var (
	_ channel.Adapter = (*Phono)(nil)
	_ channel.Typer   = (*Phono)(nil)
	_ channel.Limiter = (*Phono)(nil)
)
