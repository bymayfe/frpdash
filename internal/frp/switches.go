package frp

import (
	"net"
	"slices"
	"strconv"
)

// KindVisitor is the Switch kind of a connection to another client's service.
// Shared services use their proxy type (tcp, udp, stcp) as the kind.
const KindVisitor = "visitor"

// Switch names one thing a machine's owner turned off on the machine itself:
// a service it shares, or a connection to another client's service.
type Switch struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	Addr string `json:"addr"` // the program's address, or where a visitor listens
	// Remote is a public service's VDS port. It tells apart two services that
	// share the same program.
	Remote int `json:"remote,omitempty"`
}

// Switch returns the local switch of a shared service.
func (p Proxy) Switch() Switch {
	return Switch{Kind: p.Type, Name: p.Name, Addr: net.JoinHostPort(p.LocalIP, strconv.Itoa(p.LocalPort)),
		Remote: p.RemotePort}
}

// Switch returns the local switch of a connection to another client.
func (v Visitor) Switch() Switch {
	return Switch{Kind: KindVisitor, Name: v.Name, Addr: net.JoinHostPort(v.BindAddr, strconv.Itoa(v.BindPort))}
}

// Matches reports whether two switches mean the same thing. The same name
// or the same route is enough, so renaming a service or moving it to another
// port in the panel does not turn it back on.
func (s Switch) Matches(o Switch) bool {
	if (s.Kind == KindVisitor) != (o.Kind == KindVisitor) {
		return false
	}
	return s.Name == o.Name || (s.Kind == o.Kind && s.Addr == o.Addr && s.Remote == o.Remote)
}

// IsOff reports whether s is in the list of things turned off.
func IsOff(off []Switch, s Switch) bool { return slices.ContainsFunc(off, s.Matches) }

// Without returns the config with everything in off left out.
func (c ClientConfig) Without(off []Switch) ClientConfig {
	proxies, visitors := []Proxy{}, []Visitor{}
	for _, p := range c.Proxies {
		if !IsOff(off, p.Switch()) {
			proxies = append(proxies, p)
		}
	}
	for _, v := range c.Visitors {
		if !IsOff(off, v.Switch()) {
			visitors = append(visitors, v)
		}
	}
	c.Proxies, c.Visitors = proxies, visitors
	return c
}
