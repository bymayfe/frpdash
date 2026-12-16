package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/bymayfe/frpdash/internal/agent"
)

// MenuCommand is the interactive list of this machine's tunnels, also opened
// by `frpdash` without arguments on a client.
type MenuCommand struct {
	io      IO
	service agentService
}

// Name implements Command.
func (c *MenuCommand) Name() string { return "menu" }

// Summary implements Command.
func (c *MenuCommand) Summary() string {
	return "Client (frpc side): turn this machine's tunnels on and off in a list"
}

// Keys the menu reacts to; printable ones are used as they are.
const (
	keyUp = iota + 0x100
	keyDown
	keyQuit
	keyOther
)

// Run implements Command.
func (c *MenuCommand) Run(ctx context.Context, args []string) error {
	var f localFlags
	if err := parseFlags(localFlagSet(c.Name(), c.io, &f), args); err != nil {
		return err
	}
	m, err := openMachine(c.io, f, c.service)
	if err != nil {
		return err
	}
	if !c.io.IsTerminal || c.io.RawMode == nil {
		return errors.New("the menu needs a terminal; use `frpdash status`, `on` and `off` instead")
	}
	restore, err := c.io.RawMode()
	if err != nil {
		return err
	}
	// The alternate screen leaves the operator's scrollback untouched.
	fmt.Fprint(c.io.Stdout, "\x1b[?1049h\x1b[?25l")
	defer func() {
		fmt.Fprint(c.io.Stdout, "\x1b[?25h\x1b[?1049l")
		restore()
	}()
	return c.loop(ctx, m, bufio.NewReader(c.io.Stdin))
}

func (c *MenuCommand) loop(ctx context.Context, m *machine, in *bufio.Reader) error {
	cursor, message := 0, ""
	for {
		items, err := m.Items()
		if err != nil {
			return err
		}
		running := m.service.Running(ctx)
		cursor = max(0, min(cursor, len(items)-1))
		all := "a: turn everything off"
		if !running {
			all = "a: turn on"
		}
		c.draw(renderItems(m.Creds.ClientName, items, running, cursor) +
			"\nUp/Down: choose   Space: on/off   " + all + "   q: quit\n" + message)
		message = ""

		switch readKey(in) {
		case keyQuit, 'q', 'Q':
			return nil
		case keyUp, 'k':
			cursor--
		case keyDown, 'j':
			cursor++
		case ' ', '\r', '\n':
			if len(items) == 0 {
				continue
			}
			it := items[cursor]
			if !c.confirm(in, m.warning([]agent.Item{it}, !it.On)) {
				continue
			}
			if err := m.Set(it.Switch, !it.On); err != nil {
				return err
			}
			if !running {
				message = "Saved. Nothing is connected until you press a."
			}
		case 'a', 'A':
			if !c.confirm(in, m.warning(nil, !running)) {
				continue
			}
			if err := m.service.SetRunning(ctx, !running); err != nil {
				message = err.Error()
			}
		}
	}
}

// draw replaces the screen; raw mode needs explicit carriage returns.
func (c *MenuCommand) draw(text string) {
	fmt.Fprint(c.io.Stdout, "\x1b[H\x1b[2J"+strings.ReplaceAll(text, "\n", "\r\n"))
}

func (c *MenuCommand) confirm(in *bufio.Reader, warning string) bool {
	if warning == "" {
		return true
	}
	c.draw(warning + "\n\nContinue? y/n\n")
	k := readKey(in)
	return k == 'y' || k == 'Y'
}

// readKey reads one key press. Arrow keys arrive as ESC [ A or ESC O A.
func readKey(in *bufio.Reader) int {
	b, err := in.ReadByte()
	switch {
	case err != nil, b == 3, b == 4: // closed, Ctrl+C, Ctrl+D
		return keyQuit
	case b != 0x1b:
		return int(b)
	case in.Buffered() < 2:
		return keyOther
	}
	_, _ = in.ReadByte()
	last, _ := in.ReadByte()
	switch last {
	case 'A':
		return keyUp
	case 'B':
		return keyDown
	}
	return keyOther
}
