package markdown

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/raucheacho/agentkit/llm"
)

// Result décrit un rêve.
type Result struct {
	// Dreamed est faux s'il n'y avait rien dans le journal.
	Dreamed       bool
	UserChanged   bool
	MemoryChanged bool
	Usage         llm.Usage
}

// ErrNoProvider : Dream sans modèle configuré.
var ErrNoProvider = errors.New("markdown : pas de modèle pour le rêve (Config.Provider)")

// Dream intègre le journal à USER.md et MEMORY.md.
//
// Le journal est d'abord mis de côté (journal.processing.md) : ce qui arrive
// pendant le rêve va dans un nouveau journal. En cas d'échec, rien n'est
// réécrit et le journal mis de côté est repris au rêve suivant. Les
// anciennes versions des fichiers modifiés sont copiées dans .versions.
func (m *Markdown) Dream(ctx context.Context) (Result, error) {
	if m.cfg.Provider == nil {
		return Result{}, ErrNoProvider
	}
	m.dream.Lock()
	defer m.dream.Unlock()

	if err := m.takeJournal(); err != nil {
		return Result{}, err
	}
	journal, err := m.read(processingFile)
	if err != nil || journal == "" {
		_ = os.Remove(m.path(processingFile))
		return Result{}, err
	}
	user, err := m.read(UserFile)
	if err != nil {
		return Result{}, err
	}
	mem, err := m.read(MemoryFile)
	if err != nil {
		return Result{}, err
	}

	newUser, newMem, usage, err := m.consolidate(ctx, user, mem, clip(journal, m.cfg.MaxJournalChars))
	res := Result{Usage: usage}
	if err != nil {
		return res, err
	}
	stamp := m.cfg.Now().Format("20060102-150405")
	if newUser != user {
		if err := m.replace(UserFile, user, newUser, stamp); err != nil {
			return res, err
		}
		res.UserChanged = true
	}
	if newMem != mem {
		if err := m.replace(MemoryFile, mem, newMem, stamp); err != nil {
			return res, err
		}
		res.MemoryChanged = true
	}
	// Le journal intégré est gardé avec les versions : on peut relire ce
	// que le rêve a reçu.
	if err := m.saveVersion("journal.md", journal, stamp); err != nil {
		m.log.Warn("markdown : journal intégré non archivé", "err", err)
	}
	if err := os.Remove(m.path(processingFile)); err != nil {
		return res, fmt.Errorf("markdown : %w", err)
	}
	res.Dreamed = true
	return res, nil
}

// takeJournal ajoute le journal courant au journal mis de côté.
func (m *Markdown) takeJournal() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, err := os.ReadFile(m.path(JournalFile))
	if errors.Is(err, os.ErrNotExist) || err == nil && len(data) == 0 {
		return nil
	}
	if err != nil {
		return fmt.Errorf("markdown : journal : %w", err)
	}
	f, err := os.OpenFile(m.path(processingFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("markdown : journal : %w", err)
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("markdown : journal : %w", err)
	}
	// Un arrêt entre l'ajout et la suppression ferait lire deux fois les
	// mêmes entrées : sans gravité, le rêve les fusionne.
	return os.Remove(m.path(JournalFile))
}

func (m *Markdown) replace(name, old, content, stamp string) error {
	if err := m.saveVersion(name, old, stamp); err != nil {
		return fmt.Errorf("markdown : copie de %s : %w", name, err)
	}
	if err := writeFile(m.path(name), content+"\n"); err != nil {
		return fmt.Errorf("markdown : écriture de %s : %w", name, err)
	}
	return nil
}

// consolidate demande au modèle les nouvelles versions des deux fichiers.
// Une réponse trop longue est renvoyée une fois au modèle pour qu'il la
// raccourcisse.
func (m *Markdown) consolidate(ctx context.Context, user, mem, journal string) (string, string, llm.Usage, error) {
	temp := 0.2
	req := &llm.Request{
		Model:       m.cfg.Model,
		Temperature: &temp,
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: fmt.Sprintf(m.cfg.Texts.Dream, m.cfg.MaxChars)},
			{Role: llm.RoleUser, Content: fmt.Sprintf("<USER.md>\n%s\n</USER.md>\n\n<MEMORY.md>\n%s\n</MEMORY.md>\n\n<journal>\n%s\n</journal>\n\n%s",
				user, mem, journal, m.cfg.Texts.DreamAsk)},
		},
	}
	var usage llm.Usage
	for attempt := 0; ; attempt++ {
		resp, err := m.cfg.Provider.Chat(ctx, req)
		if err != nil {
			return "", "", usage, fmt.Errorf("markdown : rêve : %w", err)
		}
		usage = usage.Add(resp.Usage)
		if resp.FinishReason == "length" {
			return "", "", usage, errors.New("markdown : rêve : réponse coupée (limite de jetons)")
		}
		newUser, newMem, err := parse(resp.Message.Content)
		if err != nil {
			return "", "", usage, fmt.Errorf("%w : « %s »", err, clip(strings.TrimSpace(resp.Message.Content), 300))
		}
		if err := guardWipe(UserFile, user, newUser); err != nil {
			return "", "", usage, err
		}
		if err := guardWipe(MemoryFile, mem, newMem); err != nil {
			return "", "", usage, err
		}
		nu, nm := utf8.RuneCountInString(newUser), utf8.RuneCountInString(newMem)
		if nu <= m.cfg.MaxChars && nm <= m.cfg.MaxChars {
			return newUser, newMem, usage, nil
		}
		if attempt == 1 {
			return "", "", usage, fmt.Errorf("markdown : rêve : fichiers trop longs (USER.md %d, MEMORY.md %d, au plus %d caractères)", nu, nm, m.cfg.MaxChars)
		}
		req.Messages = append(req.Messages, resp.Message,
			llm.Message{Role: llm.RoleUser, Content: fmt.Sprintf(m.cfg.Texts.TooLong, nu, nm, m.cfg.MaxChars)})
	}
}

// parse extrait les deux fichiers de la réponse du rêve.
func parse(s string) (user, mem string, err error) {
	user, okU := between(s, "<USER.md>", "</USER.md>")
	mem, okM := between(s, "<MEMORY.md>", "</MEMORY.md>")
	if !okU || !okM {
		return "", "", errors.New("markdown : rêve : réponse sans <USER.md> et <MEMORY.md>")
	}
	return user, mem, nil
}

func between(s, open, close string) (string, bool) {
	_, rest, ok := strings.Cut(s, open)
	if !ok {
		return "", false
	}
	body, _, ok := strings.Cut(rest, close)
	if !ok {
		return "", false
	}
	return strings.TrimSpace(body), true
}

// guardWipe refuse qu'un rêve vide un fichier qui avait du contenu : un
// modèle qui déraille ne doit pas effacer la mémoire.
func guardWipe(name, old, new string) error {
	if utf8.RuneCountInString(old) > 200 && strings.TrimSpace(new) == "" {
		return fmt.Errorf("markdown : rêve : %s vidé, réponse refusée", name)
	}
	return nil
}

// Run rêve à chaque intervalle tant que ctx vit, si le journal n'est pas vide.
func (m *Markdown) Run(ctx context.Context, every time.Duration) {
	if every <= 0 {
		every = 2 * time.Hour
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if !m.Pending() {
				continue
			}
			res, err := m.Dream(ctx)
			if err != nil {
				m.log.Warn("markdown : rêve échoué, journal gardé pour le prochain", "err", err)
				continue
			}
			m.log.Info("markdown : rêve", "user", res.UserChanged, "memory", res.MemoryChanged,
				"input_tokens", res.Usage.InputTokens, "output_tokens", res.Usage.OutputTokens)
		}
	}
}
