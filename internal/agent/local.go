package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bymayfe/frpdash/internal/frp"
)

// localFile holds what the machine's owner turned off here. Only the local
// commands write it and the server cannot change it.
type localFile struct {
	Client string       `json:"client"` // owner(), so another pairing starts clean
	Off    []frp.Switch `json:"off"`
}

// savedState is the last config received from the server. Agent ties it to one
// pairing: revision numbers start over when a client is deleted and added
// again, so an older pairing's state must not be reused.
type savedState struct {
	frp.Desired
	Agent string `json:"agent"`
}

func localPath(dataDir string) string { return filepath.Join(dataDir, "local.json") }
func statePath(dataDir string) string { return filepath.Join(dataDir, "state.json") }

// owner identifies the client across re-pairing with the same server.
func (c Credentials) owner() string { return c.ClientName + "@" + c.Server }

func (c Credentials) pairing() string { return frp.HashSecret(c.Secret) }

func (c Credentials) loadState(dataDir string) (frp.Desired, error) {
	b, err := os.ReadFile(statePath(dataDir))
	if err != nil {
		return frp.Desired{}, err
	}
	var st savedState
	if err := json.Unmarshal(b, &st); err != nil {
		return frp.Desired{}, err
	}
	if st.Agent != c.pairing() {
		return frp.Desired{}, fmt.Errorf("state of an earlier pairing: %w", fs.ErrNotExist)
	}
	return st.Desired, nil
}

func (c Credentials) saveState(dataDir string, d frp.Desired) error {
	b, err := json.Marshal(savedState{Desired: d, Agent: c.pairing()})
	if err != nil {
		return err
	}
	return frp.WriteFileAtomic(statePath(dataDir), b, 0o600)
}

// loadOff returns what is turned off on this machine; nothing when the file
// does not exist. A damaged file is an error, never "nothing is off".
func (c Credentials) loadOff(dataDir string) ([]frp.Switch, error) {
	b, err := os.ReadFile(localPath(dataDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f localFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s is damaged: %w", localPath(dataDir), err)
	}
	if f.Client != c.owner() {
		return nil, nil
	}
	return f.Off, nil
}

// Item is one service this machine shares, or one connection it opens.
type Item struct {
	frp.Switch
	On     bool
	Detail string // who can reach it, or what it leads to
}

// Control reads and changes what is turned off on this machine. The running
// agent notices changes by itself; a stopped one applies them when it starts.
type Control struct {
	Creds   Credentials
	dataDir string
}

// OpenControl loads the machine's credentials.
func OpenControl(credsPath, dataDir string) (*Control, error) {
	creds, err := LoadCredentials(credsPath)
	if err != nil {
		return nil, err
	}
	return &Control{Creds: creds, dataDir: dataDir}, nil
}

// Items lists the last config received from the server: shared services first,
// then connections to other clients.
func (c *Control) Items() ([]Item, error) {
	off, err := c.Creds.loadOff(c.dataDir)
	if err != nil {
		return nil, err
	}
	st, err := c.Creds.loadState(c.dataDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var items []Item
	for _, p := range st.Config.Proxies {
		detail := fmt.Sprintf("anyone, at %s:%d", st.Config.ServerAddr, p.RemotePort)
		if p.RemotePort == 0 {
			detail = "no client yet"
			if len(p.AllowUsers) > 0 {
				detail = strings.Join(p.AllowUsers, ", ")
			}
		}
		items = append(items, Item{Switch: p.Switch(), On: !frp.IsOff(off, p.Switch()), Detail: detail})
	}
	for _, v := range st.Config.Visitors {
		items = append(items, Item{Switch: v.Switch(), On: !frp.IsOff(off, v.Switch()),
			Detail: v.ServerName + " on " + v.ServerUser})
	}
	return items, nil
}

// Set turns one item on or off.
func (c *Control) Set(s frp.Switch, on bool) error {
	off, err := c.Creds.loadOff(c.dataDir)
	if err != nil {
		return err
	}
	off = slices.DeleteFunc(off, s.Matches)
	if !on {
		off = append(off, s)
	}
	b, err := json.MarshalIndent(localFile{Client: c.Creds.owner(), Off: off}, "", "  ")
	if err != nil {
		return err
	}
	return frp.WriteFileAtomic(localPath(c.dataDir), b, 0o600)
}
