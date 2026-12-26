package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona-extensions/pluginkit"
	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
)

//go:embed persona-extension.json
var authorManifest []byte

var manifest = pluginkit.PackagedManifest(authorManifest)

// connectorID is the connector's id: its tools are named chatgpt_*.
const connectorID = "chatgpt"

// endpoints are where it talks to: chatgpt.com's web backend and OpenAI's sign-in. Tests point them at a fake.
type endpoints struct {
	API  string // https://chatgpt.com/backend-api
	Auth string // https://auth.openai.com
}

func liveEndpoints() endpoints {
	return endpoints{API: "https://chatgpt.com/backend-api", Auth: "https://auth.openai.com"}
}

// App is the program's state. Tokens live only here and in the hub's connector secrets.
type App struct {
	ep   endpoints
	http *http.Client
	now  func() time.Time
	// loadTimeout is how long a call waits for the tokens to come from the hub after a start.
	loadTimeout time.Duration
	// answerMost is the most of one ChatGPT answer read (maxAnswer; tests make it small).
	answerMost int64
	// Optional test hooks (set before Start; nil in production).
	beforeCompleteLogin func()
	afterPoll           func()

	mu      sync.Mutex
	ctx     context.Context // the program's, from Init
	hub     *ext.Hub
	text    texts
	dataDir string
	loaded  chan struct{} // closed once the stored tokens were asked for
	tok     *tokens       // nil: not signed in
	expired bool          // the last sign-in stopped working (refresh refused)
	login   *deviceLogin  // the sign-in in progress, if any
	authGen uint64        // monotonic counter for local auth mutations (guards late loadTokens)

	refreshMu sync.Mutex // one refresh at a time: a refresh token works once

	tools   []mcpTool // the connected apps' tools, as ChatGPT listed them last
	toolsAt time.Time

	plugins map[string]pluginDetail // plugin details seen in reads, by id and by name, for the cards
	ledger  *ledger

	// The plugin pages' reads (ui.go): marketplace listings by search, the installed plugins, package hosts logged.
	listMu   sync.Mutex // one listing read at a time
	listings map[string]*listing
	inst     []pluginDetail
	instAt   time.Time
	hosts    map[string]bool
}

func newApp(ep endpoints) *App {
	return &App{
		ep: ep,
		http: &http.Client{
			Timeout: 110 * time.Second, // HTTPS_PROXY from the environment: the hub's egress
			// The shared client only fetches unauthenticated plugin packages from the CDN, which
			// may answer 3xx; follow them with the stdlib policy. Credentialed calls use
			// authHTTP(), a copy that refuses redirects via ext.CloneNoRedirectClient.
			CheckRedirect: followRedirects,
		},
		now:         time.Now,
		loadTimeout: 8 * time.Second,
		answerMost:  maxAnswer,
		text:        zhHans,
		loaded:      make(chan struct{}),
		plugins:     map[string]pluginDetail{},
		ledger:      newLedger(""),
		listings:    map[string]*listing{},
		hosts:       map[string]bool{},
	}
}

// maxRedirectHops is the stdlib default ceiling for one plugin download chain.
const maxRedirectHops = 10

// sensitiveRedirectHeaders are credentials that must not reach another origin. net/http
// still copies them to a sibling subdomain and can re-copy them on an A -> B -> A chain,
// so the policy drops them explicitly on every cross-origin hop.
var sensitiveRedirectHeaders = []string{
	"Authorization",
	"Cookie",
	"Proxy-Authorization",
}

// followRedirects guards the unauthenticated CDN download client. It follows at most
// ten GET/HEAD hops, never leaves http(s), never downgrades an HTTPS hop to plaintext,
// and refuses URL userinfo. A redirect to another host that names loopback, private,
// link-local, unspecified or CGNAT space, or a reserved local/intranet namespace, is
// refused; the same host as the first hop stays allowed so a local loopback test server
// can redirect between its own paths. When the target is cross-origin against the first
// or previous hop, the credential headers are removed before the request is sent.
func followRedirects(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirectHops {
		return errors.New("stopped after 10 redirects")
	}
	// Direct unit calls pass nil; net/http always supplies the request.
	if req == nil {
		return nil
	}
	if len(via) == 0 || via[0] == nil || via[0].URL == nil || req.URL == nil {
		return http.ErrUseLastResponse
	}
	first := via[0]
	last := via[len(via)-1]
	if last == nil || last.URL == nil {
		return http.ErrUseLastResponse
	}

	if !isRedirectReadMethod(first.Method) || !isRedirectReadMethod(req.Method) {
		return http.ErrUseLastResponse
	}
	targetScheme := canonicalRedirectScheme(req.URL.Scheme)
	if targetScheme != "http" && targetScheme != "https" {
		return http.ErrUseLastResponse
	}
	if req.URL.User != nil {
		return http.ErrUseLastResponse
	}
	// Once any predecessor used HTTPS, a plaintext target would expose the download URL's
	// token in the query string; checking every hop also rejects http -> https -> http.
	for _, previous := range via {
		if previous != nil && previous.URL != nil &&
			canonicalRedirectScheme(previous.URL.Scheme) == "https" && targetScheme != "https" {
			return http.ErrUseLastResponse
		}
	}

	targetHost := canonicalRedirectHost(req.URL.Hostname())
	if targetHost == "" {
		return http.ErrUseLastResponse
	}
	firstHost := canonicalRedirectHost(first.URL.Hostname())
	if targetHost != firstHost && isBlockedRedirectHost(targetHost) {
		return http.ErrUseLastResponse
	}

	targetOrigin := redirectOrigin(req.URL)
	if targetOrigin != redirectOrigin(first.URL) || targetOrigin != redirectOrigin(last.URL) {
		for _, name := range sensitiveRedirectHeaders {
			req.Header.Del(name)
		}
	}
	return nil
}

func isRedirectReadMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead
}

func canonicalRedirectScheme(scheme string) string {
	return strings.ToLower(strings.TrimSpace(scheme))
}

// canonicalRedirectHost lowercases a hostname and removes whitespace, IPv6 brackets
// and the root-label trailing dot(s).
func canonicalRedirectHost(host string) string {
	host = strings.TrimSpace(host)
	host = strings.TrimPrefix(host, "[")
	host = strings.TrimSuffix(host, "]")
	for strings.HasSuffix(host, ".") {
		host = strings.TrimSuffix(host, ".")
	}
	return strings.ToLower(host)
}

// redirectOrigin identifies an origin by canonical scheme, host and effective port,
// treating the default HTTP/HTTPS ports as omitted.
func redirectOrigin(u *url.URL) string {
	scheme := canonicalRedirectScheme(u.Scheme)
	host := canonicalRedirectHost(u.Hostname())
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return scheme + "://" + host + ":" + port
}

// isBlockedRedirectHost reports whether a cross-host target names this machine or a
// reserved local/intranet namespace. IP literals are classified first (including
// IPv4-mapped IPv6 after Unmap); DNS names then match the local-name suffixes and
// dotless single-label rule.
func isBlockedRedirectHost(host string) bool {
	host = canonicalRedirectHost(host)
	if addr, err := netip.ParseAddr(strings.Split(host, "%")[0]); err == nil {
		addr = addr.Unmap()
		switch {
		case addr.IsLoopback(),
			addr.IsPrivate(),
			addr.IsLinkLocalUnicast(),
			addr.IsLinkLocalMulticast(),
			addr.IsMulticast(),
			addr.IsUnspecified(),
			isCGNATAddr(addr):
			return true
		}
		return false
	}
	switch {
	case host == "localhost",
		strings.HasSuffix(host, ".localhost"),
		strings.HasSuffix(host, ".internal"),
		strings.HasSuffix(host, ".local"),
		host == "home.arpa",
		strings.HasSuffix(host, ".home.arpa"),
		!strings.Contains(host, "."):
		return true
	}
	return false
}

// isCGNATAddr reports the RFC 6598 shared-address range, which the stdlib private
// predicate does not cover: its first byte is 100 and the second byte is 64..127.
func isCGNATAddr(addr netip.Addr) bool {
	if !addr.Is4() {
		return false
	}
	octets := addr.As4()
	return octets[0] == 100 && octets[1] >= 64 && octets[1] <= 127
}

// authHTTP is a shallow copy of the shared client for requests that carry the sign-in
// credentials: the backend API (Bearer token and chatgpt-account-id header) and the
// OAuth token exchange (refresh_token or code_verifier in the form). It answers a 3xx
// response as-is instead of following it, so those credentials are never replayed to
// a redirect target. The shared a.http is left untouched and keeps following redirects
// for unauthenticated downloads, such as plugin packages on a CDN.
func (a *App) authHTTP() *http.Client {
	if a.http == nil {
		return ext.NewSafeHTTPClient(110 * time.Second)
	}
	return ext.CloneNoRedirectClient(a.http)
}

func (a *App) program() ext.Program {
	return ext.Program{
		ID:       "chatgpt-apps",
		Version:  manifestVersion(),
		Manifest: manifest,
		Init:     a.init,
		Namespaces: map[string]ext.Handler{
			"auth": ext.AuthHandler(a),
			ext.ConnectorNamespace: ext.Methods{
				"status":           ext.Method(a.status),
				"tools.list":       ext.Method(func(context.Context, wire.ConnectorParams) (wire.ConnectorTools, error) { return readTools(), nil }),
				"tools.call":       ext.Method(whole(a.callRead)),
				"actions.list":     ext.Method(func(context.Context, wire.ConnectorParams) (wire.ConnectorTools, error) { return writeTools(), nil }),
				"actions.describe": ext.Method(a.describe),
				"actions.do":       ext.Method(whole(a.do)),
			}.For(connectorID),
		},
		UI: map[string]ext.Page{uiPlugins: a.pluginsPage()},
	}
}

func manifestVersion() string {
	var m struct{ Version string }
	_ = json.Unmarshal(manifest, &m)
	return m.Version
}

func (a *App) init(ctx context.Context, in *ext.Init, hub *ext.Hub) (map[string]any, error) {
	loaded := make(chan struct{})
	a.mu.Lock()
	a.ctx, a.hub, a.text = ctx, hub, textsFor(in.Hub.Locale)
	a.dataDir = in.Info().DataDir
	if a.dataDir == "" {
		a.dataDir = ext.Env().Data
	}
	a.ledger = newLedger(a.dataDir)
	a.loaded = loaded
	a.mu.Unlock()
	// The stored sign-in comes from the hub (connector.secrets.load), asked once initialize is answered.
	go a.loadTokensWith(ctx, hub, loaded)
	// The connector as the manifest has it, so the hub does not log that the program does not say it has one.
	var m struct {
		Contributes struct {
			Connectors json.RawMessage `json:"connectors"`
		} `json:"contributes"`
	}
	if err := json.Unmarshal(manifest, &m); err != nil || len(m.Contributes.Connectors) == 0 {
		return nil, nil
	}
	return map[string]any{"connectors": m.Contributes.Connectors}, nil
}

func (a *App) getLedger() *ledger {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ledger
}

func (a *App) loadTokens(ctx context.Context) {
	a.mu.Lock()
	hub, loaded := a.hub, a.loaded
	a.mu.Unlock()
	a.loadTokensWith(ctx, hub, loaded)
}

func (a *App) loadTokensWith(ctx context.Context, hub *ext.Hub, loaded chan struct{}) {
	defer close(loaded)
	if hub == nil {
		return
	}
	data, err := hub.LoadSecret(ctx, connectorID)
	if err != nil {
		log.Printf("could not read the stored sign-in: %v", err)
		return
	}
	t, err := decodeSecret(data)
	if err != nil {
		log.Printf("the stored sign-in does not decode; signed out")
		return
	}
	a.mu.Lock()
	if a.authGen == 0 {
		a.tok = t
	}
	a.mu.Unlock()
}

// waitLoaded waits (a little) for the stored sign-in, so a call right after a start does not read as signed out.
func (a *App) waitLoaded(ctx context.Context) {
	a.mu.Lock()
	loaded := a.loaded
	a.mu.Unlock()
	timer := time.NewTimer(a.loadTimeout)
	defer timer.Stop()
	select {
	case <-loaded:
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (a *App) status(ctx context.Context, _ wire.ConnectorParams) (wire.ConnectorStatus, error) {
	a.waitLoaded(ctx)
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.tok != nil:
		return wire.ConnectorStatus{State: wire.ConnectorStateOk, Account: a.tok.account(), Via: "ChatGPT"}, nil
	case a.expired:
		return wire.ConnectorStatus{State: wire.ConnectorStateNotSignedIn, Error: a.text.expiredError, Guide: []string{a.text.signInGuide}}, nil
	}
	return wire.ConnectorStatus{State: wire.ConnectorStateNotSignedIn, Error: a.text.notSignedIn, Guide: []string{a.text.signInGuide}}, nil
}

// changed tells the hub the sign-in changed by itself: it asks auth.status again (and connector.status on its round).
func (a *App) changed() {
	a.mu.Lock()
	hub := a.hub
	a.mu.Unlock()
	if hub != nil {
		if err := hub.AuthChanged(); err != nil {
			log.Printf("auth.changed: %v", err)
		}
	}
}

func init() {
	log.SetFlags(0)
	log.SetOutput(os.Stderr) // stdout carries the protocol
}
