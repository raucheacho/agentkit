package chromium

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Local lance Chromium (ou Chrome) sur la machine, sans écran, avec un
// profil jetable. Aucune isolation : pour le développement et les tests ;
// Docker est recommandé ailleurs.
type Local struct {
	// Path de l'exécutable (vide : cherché parmi les emplacements courants,
	// ou AGENTKIT_CHROME).
	Path string
	// Args ajoutés à la ligne de commande.
	Args []string

	mu   sync.Mutex
	cmd  *exec.Cmd
	dir  string
	done chan struct{}
}

// FindChrome renvoie le chemin d'un Chromium ou Chrome installé ("" : aucun).
func FindChrome() string {
	if p := os.Getenv("AGENTKIT_CHROME"); p != "" {
		return p
	}
	for _, p := range []string{
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
		"/usr/bin/chromium", "/usr/bin/chromium-browser", "/usr/bin/google-chrome", "/usr/bin/google-chrome-stable",
	} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

func (l *Local) Start(ctx context.Context) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	path := l.Path
	if path == "" {
		path = FindChrome()
	}
	if path == "" {
		return "", errors.New("chromium : aucun Chrome ni Chromium trouvé (AGENTKIT_CHROME)")
	}
	dir, err := os.MkdirTemp("", "agentkit-chromium-")
	if err != nil {
		return "", err
	}
	args := append([]string{"--headless=new", "--remote-debugging-address=127.0.0.1", "--remote-debugging-port=0",
		"--user-data-dir=" + dir, "--no-first-run", "--no-default-browser-check", "--disable-gpu",
		"--disable-background-networking", "--disable-sync", "--mute-audio",
		// Ni trousseau du système (macOS demanderait le sien) ni mots de passe gardés.
		"--use-mock-keychain", "--password-store=basic"}, l.Args...)
	cmd := exec.Command(path, append(args, "about:blank")...)
	cmd.Env = []string{"HOME=" + dir} // rien de l'application
	if err := cmd.Start(); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	l.cmd, l.dir, l.done = cmd, dir, done
	// Chromium écrit son port dans DevToolsActivePort quand il est prêt.
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(filepath.Join(dir, "DevToolsActivePort")); err == nil {
			if port := strings.SplitN(strings.TrimSpace(string(data)), "\n", 2)[0]; port != "" {
				return "http://127.0.0.1:" + port, nil
			}
		}
		select {
		case <-done:
			l.cleanup()
			return "", errors.New("chromium : arrêté au démarrage")
		case <-ctx.Done():
			l.stop()
			return "", ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	l.stop()
	return "", fmt.Errorf("chromium : pas prêt après 30 s")
}

func (l *Local) Stop(context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stop()
	return nil
}

func (l *Local) stop() {
	if l.cmd != nil && l.cmd.Process != nil {
		_ = l.cmd.Process.Kill()
		select {
		case <-l.done:
		case <-time.After(5 * time.Second):
		}
	}
	l.cleanup()
}

func (l *Local) cleanup() {
	if l.dir != "" {
		os.RemoveAll(l.dir)
	}
	l.cmd, l.dir = nil, ""
}
