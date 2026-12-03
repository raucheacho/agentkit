package phono

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/raucheacho/agentkit/channel"
)

// fake est un faux Phono : /v1/me, le flux d'événements, l'envoi.
type fake struct {
	t       *testing.T
	orgKind string

	mu       sync.Mutex
	streams  chan chan string // un flux ouvert reçoit ses événements par ici
	sent     []map[string]any
	activity []map[string]string
	convs    string // réponse de /v1/conversations
	messages string // réponse de /v1/messages
}

func newFake(t *testing.T) (*fake, *httptest.Server) {
	f := &fake{t: t, orgKind: "company", streams: make(chan chan string, 4), convs: "[]", messages: `{"messages":[]}`}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer cle" {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":"unauthorized","message":"clé inconnue"}`)
		return
	}
	switch {
	case r.URL.Path == "/v1/me":
		fmt.Fprintf(w, `{"handle":{"id":"bot-id","handle":"bot.acme","kind":"agent"},"org":{"kind":%q}}`, f.orgKind)
	case r.URL.Path == "/v1/events":
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "retry: 3000\n: connecté\n\n")
		w.(http.Flusher).Flush()
		events := make(chan string, 8)
		f.streams <- events
		for {
			select {
			case <-r.Context().Done():
				return
			case ev, ok := <-events:
				if !ok {
					return // coupure
				}
				io.WriteString(w, ev)
				w.(http.Flusher).Flush()
			}
		}
	case r.URL.Path == "/v1/messages" && r.Method == http.MethodPost:
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if body["to"] == "inconnu" {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"error":"contact_required","message":"pas un contact"}`)
			return
		}
		f.mu.Lock()
		f.sent = append(f.sent, body)
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{}`)
	case r.URL.Path == "/v1/messages":
		f.mu.Lock()
		io.WriteString(w, f.messages)
		f.mu.Unlock()
	case r.URL.Path == "/v1/conversations":
		f.mu.Lock()
		io.WriteString(w, f.convs)
		f.mu.Unlock()
	case r.URL.Path == "/v1/activity":
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.activity = append(f.activity, body)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case r.URL.Path == "/v1/media/m1":
		io.WriteString(w, "OggS…")
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fake) stream() chan string {
	select {
	case s := <-f.streams:
		return s
	case <-time.After(3 * time.Second):
		f.t.Fatal("le canal n'a pas ouvert le flux")
		return nil
	}
}

// sse écrit un événement message.* comme Phono.
func sse(typ, msg, sender string, grp string) string {
	data := fmt.Sprintf(`{"message":%s,"sender":%s`, msg, sender)
	if grp != "" {
		data += `,"group":` + grp
	}
	data += "}"
	return fmt.Sprintf("id: e\nevent: %s\ndata: {\"id\":\"e\",\"type\":%q,\"data\":%s}\n\n", typ, typ, data)
}

const jean = `{"id":"jean-id","handle":"jean.acme","display_name":"Jean","kind":"human"}`

func run(t *testing.T, cfg Config) (*Phono, chan channel.Message) {
	p := New(cfg)
	got := make(chan channel.Message, 8)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = p.Run(ctx, func(_ context.Context, m channel.Message) { got <- m })
	}()
	t.Cleanup(func() { cancel(); <-done })
	return p, got
}

func next(t *testing.T, got chan channel.Message) channel.Message {
	t.Helper()
	select {
	case m := <-got:
		return m
	case <-time.After(3 * time.Second):
		t.Fatal("aucun message reçu")
		return channel.Message{}
	}
}

func none(t *testing.T, got chan channel.Message, d time.Duration) {
	t.Helper()
	select {
	case m := <-got:
		t.Fatalf("message inattendu : %+v", m)
	case <-time.After(d):
	}
}

func TestReceiveAndReply(t *testing.T) {
	f, srv := newFake(t)
	p, got := run(t, Config{BaseURL: srv.URL, Key: "cle"})
	s := f.stream()

	s <- sse("message.created", `{"id":"m0","sender_id":"bot-id","kind":"text","body":"écho de soi"}`,
		`{"id":"bot-id","handle":"bot.acme","kind":"agent"}`, "")
	s <- sse("message.created", `{"id":"m1","sender_id":"jean-id","kind":"text","body":"Bonjour","created_at":"2026-12-03T10:00:00Z","reply_to":{"id":"m0"}}`, jean, "")
	m := next(t, got)
	if m.Channel != "phono" || m.ChatID != "jean.acme" || m.Sender != "jean.acme" || m.SenderName != "Jean" ||
		m.Text != "Bonjour" || m.ID != "m1" || m.Group || m.Meta["reply_to"] != "m0" {
		t.Fatalf("message = %+v", m)
	}

	// Un groupe : la conversation est le groupe, pas l'expéditeur.
	s <- sse("message.created", `{"id":"m2","sender_id":"jean-id","kind":"text","body":"Salut"}`, jean, `{"id":"g1","title":"Équipe"}`)
	m = next(t, got)
	if m.ChatID != "group:g1" || !m.Group || m.Sender != "jean.acme" || m.Meta["group_title"] != "Équipe" {
		t.Fatalf("groupe = %+v", m)
	}

	ctx := context.Background()
	if err := p.Send(ctx, channel.Outgoing{ChatID: "jean.acme", Text: "Bien reçu", ReplyTo: "m1"}); err != nil {
		t.Fatal(err)
	}
	if err := p.Send(ctx, channel.Outgoing{ChatID: "group:g1", Text: "À tous"}); err != nil {
		t.Fatal(err)
	}
	err := p.Send(ctx, channel.Outgoing{ChatID: "inconnu", Text: "x"})
	if ae, ok := err.(*APIError); !ok || ae.Code != "contact_required" {
		t.Fatalf("refus = %v", err)
	}
	if err := p.Typing(ctx, "jean.acme"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sent) != 2 || f.sent[0]["to"] != "jean.acme" || f.sent[0]["reply_to"] != "m1" ||
		f.sent[1]["group"] != "g1" || f.sent[1]["to"] != nil {
		t.Fatalf("envoyés = %+v", f.sent)
	}
	if len(f.activity) != 1 || f.activity[0]["to"] != "jean.acme" || f.activity[0]["state"] != "typing" {
		t.Fatalf("activité = %+v", f.activity)
	}
}

func TestFilters(t *testing.T) {
	f, srv := newFake(t)
	_, got := run(t, Config{BaseURL: srv.URL, Key: "cle", AllowFrom: []string{"@Jean.Acme"}})
	s := f.stream()

	// Un autre agent : écarté (deux agents ne se répondent pas sans fin).
	s <- sse("message.created", `{"id":"a1","sender_id":"x","kind":"text","body":"Je suis un bot"}`,
		`{"id":"x","handle":"autre.globex","kind":"agent"}`, "")
	// Hors de AllowFrom : écarté.
	s <- sse("message.created", `{"id":"a2","sender_id":"y","kind":"text","body":"Coucou"}`,
		`{"id":"y","handle":"alice","kind":"human"}`, "")
	// Supprimé, système : écartés.
	s <- sse("message.created", `{"id":"a3","sender_id":"jean-id","kind":"text","body":"","deleted_at":"2026-12-03T10:00:00Z"}`, jean, "")
	s <- sse("message.created", `{"id":"a4","sender_id":"jean-id","kind":"system","body":"a rejoint"}`, jean, "")
	s <- sse("message.created", `{"id":"a5","sender_id":"jean-id","kind":"location","body":"","location":{"lat":5.3,"lng":-4.01,"label":"Bureau"}}`, jean, "")
	m := next(t, got)
	if m.ID != "a5" || len(m.Media) != 1 || m.Media[0].Kind != "location" || !strings.HasPrefix(m.Media[0].Name, "Bureau (5.300000") {
		t.Fatalf("message = %+v", m)
	}
	none(t, got, 200*time.Millisecond)
}

func TestVoiceWaitsForTranscript(t *testing.T) {
	f, srv := newFake(t)
	p, got := run(t, Config{BaseURL: srv.URL, Key: "cle", WaitTranscript: 300 * time.Millisecond})
	s := f.stream()

	voice := `{"id":"v1","sender_id":"jean-id","kind":"voice","media_id":"m1"}`
	s <- sse("message.created", voice, jean, "")
	none(t, got, 100*time.Millisecond) // retenu : la transcription arrive
	s <- sse("message.transcribed", `{"id":"v1","sender_id":"jean-id","kind":"voice","media_id":"m1","transcript":"Rappelle-moi"}`, jean, "")
	m := next(t, got)
	if m.ID != "v1" || m.Text != "Rappelle-moi" || len(m.Media) != 1 || m.Media[0].Kind != "audio" || m.Media[0].Ref != "m1" {
		t.Fatalf("vocal = %+v", m)
	}

	// Sans transcription à temps : remis tel quel, une seule fois.
	s <- sse("message.created", `{"id":"v2","sender_id":"jean-id","kind":"voice","media_id":"m1"}`, jean, "")
	m = next(t, got)
	if m.ID != "v2" || m.Text != "" || len(m.Media) != 1 {
		t.Fatalf("vocal sans transcription = %+v", m)
	}
	s <- sse("message.transcribed", `{"id":"v2","sender_id":"jean-id","kind":"voice","media_id":"m1","transcript":"trop tard"}`, jean, "")
	none(t, got, 200*time.Millisecond)

	data, err := p.Download(context.Background(), "m1")
	if err != nil || string(data) != "OggS…" {
		t.Fatalf("download = %q, %v", data, err)
	}
}

func TestPersonalVoiceNotHeld(t *testing.T) {
	f, srv := newFake(t)
	f.orgKind = "personal" // Phono ne transcrit pas les comptes personnels
	_, got := run(t, Config{BaseURL: srv.URL, Key: "cle", WaitTranscript: time.Hour})
	s := f.stream()
	s <- sse("message.created", `{"id":"v1","sender_id":"jean-id","kind":"voice","media_id":"m1"}`, jean, "")
	if m := next(t, got); m.ID != "v1" {
		t.Fatalf("vocal = %+v", m)
	}
}

func TestCatchUpAfterCut(t *testing.T) {
	f, srv := newFake(t)
	_, got := run(t, Config{BaseURL: srv.URL, Key: "cle"})
	s := f.stream()

	// Pendant la coupure, jean écrit ; au retour, le canal relit.
	now := time.Now().UTC()
	f.mu.Lock()
	f.convs = fmt.Sprintf(`[{"kind":"direct","peer":%s,"last_message_at":%q}]`, jean, now.Format(time.RFC3339Nano))
	f.messages = fmt.Sprintf(`{"messages":[
		{"id":"c2","sender_id":"jean-id","kind":"text","body":"Tu es là ?","created_at":%q},
		{"id":"c1","sender_id":"bot-id","kind":"text","body":"ma réponse","created_at":%q},
		{"id":"c0","sender_id":"jean-id","kind":"text","body":"vieux","created_at":"2020-01-01T00:00:00Z"}]}`,
		now.Format(time.RFC3339Nano), now.Add(-time.Second).Format(time.RFC3339Nano))
	f.mu.Unlock()
	close(s)

	f.stream() // reconnecté
	m := next(t, got)
	if m.ID != "c2" || m.ChatID != "jean.acme" || m.Text != "Tu es là ?" {
		t.Fatalf("relu = %+v", m)
	}
	none(t, got, 200*time.Millisecond)
}

func TestBadKeyStops(t *testing.T) {
	_, srv := newFake(t)
	p := New(Config{BaseURL: srv.URL, Key: "mauvaise"})
	err := p.Run(context.Background(), func(context.Context, channel.Message) {})
	if ae, ok := err.(*APIError); !ok || ae.Status != http.StatusUnauthorized {
		t.Fatalf("Run = %v", err)
	}
}
