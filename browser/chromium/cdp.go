package chromium

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// cdp est une liaison au protocole DevTools du navigateur entier. Les pages
// y sont attachées en mode « flatten » : chaque commande porte l'identifiant
// de session de sa page, sur la même liaison.
type cdp struct {
	ws *wsConn

	mu      sync.Mutex
	next    int64
	pending map[int64]chan cdpReply
	err     error // liaison perdue
	done    chan struct{}
}

type cdpReply struct {
	Result json.RawMessage
	Err    error
}

type cdpMessage struct {
	ID     int64           `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// connect lit l'adresse WebSocket du navigateur (/json/version) et s'y relie.
func connect(ctx context.Context, endpoint string) (*cdp, error) {
	host, err := hostOf(endpoint)
	if err != nil {
		return nil, err
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+host+"/json/version", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("chromium : DevTools injoignable sur %s : %w", host, err)
	}
	defer resp.Body.Close()
	var v struct {
		WS string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil || v.WS == "" {
		return nil, fmt.Errorf("chromium : réponse DevTools illisible sur %s", host)
	}
	// Dans un conteneur, Chromium annonce son propre port : on garde le chemin
	// et on passe par l'adresse publiée.
	i := strings.Index(v.WS, "/devtools/")
	if i < 0 {
		return nil, fmt.Errorf("chromium : adresse WebSocket inattendue %q", v.WS)
	}
	ws, err := dialWS("ws://"+host+v.WS[i:], 10*time.Second)
	if err != nil {
		return nil, err
	}
	c := &cdp{ws: ws, pending: map[int64]chan cdpReply{}, done: make(chan struct{})}
	go c.loop()
	return c, nil
}

func (c *cdp) loop() {
	defer close(c.done)
	for {
		data, err := c.ws.read()
		if err != nil {
			c.fail(err)
			return
		}
		var m cdpMessage
		if json.Unmarshal(data, &m) != nil || m.ID == 0 {
			continue // les événements ne sont pas écoutés : l'état est relu à la demande
		}
		c.mu.Lock()
		ch := c.pending[m.ID]
		delete(c.pending, m.ID)
		c.mu.Unlock()
		if ch == nil {
			continue
		}
		if m.Error != nil {
			ch <- cdpReply{Err: fmt.Errorf("%s", m.Error.Message)}
		} else {
			ch <- cdpReply{Result: m.Result}
		}
	}
}

func (c *cdp) fail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil {
		c.err = fmt.Errorf("chromium : liaison DevTools perdue : %w", err)
	}
	for id, ch := range c.pending {
		ch <- cdpReply{Err: c.err}
		delete(c.pending, id)
	}
}

// alive : la liaison tient toujours.
func (c *cdp) alive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err == nil
}

// call envoie une commande (session vide : le navigateur) et décode son
// résultat dans out (nil : ignoré).
func (c *cdp) call(ctx context.Context, session, method string, params any, out any) error {
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return err
	}
	c.next++
	id := c.next
	ch := make(chan cdpReply, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	msg := map[string]any{"id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if session != "" {
		msg["sessionId"] = session
	}
	data, err := json.Marshal(msg)
	if err == nil {
		err = c.ws.writeText(data)
	}
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return err
	}
	select {
	case r := <-ch:
		if r.Err != nil {
			return fmt.Errorf("%s : %w", method, r.Err)
		}
		if out != nil && len(r.Result) > 0 {
			return json.Unmarshal(r.Result, out)
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return ctx.Err()
	}
}

func (c *cdp) close() error {
	err := c.ws.close()
	<-c.done
	return err
}
