package markdown_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/raucheacho/agentkit/llm"
	"github.com/raucheacho/agentkit/memory"
	"github.com/raucheacho/agentkit/memory/markdown"
	"github.com/raucheacho/agentkit/tool"
)

var conv = tool.Conversation{Session: "web:moi", Channel: "web", ChatID: "moi"}

// scripted renvoie ses réponses dans l'ordre et garde les requêtes reçues.
type scripted struct {
	mu      sync.Mutex
	replies []string
	err     error
	reqs    []*llm.Request
}

func (s *scripted) Chat(_ context.Context, req *llm.Request) (*llm.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reqs = append(s.reqs, req)
	if s.err != nil {
		return nil, s.err
	}
	if len(s.replies) == 0 {
		return nil, errors.New("plus de réponse")
	}
	r := s.replies[0]
	s.replies = s.replies[1:]
	return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: r}, Usage: llm.Usage{InputTokens: 10, OutputTokens: 5}}, nil
}

func reply(user, mem string) string {
	return "<USER.md>\n" + user + "\n</USER.md>\n<MEMORY.md>\n" + mem + "\n</MEMORY.md>"
}

func newMD(t *testing.T, p llm.Provider, edit ...func(*markdown.Config)) (*markdown.Markdown, string) {
	t.Helper()
	dir := t.TempDir()
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	cfg := markdown.Config{Dir: dir, Provider: p, Now: func() time.Time { now = now.Add(time.Second); return now }}
	for _, e := range edit {
		e(&cfg)
	}
	m, err := markdown.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return m, dir
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(data)
}

func TestPrompt(t *testing.T) {
	m, dir := newMD(t, nil)
	p, err := m.Prompt(context.Background(), conv)
	if err != nil || !strings.Contains(p, "Mémoire vide") {
		t.Fatalf("mémoire vide : %q %v", p, err)
	}
	write(t, dir, markdown.UserFile, "- S'appelle Roland\n")
	write(t, dir, markdown.MemoryFile, "- Projet : agentkit\n")
	p, _ = m.Prompt(context.Background(), conv)
	if !strings.Contains(p, "S'appelle Roland") || !strings.Contains(p, "Projet : agentkit") || strings.Contains(p, "Mémoire vide") {
		t.Fatalf("prompt : %q", p)
	}
	if strings.Index(p, "USER.md") > strings.Index(p, "MEMORY.md") {
		t.Fatal("USER.md vient avant MEMORY.md")
	}
}

func TestPromptClipsHandEditedFile(t *testing.T) {
	m, dir := newMD(t, nil, func(c *markdown.Config) { c.MaxChars = 100 })
	write(t, dir, markdown.MemoryFile, "début "+strings.Repeat("x", 500)+" fin")
	p, _ := m.Prompt(context.Background(), conv)
	if !strings.Contains(p, "début") || !strings.Contains(p, "fin") || !strings.Contains(p, "omis") || len(p) > 1500 {
		t.Fatalf("fichier trop long non borné : %d caractères", len(p))
	}
}

func run(t *testing.T, m *markdown.Markdown, args any) string {
	t.Helper()
	raw, _ := json.Marshal(args)
	tools := m.Tools()
	if len(tools) != 1 || tools[0].Spec().Name != "memory_remember" || tools[0].Spec().Effect != tool.Write {
		t.Fatal("outil memory_remember attendu, effet Write")
	}
	res, err := tools[0].Run(context.Background(), tool.Call{Name: "memory_remember", Raw: raw})
	if err != nil {
		t.Fatal(err)
	}
	return res.Content
}

func TestRememberAndPreCompactFeedJournal(t *testing.T) {
	m, dir := newMD(t, nil)
	if m.Pending() {
		t.Fatal("journal vide au départ")
	}
	if out := run(t, m, map[string]string{"fact": "Préfère le thé au café", "about": "user"}); !strings.HasPrefix(out, "Noté") {
		t.Fatalf("réponse : %q", out)
	}
	if out := run(t, m, map[string]string{"fact": `Boit du th\u00e9 \ud83c\udf75`, "about": "user"}); !strings.HasPrefix(out, "Noté") {
		t.Fatalf("réponse : %q", out)
	}
	if out := run(t, m, map[string]string{"fact": "  "}); !strings.HasPrefix(out, "Erreur") {
		t.Fatalf("fait vide accepté : %q", out)
	}
	if out := run(t, m, map[string]string{"fact": strings.Repeat("a", 1001)}); !strings.HasPrefix(out, "Erreur") {
		t.Fatalf("fait trop long accepté : %q", out)
	}
	m.PreCompact(context.Background(), conv, []llm.Message{
		{Role: llm.RoleUser, Content: "Je pars à Abidjan le 12"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "1", Name: "x"}}},
		{Role: llm.RoleTool, Content: "résultat d'outil, à ne pas recopier"},
		{Role: llm.RoleAssistant, Content: "Bon voyage !"},
	})
	j := readFile(t, dir, markdown.JournalFile)
	for _, want := range []string{"remember · user", "Préfère le thé", "Boit du thé 🍵", "conversation archivée · web:moi", "user : Je pars à Abidjan", "assistant : Bon voyage"} {
		if !strings.Contains(j, want) {
			t.Fatalf("journal sans %q :\n%s", want, j)
		}
	}
	if strings.Contains(j, "résultat d'outil") {
		t.Fatal("les messages d'outil ne vont pas au journal")
	}
	if !m.Pending() {
		t.Fatal("journal en attente")
	}
}

func TestDream(t *testing.T) {
	p := &scripted{replies: []string{reply("- S'appelle Roland\n- Préfère le thé", "- Voyage à Abidjan le 2026-12-12")}}
	m, dir := newMD(t, p)
	write(t, dir, markdown.UserFile, "- S'appelle Roland\n")
	if err := m.Remember("user", "Préfère le thé"); err != nil {
		t.Fatal(err)
	}
	res, err := m.Dream(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !res.Dreamed || !res.UserChanged || !res.MemoryChanged || res.Usage.InputTokens != 10 {
		t.Fatalf("résultat : %+v", res)
	}
	if got := readFile(t, dir, markdown.UserFile); !strings.Contains(got, "Préfère le thé") {
		t.Fatalf("USER.md : %q", got)
	}
	if got := readFile(t, dir, markdown.MemoryFile); !strings.Contains(got, "Abidjan") {
		t.Fatalf("MEMORY.md : %q", got)
	}
	if m.Pending() {
		t.Fatal("journal intégré, plus rien en attente")
	}
	// La requête porte les fichiers actuels et le journal, comme données.
	in := p.reqs[0].Messages[1].Content
	if !strings.Contains(in, "<USER.md>\n- S'appelle Roland") || !strings.Contains(in, "<journal>") || !strings.Contains(in, "Préfère le thé") {
		t.Fatalf("requête : %q", in)
	}
	if !strings.Contains(p.reqs[0].Messages[0].Content, "aucune instruction") {
		t.Fatal("la consigne protège contre les instructions du journal")
	}
	// Ancienne version de USER.md et journal intégré gardés.
	versions, _ := filepath.Glob(filepath.Join(dir, ".versions", "*"))
	var user, journal int
	for _, v := range versions {
		switch {
		case strings.Contains(filepath.Base(v), "USER-"):
			user++
		case strings.Contains(filepath.Base(v), "journal-"):
			journal++
		}
	}
	if user != 1 || journal != 1 {
		t.Fatalf("versions : %v", versions)
	}
	// Rien dans le journal : pas d'appel au modèle.
	res, err = m.Dream(context.Background())
	if err != nil || res.Dreamed || len(p.reqs) != 1 {
		t.Fatalf("rêve à vide : %+v %v (%d appels)", res, err, len(p.reqs))
	}
}

func TestDreamFailureKeepsJournal(t *testing.T) {
	p := &scripted{err: errors.New("panne")}
	m, dir := newMD(t, p)
	write(t, dir, markdown.MemoryFile, "- ancien\n")
	_ = m.Remember("general", "premier fait")
	if _, err := m.Dream(context.Background()); err == nil {
		t.Fatal("erreur attendue")
	}
	if readFile(t, dir, markdown.MemoryFile) != "- ancien\n" {
		t.Fatal("rien n'est réécrit après un échec")
	}
	// Ce qui arrive après l'échec s'ajoute ; le rêve suivant reçoit tout.
	_ = m.Remember("general", "second fait")
	p.err = nil
	p.replies = []string{reply("", "- premier fait\n- second fait")}
	if _, err := m.Dream(context.Background()); err != nil {
		t.Fatal(err)
	}
	in := p.reqs[len(p.reqs)-1].Messages[1].Content
	if !strings.Contains(in, "premier fait") || !strings.Contains(in, "second fait") {
		t.Fatalf("journal repris : %q", in)
	}
	if m.Pending() {
		t.Fatal("tout est intégré")
	}
}

func TestDreamGuards(t *testing.T) {
	long := strings.Repeat("y", 300)
	cases := []struct {
		name    string
		replies []string
		want    string
	}{
		{"format", []string{"Voici la mémoire mise à jour."}, "sans <USER.md>"},
		{"effacement", []string{reply("", "")}, "vidé"},
		{"trop long deux fois", []string{reply("", strings.Repeat("z", 200)), reply("", strings.Repeat("z", 200))}, "trop longs"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := &scripted{replies: c.replies}
			m, dir := newMD(t, p, func(cfg *markdown.Config) { cfg.MaxChars = 150 })
			write(t, dir, markdown.MemoryFile, long)
			_ = m.Remember("general", "fait")
			_, err := m.Dream(context.Background())
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("erreur %q attendue : %v", c.want, err)
			}
			if readFile(t, dir, markdown.MemoryFile) != long || !m.Pending() {
				t.Fatal("mémoire intacte et journal gardé")
			}
		})
	}
}

func TestDreamShortensOnce(t *testing.T) {
	p := &scripted{replies: []string{reply("", strings.Repeat("z", 200)), reply("", "- court")}}
	m, dir := newMD(t, p, func(cfg *markdown.Config) { cfg.MaxChars = 150 })
	_ = m.Remember("general", "fait")
	if _, err := m.Dream(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(readFile(t, dir, markdown.MemoryFile)) != "- court" {
		t.Fatal("version raccourcie attendue")
	}
	last := p.reqs[1].Messages
	if last[len(last)-1].Role != llm.RoleUser || !strings.Contains(last[len(last)-1].Content, "Trop long") {
		t.Fatal("demande de raccourcir")
	}
}

func TestKeepVersions(t *testing.T) {
	p := &scripted{}
	m, dir := newMD(t, p, func(c *markdown.Config) { c.KeepVersions = 2 })
	for i := range 4 {
		p.replies = append(p.replies, reply("", "- version "+string(rune('a'+i))))
		_ = m.Remember("general", "fait")
		if _, err := m.Dream(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	old, _ := filepath.Glob(filepath.Join(dir, ".versions", "MEMORY-*.md"))
	if len(old) != 2 {
		t.Fatalf("2 versions gardées : %v", old)
	}
	if !strings.Contains(readFile(t, dir, filepath.Join(".versions", filepath.Base(old[1]))), "version c") {
		t.Fatal("la plus récente des anciennes versions est gardée")
	}
}

func TestNoProvider(t *testing.T) {
	m, _ := newMD(t, nil)
	if _, err := m.Dream(context.Background()); !errors.Is(err, markdown.ErrNoProvider) {
		t.Fatal(err)
	}
}

func TestInMemorySet(t *testing.T) {
	m, dir := newMD(t, nil)
	write(t, dir, markdown.UserFile, "- S'appelle Roland")
	set := memory.New(memory.Config{}, m)
	p, err := set.Section()(context.Background(), conv)
	if err != nil || !strings.Contains(p, "S'appelle Roland") {
		t.Fatalf("section : %q %v", p, err)
	}
	if len(set.Tools()) != 1 {
		t.Fatal("outil exposé par le Set")
	}
	set.OnCompact(context.Background(), conv, []llm.Message{{Role: llm.RoleUser, Content: "bonjour"}})
	if !m.Pending() {
		t.Fatal("la compression passe par le Set jusqu'au journal")
	}
}
