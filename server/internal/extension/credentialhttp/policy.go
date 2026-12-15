// Package credentialhttp defines the opt-in allowlist policy, credential
// injection placement, handle binding metadata, and bounded request/response
// types for the host-managed credential HTTP broker. It performs no I/O and
// never holds secret values.
//
//persona:layer library
package credentialhttp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/extension/hostmodule"
)

// Host-module identity and hard safety bounds enforced by the host boundary.
const (
	HostModuleName      = "credential_http"
	HostModuleNamespace = "credential_http"
	HostModuleVersion   = 1
	MethodRequest       = "credential_http.request"
	PermissionUse       = "credential_http.use"

	LocationHeader = "header"
	LocationQuery  = "query"

	MinHandleTTL     = time.Second
	DefaultHandleTTL = 5 * time.Minute
	MaxHandleTTL     = 15 * time.Minute

	MaxRulesPerPolicy        = 32
	MaxMethodsPerRule        = 8
	MaxPathsPerRule          = 32
	MaxRequestBodyBytes      = 1 << 20
	MaxResponseBodyBytes     = 2 << 20
	HardMaxResponseBodyBytes = 4 << 20
	MaxResponseHeaderBytes   = 32 << 10
	MaxResponseHeaderCount   = 64
	MaxRequestHeaderBytes    = 16 << 10
	MaxRequestHeaderCount    = 32
	MinTimeout               = 100 * time.Millisecond
	DefaultTimeout           = 30 * time.Second
	MaxTimeout               = 60 * time.Second

	MaxIDLen            = 32
	MaxTokenLen         = 128
	MaxCredentialKeyLen = 64
	MaxHeaderNameLen    = 64
	MaxPrefixLen        = 32
	MaxPathLen          = 1024
	MaxURLLen           = 4096
)

var (
	// ErrInvalidPolicy means a credential HTTP policy failed strict validation.
	ErrInvalidPolicy = errors.New("credentialhttp: invalid policy")
	// ErrNodeSafeForbidden means a policy or caller attempted to enable NodeSafe execution.
	ErrNodeSafeForbidden = errors.New("credentialhttp: hub-side only; NodeSafe is forbidden")
	// ErrOriginNotAllowed means no policy rule explicitly allows the request origin.
	ErrOriginNotAllowed = errors.New("credentialhttp: origin is not in allowlist")
	// ErrMethodNotAllowed means the HTTP method is not allowed for the target origin.
	ErrMethodNotAllowed = errors.New("credentialhttp: method is not in allowlist")
	// ErrPathNotAllowed means the request path is not allowed for the target origin and method.
	ErrPathNotAllowed = errors.New("credentialhttp: path is not in allowlist")
	// ErrInvalidRequest means a guest HTTP broker request is malformed or exceeds bounds.
	ErrInvalidRequest = errors.New("credentialhttp: invalid broker request")
	// ErrCredentialFieldCollision means guest input attempted to set a host-managed credential field.
	ErrCredentialFieldCollision = errors.New("credentialhttp: guest request cannot supply managed credential field")
	// ErrInvalidHandle means handle binding metadata is incomplete or violates bounds.
	ErrInvalidHandle = errors.New("credentialhttp: invalid credential handle binding")
)

var allowedMethods = []string{
	http.MethodGet,
	http.MethodHead,
	http.MethodPost,
	http.MethodPut,
	http.MethodPatch,
	http.MethodDelete,
}

// forbiddenCredentialHeaders are transport, routing, or proxy headers that no
// credential rule may overwrite.
var forbiddenCredentialHeaders = []string{
	"connection",
	"content-length",
	"content-type",
	"forwarded",
	"host",
	"keep-alive",
	"origin",
	"proxy-authorization",
	"proxy-connection",
	"te",
	"trailer",
	"transfer-encoding",
	"upgrade",
	"x-forwarded-for",
	"x-forwarded-host",
	"x-forwarded-proto",
}

// forbiddenGuestHeaders are transport or proxy headers that guest requests
// cannot pass through the credential HTTP broker.
var forbiddenGuestHeaders = []string{
	"connection",
	"content-length",
	"forwarded",
	"host",
	"keep-alive",
	"proxy-authorization",
	"proxy-connection",
	"te",
	"trailer",
	"transfer-encoding",
	"upgrade",
	"x-forwarded-for",
	"x-forwarded-host",
	"x-forwarded-proto",
}

// CredentialField declares where the host injects a managed credential value.
// It carries only placement metadata, never secret material.
type CredentialField struct {
	key      string
	location string
	name     string
	prefix   string
}

// NewCredentialField validates and constructs a host credential injection field.
func NewCredentialField(key, location, name, prefix string) (CredentialField, error) {
	if !validCredentialKey(key) {
		return CredentialField{}, fmt.Errorf("%w: invalid credential key", ErrInvalidPolicy)
	}
	if len(prefix) > MaxPrefixLen || hasControlChars(prefix) {
		return CredentialField{}, fmt.Errorf("%w: invalid credential prefix", ErrInvalidPolicy)
	}
	switch location {
	case LocationHeader:
		if !validHeaderName(name) {
			return CredentialField{}, fmt.Errorf("%w: invalid credential header name", ErrInvalidPolicy)
		}
		if slices.Contains(forbiddenCredentialHeaders, strings.ToLower(name)) {
			return CredentialField{}, fmt.Errorf("%w: credential header %q is reserved", ErrInvalidPolicy, name)
		}
		name = http.CanonicalHeaderKey(name)
	case LocationQuery:
		if !validQueryName(name) {
			return CredentialField{}, fmt.Errorf("%w: invalid credential query field name", ErrInvalidPolicy)
		}
		if strings.ContainsAny(prefix, " \t\r\n") {
			return CredentialField{}, fmt.Errorf("%w: invalid query credential prefix", ErrInvalidPolicy)
		}
	default:
		return CredentialField{}, fmt.Errorf("%w: credential location must be %q or %q", ErrInvalidPolicy, LocationHeader, LocationQuery)
	}
	return CredentialField{
		key:      key,
		location: location,
		name:     name,
		prefix:   prefix,
	}, nil
}

// Key returns the managed credential key identifier.
func (c CredentialField) Key() string { return c.key }

// Location returns "header" or "query".
func (c CredentialField) Location() string { return c.location }

// Name returns the canonical header name or query parameter name.
func (c CredentialField) Name() string { return c.name }

// Prefix returns the optional static prefix prepended before the secret value.
func (c CredentialField) Prefix() string { return c.prefix }

// Valid reports whether c was constructed with valid placement metadata.
func (c CredentialField) Valid() bool {
	_, err := NewCredentialField(c.key, c.location, c.name, c.prefix)
	return err == nil
}

// Rule explicitly allows credential injection for one exact HTTPS origin,
// method set, path set, and credential field.
type Rule struct {
	origin     string
	host       string
	port       string
	methods    []string
	paths      []string
	credential CredentialField
}

// NewRule validates and builds one explicit allowlist rule.
func NewRule(origin string, methods, paths []string, credential CredentialField) (Rule, error) {
	canon, host, port, err := CanonicalOrigin(origin)
	if err != nil {
		return Rule{}, fmt.Errorf("%w: %v", ErrInvalidPolicy, err)
	}
	if !credential.Valid() {
		return Rule{}, fmt.Errorf("%w: invalid credential field", ErrInvalidPolicy)
	}
	if len(methods) == 0 || len(methods) > MaxMethodsPerRule {
		return Rule{}, fmt.Errorf("%w: methods must list 1 to %d HTTP methods", ErrInvalidPolicy, MaxMethodsPerRule)
	}
	cleanMethods := make([]string, 0, len(methods))
	for _, m := range methods {
		if !slices.Contains(allowedMethods, m) {
			return Rule{}, fmt.Errorf("%w: unsupported HTTP method %q", ErrInvalidPolicy, m)
		}
		if slices.Contains(cleanMethods, m) {
			return Rule{}, fmt.Errorf("%w: duplicate HTTP method %q", ErrInvalidPolicy, m)
		}
		cleanMethods = append(cleanMethods, m)
	}
	if len(paths) == 0 || len(paths) > MaxPathsPerRule {
		return Rule{}, fmt.Errorf("%w: paths must list 1 to %d path patterns", ErrInvalidPolicy, MaxPathsPerRule)
	}
	cleanPaths := make([]string, 0, len(paths))
	for _, p := range paths {
		if err := validatePathPattern(p); err != nil {
			return Rule{}, fmt.Errorf("%w: %v", ErrInvalidPolicy, err)
		}
		if slices.Contains(cleanPaths, p) {
			return Rule{}, fmt.Errorf("%w: duplicate path pattern %q", ErrInvalidPolicy, p)
		}
		cleanPaths = append(cleanPaths, p)
	}
	return Rule{
		origin:     canon,
		host:       host,
		port:       port,
		methods:    cleanMethods,
		paths:      cleanPaths,
		credential: credential,
	}, nil
}

// Origin returns the canonical HTTPS origin ("https://host" or "https://host:port").
func (r Rule) Origin() string { return r.origin }

// Host returns the canonical lowercase hostname.
func (r Rule) Host() string { return r.host }

// Port returns the canonical decimal TCP port ("443" when omitted).
func (r Rule) Port() string { return r.port }

// Methods returns a copy of the allowed HTTP methods.
func (r Rule) Methods() []string { return slices.Clone(r.methods) }

// Paths returns a copy of the allowed path patterns.
func (r Rule) Paths() []string { return slices.Clone(r.paths) }

// Credential returns the host credential injection placement for this rule.
func (r Rule) Credential() CredentialField { return r.credential }

// MatchesMethod reports whether method is explicitly listed by r.
func (r Rule) MatchesMethod(method string) bool {
	return slices.Contains(r.methods, method)
}

// MatchesPath reports whether cleaned requestPath matches one of r's explicit paths.
func (r Rule) MatchesPath(requestPath string) bool {
	if err := validateRequestPath(requestPath, requestPath); err != nil {
		return false
	}
	for _, pat := range r.paths {
		if matchPathPattern(pat, requestPath) {
			return true
		}
	}
	return false
}

// Policy is the validated, hub-only allowlist policy for one extension.
// Zero values are invalid and fail closed.
type Policy struct {
	id                     string
	nodeSafe               bool
	rules                  []Rule
	maxResponseBodyBytes   int
	maxResponseHeaderBytes int
	maxResponseHeaderCount int
}

// NewPolicy constructs a hub-side-only allowlist policy with default response bounds.
func NewPolicy(id string, rules []Rule) (Policy, error) {
	if !validPolicyID(id) {
		return Policy{}, fmt.Errorf("%w: invalid policy id", ErrInvalidPolicy)
	}
	if len(rules) == 0 || len(rules) > MaxRulesPerPolicy {
		return Policy{}, fmt.Errorf("%w: policy must declare 1 to %d rules", ErrInvalidPolicy, MaxRulesPerPolicy)
	}
	cloned := make([]Rule, len(rules))
	for i, r := range rules {
		checked, err := NewRule(r.origin, r.methods, r.paths, r.credential)
		if err != nil {
			return Policy{}, err
		}
		cloned[i] = checked
	}
	return Policy{
		id:                     id,
		nodeSafe:               false,
		rules:                  cloned,
		maxResponseBodyBytes:   MaxResponseBodyBytes,
		maxResponseHeaderBytes: MaxResponseHeaderBytes,
		maxResponseHeaderCount: MaxResponseHeaderCount,
	}, nil
}

// WithResponseBounds returns a copy of p with tighter or equal response size limits.
func (p Policy) WithResponseBounds(maxBodyBytes, maxHeaderBytes, maxHeaderCount int) (Policy, error) {
	if err := p.Validate(); err != nil {
		return Policy{}, err
	}
	out := p
	out.rules = slices.Clone(p.rules)
	if maxBodyBytes != 0 {
		if maxBodyBytes < 1 || maxBodyBytes > HardMaxResponseBodyBytes {
			return Policy{}, fmt.Errorf("%w: max_response_body_bytes must be 1 to %d", ErrInvalidPolicy, HardMaxResponseBodyBytes)
		}
		out.maxResponseBodyBytes = maxBodyBytes
	}
	if maxHeaderBytes != 0 {
		if maxHeaderBytes < 256 || maxHeaderBytes > MaxResponseHeaderBytes {
			return Policy{}, fmt.Errorf("%w: max_response_header_bytes must be 256 to %d", ErrInvalidPolicy, MaxResponseHeaderBytes)
		}
		out.maxResponseHeaderBytes = maxHeaderBytes
	}
	if maxHeaderCount != 0 {
		if maxHeaderCount < 1 || maxHeaderCount > MaxResponseHeaderCount {
			return Policy{}, fmt.Errorf("%w: max_response_header_count must be 1 to %d", ErrInvalidPolicy, MaxResponseHeaderCount)
		}
		out.maxResponseHeaderCount = maxHeaderCount
	}
	return out, nil
}

// Validate re-checks every policy invariant, including the NodeSafe prohibition.
func (p Policy) Validate() error {
	if p.nodeSafe {
		return ErrNodeSafeForbidden
	}
	if !validPolicyID(p.id) || len(p.rules) == 0 || len(p.rules) > MaxRulesPerPolicy {
		return ErrInvalidPolicy
	}
	if p.maxResponseBodyBytes < 1 || p.maxResponseBodyBytes > HardMaxResponseBodyBytes ||
		p.maxResponseHeaderBytes < 256 || p.maxResponseHeaderBytes > MaxResponseHeaderBytes ||
		p.maxResponseHeaderCount < 1 || p.maxResponseHeaderCount > MaxResponseHeaderCount {
		return ErrInvalidPolicy
	}
	for _, r := range p.rules {
		if _, err := NewRule(r.origin, r.methods, r.paths, r.credential); err != nil {
			return err
		}
	}
	return nil
}

// ID returns the policy identifier.
func (p Policy) ID() string { return p.id }

// HubOnly always reports true; v1 credential HTTP brokering runs only in the hub.
func (p Policy) HubOnly() bool { return true }

// NodeSafe always reports false; node-side execution is explicitly forbidden.
func (p Policy) NodeSafe() bool { return false }

// Rules returns a defensive copy of the policy's allowlist rules.
func (p Policy) Rules() []Rule {
	out := make([]Rule, len(p.rules))
	for i, r := range p.rules {
		out[i] = Rule{
			origin:     r.origin,
			host:       r.host,
			port:       r.port,
			methods:    slices.Clone(r.methods),
			paths:      slices.Clone(r.paths),
			credential: r.credential,
		}
	}
	return out
}

// MaxResponseBodyBytes returns the bounded response body byte limit.
func (p Policy) MaxResponseBodyBytes() int { return p.maxResponseBodyBytes }

// MaxResponseHeaderBytes returns the bounded total response header byte limit.
func (p Policy) MaxResponseHeaderBytes() int { return p.maxResponseHeaderBytes }

// MaxResponseHeaderCount returns the bounded response header entry limit.
func (p Policy) MaxResponseHeaderCount() int { return p.maxResponseHeaderCount }

// AllowsOriginCredential reports whether at least one rule in p binds origin and credentialKey.
func (p Policy) AllowsOriginCredential(origin, credentialKey string) bool {
	canon, _, _, err := CanonicalOrigin(origin)
	if err != nil {
		return false
	}
	for _, r := range p.rules {
		if r.origin == canon && r.credential.key == credentialKey {
			return true
		}
	}
	return false
}

// MatchRequest finds the explicit rule permitting req for credentialKey and
// refuses any guest request attempting to collide with the managed credential field.
func (p Policy) MatchRequest(req Request, credentialKey string) (Rule, error) {
	if err := p.Validate(); err != nil {
		return Rule{}, err
	}
	if !req.Valid() {
		return Rule{}, ErrInvalidRequest
	}
	originSeen := false
	methodSeen := false
	for _, r := range p.rules {
		if r.origin != req.origin {
			continue
		}
		originSeen = true
		if !r.MatchesMethod(req.method) {
			continue
		}
		methodSeen = true
		if !r.MatchesPath(req.path) {
			continue
		}
		if credentialKey != "" && r.credential.key != credentialKey {
			continue
		}
		if err := checkNoCredentialCollision(req, r.credential); err != nil {
			return Rule{}, err
		}
		return r, nil
	}
	switch {
	case !originSeen:
		return Rule{}, ErrOriginNotAllowed
	case !methodSeen:
		return Rule{}, ErrMethodNotAllowed
	default:
		return Rule{}, ErrPathNotAllowed
	}
}

type policyWire struct {
	ID                     string     `json:"id"`
	NodeSafe               bool       `json:"node_safe,omitempty"`
	Rules                  []ruleWire `json:"rules"`
	MaxResponseBodyBytes   int        `json:"max_response_body_bytes,omitempty"`
	MaxResponseHeaderBytes int        `json:"max_response_header_bytes,omitempty"`
	MaxResponseHeaderCount int        `json:"max_response_header_count,omitempty"`
}

type ruleWire struct {
	Origin     string              `json:"origin"`
	Methods    []string            `json:"methods"`
	Paths      []string            `json:"paths"`
	Credential credentialFieldWire `json:"credential"`
}

type credentialFieldWire struct {
	Key      string `json:"key"`
	Location string `json:"location"`
	Name     string `json:"name"`
	Prefix   string `json:"prefix,omitempty"`
}

// ParsePolicy strictly decodes and validates a JSON policy document.
// Any unknown field or node_safe=true fails closed.
func ParsePolicy(raw []byte) (Policy, error) {
	var in policyWire
	if err := decodeStrictJSON(raw, &in); err != nil {
		return Policy{}, fmt.Errorf("%w: %v", ErrInvalidPolicy, err)
	}
	if in.NodeSafe {
		return Policy{}, ErrNodeSafeForbidden
	}
	rules := make([]Rule, 0, len(in.Rules))
	for _, rw := range in.Rules {
		cf, err := NewCredentialField(rw.Credential.Key, rw.Credential.Location, rw.Credential.Name, rw.Credential.Prefix)
		if err != nil {
			return Policy{}, err
		}
		r, err := NewRule(rw.Origin, rw.Methods, rw.Paths, cf)
		if err != nil {
			return Policy{}, err
		}
		rules = append(rules, r)
	}
	p, err := NewPolicy(in.ID, rules)
	if err != nil {
		return Policy{}, err
	}
	return p.WithResponseBounds(in.MaxResponseBodyBytes, in.MaxResponseHeaderBytes, in.MaxResponseHeaderCount)
}

// MarshalJSON encodes p into the canonical JSON schema shape.
func (p Policy) MarshalJSON() ([]byte, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	rules := make([]ruleWire, len(p.rules))
	for i, r := range p.rules {
		rules[i] = ruleWire{
			Origin:  r.origin,
			Methods: slices.Clone(r.methods),
			Paths:   slices.Clone(r.paths),
			Credential: credentialFieldWire{
				Key:      r.credential.key,
				Location: r.credential.location,
				Name:     r.credential.name,
				Prefix:   r.credential.prefix,
			},
		}
	}
	return json.Marshal(policyWire{
		ID:                     p.id,
		NodeSafe:               false,
		Rules:                  rules,
		MaxResponseBodyBytes:   p.maxResponseBodyBytes,
		MaxResponseHeaderBytes: p.maxResponseHeaderBytes,
		MaxResponseHeaderCount: p.maxResponseHeaderCount,
	})
}

// UnmarshalJSON decodes a policy strictly.
func (p *Policy) UnmarshalJSON(raw []byte) error {
	parsed, err := ParsePolicy(raw)
	if err != nil {
		return err
	}
	*p = parsed
	return nil
}

// HandleBinding captures the host-verified authority bound to one opaque
// credential handle: installation, exact origin, account, process generation,
// and short TTL. It never holds secret material.
type HandleBinding struct {
	handleID       string
	extension      hostmodule.ExtensionID
	installationID string
	origin         string
	accountID      string
	generation     hostmodule.Generation
	processRun     string
	credentialKey  string
	issuedAt       time.Time
	expiresAt      time.Time
}

// NewHandleBinding validates and constructs one immutable handle binding.
func NewHandleBinding(
	handleID string,
	extension hostmodule.ExtensionID,
	installationID string,
	origin string,
	accountID string,
	generation hostmodule.Generation,
	processRun string,
	credentialKey string,
	issuedAt time.Time,
	expiresAt time.Time,
) (HandleBinding, error) {
	if !boundedToken(handleID, MaxTokenLen, "._:-") {
		return HandleBinding{}, fmt.Errorf("%w: invalid handle id", ErrInvalidHandle)
	}
	if !extension.Valid() {
		return HandleBinding{}, fmt.Errorf("%w: invalid extension id", ErrInvalidHandle)
	}
	if !boundedToken(installationID, MaxTokenLen, "._:-") {
		return HandleBinding{}, fmt.Errorf("%w: invalid installation id", ErrInvalidHandle)
	}
	canonOrigin, _, _, err := CanonicalOrigin(origin)
	if err != nil {
		return HandleBinding{}, fmt.Errorf("%w: %v", ErrInvalidHandle, err)
	}
	if !boundedToken(accountID, MaxTokenLen, "._:@-") {
		return HandleBinding{}, fmt.Errorf("%w: invalid account id", ErrInvalidHandle)
	}
	if !generation.Valid() {
		return HandleBinding{}, fmt.Errorf("%w: generation must be nonzero", ErrInvalidHandle)
	}
	if processRun != "" && !boundedToken(processRun, MaxTokenLen, "._:-") {
		return HandleBinding{}, fmt.Errorf("%w: invalid process run", ErrInvalidHandle)
	}
	if !validCredentialKey(credentialKey) {
		return HandleBinding{}, fmt.Errorf("%w: invalid credential key", ErrInvalidHandle)
	}
	if issuedAt.IsZero() || expiresAt.IsZero() {
		return HandleBinding{}, fmt.Errorf("%w: issued_at and expires_at are required", ErrInvalidHandle)
	}
	ttl := expiresAt.Sub(issuedAt)
	if ttl < MinHandleTTL || ttl > MaxHandleTTL {
		return HandleBinding{}, fmt.Errorf("%w: handle TTL must be between %s and %s", ErrInvalidHandle, MinHandleTTL, MaxHandleTTL)
	}
	return HandleBinding{
		handleID:       handleID,
		extension:      extension,
		installationID: installationID,
		origin:         canonOrigin,
		accountID:      accountID,
		generation:     generation,
		processRun:     processRun,
		credentialKey:  credentialKey,
		issuedAt:       issuedAt.UTC(),
		expiresAt:      expiresAt.UTC(),
	}, nil
}

// HandleID returns the opaque host-issued handle identifier.
func (h HandleBinding) HandleID() string { return h.handleID }

// Extension returns the bound extension ID.
func (h HandleBinding) Extension() hostmodule.ExtensionID { return h.extension }

// InstallationID returns the bound installation storage key.
func (h HandleBinding) InstallationID() string { return h.installationID }

// Origin returns the exact bound HTTPS origin.
func (h HandleBinding) Origin() string { return h.origin }

// AccountID returns the bound account identifier.
func (h HandleBinding) AccountID() string { return h.accountID }

// Generation returns the bound active hostmodule generation.
func (h HandleBinding) Generation() hostmodule.Generation { return h.generation }

// ProcessRun returns the optional bound process invocation run token.
func (h HandleBinding) ProcessRun() string { return h.processRun }

// CredentialKey returns the bound managed credential key name.
func (h HandleBinding) CredentialKey() string { return h.credentialKey }

// IssuedAt returns the UTC issuance timestamp.
func (h HandleBinding) IssuedAt() time.Time { return h.issuedAt }

// ExpiresAt returns the UTC expiration timestamp.
func (h HandleBinding) ExpiresAt() time.Time { return h.expiresAt }

// Expired reports whether now is at or past the handle's short TTL.
func (h HandleBinding) Expired(now time.Time) bool {
	return h.expiresAt.IsZero() || !now.Before(h.expiresAt)
}

// MatchesCaller verifies all host-supplied caller identity dimensions and the target origin.
func (h HandleBinding) MatchesCaller(ext hostmodule.ExtensionID, installationID string, gen hostmodule.Generation, processRun, origin string) bool {
	if h.handleID == "" || h.extension != ext || h.installationID != installationID || h.generation != gen || h.origin != origin {
		return false
	}
	if h.processRun != "" && h.processRun != processRun {
		return false
	}
	return true
}

// String formats safe non-secret binding metadata for diagnostics.
func (h HandleBinding) String() string {
	return fmt.Sprintf("handle(%s ext=%s origin=%s gen=%d)", h.handleID, h.extension, h.origin, h.generation)
}

// MarshalJSON encodes safe handle metadata matching HandleBinding in the schema.
func (h HandleBinding) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		HandleID       string `json:"handle_id"`
		InstallationID string `json:"installation_id"`
		Origin         string `json:"origin"`
		AccountID      string `json:"account_id"`
		Generation     uint64 `json:"generation"`
		CredentialKey  string `json:"credential_key"`
		ExpiresAt      string `json:"expires_at"`
	}{
		HandleID:       h.handleID,
		InstallationID: h.installationID,
		Origin:         h.origin,
		AccountID:      h.accountID,
		Generation:     uint64(h.generation),
		CredentialKey:  h.credentialKey,
		ExpiresAt:      h.expiresAt.UTC().Format(time.RFC3339),
	})
}

// Request is one validated guest HTTP request referencing an opaque credential handle.
type Request struct {
	handleID string
	rawURL   string
	origin   string
	host     string
	port     string
	path     string
	rawQuery string
	method   string
	headers  http.Header
	body     []byte
	timeout  time.Duration
}

// NewRequest validates and constructs a bounded broker request.
func NewRequest(handleID, method, rawURL string, headers http.Header, body []byte, timeout time.Duration) (Request, error) {
	if !boundedToken(handleID, MaxTokenLen, "._:-") {
		return Request{}, fmt.Errorf("%w: invalid handle_id", ErrInvalidRequest)
	}
	if !slices.Contains(allowedMethods, method) {
		return Request{}, fmt.Errorf("%w: unsupported method", ErrInvalidRequest)
	}
	if rawURL == "" || len(rawURL) > MaxURLLen || hasControlChars(rawURL) {
		return Request{}, fmt.Errorf("%w: invalid url", ErrInvalidRequest)
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.User != nil || u.Fragment != "" || strings.Contains(rawURL, "#") {
		return Request{}, fmt.Errorf("%w: invalid url structure", ErrInvalidRequest)
	}
	origin, host, port, err := canonicalOriginFromURL(u)
	if err != nil {
		return Request{}, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	rawPath := rawPathSegment(rawURL)
	if u.Path == "" {
		u.Path = "/"
	}
	if rawPath == "" {
		rawPath = "/"
	}
	if err := validateRequestPath(rawPath, u.Path); err != nil {
		return Request{}, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	if len(u.RawQuery) > MaxURLLen || hasControlChars(u.RawQuery) {
		return Request{}, fmt.Errorf("%w: invalid query", ErrInvalidRequest)
	}
	if len(body) > MaxRequestBodyBytes {
		return Request{}, fmt.Errorf("%w: request body exceeds %d bytes", ErrInvalidRequest, MaxRequestBodyBytes)
	}
	if method == http.MethodHead && len(body) > 0 {
		return Request{}, fmt.Errorf("%w: HEAD request cannot carry a body", ErrInvalidRequest)
	}
	cleanHeaders, err := validateGuestHeaders(headers)
	if err != nil {
		return Request{}, err
	}
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	if timeout < MinTimeout || timeout > MaxTimeout {
		return Request{}, fmt.Errorf("%w: timeout must be between %s and %s", ErrInvalidRequest, MinTimeout, MaxTimeout)
	}
	canonicalURL := origin + u.Path
	if u.RawQuery != "" {
		canonicalURL += "?" + u.RawQuery
	}
	return Request{
		handleID: handleID,
		rawURL:   canonicalURL,
		origin:   origin,
		host:     host,
		port:     port,
		path:     u.Path,
		rawQuery: u.RawQuery,
		method:   method,
		headers:  cleanHeaders,
		body:     bytes.Clone(body),
		timeout:  timeout,
	}, nil
}

// ParseRequestJSON strictly decodes a guest RPC BrokerRequestParams payload.
func ParseRequestJSON(raw []byte) (Request, error) {
	var in struct {
		HandleID   string            `json:"handle_id"`
		URL        string            `json:"url"`
		Method     string            `json:"method"`
		Headers    map[string]string `json:"headers,omitempty"`
		BodyBase64 string            `json:"body_base64,omitempty"`
		TimeoutMS  int               `json:"timeout_ms,omitempty"`
	}
	if err := decodeStrictJSON(raw, &in); err != nil {
		return Request{}, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	if in.TimeoutMS < 0 {
		return Request{}, fmt.Errorf("%w: negative timeout_ms", ErrInvalidRequest)
	}
	var body []byte
	if in.BodyBase64 != "" {
		if base64.StdEncoding.DecodedLen(len(in.BodyBase64)) > MaxRequestBodyBytes+3 {
			return Request{}, fmt.Errorf("%w: request body too large", ErrInvalidRequest)
		}
		var err error
		body, err = base64.StdEncoding.DecodeString(in.BodyBase64)
		if err != nil {
			return Request{}, fmt.Errorf("%w: invalid body_base64", ErrInvalidRequest)
		}
	}
	hdr := make(http.Header, len(in.Headers))
	for k, v := range in.Headers {
		hdr.Add(k, v)
	}
	return NewRequest(in.HandleID, in.Method, in.URL, hdr, body, time.Duration(in.TimeoutMS)*time.Millisecond)
}

// Valid reports whether r was validated through NewRequest.
func (r Request) Valid() bool {
	return r.handleID != "" && r.origin != "" && r.host != "" && r.port != "" && r.path != "" && r.method != ""
}

// HandleID returns the opaque credential handle identifier.
func (r Request) HandleID() string { return r.handleID }

// Method returns the uppercase HTTP method.
func (r Request) Method() string { return r.method }

// URL returns the canonicalized request URL without injected credentials.
func (r Request) URL() string { return r.rawURL }

// Origin returns the canonical HTTPS origin.
func (r Request) Origin() string { return r.origin }

// Host returns the canonical lowercase hostname.
func (r Request) Host() string { return r.host }

// Port returns the canonical TCP port.
func (r Request) Port() string { return r.port }

// Path returns the validated request path.
func (r Request) Path() string { return r.path }

// RawQuery returns the guest-supplied query string without injected credentials.
func (r Request) RawQuery() string { return r.rawQuery }

// Headers returns a defensive clone of the validated guest headers.
func (r Request) Headers() http.Header { return r.headers.Clone() }

// Body returns a defensive clone of the guest request body.
func (r Request) Body() []byte { return bytes.Clone(r.body) }

// Timeout returns the bounded per-request timeout.
func (r Request) Timeout() time.Duration { return r.timeout }

// Response is one bounded, scrubbed HTTP response returned to the guest.
type Response struct {
	status  int
	headers http.Header
	body    []byte
}

// NewResponse validates and constructs a bounded guest-visible HTTP response.
func NewResponse(status int, headers http.Header, body []byte) (Response, error) {
	if status < 100 || status > 599 {
		return Response{}, errors.New("credentialhttp: invalid HTTP status code")
	}
	cloned := make(http.Header, len(headers))
	for k, vs := range headers {
		cloned[k] = slices.Clone(vs)
	}
	return Response{
		status:  status,
		headers: cloned,
		body:    bytes.Clone(body),
	}, nil
}

// Status returns the upstream HTTP status code.
func (r Response) Status() int { return r.status }

// Headers returns a defensive copy of the sanitized upstream response headers.
func (r Response) Headers() http.Header { return r.headers.Clone() }

// Body returns a defensive copy of the scrubbed, size-bounded response body.
func (r Response) Body() []byte { return bytes.Clone(r.body) }

// MarshalJSON encodes r in the BrokerRequestResult schema shape.
func (r Response) MarshalJSON() ([]byte, error) {
	headers := make(map[string][]string, len(r.headers))
	for k, vs := range r.headers {
		headers[k] = slices.Clone(vs)
	}
	return json.Marshal(struct {
		Status     int                 `json:"status"`
		Headers    map[string][]string `json:"headers"`
		BodyBase64 string              `json:"body_base64"`
	}{
		Status:     r.status,
		Headers:    headers,
		BodyBase64: base64.StdEncoding.EncodeToString(r.body),
	})
}

// CanonicalOrigin parses and canonicalizes an exact HTTPS origin with no path,
// query, fragment, userinfo, wildcard, loopback, or IP literal.
func CanonicalOrigin(raw string) (origin, host, port string, err error) {
	if raw == "" || len(raw) > 512 || hasControlChars(raw) || strings.ContainsAny(raw, " \t") {
		return "", "", "", errors.New("origin must be a valid https URL")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", "", errors.New("origin must be a valid https URL")
	}
	if u.User != nil || u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.Fragment != "" ||
		strings.ContainsAny(raw, "?#") {
		return "", "", "", errors.New("origin must not contain userinfo, path, query, or fragment")
	}
	return canonicalOriginFromURL(u)
}

func canonicalOriginFromURL(u *url.URL) (origin, host, port string, err error) {
	if u == nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" {
		return "", "", "", errors.New("origin scheme must be https")
	}
	if strings.Contains(u.Host, "*") {
		return "", "", "", errors.New("wildcard origins are forbidden")
	}
	host, port = u.Hostname(), u.Port()
	if port == "" {
		port = "443"
	} else if !validPort(port) {
		return "", "", "", errors.New("invalid origin port")
	}
	if host == "" || strings.HasSuffix(host, ".") || strings.HasPrefix(host, ".") || strings.Contains(host, "..") {
		return "", "", "", errors.New("invalid origin host")
	}
	host = strings.ToLower(host)
	if net.ParseIP(host) != nil {
		return "", "", "", errors.New("IP literal origins are forbidden")
	}
	if !validHostname(host) || isReservedOriginHost(host) {
		return "", "", "", errors.New("origin host is invalid or reserved")
	}
	if port == "443" {
		return "https://" + host, host, port, nil
	}
	return "https://" + net.JoinHostPort(host, port), host, port, nil
}

func isReservedOriginHost(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	if strings.HasSuffix(host, ".internal") {
		return true
	}
	return false
}

func validHostname(host string) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if !lowerAlphaNum(label[0]) || !lowerAlphaNum(label[len(label)-1]) {
			return false
		}
		for i := 1; i < len(label)-1; i++ {
			if !lowerAlphaNum(label[i]) && label[i] != '-' {
				return false
			}
		}
	}
	return true
}

func validPort(raw string) bool {
	if len(raw) == 0 || len(raw) > 5 || raw[0] == '0' {
		return false
	}
	n, err := strconv.Atoi(raw)
	return err == nil && n >= 1 && n <= 65535
}

func validatePathPattern(p string) error {
	if len(p) == 0 || len(p) > MaxPathLen || p[0] != '/' {
		return errors.New("path pattern must start with / and fit within bounds")
	}
	if p == "/*" {
		return errors.New("root wildcard path /* is forbidden")
	}
	if hasControlChars(p) || strings.ContainsAny(p, " \t?#\\") || hasEncodedTraversal(p) {
		return errors.New("path pattern contains forbidden characters")
	}
	if strings.Contains(p, "//") {
		return errors.New("path pattern must not contain empty segments")
	}
	check := p
	if strings.HasSuffix(p, "/*") {
		check = strings.TrimSuffix(p, "/*")
		if check == "" {
			return errors.New("root wildcard path /* is forbidden")
		}
	}
	if strings.Contains(check, "*") {
		return errors.New("wildcard * is only permitted as a trailing /* segment")
	}
	for _, seg := range strings.Split(check, "/") {
		if seg == "." || seg == ".." {
			return errors.New("path pattern must not contain dot segments")
		}
	}
	return nil
}

func validateRequestPath(rawPath, decodedPath string) error {
	for _, candidate := range []string{rawPath, decodedPath} {
		if len(candidate) == 0 || len(candidate) > MaxPathLen || candidate[0] != '/' {
			return errors.New("request path must start with /")
		}
		if hasControlChars(candidate) || strings.ContainsAny(candidate, " \t?#\\") || hasEncodedTraversal(candidate) {
			return errors.New("request path contains forbidden characters or encoding")
		}
		if strings.Contains(candidate, "//") {
			return errors.New("request path contains empty segments")
		}
		for _, seg := range strings.Split(candidate, "/") {
			if seg == "." || seg == ".." {
				return errors.New("request path contains dot segments")
			}
		}
	}
	cleaned := path.Clean(decodedPath)
	if decodedPath != "/" && strings.HasSuffix(decodedPath, "/") {
		cleaned += "/"
	}
	if cleaned != decodedPath {
		return errors.New("request path must be canonical")
	}
	return nil
}

func matchPathPattern(pattern, requestPath string) bool {
	if prefix, ok := strings.CutSuffix(pattern, "/*"); ok {
		return strings.HasPrefix(requestPath, prefix+"/")
	}
	return pattern == requestPath
}

func hasEncodedTraversal(raw string) bool {
	lower := strings.ToLower(raw)
	for _, seq := range []string{"%2e", "%2f", "%5c", "%00"} {
		if strings.Contains(lower, seq) {
			return true
		}
	}
	return false
}

func rawPathSegment(rawURL string) string {
	idx := strings.Index(rawURL, "://")
	if idx < 0 {
		return ""
	}
	rest := rawURL[idx+3:]
	if cut := strings.IndexAny(rest, "?#"); cut >= 0 {
		rest = rest[:cut]
	}
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		return "/"
	}
	return rest[slash:]
}

func validateGuestHeaders(headers http.Header) (http.Header, error) {
	clean := make(http.Header, len(headers))
	count := 0
	totalBytes := 0
	for k, vals := range headers {
		if !validHeaderName(k) {
			return nil, fmt.Errorf("%w: invalid header name", ErrInvalidRequest)
		}
		if slices.Contains(forbiddenGuestHeaders, strings.ToLower(k)) {
			return nil, fmt.Errorf("%w: forbidden request header %q", ErrInvalidRequest, k)
		}
		canon := http.CanonicalHeaderKey(k)
		for _, v := range vals {
			if hasControlChars(v) {
				return nil, fmt.Errorf("%w: invalid header value", ErrInvalidRequest)
			}
			count++
			totalBytes += len(canon) + len(v)
			if count > MaxRequestHeaderCount || totalBytes > MaxRequestHeaderBytes {
				return nil, fmt.Errorf("%w: request headers exceed bounds", ErrInvalidRequest)
			}
			clean.Add(canon, v)
		}
	}
	return clean, nil
}

func checkNoCredentialCollision(req Request, cred CredentialField) error {
	switch cred.location {
	case LocationHeader:
		for k := range req.headers {
			if strings.EqualFold(k, cred.name) {
				return ErrCredentialFieldCollision
			}
		}
	case LocationQuery:
		if req.rawQuery == "" {
			return nil
		}
		vals, err := url.ParseQuery(req.rawQuery)
		if err != nil {
			return fmt.Errorf("%w: invalid query string", ErrInvalidRequest)
		}
		for k := range vals {
			if k == cred.name || strings.EqualFold(k, cred.name) {
				return ErrCredentialFieldCollision
			}
		}
	}
	return nil
}

func decodeStrictJSON(raw []byte, dst any) error {
	if err := checkUniqueObjectKeys(raw); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("trailing JSON data")
	}
	return nil
}

func checkUniqueObjectKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	var walk func() error
	walk = func() error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := make(map[string]struct{})
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return err
				}
				key, ok := keyTok.(string)
				if !ok {
					return errors.New("expected string object key")
				}
				lower := strings.ToLower(key)
				if _, dup := seen[lower]; dup {
					return fmt.Errorf("duplicate or case-variant key %q", key)
				}
				seen[lower] = struct{}{}
				if err := walk(); err != nil {
					return err
				}
			}
			_, err := dec.Token() // closing '}'
			return err
		case '[':
			for dec.More() {
				if err := walk(); err != nil {
					return err
				}
			}
			_, err := dec.Token() // closing ']'
			return err
		default:
			return errors.New("unexpected JSON delimiter")
		}
	}
	return walk()
}

func validPolicyID(s string) bool {
	if len(s) == 0 || len(s) > MaxIDLen || !lowerAlphaNum(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !lowerAlphaNum(s[i]) && s[i] != '_' && s[i] != '-' {
			return false
		}
	}
	return true
}

func validCredentialKey(s string) bool {
	if len(s) == 0 || len(s) > MaxCredentialKeyLen || !lowerAlphaNum(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !lowerAlphaNum(s[i]) && s[i] != '_' && s[i] != '-' && s[i] != '.' {
			return false
		}
	}
	return true
}

func validHeaderName(s string) bool {
	if len(s) == 0 || len(s) > MaxHeaderNameLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' {
			continue
		}
		return false
	}
	return true
}

func validQueryName(s string) bool {
	if len(s) == 0 || len(s) > MaxHeaderNameLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.' {
			continue
		}
		return false
	}
	return true
}

func boundedToken(raw string, most int, punctuation string) bool {
	if raw == "" || len(raw) > most {
		return false
	}
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune(punctuation, r) {
			continue
		}
		return false
	}
	return true
}

func lowerAlphaNum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

func hasControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}
