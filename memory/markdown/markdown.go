// Package markdown est une mémoire en fichiers Markdown, lisibles et
// corrigeables à la main, pour un agent à un seul propriétaire.
//
// Dans le dossier de la mémoire :
//   - USER.md : ce que l'agent sait de son propriétaire (préférences, faits
//     stables, personnes proches) ;
//   - MEMORY.md : le reste de ce qui compte (projets, décisions,
//     engagements) ;
//   - journal.md : ce qui attend d'être intégré, en ajout seul ;
//   - .versions/ : les versions précédentes, pour revenir en arrière.
//
// Les deux fichiers sont donnés en entier dans le prompt système, figé pour
// la session : ils doivent rester courts. Pendant la conversation, l'agent
// n'y écrit pas : il note dans le journal (outil memory_remember), et les
// messages archivés par la compression y sont recopiés. Le rêve (Dream),
// lancé à intervalle régulier (Run), intègre le journal aux deux fichiers en
// les réécrivant, avec un garde-fou de taille et une copie de l'ancienne
// version.
//
// L'identité de l'agent (SOUL.md) n'est pas ici : elle appartient à son
// propriétaire et n'est jamais réécrite (kit la lit dans ContextDir).
//
// Une seule mémoire pour toutes les conversations : à réserver à un agent
// personnel. Un agent qui sert plusieurs interlocuteurs utilise
// memory/notes, dont les notes sont rangées par conversation.
package markdown

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/raucheacho/agentkit/llm"
	"github.com/raucheacho/agentkit/memory"
	"github.com/raucheacho/agentkit/tool"
)

// Noms des fichiers du dossier de la mémoire.
const (
	UserFile    = "USER.md"
	MemoryFile  = "MEMORY.md"
	JournalFile = "journal.md"
	// processingFile : le journal pris par un rêve en cours ou échoué. Il est
	// repris au rêve suivant, et supprimé seulement après un rêve réussi.
	processingFile = "journal.processing.md"
	versionsDir    = ".versions"
)

// Config configure la mémoire.
type Config struct {
	// Dir est le dossier de la mémoire (obligatoire). Il est créé au besoin.
	Dir string
	// Provider est le modèle du rêve (nil : pas de rêve, le journal s'accumule).
	Provider llm.Provider
	// Model remplace le modèle par défaut du fournisseur pour le rêve.
	Model string
	// MaxChars borne chacun des deux fichiers (défaut 4 000 caractères).
	MaxChars int
	// MaxJournalChars borne ce qu'un rêve lit du journal (défaut 40 000) :
	// au-delà, le milieu est omis. Rêver plus souvent l'évite.
	MaxJournalChars int
	// MaxArchiveChars borne la transcription d'une compression recopiée
	// dans le journal (défaut 8 000).
	MaxArchiveChars int
	// KeepVersions : versions précédentes gardées par fichier (défaut 30).
	KeepVersions int
	Texts        Texts
	Logger       *slog.Logger
	// Now donne l'heure (tests ; défaut time.Now).
	Now func() time.Time
}

// Markdown est le fournisseur de mémoire.
type Markdown struct {
	cfg Config
	log *slog.Logger
	// mu protège les ajouts au journal et sa prise par un rêve.
	mu sync.Mutex
	// dream : un seul rêve à la fois.
	dream sync.Mutex
}

// New crée la mémoire et son dossier.
func New(cfg Config) (*Markdown, error) {
	if cfg.Dir == "" {
		return nil, errors.New("markdown : Dir est obligatoire")
	}
	if err := os.MkdirAll(filepath.Join(cfg.Dir, versionsDir), 0o700); err != nil {
		return nil, fmt.Errorf("markdown : %w", err)
	}
	if cfg.MaxChars <= 0 {
		cfg.MaxChars = 4000
	}
	if cfg.MaxJournalChars <= 0 {
		cfg.MaxJournalChars = 40000
	}
	if cfg.MaxArchiveChars <= 0 {
		cfg.MaxArchiveChars = 8000
	}
	if cfg.KeepVersions <= 0 {
		cfg.KeepVersions = 30
	}
	cfg.Texts = cfg.Texts.withDefaults()
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Markdown{cfg: cfg, log: log}, nil
}

func (m *Markdown) Name() string { return "markdown" }

func (m *Markdown) path(name string) string { return filepath.Join(m.cfg.Dir, name) }

// read lit un fichier du dossier ("" s'il n'existe pas).
func (m *Markdown) read(name string) (string, error) {
	data, err := os.ReadFile(m.path(name))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("markdown : lecture de %s : %w", name, err)
	}
	return strings.TrimSpace(string(data)), nil
}

// Prompt donne les consignes, USER.md et MEMORY.md, figés pour la session.
func (m *Markdown) Prompt(ctx context.Context, conv tool.Conversation) (string, error) {
	user, err := m.read(UserFile)
	if err != nil {
		return "", err
	}
	mem, err := m.read(MemoryFile)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	sb.WriteString(m.cfg.Texts.Intro)
	if user == "" && mem == "" {
		sb.WriteString("\n\n")
		sb.WriteString(m.cfg.Texts.Empty)
		return sb.String(), nil
	}
	// Un fichier corrigé à la main peut dépasser la limite : le prompt reste borné.
	if user != "" {
		fmt.Fprintf(&sb, "\n\n### %s\n\n%s", m.cfg.Texts.UserHeading, clip(user, m.cfg.MaxChars))
	}
	if mem != "" {
		fmt.Fprintf(&sb, "\n\n### %s\n\n%s", m.cfg.Texts.MemoryHeading, clip(mem, m.cfg.MaxChars))
	}
	return sb.String(), nil
}

// Remember ajoute un fait au journal. about vaut "user" (le propriétaire)
// ou "general".
func (m *Markdown) Remember(about, fact string) error {
	fact = strings.TrimSpace(unescapeUnicode(fact))
	if fact == "" {
		return errors.New("fait vide")
	}
	if n := utf8.RuneCountInString(fact); n > 1000 {
		return fmt.Errorf("fait trop long (%d caractères, au plus 1 000) : garde l'essentiel", n)
	}
	if about != "user" {
		about = "general"
	}
	return m.appendJournal("remember · "+about, fact)
}

// PreCompact recopie dans le journal les messages que la compression va
// archiver : dernière chance d'en garder l'essentiel au prochain rêve.
func (m *Markdown) PreCompact(ctx context.Context, conv tool.Conversation, msgs []llm.Message) {
	var sb strings.Builder
	for _, msg := range msgs {
		if (msg.Role != llm.RoleUser && msg.Role != llm.RoleAssistant) || strings.TrimSpace(msg.Content) == "" {
			continue
		}
		fmt.Fprintf(&sb, "%s : %s\n", msg.Role, clip(strings.Join(strings.Fields(msg.Content), " "), 600))
	}
	text := strings.TrimSpace(sb.String())
	if text == "" {
		return
	}
	text = clip(text, m.cfg.MaxArchiveChars)
	if err := m.appendJournal("conversation archivée · "+conv.Session, text); err != nil {
		m.log.Warn("markdown : journal de compression non écrit", "session", conv.Session, "err", err)
	}
}

func (m *Markdown) appendJournal(kind, body string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, err := os.OpenFile(m.path(JournalFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("markdown : journal : %w", err)
	}
	_, err = fmt.Fprintf(f, "## %s · %s\n\n%s\n\n", m.cfg.Now().Format("2006-01-02 15:04"), kind, body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

type rememberIn struct {
	Fact  string `json:"fact" desc:"le fait à retenir, en une ou deux phrases autonomes (qui, quoi, quand)"`
	About string `json:"about" enum:"user,general" desc:"user : ton propriétaire (préférence, fait sur lui ou ses proches) ; general : le reste (projet, décision, engagement)"`
}

// Tools renvoie memory_remember.
func (m *Markdown) Tools() []tool.Tool {
	return []tool.Tool{
		tool.New("memory_remember", m.cfg.Texts.RememberTool,
			func(ctx context.Context, in rememberIn) (tool.Result, error) {
				if err := m.Remember(in.About, in.Fact); err != nil {
					return tool.Text("Erreur : " + err.Error()), nil
				}
				return tool.Text(m.cfg.Texts.Remembered), nil
			}, tool.WithEffect(tool.Write)),
	}
}

// Pending indique si le journal attend un rêve.
func (m *Markdown) Pending() bool {
	for _, n := range []string{JournalFile, processingFile} {
		if st, err := os.Stat(m.path(n)); err == nil && st.Size() > 0 {
			return true
		}
	}
	return false
}

// reEscapes : des séquences \uXXXX écrites en toutes lettres.
var reEscapes = regexp.MustCompile(`(?:\\u[0-9a-fA-F]{4})+`)

// unescapeUnicode décode les \uXXXX qu'un petit modèle échappe lui-même
// dans ses arguments (« th\u00e9 » pour « thé »).
func unescapeUnicode(s string) string {
	return reEscapes.ReplaceAllStringFunc(s, func(seq string) string {
		units := make([]uint16, 0, len(seq)/6)
		for i := 0; i+6 <= len(seq); i += 6 {
			v, err := strconv.ParseUint(seq[i+2:i+6], 16, 16)
			if err != nil {
				return seq
			}
			units = append(units, uint16(v))
		}
		// utf16 recolle les paires (émojis : \ud83c\udf75).
		return string(utf16.Decode(units))
	})
}

// clip borne s à max caractères, début et fin conservés.
func clip(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	head, tail := max*2/3, max/3
	return string(r[:head]) + fmt.Sprintf("\n\n[… %d caractères omis …]\n\n", len(r)-head-tail) + string(r[len(r)-tail:])
}

// writeFile remplace un fichier d'un coup (fichier temporaire puis
// renommage) : un lecteur voit l'ancienne version ou la nouvelle, jamais un
// mélange.
func writeFile(path, content string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// saveVersion copie l'état actuel d'un fichier dans .versions, puis ne garde
// que les KeepVersions plus récentes.
func (m *Markdown) saveVersion(name, content, stamp string) error {
	if content == "" {
		return nil
	}
	base := strings.TrimSuffix(name, ".md")
	dir := m.path(versionsDir)
	if err := writeFile(filepath.Join(dir, base+"-"+stamp+".md"), content+"\n"); err != nil {
		return err
	}
	old, err := filepath.Glob(filepath.Join(dir, base+"-*.md"))
	if err != nil {
		return err
	}
	sort.Strings(old) // l'horodatage se trie comme du texte
	for len(old) > m.cfg.KeepVersions {
		_ = os.Remove(old[0])
		old = old[1:]
	}
	return nil
}

var (
	_ memory.Provider     = (*Markdown)(nil)
	_ memory.Prompter     = (*Markdown)(nil)
	_ memory.ToolProvider = (*Markdown)(nil)
	_ memory.PreCompactor = (*Markdown)(nil)
)
