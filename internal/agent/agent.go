// Package agent runs on client machines: it pairs with a server, keeps a
// WebSocket to it, and applies the desired frpc config the server sends.
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/bymayfe/frpdash/internal/frp"
)

const (
	maxBackoff  = time.Minute
	dialTimeout = 15 * time.Second
	maxMessage  = 1 << 20
	localPoll   = time.Second
)

// Credentials are written by `frpdash connect` and read by the agent.
type Credentials struct {
	Server      string `json:"server"` // host:port of the agent listener
	Fingerprint string `json:"fingerprint"`
	ClientID    int64  `json:"clientId"`
	ClientName  string `json:"clientName"`
	Secret      string `json:"secret"`
}

// LoadCredentials reads a credentials file.
func LoadCredentials(path string) (Credentials, error) {
	var c Credentials
	b, err := os.ReadFile(path) //nolint:gosec // operator-supplied path
	if err != nil {
		return c, fmt.Errorf("read credentials (run `frpdash connect` first): %w", err)
	}
	return c, json.Unmarshal(b, &c)
}

// Save writes the credentials with mode 0600.
func (c Credentials) Save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ") //nolint:gosec // the secret belongs in this 0600 file
	if err != nil {
		return err
	}
	return frp.WriteFileAtomic(path, b, 0o600)
}

func httpClient(fingerprint string) *http.Client {
	return &http.Client{
		Timeout:   dialTimeout,
		Transport: &http.Transport{TLSClientConfig: frp.PinnedTLSConfig(fingerprint)},
	}
}

// Pair redeems a pairing code and returns the agent's credentials.
func Pair(ctx context.Context, code string) (Credentials, error) {
	pc, err := frp.DecodePairingCode(code)
	if err != nil {
		return Credentials{}, err
	}
	body, _ := json.Marshal(frp.PairRequest{Token: pc.Token})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+pc.Addr+frp.PathPair, bytes.NewReader(body))
	if err != nil {
		return Credentials{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient(pc.Fingerprint).Do(req)
	if err != nil {
		return Credentials{}, fmt.Errorf("contact server: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Credentials{}, fmt.Errorf("server refused pairing: %s", resp.Status)
	}
	var pr frp.PairResponse
	if err := json.NewDecoder(resp.Body).Decode(&pr); err != nil {
		return Credentials{}, err
	}
	return Credentials{Server: pc.Addr, Fingerprint: pc.Fingerprint, ClientID: pr.ClientID,
		ClientName: pr.ClientName, Secret: pr.Secret}, nil
}

// Agent applies desired state from the server to a local frpc.
type Agent struct {
	creds     Credentials
	dataDir   string
	version   string // reported to the server in Hello
	installer *frp.Installer
	log       *slog.Logger

	frpcBin string
	frpc    *frp.Process
	changed chan struct{} // signals session that off changed

	mu      sync.Mutex // guards the fields below; config changes come from the server and from this machine
	started bool
	current frp.Desired // Rev 0: nothing received yet
	off     []frp.Switch
}

// New builds an Agent storing its frpc binary and config under dataDir.
// version is the frpdash build it reports to the server.
func New(creds Credentials, dataDir, version string, log *slog.Logger) *Agent {
	return &Agent{creds: creds, dataDir: dataDir, version: version, installer: frp.NewInstaller(filepath.Join(dataDir, "bin")),
		changed: make(chan struct{}, 1),
		log:     log.With("component", "agent", "client", creds.ClientName)}
}

func (a *Agent) configPath() string { return filepath.Join(a.dataDir, "frpc.toml") }

// Run installs frpc, restores the last applied config and keeps a
// connection to the server until ctx ends.
func (a *Agent) Run(ctx context.Context) error {
	if err := os.MkdirAll(a.dataDir, 0o700); err != nil {
		return err
	}
	var err error
	if a.frpcBin, err = a.ensureFRPC(ctx); err != nil {
		return err
	}
	a.frpc = frp.NewProcess("frpc", a.frpcBin, a.log, "-c", a.configPath())

	// Restart frpc with the last applied state, so tunnels survive while the
	// server is unreachable.
	if st, err := a.creds.loadState(a.dataDir); err == nil {
		if err := a.apply(ctx, st); err != nil {
			a.log.Error("restore last config", "rev", st.Rev, "err", err)
		} else {
			a.log.Info("restored last config", "rev", st.Rev)
		}
	}
	go a.watchLocal(ctx)

	backoff := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := a.session(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		a.log.Warn("server connection lost", "err", err, "retry_in", backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
	return nil
}

func (a *Agent) ensureFRPC(ctx context.Context) (string, error) {
	backoff := 5 * time.Second
	for {
		bin, err := a.installer.Ensure(ctx, "frpc")
		if err == nil {
			return bin, nil
		}
		a.log.Error("install frpc", "err", err, "retry_in", backoff)
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func (a *Agent) startFRPC(ctx context.Context) {
	if a.started {
		a.frpc.Restart()
		return
	}
	a.started = true
	go a.frpc.Run(ctx)
}

// session runs one WebSocket connection.
func (a *Agent) session(ctx context.Context) error {
	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	//nolint:bodyclose // coder/websocket closes the handshake response body
	conn, _, err := websocket.Dial(dctx, "wss://"+a.creds.Server+frp.PathConnect, &websocket.DialOptions{
		HTTPClient: httpClient(a.creds.Fingerprint),
		HTTPHeader: http.Header{"Authorization": {frp.AuthHeader(a.creds.ClientID, a.creds.Secret)}},
	})
	cancel()
	if err != nil {
		return err
	}
	defer conn.CloseNow() //nolint:errcheck // best effort
	conn.SetReadLimit(maxMessage)

	rev, off := a.status()
	if err := wsjson.Write(ctx, conn, frp.Message{Type: frp.TypeHello,
		Hello: &frp.Hello{AppliedRev: rev, Version: a.version, Off: off}}); err != nil {
		return err
	}
	a.log.Info("connected to server", "applied_rev", rev)

	sctx, stop := context.WithCancel(ctx)
	defer stop()
	go a.reportLocal(sctx, conn)

	for {
		var m frp.Message
		if err := wsjson.Read(ctx, conn, &m); err != nil {
			return err
		}
		if m.Type != frp.TypeDesired || m.Desired == nil {
			continue
		}
		ack := frp.Ack{Rev: m.Desired.Rev}
		if err := a.apply(ctx, *m.Desired); err != nil {
			a.log.Error("apply desired state", "rev", m.Desired.Rev, "err", err)
			ack.Error = err.Error()
		} else {
			a.log.Info("applied desired state", "rev", m.Desired.Rev,
				"proxies", len(m.Desired.Config.Proxies), "visitors", len(m.Desired.Config.Visitors))
		}
		if err := wsjson.Write(ctx, conn, frp.Message{Type: frp.TypeAck, Ack: &ack}); err != nil {
			return err
		}
	}
}

// status returns the applied revision and what is turned off here.
func (a *Agent) status() (int64, []frp.Switch) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.current.Rev, a.off
}

// reportLocal tells the server about local changes, so the panel can show them.
func (a *Agent) reportLocal(ctx context.Context, conn *websocket.Conn) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.changed:
			_, off := a.status()
			if err := wsjson.Write(ctx, conn, frp.Message{Type: frp.TypeLocal, Local: &frp.Local{Off: off}}); err != nil {
				return // the session ends too; the next hello carries the list
			}
		}
	}
}

// watchLocal applies what `frpdash on` and `off` change while the agent runs.
func (a *Agent) watchLocal(ctx context.Context) {
	tick := time.NewTicker(localPoll)
	defer tick.Stop()
	failed := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		err := a.syncLocal(ctx)
		switch {
		case err == nil:
			failed = ""
		case err.Error() != failed:
			failed = err.Error()
			a.log.Error("apply local switches", "err", err)
		}
	}
}

func (a *Agent) syncLocal(ctx context.Context) error {
	off, err := a.creds.loadOff(a.dataDir)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if slices.Equal(off, a.off) {
		return nil
	}
	if a.current.Rev != 0 {
		if err := a.install(ctx, a.current.Config.Without(off)); err != nil {
			return err
		}
	}
	a.off = off
	a.log.Info("applied local switches", "off", len(off))
	select {
	case a.changed <- struct{}{}:
	default:
	}
	return nil
}

// apply installs a desired state, minus what is turned off on this machine.
func (a *Agent) apply(ctx context.Context, d frp.Desired) error {
	off, err := a.creds.loadOff(a.dataDir)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.install(ctx, d.Config.Without(off)); err != nil {
		return err
	}
	if err := a.creds.saveState(a.dataDir, d); err != nil {
		return err
	}
	if !slices.Equal(off, a.off) {
		a.off = off
		select {
		case a.changed <- struct{}{}:
		default:
		}
	}
	a.current = d
	return nil
}

// install renders and verifies a config, then (re)starts frpc with it. A
// config frpc rejects is never installed.
func (a *Agent) install(ctx context.Context, cfg frp.ClientConfig) error {
	body, err := cfg.TOML()
	if err != nil {
		return err
	}
	candidate := a.configPath() + ".new"
	if err := frp.WriteFileAtomic(candidate, body, 0o600); err != nil {
		return err
	}
	if err := frp.Verify(ctx, a.frpcBin, candidate); err != nil {
		_ = os.Remove(candidate)
		return err
	}
	if err := os.Rename(candidate, a.configPath()); err != nil {
		return err
	}
	a.startFRPC(ctx)
	return nil
}
