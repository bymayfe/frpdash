// This part (web) serves the panel: login, clients, services and settings. It
// listens on loopback only; the operator reaches it over an SSH tunnel.

package server

import (
	"context"
	"errors"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bymayfe/frpdash/internal/frp"
	"github.com/bymayfe/frpdash/internal/store"
	assets "github.com/bymayfe/frpdash/web"
)

const sessionCookie = "frpdash_session"

// Presence reports which agents are connected.
type Presence interface {
	Online(clientID int64) bool
	// LocalOff lists what is turned off on a connected client's own machine.
	LocalOff(clientID int64) []frp.Switch
}

// ProcessStatus reports on the frps child process.
type ProcessStatus interface {
	Running() bool
	Logs() []string
}

// UIConfig is what the UI shows about the agent listener.
type UIConfig struct {
	AgentAddr    string // host:port agents dial
	Fingerprint  string
	PublicKeyPin string   // for the one-line install command
	Firewall     Firewall // nil: no firewall section in Settings
}

// UI is the panel's HTTP handler.
type UI struct {
	auth     *AuthService
	fleet    *FleetService
	presence Presence
	frps     ProcessStatus
	cfg      UIConfig
	log      *slog.Logger
	pages    map[string]*template.Template
	limiter  *loginLimiter
}

// NewUI parses the embedded templates and builds the UI.
func NewUI(a *AuthService, f *FleetService, p Presence, frps ProcessStatus, cfg UIConfig, log *slog.Logger) (*UI, error) {
	u := &UI{auth: a, fleet: f, presence: p, frps: frps, cfg: cfg, log: log.With("component", "ui"),
		pages: map[string]*template.Template{}, limiter: newLoginLimiter()}
	for _, name := range []string{"login", "clients", "client-new", "pair", "client", "proxy-edit", "settings"} {
		t, err := parsePage(name)
		if err != nil {
			return nil, err
		}
		u.pages[name] = t
	}
	return u, nil
}

// Handler returns the panel's routes wrapped in security middleware.
func (u *UI) Handler() http.Handler {
	static, _ := fs.Sub(assets.Static, "static") // embedded path: cannot fail
	mux := http.NewServeMux()
	mux.Handle("GET /static/", staticHandler(static))
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("GET /login", u.loginPage)
	mux.HandleFunc("POST /login", u.login)
	mux.HandleFunc("POST /logout", u.logout)

	authed := map[string]func(http.ResponseWriter, *http.Request, *pageData){
		"GET /{$}":                                 u.clientsPage,
		"GET /clients/table":                       u.clientsTable,
		"GET /clients/new":                         u.newClientPage,
		"POST /clients":                            u.createClient,
		"GET /clients/{id}":                        u.clientPage,
		"GET /clients/{id}/status":                 u.clientStatus,
		"POST /clients/{id}/delete":                u.deleteClient,
		"POST /clients/{id}/pair":                  u.pairClient,
		"GET /clients/{id}/pair-status":            u.pairStatus,
		"POST /clients/{id}/proxies":               u.addProxy,
		"GET /proxies/{id}/edit":                   u.editProxyPage,
		"POST /proxies/{id}":                       u.updateProxy,
		"POST /proxies/{id}/delete":                u.deleteProxy,
		"POST /proxies/{id}/visitors":              u.grantVisitor,
		"POST /proxies/{id}/visitors/{cid}/delete": u.revokeVisitor,
		"GET /settings":                            u.settingsPage,
		"POST /settings/firewall":                  u.openFirewall,
	}
	for pattern, h := range authed {
		mux.HandleFunc(pattern, u.requireUser(h))
	}
	return securityHeaders(sameOrigin(mux))
}

// pageData is the template model; each page uses the fields it needs.
type pageData struct {
	User         *store.User
	Section      string // current menu entry, set by render
	Error, Flash string

	Clients     []clientView
	OnlineCount int
	PublicCount int // VDS ports open for services

	Client     clientView
	Proxies    []proxyView
	Proxy      store.Proxy // values of the service form
	FormOpen   bool        // show the "add service" form, with an error to fix
	Others     []store.Client
	Global     Global
	PublicHost string
	AgentAddr  string

	Code       string
	Token      string // pairing token, for polling its state
	PairState  string // Pairing* constants
	InstallCmd string
	Expires    time.Time
	TTL        time.Duration

	Fingerprint string
	FRPSRunning bool
	FRPSLogs    []string
	FRPVersion  string
	Firewall    *firewallView
}

type clientView struct {
	store.Client
	Online  bool
	Proxies []store.Proxy
}

type visitorView struct {
	store.VisitorView
	LocalOff bool // turned off on the visiting machine
}

// localSwitch is how the owner's agent names a service.
func localSwitch(p store.Proxy) frp.Switch {
	return frp.Proxy{Name: p.Name, Type: p.Type, LocalIP: p.LocalIP, LocalPort: p.LocalPort, RemotePort: p.RemotePort}.Switch()
}

type proxyView struct {
	store.Proxy
	LocalOff  bool // turned off on the machine that shares it
	Visitors  []visitorView
	Grantable []store.Client // clients that could still get access
}

func (u *UI) render(w http.ResponseWriter, page, tmpl string, status int, d *pageData) {
	d.Section = "clients"
	if page == "settings" {
		d.Section = "settings"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := u.pages[page].ExecuteTemplate(w, tmpl, d); err != nil {
		u.log.Error("render", "page", page, "err", err)
	}
}

// redirect works for plain forms and htmx requests alike.
func redirect(w http.ResponseWriter, r *http.Request, to string) {
	if r.Header.Get("HX-Request") == "true" {
		w.Header().Set("HX-Redirect", to)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// fail shows user-input errors on the current page and hides internal ones.
func (u *UI) fail(w http.ResponseWriter, r *http.Request, err error, retry func(msg string)) {
	switch {
	case errors.Is(err, ErrInvalid) && retry != nil:
		retry(strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": "))
	case errors.Is(err, ErrInvalid):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, store.ErrNotFound):
		http.NotFound(w, r)
	default:
		u.log.Error("request failed", "path", r.URL.Path, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func (u *UI) requireUser(h func(http.ResponseWriter, *http.Request, *pageData)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var token string
		if c, err := r.Cookie(sessionCookie); err == nil {
			token = c.Value
		}
		user, err := u.auth.SessionUser(r.Context(), token)
		if err != nil {
			if !errors.Is(err, ErrNoSession) {
				u.log.Error("session lookup", "err", err)
			}
			redirect(w, r, "/login")
			return
		}
		h(w, r, &pageData{User: &user, Flash: flashes[r.URL.Query().Get("ok")]})
	}
}

// flashes maps fixed keys to messages, so the query string cannot inject text.
var flashes = map[string]string{
	"proxy-added":     "Service added. The agent picks it up within seconds.",
	"proxy-updated":   "Service updated. The agent picks it up within seconds.",
	"proxy-deleted":   "Service deleted.",
	"visitor-granted": "Access granted.",
	"visitor-revoked": "Access revoked.",
	"client-deleted":  "Client deleted.",
	"client-paired":   "✓ Connected. Add a service below to open a tunnel to this machine.",
}

func pathID(r *http.Request, name string) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	return id, err == nil && id > 0
}

func formInt(r *http.Request, name string) int {
	n, _ := strconv.Atoi(r.FormValue(name))
	return n
}

// --- auth ---

func (u *UI) loginPage(w http.ResponseWriter, _ *http.Request) {
	u.render(w, "login", "base", http.StatusOK, &pageData{})
}

func (u *UI) login(w http.ResponseWriter, r *http.Request) {
	key := loginKey(r)
	if u.limiter.blocked(key) {
		u.log.Warn("login rate limited", "username", truncate(r.FormValue("username"), 64))
		u.render(w, "login", "base", http.StatusTooManyRequests, &pageData{Error: "Invalid username or password."})
		return
	}
	user, err := u.auth.Authenticate(r.Context(), r.FormValue("username"), r.FormValue("password"))
	if err != nil {
		if !errors.Is(err, ErrInvalidCredentials) {
			u.log.Error("login", "err", err)
		}
		u.limiter.fail(key)
		u.log.Warn("failed login", "username", truncate(r.FormValue("username"), 64))
		u.render(w, "login", "base", http.StatusUnauthorized, &pageData{Error: "Invalid username or password."})
		return
	}
	u.limiter.reset(key)
	token, expires, err := u.auth.StartSession(r.Context(), user.ID)
	if err != nil {
		u.fail(w, r, err, nil)
		return
	}
	// Not Secure: the panel is plain HTTP on loopback behind an SSH tunnel, and
	// some browsers drop Secure cookies on http://localhost.
	//nolint:gosec // see above
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: token, Path: "/", Expires: expires,
		HttpOnly: true, SameSite: http.SameSiteStrictMode})
	redirect(w, r, "/")
}

func (u *UI) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		_ = u.auth.EndSession(r.Context(), c.Value)
	}
	//nolint:gosec // not Secure, see login
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true,
		SameSite: http.SameSiteStrictMode})
	redirect(w, r, "/login")
}

// --- clients ---

// loadClients fills the client list and its totals.
func (u *UI) loadClients(ctx context.Context, d *pageData) error {
	cs, err := u.fleet.Clients(ctx)
	if err != nil {
		return err
	}
	byClient, err := u.fleet.AllProxies(ctx)
	if err != nil {
		return err
	}
	for _, c := range cs {
		v := clientView{Client: c, Online: u.presence.Online(c.ID), Proxies: byClient[c.ID]}
		if v.Online {
			d.OnlineCount++
		}
		for _, p := range v.Proxies {
			if p.Mode == store.ModePublic && !frp.IsOff(u.presence.LocalOff(c.ID), localSwitch(p)) {
				d.PublicCount++
			}
		}
		d.Clients = append(d.Clients, v)
	}
	return nil
}

func (u *UI) clientsPage(w http.ResponseWriter, r *http.Request, d *pageData) {
	if err := u.loadClients(r.Context(), d); err != nil {
		u.fail(w, r, err, nil)
		return
	}
	u.render(w, "clients", "base", http.StatusOK, d)
}

func (u *UI) clientsTable(w http.ResponseWriter, r *http.Request, d *pageData) {
	if err := u.loadClients(r.Context(), d); err != nil {
		u.fail(w, r, err, nil)
		return
	}
	u.render(w, "clients", "client-table", http.StatusOK, d)
}

func (u *UI) newClientPage(w http.ResponseWriter, r *http.Request, d *pageData) {
	var err error
	if d.Global, err = u.fleet.Global(r.Context()); err != nil {
		u.fail(w, r, err, nil)
		return
	}
	u.render(w, "client-new", "base", http.StatusOK, d)
}

func (u *UI) createClient(w http.ResponseWriter, r *http.Request, d *pageData) {
	in := ClientInput{Name: r.FormValue("name")}
	if pmin, pmax := formInt(r, "port_min"), formInt(r, "port_max"); pmin != 0 || pmax != 0 {
		in.PortRange = &frp.PortRange{Min: pmin, Max: pmax}
	}
	c, err := u.fleet.CreateClient(r.Context(), in)
	if err != nil {
		u.fail(w, r, err, func(msg string) {
			d.Error = msg
			d.Global, _ = u.fleet.Global(r.Context())
			u.render(w, "client-new", "base", http.StatusUnprocessableEntity, d)
		})
		return
	}
	u.showPairing(w, r, d, c)
}

func (u *UI) pairClient(w http.ResponseWriter, r *http.Request, d *pageData) {
	id, ok := pathID(r, "id")
	if !ok {
		http.NotFound(w, r)
		return
	}
	c, err := u.fleet.Client(r.Context(), id)
	if err != nil {
		u.fail(w, r, err, nil)
		return
	}
	u.showPairing(w, r, d, c)
}

func (u *UI) showPairing(w http.ResponseWriter, r *http.Request, d *pageData, c store.Client) {
	token, expires, err := u.fleet.CreatePairingToken(r.Context(), c.ID)
	if err != nil {
		u.fail(w, r, err, nil)
		return
	}
	d.Client = clientView{Client: c}
	d.Code = frp.PairingCode{Addr: u.cfg.AgentAddr, Fingerprint: u.cfg.Fingerprint, Token: token}.Encode()
	d.InstallCmd = frp.InstallCommand(u.cfg.AgentAddr, u.cfg.PublicKeyPin, token)
	d.Token, d.PairState = token, PairingWaiting
	d.Expires, d.TTL, d.AgentAddr = expires, PairingTTL, u.cfg.AgentAddr
	u.render(w, "pair", "base", http.StatusOK, d)
}

// pairStatus is polled by the pairing page: it shows how far the client got
// and, once its agent is connected, moves on to the client's page.
func (u *UI) pairStatus(w http.ResponseWriter, r *http.Request, d *pageData) {
	id, ok := pathID(r, "id")
	if !ok {
		http.NotFound(w, r)
		return
	}
	c, err := u.fleet.Client(r.Context(), id)
	if err != nil {
		u.fail(w, r, err, nil)
		return
	}
	state, err := u.fleet.PairingState(r.Context(), id, r.URL.Query().Get("t"))
	if err != nil {
		u.fail(w, r, err, nil)
		return
	}
	if state == PairingUsed && u.presence.Online(id) {
		redirect(w, r, clientURL(id, "client-paired"))
		return
	}
	d.Client, d.PairState = clientView{Client: c}, state
	status := http.StatusOK
	if state == PairingExpired {
		status = htmxStopPolling
	}
	u.render(w, "pair", "pair-status", status, d)
}

// htmxStopPolling is the status that makes htmx stop an "every Ns" trigger.
const htmxStopPolling = 286

func (u *UI) clientPage(w http.ResponseWriter, r *http.Request, d *pageData) {
	id, ok := pathID(r, "id")
	if !ok {
		http.NotFound(w, r)
		return
	}
	u.renderClient(w, r, d, id, http.StatusOK)
}

// clientStatus is polled by the client page.
func (u *UI) clientStatus(w http.ResponseWriter, r *http.Request, _ *pageData) {
	id, ok := pathID(r, "id")
	if !ok {
		http.NotFound(w, r)
		return
	}
	c, err := u.fleet.Client(r.Context(), id)
	if err != nil {
		u.fail(w, r, err, nil)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := u.pages["client"].ExecuteTemplate(w, "client-status", clientView{Client: c, Online: u.presence.Online(id)}); err != nil {
		u.log.Error("render", "page", "client-status", "err", err)
	}
}

func (u *UI) renderClient(w http.ResponseWriter, r *http.Request, d *pageData, id int64, status int) {
	ctx := r.Context()
	c, err := u.fleet.Client(ctx, id)
	if err != nil {
		u.fail(w, r, err, nil)
		return
	}
	d.Client = clientView{Client: c, Online: u.presence.Online(c.ID)}
	d.PublicHost = u.fleet.PublicHost()
	all, err := u.fleet.Clients(ctx)
	if err != nil {
		u.fail(w, r, err, nil)
		return
	}
	for _, o := range all {
		if o.ID != id {
			d.Others = append(d.Others, o)
		}
	}
	ps, err := u.fleet.Proxies(ctx, id)
	if err != nil {
		u.fail(w, r, err, nil)
		return
	}
	for _, p := range ps {
		pv := proxyView{Proxy: p, LocalOff: frp.IsOff(u.presence.LocalOff(id), localSwitch(p))}
		if p.Mode == store.ModePrivate {
			vs, err := u.fleet.VisitorsOfProxy(ctx, p.ID)
			if err != nil {
				u.fail(w, r, err, nil)
				return
			}
			for _, v := range vs {
				pv.Visitors = append(pv.Visitors, visitorView{VisitorView: v,
					LocalOff: frp.IsOff(u.presence.LocalOff(v.VisitorClientID), visitorConfig(v).Switch())})
			}
			for _, o := range d.Others {
				if !slices.ContainsFunc(pv.Visitors, func(v visitorView) bool { return v.VisitorClientID == o.ID }) {
					pv.Grantable = append(pv.Grantable, o)
				}
			}
		}
		d.Proxies = append(d.Proxies, pv)
	}
	u.render(w, "client", "base", status, d)
}

func (u *UI) deleteClient(w http.ResponseWriter, r *http.Request, _ *pageData) {
	id, ok := pathID(r, "id")
	if !ok {
		http.NotFound(w, r)
		return
	}
	if err := u.fleet.DeleteClient(r.Context(), id); err != nil {
		u.fail(w, r, err, nil)
		return
	}
	redirect(w, r, "/?ok=client-deleted")
}

// --- services ---

func (u *UI) addProxy(w http.ResponseWriter, r *http.Request, d *pageData) {
	id, ok := pathID(r, "id")
	if !ok {
		http.NotFound(w, r)
		return
	}
	in := proxyInput(r)
	_, err := u.fleet.AddProxy(r.Context(), id, in)
	if err != nil {
		u.fail(w, r, err, func(msg string) {
			d.Error, d.FormOpen = msg, true
			d.Proxy = store.Proxy{Mode: in.Mode}
			in.fill(&d.Proxy)
			u.renderClient(w, r, d, id, http.StatusUnprocessableEntity)
		})
		return
	}
	redirect(w, r, "/clients/"+strconv.FormatInt(id, 10)+"?ok=proxy-added")
}

func proxyInput(r *http.Request) ProxyInput {
	return ProxyInput{
		Name: r.FormValue("name"), Mode: r.FormValue("mode"), Type: r.FormValue("type"),
		LocalIP: r.FormValue("local_ip"), LocalPort: formInt(r, "local_port"), RemotePort: formInt(r, "remote_port"),
	}
}

// fill copies what the user typed to p, to show the form again after an error.
func (in ProxyInput) fill(p *store.Proxy) {
	p.Name, p.Type, p.LocalIP, p.LocalPort, p.RemotePort = in.Name, in.Type, in.LocalIP, in.LocalPort, in.RemotePort
}

// renderEditProxy shows the edit form with p's values.
func (u *UI) renderEditProxy(w http.ResponseWriter, r *http.Request, d *pageData, p store.Proxy, status int) {
	c, err := u.fleet.Client(r.Context(), p.ClientID)
	if err != nil {
		u.fail(w, r, err, nil)
		return
	}
	d.Client, d.Proxy = clientView{Client: c}, p
	u.render(w, "proxy-edit", "base", status, d)
}

func (u *UI) editProxyPage(w http.ResponseWriter, r *http.Request, d *pageData) {
	p, ok := u.proxyOwner(w, r)
	if !ok {
		return
	}
	u.renderEditProxy(w, r, d, p, http.StatusOK)
}

func (u *UI) updateProxy(w http.ResponseWriter, r *http.Request, d *pageData) {
	p, ok := u.proxyOwner(w, r)
	if !ok {
		return
	}
	in := proxyInput(r)
	if err := u.fleet.UpdateProxy(r.Context(), p.ID, in); err != nil {
		u.fail(w, r, err, func(msg string) {
			d.Error = msg
			in.fill(&p)
			u.renderEditProxy(w, r, d, p, http.StatusUnprocessableEntity)
		})
		return
	}
	redirect(w, r, clientURL(p.ClientID, "proxy-updated"))
}

// proxyOwner loads a proxy for the {id} path value.
func (u *UI) proxyOwner(w http.ResponseWriter, r *http.Request) (store.Proxy, bool) {
	id, ok := pathID(r, "id")
	if !ok {
		http.NotFound(w, r)
		return store.Proxy{}, false
	}
	p, err := u.fleet.Proxy(r.Context(), id)
	if err != nil {
		u.fail(w, r, err, nil)
		return store.Proxy{}, false
	}
	return p, true
}

func clientURL(id int64, ok string) string {
	return "/clients/" + strconv.FormatInt(id, 10) + "?ok=" + ok
}

func (u *UI) deleteProxy(w http.ResponseWriter, r *http.Request, _ *pageData) {
	p, ok := u.proxyOwner(w, r)
	if !ok {
		return
	}
	if err := u.fleet.RemoveProxy(r.Context(), p.ID); err != nil {
		u.fail(w, r, err, nil)
		return
	}
	redirect(w, r, clientURL(p.ClientID, "proxy-deleted"))
}

func (u *UI) grantVisitor(w http.ResponseWriter, r *http.Request, d *pageData) {
	p, ok := u.proxyOwner(w, r)
	if !ok {
		return
	}
	visitor, _ := strconv.ParseInt(r.FormValue("client_id"), 10, 64)
	if err := u.fleet.GrantVisitor(r.Context(), p.ID, visitor, formInt(r, "bind_port")); err != nil {
		u.fail(w, r, err, func(msg string) {
			d.Error = msg
			u.renderClient(w, r, d, p.ClientID, http.StatusUnprocessableEntity)
		})
		return
	}
	redirect(w, r, clientURL(p.ClientID, "visitor-granted"))
}

func (u *UI) revokeVisitor(w http.ResponseWriter, r *http.Request, _ *pageData) {
	p, ok := u.proxyOwner(w, r)
	if !ok {
		return
	}
	visitor, ok := pathID(r, "cid")
	if !ok {
		http.NotFound(w, r)
		return
	}
	if err := u.fleet.RevokeVisitor(r.Context(), p.ID, visitor); err != nil {
		u.fail(w, r, err, nil)
		return
	}
	redirect(w, r, clientURL(p.ClientID, "visitor-revoked"))
}

// --- settings ---

func (u *UI) settingsPage(w http.ResponseWriter, r *http.Request, d *pageData) {
	var err error
	if d.Firewall, err = firewallStatus(r.Context(), u.cfg.Firewall); err != nil {
		u.fail(w, r, err, nil)
		return
	}
	u.renderSettings(w, r, d)
}

func (u *UI) renderSettings(w http.ResponseWriter, r *http.Request, d *pageData) {
	var err error
	if d.Global, err = u.fleet.Global(r.Context()); err != nil {
		u.fail(w, r, err, nil)
		return
	}
	d.PublicHost, d.AgentAddr, d.Fingerprint = u.fleet.PublicHost(), u.cfg.AgentAddr, u.cfg.Fingerprint
	d.FRPSRunning, d.FRPSLogs, d.FRPVersion = u.frps.Running(), u.frps.Logs(), frp.Version
	u.render(w, "settings", "base", http.StatusOK, d)
}

// --- middleware ---

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

// sameOrigin rejects cross-site state-changing requests (CSRF), on top of the
// SameSite=Strict session cookie. Browsers send Sec-Fetch-Site; it is
// checked first because Origin can legitimately be "null" (e.g. under some
// referrer policies). Without it (old browsers), Origin must match the host.
func sameOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			var bad bool
			if site := r.Header.Get("Sec-Fetch-Site"); site != "" {
				bad = site != "same-origin"
			} else if origin := r.Header.Get("Origin"); origin != "" {
				bad = origin != "http://"+r.Host && origin != "https://"+r.Host
			}
			if bad {
				http.Error(w, "cross-origin request refused", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
