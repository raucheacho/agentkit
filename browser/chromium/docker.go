package chromium

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"time"
)

//go:embed Dockerfile
var dockerfile []byte

// DefaultImage est l'image construite par Docker à partir du Dockerfile embarqué.
const DefaultImage = "agentkit-browser:1"

// Docker lance Chromium dans un conteneur verrouillé, piloté par la commande
// docker (aucun SDK) :
//   - conteneur sans aucune capacité, sans élévation de privilèges, racine
//     en lecture seule, utilisateur sans privilège, mémoire et processus bornés ;
//   - séparé de l'espace de travail de l'agent : aucun volume partagé ;
//   - réseau "public" (défaut) : Internet public seulement, comme
//     computer/docker (un conteneur voisin refuse les réseaux privés, le
//     réseau local et les métadonnées du cloud) ; "open" : sans filtre ;
//   - DevTools n'est publié que sur 127.0.0.1 de l'hôte ;
//   - rien n'est gardé : le conteneur est recréé à chaque démarrage.
type Docker struct {
	// Name nomme les conteneurs (défaut "agentkit-browser").
	Name string
	// Image (défaut DefaultImage, construite au besoin).
	Image string
	// Network : "public" (défaut) ou "open".
	Network string
	// Memory (défaut "2g") et Pids (défaut 512).
	Memory string
	Pids   int
	// Command : chemin de la commande docker (défaut "docker").
	Command string
}

func (d *Docker) defaults() {
	if d.Name == "" {
		d.Name = "agentkit-browser"
	}
	if d.Image == "" {
		d.Image = DefaultImage
	}
	if d.Network == "" {
		d.Network = "public"
	}
	if d.Memory == "" {
		d.Memory = "2g"
	}
	if d.Pids <= 0 {
		d.Pids = 512
	}
	if d.Command == "" {
		d.Command = "docker"
	}
}

func (d *Docker) docker(ctx context.Context, stdin []byte, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, d.Command, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		return "", fmt.Errorf("docker %s : %w : %s", args[0], err, lines[len(lines)-1])
	}
	return strings.TrimSpace(string(out)), nil
}

func (d *Docker) Start(ctx context.Context) (string, error) {
	d.defaults()
	if _, err := d.docker(ctx, nil, "image", "inspect", d.Image); err != nil {
		if d.Image != DefaultImage {
			return "", fmt.Errorf("docker : image %s introuvable", d.Image)
		}
		if _, err := d.docker(ctx, dockerfile, "build", "-t", d.Image, "-"); err != nil {
			return "", fmt.Errorf("docker : construction de l'image du navigateur : %w", err)
		}
	}
	_ = d.remove(ctx)
	locked := []string{"--init", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--read-only"}
	var network, portOwner string
	switch d.Network {
	case "public":
		net := d.Name + "-net"
		args := append([]string{"run", "-d", "--name", net}, locked...)
		args = append(args, "--cap-add=NET_ADMIN", "--tmpfs=/tmp:size=1m", "--memory=64m", "--pids-limit=32",
			"--dns=1.1.1.1", "--dns=8.8.8.8", "--user=0", "--publish=127.0.0.1::9222",
			"--entrypoint=/usr/local/bin/agentkit-network", d.Image)
		if _, err := d.docker(ctx, nil, args...); err != nil {
			return "", err
		}
		ok := false
		for i := 0; i < 50 && !ok; i++ {
			_, err := d.docker(ctx, nil, "exec", net, "test", "-f", "/tmp/network-ready")
			if ok = err == nil; !ok {
				time.Sleep(200 * time.Millisecond)
			}
		}
		if !ok {
			_ = d.remove(ctx)
			return "", errors.New("docker : le filtrage réseau du navigateur n'est pas prêt")
		}
		network, portOwner = "--network=container:"+net, net
	case "open":
		network, portOwner = "--publish=127.0.0.1::9222", d.Name
	default:
		return "", fmt.Errorf("docker : réseau %q inconnu (public, open)", d.Network)
	}
	args := append([]string{"run", "-d", "--name", d.Name}, locked...)
	args = append(args, "--tmpfs=/tmp:size=1g,mode=1777", "--shm-size=256m", "--memory="+d.Memory,
		fmt.Sprintf("--pids-limit=%d", d.Pids), network, d.Image)
	if _, err := d.docker(ctx, nil, args...); err != nil {
		_ = d.remove(ctx)
		return "", err
	}
	port, err := d.docker(ctx, nil, "port", portOwner, "9222/tcp")
	if err != nil {
		_ = d.remove(ctx)
		return "", err
	}
	endpoint := "http://" + strings.SplitN(port, "\n", 2)[0]
	// DevTools répond quand Chromium est prêt.
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/json/version", nil)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return endpoint, nil
			}
		}
		select {
		case <-ctx.Done():
			_ = d.remove(context.WithoutCancel(ctx))
			return "", ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	_ = d.remove(ctx)
	return "", errors.New("docker : Chromium n'a pas démarré dans le conteneur")
}

func (d *Docker) Stop(ctx context.Context) error {
	d.defaults()
	return d.remove(ctx)
}

func (d *Docker) remove(ctx context.Context) error {
	_, err := d.docker(ctx, nil, "rm", "-f", d.Name, d.Name+"-net")
	if err != nil && strings.Contains(err.Error(), "No such container") {
		return nil
	}
	return err
}
