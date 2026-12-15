// Package httpbroker executes opt-in, hub-side-only extension HTTP requests
// with host-managed credential injection. A Broker starts disabled, enforces
// explicit origin/method/path/credential allowlists, fences every call through
// extmgr/hostmodule.Guard, dials via egress.Proxy.DialPinned without redirects,
// bounds headers and bodies, fails closed on credential refresh failure, and
// scrubs secret material from guest-visible responses, errors, and logs.
//
//persona:layer application
package httpbroker

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/extension/credentialhttp"
	"github.com/nwverse/persona/server/internal/extension/egress"
	contract "github.com/nwverse/persona/server/internal/extension/hostmodule"
	guard "github.com/nwverse/persona/server/internal/extmgr/hostmodule"
)

var (
	// ErrDisabled means the broker or target extension is disabled (default off).
	ErrDisabled = errors.New("httpbroker: broker is disabled")
	// ErrInvalidCall means a host caller supplied invalid execution arguments.
	ErrInvalidCall = errors.New("httpbroker: invalid broker call")
	// ErrHandleInvalid means the credential handle is unknown or does not match caller bindings.
	ErrHandleInvalid = errors.New("httpbroker: credential handle is invalid")
	// ErrHandleExpired means the credential handle exceeded its short TTL.
	ErrHandleExpired = errors.New("httpbroker: credential handle expired")
	// ErrHandleRevoked means the credential handle was revoked before or during execution.
	ErrHandleRevoked = errors.New("httpbroker: credential handle revoked")
	// ErrStaleGeneration means the handle or invocation belongs to a retired generation.
	ErrStaleGeneration = errors.New("httpbroker: stale extension generation")
	// ErrPolicyDenied means the request does not match an explicit allowlist rule.
	ErrPolicyDenied = errors.New("httpbroker: request denied by allowlist policy")
	// ErrCredentialExpired means the resolved secret is expired and cannot be used.
	ErrCredentialExpired = errors.New("httpbroker: managed credential expired")
	// ErrCredentialRefreshFailed means refreshing an expired secret failed; expired secrets are never reused.
	ErrCredentialRefreshFailed = errors.New("httpbroker: managed credential refresh failed")
	// ErrRedirectRefused means the upstream returned a redirect; credentials are never forwarded across redirects.
	ErrRedirectRefused = errors.New("httpbroker: upstream redirect refused")
	// ErrAddressRefused means the target address failed pinned DNS or protected-address checks.
	ErrAddressRefused = errors.New("httpbroker: target address refused")
	// ErrResponseHeadersTooLarge means upstream response headers exceeded configured bounds.
	ErrResponseHeadersTooLarge = errors.New("httpbroker: response headers exceed limit")
	// ErrResponseBodyTooLarge means the upstream response body exceeded configured bounds.
	ErrResponseBodyTooLarge = errors.New("httpbroker: response body exceeds limit")
	// ErrUpstreamFailed means the upstream exchange failed without exposing raw transport details.
	ErrUpstreamFailed = errors.New("httpbroker: upstream request failed")
)

const redactedToken = "[REDACTED]"

var strippedResponseHeaders = []string{
	"authorization",
	"connection",
	"keep-alive",
	"proxy-authenticate",
	"proxy-authorization",
	"set-cookie",
	"te",
	"trailer",
	"transfer-encoding",
	"upgrade",
}

// Credential holds one resolved host-managed secret value and its expiration.
// Formatting methods always redact the value so logs and diagnostics never leak it.
type Credential struct {
	value     string
	expiresAt time.Time
	version   string
}

// NewCredential wraps a host-resolved secret value and optional expiry timestamp.
func NewCredential(value string, expiresAt time.Time, version string) (Credential, error) {
	if value == "" {
		return Credential{}, ErrCredentialExpired
	}
	return Credential{
		value:     value,
		expiresAt: expiresAt.UTC(),
		version:   version,
	}, nil
}

// Expired reports whether c is empty or at/past its expiration at now.
func (c Credential) Expired(now time.Time) bool {
	if c.value == "" {
		return true
	}
	if c.expiresAt.IsZero() {
		return false
	}
	return !now.Before(c.expiresAt)
}

// ExpiresAt returns the credential's UTC expiration time (zero when non-expiring).
func (c Credential) ExpiresAt() time.Time { return c.expiresAt }

// Version returns optional opaque credential revision metadata.
func (c Credential) Version() string { return c.version }

// String always redacts the underlying secret material.
func (c Credential) String() string { return redactedToken }

// GoString always redacts the underlying secret material.
func (c Credential) GoString() string { return redactedToken }

// CredentialLookup describes the exact bound slot for which the host requests a secret.
type CredentialLookup struct {
	extension      contract.ExtensionID
	installationID string
	origin         string
	accountID      string
	credentialKey  string
	refresh        bool
}

// Extension returns the bound extension ID.
func (l CredentialLookup) Extension() contract.ExtensionID { return l.extension }

// InstallationID returns the bound installation identifier.
func (l CredentialLookup) InstallationID() string { return l.installationID }

// Origin returns the exact bound HTTPS origin.
func (l CredentialLookup) Origin() string { return l.origin }

// AccountID returns the bound logical account identifier.
func (l CredentialLookup) AccountID() string { return l.accountID }

// CredentialKey returns the bound credential key name.
func (l CredentialLookup) CredentialKey() string { return l.credentialKey }

// Refresh reports whether the broker is requesting a forced refresh of an expired credential.
func (l CredentialLookup) Refresh() bool { return l.refresh }

// CredentialProvider resolves and refreshes managed secrets exclusively inside the host.
type CredentialProvider interface {
	ResolveCredential(ctx context.Context, lookup CredentialLookup) (Credential, error)
}

// Option configures a Broker during construction.
type Option func(*Broker)

// WithProxy sets the shared egress.Proxy used for pinned anti-DNS-rebind dialing.
func WithProxy(proxy *egress.Proxy) Option {
	return func(b *Broker) { b.proxy = proxy }
}

// WithAudit sets the fail-closed hostmodule audit sink.
func WithAudit(audit guard.Audit) Option {
	return func(b *Broker) { b.audit = audit }
}

// WithClock overrides the clock used for TTL and credential expiry checks (for deterministic tests).
func WithClock(now func() time.Time) Option {
	return func(b *Broker) { b.now = now }
}

// WithTLSConfig sets a base TLS configuration (for example, test root CAs).
// ServerName is always overridden per request to the approved policy hostname.
func WithTLSConfig(cfg *tls.Config) Option {
	return func(b *Broker) {
		if cfg != nil {
			b.tlsConfig = cfg.Clone()
		}
	}
}

// WithLogger sets an optional host log callback. All emitted lines are scrubbed
// against active secret material before reaching logf.
func WithLogger(logf func(string, ...any)) Option {
	return func(b *Broker) { b.logf = logf }
}

type extensionActivation struct {
	installationID string
	generation     contract.Generation
	processRun     string
	policy         credentialhttp.Policy
}

type handleEntry struct {
	binding  credentialhttp.HandleBinding
	lifetime context.Context
	cancel   context.CancelFunc
	revoked  bool
}

type cacheKey struct {
	installationID string
	origin         string
	accountID      string
	credentialKey  string
}

// Broker mediates host-managed credential injection for approved extension HTTP
// requests. Its zero value and NewBroker start disabled and perform no network I/O.
// A Broker must not be copied after first use.
type Broker struct {
	lifecycleMu sync.Mutex // serializes SetEnabled / ActivateExtension / DisableExtension; lock order: lifecycleMu -> mu
	mu          sync.Mutex
	enabled     bool
	guard       *guard.Guard
	audit       guard.Audit
	proxy       *egress.Proxy
	provider    CredentialProvider
	now         func() time.Time
	tlsConfig   *tls.Config
	logf        func(string, ...any)
	active      map[contract.ExtensionID]*extensionActivation
	handles     map[string]*handleEntry
	cache       map[cacheKey]Credential
	handleSeq   uint64
	proxyOwned  bool
}

// NewBroker returns a disabled hub-side credential HTTP broker.
func NewBroker(provider CredentialProvider, opts ...Option) *Broker {
	b := &Broker{
		provider: provider,
		now:      time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	if b.proxy == nil {
		b.proxy = &egress.Proxy{}
		b.proxyOwned = true
	}
	b.guard = guard.NewGuard(b.audit)
	return b
}

// SetEnabled turns the broker on or off. Turning it off revokes all handles,
// purges cached secrets, disables the guard, and cancels in-flight calls.
// Turning it back on restores no previous activations or handles.
func (b *Broker) SetEnabled(enabled bool) {
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	b.mu.Lock()
	if b.guard == nil {
		b.guard = guard.NewGuard(b.audit)
	}
	g := b.guard
	if enabled {
		b.enabled = true
		b.mu.Unlock()
		g.SetEnabled(true)
		return
	}
	b.enabled = false
	cancels := b.revokeAllLocked()
	b.active = nil
	b.cache = nil
	b.mu.Unlock()
	g.SetEnabled(false)
	cancelAll(cancels)
}

// Enabled reports whether the broker is currently enabled.
func (b *Broker) Enabled() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.enabled
}

// ActivateExtension enables credential HTTP brokering for one hub-side extension
// with an explicit allowlist policy, issuing a fresh monotonic generation and
// invalidating every handle from any previous generation.
func (b *Broker) ActivateExtension(
	ext contract.ExtensionID,
	installationID string,
	processRun string,
	policy credentialhttp.Policy,
	permissions ...contract.Permission,
) (contract.Generation, error) {
	if !ext.Valid() || installationID == "" || len(installationID) > credentialhttp.MaxTokenLen {
		return 0, ErrInvalidCall
	}
	if err := policy.Validate(); err != nil {
		return 0, err
	}
	if policy.NodeSafe() || !policy.HubOnly() {
		return 0, credentialhttp.ErrNodeSafeForbidden
	}
	if len(permissions) == 0 {
		permissions = []contract.Permission{contract.Permission(credentialhttp.PermissionUse)}
	}

	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	b.mu.Lock()
	if !b.enabled || b.guard == nil {
		b.mu.Unlock()
		return 0, ErrDisabled
	}
	g := b.guard
	b.mu.Unlock()

	gen, err := g.Enable(ext, permissions...)
	if err != nil {
		return 0, err
	}

	b.mu.Lock()
	if b.active == nil {
		b.active = make(map[contract.ExtensionID]*extensionActivation)
	}
	cancels := b.revokeHandlesLocked(func(h *handleEntry) bool {
		return h.binding.Extension() == ext || h.binding.InstallationID() == installationID
	})
	b.active[ext] = &extensionActivation{
		installationID: installationID,
		generation:     gen,
		processRun:     processRun,
		policy:         policy,
	}
	b.mu.Unlock()
	cancelAll(cancels)
	return gen, nil
}

// DisableExtension withdraws ext's active generation, invalidates all its
// credential handles, purges cached credentials, and cancels in-flight calls.
func (b *Broker) DisableExtension(ext contract.ExtensionID) {
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	b.mu.Lock()
	g := b.guard
	prev := b.active[ext]
	delete(b.active, ext)
	cancels := b.revokeHandlesLocked(func(h *handleEntry) bool {
		return h.binding.Extension() == ext || (prev != nil && h.binding.InstallationID() == prev.installationID)
	})
	if prev != nil {
		b.purgeCacheLocked(func(k cacheKey) bool { return k.installationID == prev.installationID })
	}
	b.mu.Unlock()
	if g != nil {
		g.Disable(ext)
	}
	cancelAll(cancels)
}

// RevokePermission removes one permission immediately and cancels in-flight calls.
func (b *Broker) RevokePermission(ext contract.ExtensionID, perm contract.Permission) {
	b.mu.Lock()
	g := b.guard
	b.mu.Unlock()
	if g != nil {
		g.Revoke(ext, perm)
	}
}

// IssueHandle issues one opaque, short-TTL handle bound to installation, origin,
// account, current process generation, and declared credential key.
func (b *Broker) IssueHandle(
	ext contract.ExtensionID,
	installationID string,
	origin string,
	accountID string,
	credentialKey string,
	ttl time.Duration,
) (credentialhttp.HandleBinding, error) {
	if ttl == 0 {
		ttl = credentialhttp.DefaultHandleTTL
	}
	if ttl < credentialhttp.MinHandleTTL || ttl > credentialhttp.MaxHandleTTL {
		return credentialhttp.HandleBinding{}, credentialhttp.ErrInvalidHandle
	}
	canonOrigin, _, _, err := credentialhttp.CanonicalOrigin(origin)
	if err != nil {
		return credentialhttp.HandleBinding{}, credentialhttp.ErrOriginNotAllowed
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.enabled {
		return credentialhttp.HandleBinding{}, ErrDisabled
	}
	act := b.active[ext]
	if act == nil || act.installationID != installationID {
		return credentialhttp.HandleBinding{}, ErrDisabled
	}
	if !act.policy.AllowsOriginCredential(canonOrigin, credentialKey) {
		return credentialhttp.HandleBinding{}, ErrPolicyDenied
	}
	handleID, err := b.newHandleIDLocked()
	if err != nil {
		return credentialhttp.HandleBinding{}, err
	}
	now := b.clock()
	binding, err := credentialhttp.NewHandleBinding(
		handleID,
		ext,
		installationID,
		canonOrigin,
		accountID,
		act.generation,
		act.processRun,
		credentialKey,
		now,
		now.Add(ttl),
	)
	if err != nil {
		return credentialhttp.HandleBinding{}, err
	}
	lifetime, cancel := context.WithCancel(context.Background())
	if b.handles == nil {
		b.handles = make(map[string]*handleEntry)
	}
	b.handles[handleID] = &handleEntry{
		binding:  binding,
		lifetime: lifetime,
		cancel:   cancel,
	}
	return binding, nil
}

// RevokeHandle invalidates one handle immediately and cancels all in-flight calls using it.
func (b *Broker) RevokeHandle(handleID string) {
	b.mu.Lock()
	entry := b.handles[handleID]
	if entry != nil {
		entry.revoked = true
		delete(b.handles, handleID)
	}
	b.mu.Unlock()
	if entry != nil {
		entry.cancel()
	}
}

// RevokeAccount invalidates all handles and cached credentials bound to installationID + accountID.
func (b *Broker) RevokeAccount(installationID, accountID string) {
	b.mu.Lock()
	cancels := b.revokeHandlesLocked(func(h *handleEntry) bool {
		return h.binding.InstallationID() == installationID && h.binding.AccountID() == accountID
	})
	b.purgeCacheLocked(func(k cacheKey) bool {
		return k.installationID == installationID && k.accountID == accountID
	})
	b.mu.Unlock()
	cancelAll(cancels)
}

// RevokeInstallation invalidates all handles and cached credentials for installationID.
func (b *Broker) RevokeInstallation(installationID string) {
	b.mu.Lock()
	cancels := b.revokeHandlesLocked(func(h *handleEntry) bool {
		return h.binding.InstallationID() == installationID
	})
	b.purgeCacheLocked(func(k cacheKey) bool {
		return k.installationID == installationID
	})
	b.mu.Unlock()
	cancelAll(cancels)
}

// Execute validates admission, handle bindings, policy allowlist, and credential
// freshness, injects the managed credential in the host, executes a single
// non-redirecting pinned HTTPS request, and returns a bounded, scrubbed response.
func (b *Broker) Execute(
	ctx context.Context,
	invocation contract.Context,
	installationID string,
	processRun string,
	req credentialhttp.Request,
) (credentialhttp.Response, error) {
	if ctx == nil || !req.Valid() || installationID == "" {
		return credentialhttp.Response{}, ErrInvalidCall
	}
	b.mu.Lock()
	if !b.enabled || b.guard == nil {
		b.mu.Unlock()
		return credentialhttp.Response{}, ErrDisabled
	}
	g := b.guard
	provider := b.provider
	b.mu.Unlock()
	if provider == nil {
		return credentialhttp.Response{}, ErrDisabled
	}

	var response credentialhttp.Response
	err := g.Invoke(ctx, invocation, func(guardCtx context.Context) error {
		act, entry, err := b.admitHandle(invocation, installationID, processRun, req)
		if err != nil {
			b.logSafe("httpbroker denied ext=%s invocation=%s reason=%s", invocation.Extension, invocation.Invocation, safeErrorTag(err))
			return err
		}
		rule, err := act.policy.MatchRequest(req, entry.binding.CredentialKey())
		if err != nil {
			b.logSafe("httpbroker policy denied ext=%s invocation=%s origin=%s method=%s reason=%s",
				invocation.Extension, invocation.Invocation, req.Origin(), req.Method(), safeErrorTag(err))
			return fmt.Errorf("%w: %w", ErrPolicyDenied, err)
		}

		reqCtx, cancelReq := context.WithTimeout(guardCtx, req.Timeout())
		stopHandle := context.AfterFunc(entry.lifetime, cancelReq)
		defer stopHandle()
		defer cancelReq()

		secret, priorSecret, err := b.resolveFreshCredential(reqCtx, provider, entry.binding)
		if err != nil {
			b.logSafeWithSecrets([]string{priorSecret}, "httpbroker credential unavailable ext=%s invocation=%s origin=%s reason=%s",
				invocation.Extension, invocation.Invocation, rule.Origin(), safeErrorTag(err))
			return err
		}
		secretsToScrub := []string{secret.value}
		if priorSecret != "" && priorSecret != secret.value {
			secretsToScrub = append(secretsToScrub, priorSecret)
		}

		if err := b.checkHandleLive(entry, invocation.Generation); err != nil {
			return err
		}

		resp, err := b.roundTripPinned(reqCtx, entry, invocation.Generation, act.policy, rule, req, secret.value, secretsToScrub)
		if err != nil {
			b.logSafeWithSecrets(secretsToScrub, "httpbroker request failed ext=%s invocation=%s origin=%s method=%s reason=%s",
				invocation.Extension, invocation.Invocation, rule.Origin(), req.Method(), safeErrorTag(err))
			return err
		}

		if err := b.checkHandleLive(entry, invocation.Generation); err != nil {
			return err
		}
		response = resp
		b.logSafeWithSecrets(secretsToScrub, "httpbroker request completed ext=%s invocation=%s origin=%s method=%s status=%d",
			invocation.Extension, invocation.Invocation, rule.Origin(), req.Method(), resp.Status())
		return nil
	})
	if err != nil {
		return credentialhttp.Response{}, err
	}
	return response, nil
}

func (b *Broker) admitHandle(
	invocation contract.Context,
	installationID string,
	processRun string,
	req credentialhttp.Request,
) (*extensionActivation, *handleEntry, error) {
	now := b.clock()
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.enabled {
		return nil, nil, ErrDisabled
	}
	act := b.active[invocation.Extension]
	if act == nil {
		return nil, nil, ErrDisabled
	}
	if act.installationID != installationID {
		return nil, nil, ErrHandleInvalid
	}
	if act.generation != invocation.Generation {
		return nil, nil, ErrStaleGeneration
	}
	if act.processRun != "" && act.processRun != processRun {
		return nil, nil, ErrStaleGeneration
	}
	entry := b.handles[req.HandleID()]
	if entry == nil {
		return nil, nil, ErrHandleInvalid
	}
	if entry.revoked {
		delete(b.handles, req.HandleID())
		return nil, nil, ErrHandleRevoked
	}
	if entry.binding.Expired(now) {
		entry.revoked = true
		delete(b.handles, req.HandleID())
		entry.cancel()
		return nil, nil, ErrHandleExpired
	}
	if entry.binding.Generation() != act.generation {
		return nil, nil, ErrStaleGeneration
	}
	if !entry.binding.MatchesCaller(invocation.Extension, installationID, invocation.Generation, processRun, req.Origin()) {
		return nil, nil, ErrHandleInvalid
	}
	return act, entry, nil
}

func (b *Broker) checkHandleLive(entry *handleEntry, gen contract.Generation) error {
	now := b.clock()
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.enabled {
		return ErrDisabled
	}
	live := b.handles[entry.binding.HandleID()]
	if live != entry || entry.revoked {
		return ErrHandleRevoked
	}
	if entry.binding.Expired(now) {
		entry.revoked = true
		delete(b.handles, entry.binding.HandleID())
		entry.cancel()
		return ErrHandleExpired
	}
	act := b.active[entry.binding.Extension()]
	if act == nil || act.generation != gen || entry.binding.Generation() != gen {
		return ErrStaleGeneration
	}
	return nil
}

func (b *Broker) resolveFreshCredential(
	ctx context.Context,
	provider CredentialProvider,
	binding credentialhttp.HandleBinding,
) (Credential, string, error) {
	key := cacheKey{
		installationID: binding.InstallationID(),
		origin:         binding.Origin(),
		accountID:      binding.AccountID(),
		credentialKey:  binding.CredentialKey(),
	}
	now := b.clock()
	b.mu.Lock()
	cached, hasCached := b.cache[key]
	b.mu.Unlock()

	if hasCached && !cached.Expired(now) {
		return cached, "", nil
	}

	lookup := CredentialLookup{
		extension:      binding.Extension(),
		installationID: binding.InstallationID(),
		origin:         binding.Origin(),
		accountID:      binding.AccountID(),
		credentialKey:  binding.CredentialKey(),
		refresh:        hasCached,
	}

	priorSecret := ""
	if hasCached {
		priorSecret = cached.value
	}

	cred, err := provider.ResolveCredential(ctx, lookup)
	if err != nil {
		b.evictCacheKey(key)
		if lookup.refresh {
			return Credential{}, priorSecret, ErrCredentialRefreshFailed
		}
		return Credential{}, priorSecret, ErrCredentialExpired
	}

	// If an initial non-refresh lookup returned an expired credential, attempt one explicit refresh.
	if cred.Expired(b.clock()) && !lookup.refresh {
		if cred.value != "" {
			priorSecret = cred.value
		}
		lookup.refresh = true
		refreshed, refreshErr := provider.ResolveCredential(ctx, lookup)
		if refreshErr != nil {
			b.evictCacheKey(key)
			return Credential{}, priorSecret, ErrCredentialRefreshFailed
		}
		cred = refreshed
	}

	// Fail closed: never return or cache an empty or still-expired credential.
	if cred.Expired(b.clock()) {
		b.evictCacheKey(key)
		if lookup.refresh {
			return Credential{}, priorSecret, ErrCredentialRefreshFailed
		}
		return Credential{}, priorSecret, ErrCredentialExpired
	}

	b.mu.Lock()
	if b.enabled {
		if b.cache == nil {
			b.cache = make(map[cacheKey]Credential)
		}
		b.cache[key] = cred
	}
	b.mu.Unlock()
	return cred, priorSecret, nil
}

func (b *Broker) evictCacheKey(key cacheKey) {
	b.mu.Lock()
	delete(b.cache, key)
	b.mu.Unlock()
}

func (b *Broker) roundTripPinned(
	ctx context.Context,
	entry *handleEntry,
	gen contract.Generation,
	policy credentialhttp.Policy,
	rule credentialhttp.Rule,
	req credentialhttp.Request,
	secretValue string,
	secretsToScrub []string,
) (credentialhttp.Response, error) {
	outReq, err := buildUpstreamRequest(ctx, rule, req, secretValue)
	if err != nil {
		return credentialhttp.Response{}, ErrInvalidCall
	}

	approvedHost := rule.Host()
	approvedPort := rule.Port()

	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if b.tlsConfig != nil {
		tlsCfg = b.tlsConfig.Clone()
		if tlsCfg.MinVersion == 0 {
			tlsCfg.MinVersion = tls.VersionTLS12
		}
	}
	tlsCfg.ServerName = approvedHost

	var dialErr error
	var dialErrMu sync.Mutex

	wireHeaderLimit := int64(policy.MaxResponseHeaderBytes()) + 4096
	tr := &http.Transport{
		Proxy:                  nil,
		DisableKeepAlives:      true,
		ForceAttemptHTTP2:      true,
		TLSClientConfig:        tlsCfg,
		ResponseHeaderTimeout:  req.Timeout(),
		MaxResponseHeaderBytes: wireHeaderLimit,
		DialContext: func(dialCtx context.Context, network, addr string) (net.Conn, error) {
			if network != "tcp" && network != "tcp4" && network != "tcp6" {
				dialErrMu.Lock()
				dialErr = ErrAddressRefused
				dialErrMu.Unlock()
				return nil, ErrAddressRefused
			}
			h, p, splitErr := net.SplitHostPort(addr)
			if splitErr != nil || !strings.EqualFold(h, approvedHost) || p != approvedPort {
				dialErrMu.Lock()
				dialErr = ErrAddressRefused
				dialErrMu.Unlock()
				return nil, ErrAddressRefused
			}
			if err := b.checkHandleLive(entry, gen); err != nil {
				dialErrMu.Lock()
				dialErr = err
				dialErrMu.Unlock()
				return nil, err
			}
			conn, err := b.proxy.DialPinned(dialCtx, approvedHost, approvedPort)
			if err != nil {
				if errors.Is(err, egress.ErrBrokerAddressRefused) {
					dialErrMu.Lock()
					dialErr = ErrAddressRefused
					dialErrMu.Unlock()
					return nil, ErrAddressRefused
				}
				return nil, err
			}
			return conn, nil
		},
	}
	defer tr.CloseIdleConnections()

	// RoundTrip never follows redirects; credentials can never be forwarded to a second hop.
	resp, err := tr.RoundTrip(outReq)
	if err != nil {
		dialErrMu.Lock()
		captured := dialErr
		dialErrMu.Unlock()
		if captured != nil {
			return credentialhttp.Response{}, captured
		}
		if liveErr := b.checkHandleLive(entry, gen); liveErr != nil {
			return credentialhttp.Response{}, liveErr
		}
		if errors.Is(err, egress.ErrBrokerAddressRefused) {
			return credentialhttp.Response{}, ErrAddressRefused
		}
		if isHeaderLimitError(err) {
			return credentialhttp.Response{}, ErrResponseHeadersTooLarge
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return credentialhttp.Response{}, context.DeadlineExceeded
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return credentialhttp.Response{}, context.Canceled
		}
		return credentialhttp.Response{}, ErrUpstreamFailed
	}
	defer resp.Body.Close()

	if isRedirectResponse(resp) {
		return credentialhttp.Response{}, ErrRedirectRefused
	}

	variants := buildSecretVariants(secretsToScrub)
	sanitizedHeaders, err := boundAndScrubResponseHeaders(resp.Header, policy, rule.Credential(), variants)
	if err != nil {
		return credentialhttp.Response{}, err
	}

	maxBody := policy.MaxResponseBodyBytes()
	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBody)+1))
	if err != nil {
		if liveErr := b.checkHandleLive(entry, gen); liveErr != nil {
			return credentialhttp.Response{}, liveErr
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return credentialhttp.Response{}, context.DeadlineExceeded
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return credentialhttp.Response{}, context.Canceled
		}
		return credentialhttp.Response{}, ErrUpstreamFailed
	}
	if len(rawBody) > maxBody {
		return credentialhttp.Response{}, ErrResponseBodyTooLarge
	}

	scrubbedBody := scrubBytes(rawBody, variants)
	return credentialhttp.NewResponse(resp.StatusCode, sanitizedHeaders, scrubbedBody)
}

func buildUpstreamRequest(
	ctx context.Context,
	rule credentialhttp.Rule,
	req credentialhttp.Request,
	secretValue string,
) (*http.Request, error) {
	hostHeader := rule.Host()
	if rule.Port() != "443" {
		hostHeader = net.JoinHostPort(rule.Host(), rule.Port())
	}
	rawQuery := req.RawQuery()
	field := rule.Credential()
	if field.Location() == credentialhttp.LocationQuery {
		pair := url.QueryEscape(field.Name()) + "=" + url.QueryEscape(field.Prefix()+secretValue)
		if rawQuery == "" {
			rawQuery = pair
		} else {
			rawQuery = rawQuery + "&" + pair
		}
	}
	target := &url.URL{
		Scheme:   "https",
		Host:     hostHeader,
		Path:     req.Path(),
		RawQuery: rawQuery,
	}
	var bodyReader io.Reader
	if body := req.Body(); len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	outReq, err := http.NewRequestWithContext(ctx, req.Method(), target.String(), bodyReader)
	if err != nil {
		return nil, err
	}
	for k, vals := range req.Headers() {
		for _, v := range vals {
			outReq.Header.Add(k, v)
		}
	}
	if field.Location() == credentialhttp.LocationHeader {
		outReq.Header.Set(field.Name(), field.Prefix()+secretValue)
	}
	return outReq, nil
}

func isRedirectResponse(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	if resp.StatusCode == http.StatusNotModified && resp.Header.Get("Location") == "" {
		return false
	}
	return resp.StatusCode >= 300 && resp.StatusCode <= 399
}

func isHeaderLimitError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "response headers") && (strings.Contains(msg, "too large") || strings.Contains(msg, "exceed"))
}

func boundAndScrubResponseHeaders(
	src http.Header,
	policy credentialhttp.Policy,
	credField credentialhttp.CredentialField,
	variants []string,
) (http.Header, error) {
	maxCount := policy.MaxResponseHeaderCount()
	maxBytes := policy.MaxResponseHeaderBytes()
	out := make(http.Header, len(src))
	totalCount := 0
	totalBytes := 0
	for k, vals := range src {
		lower := strings.ToLower(k)
		strip := slices.Contains(strippedResponseHeaders, lower) ||
			(credField.Location() == credentialhttp.LocationHeader && strings.EqualFold(k, credField.Name()))
		for _, v := range vals {
			totalCount++
			totalBytes += len(k) + len(v)
			if totalCount > maxCount || totalBytes > maxBytes {
				return nil, ErrResponseHeadersTooLarge
			}
			if !strip {
				out.Add(scrubString(k, variants), scrubString(v, variants))
			}
		}
	}
	return out, nil
}

func buildSecretVariants(secrets []string) []string {
	seen := make(map[string]struct{})
	add := func(s string) {
		if s == "" {
			return
		}
		seen[s] = struct{}{}
	}
	for _, s := range secrets {
		if s == "" {
			continue
		}
		add(s)
		add(url.QueryEscape(s))
		add(url.PathEscape(s))
		add(base64.StdEncoding.EncodeToString([]byte(s)))
		add(base64.RawStdEncoding.EncodeToString([]byte(s)))
		add(base64.URLEncoding.EncodeToString([]byte(s)))
		add(base64.RawURLEncoding.EncodeToString([]byte(s)))
	}
	out := make([]string, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

func scrubString(input string, variants []string) string {
	out := input
	for _, v := range variants {
		if strings.Contains(out, v) {
			out = strings.ReplaceAll(out, v, redactedToken)
		}
	}
	return out
}

func scrubBytes(input []byte, variants []string) []byte {
	out := bytes.Clone(input)
	replacement := []byte(redactedToken)
	for _, v := range variants {
		needle := []byte(v)
		if bytes.Contains(out, needle) {
			out = bytes.ReplaceAll(out, needle, replacement)
		}
	}
	return out
}

func safeErrorTag(err error) string {
	switch {
	case errors.Is(err, ErrDisabled):
		return "disabled"
	case errors.Is(err, ErrHandleInvalid):
		return "handle_invalid"
	case errors.Is(err, ErrHandleExpired):
		return "handle_expired"
	case errors.Is(err, ErrHandleRevoked):
		return "handle_revoked"
	case errors.Is(err, ErrStaleGeneration):
		return "stale_generation"
	case errors.Is(err, credentialhttp.ErrOriginNotAllowed):
		return "origin_denied"
	case errors.Is(err, credentialhttp.ErrMethodNotAllowed):
		return "method_denied"
	case errors.Is(err, credentialhttp.ErrPathNotAllowed):
		return "path_denied"
	case errors.Is(err, credentialhttp.ErrCredentialFieldCollision):
		return "credential_field_collision"
	case errors.Is(err, ErrPolicyDenied):
		return "policy_denied"
	case errors.Is(err, ErrCredentialRefreshFailed):
		return "refresh_failed"
	case errors.Is(err, ErrCredentialExpired):
		return "credential_expired"
	case errors.Is(err, ErrRedirectRefused):
		return "redirect_refused"
	case errors.Is(err, ErrAddressRefused):
		return "address_refused"
	case errors.Is(err, ErrResponseHeadersTooLarge):
		return "response_headers_too_large"
	case errors.Is(err, ErrResponseBodyTooLarge):
		return "response_body_too_large"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "upstream_failed"
	}
}

func (b *Broker) logSafe(format string, args ...any) {
	b.logSafeWithSecrets(nil, format, args...)
}

func (b *Broker) logSafeWithSecrets(secrets []string, format string, args ...any) {
	if b.logf == nil {
		return
	}
	msg := fmt.Sprintf(format, args...)
	if len(secrets) > 0 {
		msg = scrubString(msg, buildSecretVariants(secrets))
	}
	b.logf("%s", msg)
}

func (b *Broker) clock() time.Time {
	if b.now != nil {
		return b.now().UTC()
	}
	return time.Now().UTC()
}

func (b *Broker) newHandleIDLocked() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	b.handleSeq++
	return fmt.Sprintf("credhandle-%d-%s", b.handleSeq, hex.EncodeToString(buf[:])), nil
}

func (b *Broker) revokeAllLocked() []context.CancelFunc {
	cancels := make([]context.CancelFunc, 0, len(b.handles))
	for id, h := range b.handles {
		h.revoked = true
		cancels = append(cancels, h.cancel)
		delete(b.handles, id)
	}
	return cancels
}

func (b *Broker) revokeHandlesLocked(match func(*handleEntry) bool) []context.CancelFunc {
	var cancels []context.CancelFunc
	for id, h := range b.handles {
		if match(h) {
			h.revoked = true
			cancels = append(cancels, h.cancel)
			delete(b.handles, id)
		}
	}
	return cancels
}

func (b *Broker) purgeCacheLocked(match func(cacheKey) bool) {
	for k := range b.cache {
		if match(k) {
			delete(b.cache, k)
		}
	}
}

func cancelAll(cancels []context.CancelFunc) {
	for _, cancel := range cancels {
		cancel()
	}
}
