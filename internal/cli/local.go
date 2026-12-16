package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/bymayfe/frpdash/internal/agent"
	"github.com/bymayfe/frpdash/internal/frp"
)

// machine is what the local commands and the menu work on: this client's
// switches and its agent service.
type machine struct {
	*agent.Control
	service agentService
	// sshPort is set when the operator is connected through a tunnel that ends
	// at this port, so turning things off may cut them off.
	sshPort int
}

// localFlags are shared by the commands that control this machine.
type localFlags struct{ config, dataDir string }

func openMachine(sys IO, f localFlags, service agentService) (*machine, error) {
	c, err := agent.OpenControl(f.config, f.dataDir)
	switch {
	case errors.Is(err, fs.ErrPermission):
		return nil, errors.New("this needs root; run it with sudo")
	case err != nil:
		return nil, err
	}
	return &machine{Control: c, service: service, sshPort: tunnelSSHPort(sys.Getenv)}, nil
}

// warning says what a change does to the operator's own connection; empty when
// they are not connected through a tunnel. items nil means everything.
func (m *machine) warning(items []agent.Item, on bool) string {
	if m.sshPort == 0 {
		return ""
	}
	if !on {
		cut := items == nil
		for _, it := range items {
			cut = cut || (it.Kind != frp.KindVisitor && strings.HasSuffix(it.Addr, fmt.Sprintf(":%d", m.sshPort)))
		}
		if cut {
			return "You are connected through this tunnel. It will close, and you cannot turn it on again from here."
		}
	}
	return "You are connected through a tunnel. It will drop for a few seconds; then connect again."
}

// SwitchCommand is `frpdash on` and `frpdash off`: it turns everything on this
// machine on or off, or only the named services.
type SwitchCommand struct {
	io      IO
	on      bool
	service agentService
}

// Name implements Command.
func (c *SwitchCommand) Name() string {
	if c.on {
		return "on"
	}
	return "off"
}

// Summary implements Command.
func (c *SwitchCommand) Summary() string {
	if c.on {
		return "Client (frpc side): turn this machine's tunnels, or the named ones, on again"
	}
	return "Client (frpc side): turn off this machine's tunnels, or only the named ones"
}

// Run implements Command.
func (c *SwitchCommand) Run(ctx context.Context, args []string) error {
	var (
		f   localFlags
		yes bool
	)
	fs := localFlagSet(c.Name(), c.io, &f)
	fs.BoolVar(&yes, "yes", false, "do not ask, even if this closes your own connection")
	fs.Usage = func() {
		fmt.Fprintf(c.io.Stderr, "Usage: frpdash %s [flags] [name...]\nWithout a name: everything on this machine.\n", c.Name())
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	m, err := openMachine(c.io, f, c.service)
	if err != nil {
		return err
	}
	var picked []agent.Item
	if fs.NArg() > 0 {
		if picked, err = m.find(fs.Args()); err != nil {
			return err
		}
	}
	if w := m.warning(picked, c.on); w != "" && !yes {
		if err := c.confirm(w); err != nil {
			return err
		}
	}
	if picked == nil {
		if err := m.service.SetRunning(ctx, c.on); err != nil {
			return err
		}
		if c.on {
			fmt.Fprintln(c.io.Stdout, "On: the agent is running. Services you turned off one by one stay off.")
		} else {
			fmt.Fprintln(c.io.Stdout, "Off: this machine is no longer connected to the server, also after a restart.")
		}
		return nil
	}
	for _, it := range picked {
		if err := m.Set(it.Switch, c.on); err != nil {
			return err
		}
		fmt.Fprintf(c.io.Stdout, "%s: %s\n", it.Name, c.Name())
	}
	if c.on && !m.service.Running(ctx) {
		fmt.Fprintln(c.io.Stdout, "The agent is stopped, so nothing is connected yet. Start it with: sudo frpdash on")
	}
	return nil
}

func (c *SwitchCommand) confirm(warning string) error {
	if !c.io.IsTerminal {
		return errors.New(warning + " Add --yes to do it anyway")
	}
	fmt.Fprintf(c.io.Stdout, "%s\nContinue? [y/N] ", warning)
	line, _ := bufio.NewReader(c.io.Stdin).ReadString('\n')
	if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
		return errors.New("nothing changed")
	}
	return nil
}

// find returns the items with the given names.
func (m *machine) find(names []string) ([]agent.Item, error) {
	items, err := m.Items()
	if err != nil {
		return nil, err
	}
	var out []agent.Item
	for _, name := range names {
		found := false
		for _, it := range items {
			if it.Name == name {
				out, found = append(out, it), true
			}
		}
		if !found {
			return nil, fmt.Errorf("no service named %q on this machine; see: sudo frpdash status", name)
		}
	}
	return out, nil
}

// StatusCommand lists this machine's tunnels.
type StatusCommand struct {
	io      IO
	service agentService
}

// Name implements Command.
func (c *StatusCommand) Name() string { return "status" }

// Summary implements Command.
func (c *StatusCommand) Summary() string {
	return "Client (frpc side): show this machine's tunnels"
}

// Run implements Command.
func (c *StatusCommand) Run(ctx context.Context, args []string) error {
	var f localFlags
	if err := parseFlags(localFlagSet(c.Name(), c.io, &f), args); err != nil {
		return err
	}
	m, err := openMachine(c.io, f, c.service)
	if err != nil {
		return err
	}
	items, err := m.Items()
	if err != nil {
		return err
	}
	fmt.Fprint(c.io.Stdout, renderItems(m.Creds.ClientName, items, m.service.Running(ctx), -1))
	return nil
}

// renderItems draws the list for status and the menu; cursor -1 marks no row.
func renderItems(client string, items []agent.Item, running bool, cursor int) string {
	var b strings.Builder
	state := "on"
	if !running {
		state = "everything off, not connected to the server"
	}
	fmt.Fprintf(&b, "%s: %s\n", client, state)
	if len(items) == 0 {
		b.WriteString("\nNothing is set up for this machine yet. Add services in the panel.\n")
		return b.String()
	}
	nameWidth, addrWidth := 0, 0
	for _, it := range items {
		nameWidth, addrWidth = max(nameWidth, len(it.Name)), max(addrWidth, len(it.Addr))
	}
	section := ""
	for i, it := range items {
		title := "Shared from this machine"
		if it.Kind == frp.KindVisitor {
			title = "Connections to other machines"
		}
		if title != section {
			section = title
			fmt.Fprintf(&b, "\n%s\n", title)
		}
		mark, onOff := " ", "off"
		if i == cursor {
			mark = ">"
		}
		if it.On {
			onOff = "on"
		}
		fmt.Fprintf(&b, "%s [%-3s] %-*s  %-*s  %s\n", mark, onOff, nameWidth, it.Name, addrWidth, it.Addr, it.Detail)
	}
	return b.String()
}

// hasAgent reports whether this machine was paired as a client. Without root
// the file cannot be seen, which also means it is there.
func hasAgent(credsPath string) bool {
	_, err := os.Stat(credsPath)
	return err == nil || errors.Is(err, fs.ErrPermission)
}
