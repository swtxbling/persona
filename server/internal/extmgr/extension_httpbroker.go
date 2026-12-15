package extmgr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/nwverse/persona/server/internal/extension"
	"github.com/nwverse/persona/server/internal/extension/credentialhttp"
	"github.com/nwverse/persona/server/internal/extension/egress"
	"github.com/nwverse/persona/server/internal/extension/host"
	contract "github.com/nwverse/persona/server/internal/extension/hostmodule"
	guard "github.com/nwverse/persona/server/internal/extmgr/hostmodule"
	"github.com/nwverse/persona/server/internal/extmgr/httpbroker"
	"github.com/nwverse/persona/server/internal/rpc"
)

const (
	codeHTTPBrokerHandleInvalid   = "credential_handle_invalid"
	codeHTTPBrokerHandleExpired   = "credential_handle_expired"
	codeHTTPBrokerHandleRevoked   = "credential_handle_revoked"
	codeHTTPBrokerStaleGeneration = "credential_stale_generation"
	codeHTTPBrokerRedirectRefused = "credential_redirect_refused"
	codeHTTPBrokerAddressRefused  = "credential_address_refused"
	codeHTTPBrokerHeadersTooLarge = "credential_response_headers_too_large"
	codeHTTPBrokerBodyTooLarge    = "credential_response_body_too_large"
	codeHTTPBrokerCredExpired     = "credential_expired"
	codeHTTPBrokerRefreshFailed   = "credential_refresh_failed"
	codeHTTPBrokerUpstreamFailed  = "credential_upstream_failed"
	codeHTTPBrokerInvalidParams   = "invalid_params"
)

// ExtensionHTTPBroker bridges an opt-in hub-side credential HTTP broker to
// extmgr's extension revision, installation storage key, process run identity,
// and shared egress proxy. It starts disabled and never exposes NodeSafe access.
type ExtensionHTTPBroker struct {
	ps     *extensions
	broker *httpbroker.Broker
	invSeq atomic.Uint64
}

// NewExtensionHTTPBroker constructs a disabled hub-side HTTP broker bridge.
// When ps has a started egress proxy and no explicit WithProxy option is passed,
// pinned broker dials share that proxy without modifying ordinary egress rules.
func NewExtensionHTTPBroker(ps *extensions, provider httpbroker.CredentialProvider, opts ...httpbroker.Option) *ExtensionHTTPBroker {
	merged := make([]httpbroker.Option, 0, len(opts)+2)
	if ps != nil {
		if px := ps.sandboxes.proxyIfStarted(); px != nil {
			merged = append(merged, httpbroker.WithProxy(px))
		}
		if ps.logf != nil {
			merged = append(merged, httpbroker.WithLogger(ps.logf))
		}
	}
	merged = append(merged, opts...)
	return &ExtensionHTTPBroker{
		ps:     ps,
		broker: httpbroker.NewBroker(provider, merged...),
	}
}

// SetEnabled turns the hub-side credential HTTP broker on or off.
func (b *ExtensionHTTPBroker) SetEnabled(enabled bool) {
	if b == nil || b.broker == nil {
		return
	}
	b.broker.SetEnabled(enabled)
}

// Enabled reports whether the broker is currently enabled.
func (b *ExtensionHTTPBroker) Enabled() bool {
	return b != nil && b.broker != nil && b.broker.Enabled()
}

// Activate registers one hub-side extension installation, process run, and
// explicit allowlist policy, issuing a new monotonic generation.
func (b *ExtensionHTTPBroker) Activate(p *extension.Extension, run string, policy credentialhttp.Policy) (contract.Generation, error) {
	if b == nil || b.broker == nil {
		return 0, httpbroker.ErrDisabled
	}
	if err := extension.ValidateHostModuleLocality(credentialhttp.HostModuleName, false); err != nil {
		return 0, err
	}
	if p == nil || !p.Record.Enabled || p.Record.Remote != nil || p.Problem != "" || !p.Record.UsesPublicRuntime() {
		return 0, httpbroker.ErrDisabled
	}
	if run == "" {
		return 0, httpbroker.ErrInvalidCall
	}
	return b.broker.ActivateExtension(
		contract.ExtensionID(p.Record.ID),
		p.Record.StorageKey(),
		run,
		policy,
		contract.Permission(credentialhttp.PermissionUse),
	)
}

// Deactivate disables extID and invalidates all its handles and in-flight requests.
func (b *ExtensionHTTPBroker) Deactivate(extID string) {
	if b == nil || b.broker == nil {
		return
	}
	b.broker.DisableExtension(contract.ExtensionID(extID))
}

// IssueHandle issues an opaque short-TTL handle bound to p's installation,
// active generation, exact origin, account, and managed credential key.
func (b *ExtensionHTTPBroker) IssueHandle(
	p *extension.Extension,
	origin string,
	accountID string,
	credentialKey string,
	ttl time.Duration,
) (credentialhttp.HandleBinding, error) {
	if b == nil || b.broker == nil || p == nil {
		return credentialhttp.HandleBinding{}, httpbroker.ErrDisabled
	}
	return b.broker.IssueHandle(
		contract.ExtensionID(p.Record.ID),
		p.Record.StorageKey(),
		origin,
		accountID,
		credentialKey,
		ttl,
	)
}

// RevokeHandle invalidates one handle and cancels its in-flight calls immediately.
func (b *ExtensionHTTPBroker) RevokeHandle(handleID string) {
	if b == nil || b.broker == nil {
		return
	}
	b.broker.RevokeHandle(handleID)
}

// RevokeAccount invalidates all handles and cached credentials for one account.
func (b *ExtensionHTTPBroker) RevokeAccount(installationID, accountID string) {
	if b == nil || b.broker == nil {
		return
	}
	b.broker.RevokeAccount(installationID, accountID)
}

// HandleNodeCall unconditionally refuses any paired-node attempt to invoke the
// hub-side credential HTTP broker (NodeSafe is explicitly forbidden in v1).
func (b *ExtensionHTTPBroker) HandleNodeCall(_ context.Context, _ string, _ string, _ string) (any, error) {
	if err := extension.ValidateHostModuleLocality(credentialhttp.HostModuleName, true); err != nil {
		return nil, &rpc.Error{Code: extension.CodePermissionDenied, Message: err.Error()}
	}
	return nil, &rpc.Error{Code: extension.CodePermissionDenied, Message: credentialhttp.ErrNodeSafeForbidden.Error()}
}

// HandleRPC executes one guest stdio RPC call against the hub-side broker.
// Extension identity, installation ID, process run, and active generation are
// supplied strictly by the manager, never from guest JSON.
func (b *ExtensionHTTPBroker) HandleRPC(
	ctx context.Context,
	p *extension.Extension,
	generation contract.Generation,
	method string,
	params json.RawMessage,
) (any, error) {
	if b == nil || b.broker == nil || !b.broker.Enabled() {
		return nil, &rpc.Error{Code: extension.CodePermissionDenied, Message: "credential HTTP broker is disabled"}
	}
	if method != credentialhttp.MethodRequest {
		return nil, &rpc.Error{Code: extension.CodeUnknownMethod, Message: "unknown credential HTTP broker method"}
	}
	if p == nil || !p.Record.Enabled || p.Record.Remote != nil || p.Problem != "" || !p.Record.UsesPublicRuntime() {
		return nil, &rpc.Error{Code: extension.CodePermissionDenied, Message: "extension is not eligible for hub credential HTTP broker"}
	}
	run := host.InvocationRun(ctx)
	if run == "" {
		return nil, &rpc.Error{Code: extension.CodePermissionDenied, Message: "missing extension invocation run"}
	}
	return b.handleRPCForRun(ctx, p, generation, run, method, params)
}

func (b *ExtensionHTTPBroker) handleRPCForRun(
	ctx context.Context,
	p *extension.Extension,
	generation contract.Generation,
	run string,
	method string,
	params json.RawMessage,
) (any, error) {
	if b == nil || b.broker == nil || !b.broker.Enabled() {
		return nil, &rpc.Error{Code: extension.CodePermissionDenied, Message: "credential HTTP broker is disabled"}
	}
	if method != credentialhttp.MethodRequest {
		return nil, &rpc.Error{Code: extension.CodeUnknownMethod, Message: "unknown credential HTTP broker method"}
	}
	if p == nil || !p.Record.Enabled || p.Record.Remote != nil || p.Problem != "" || !p.Record.UsesPublicRuntime() || run == "" {
		return nil, &rpc.Error{Code: extension.CodePermissionDenied, Message: "extension is not eligible for hub credential HTTP broker"}
	}
	if b.ps != nil && b.ps.reg != nil {
		live := b.ps.reg.SnapshotExact(p.Record.ID)
		if !sameExtensionRevision(live, p) || !live.Record.Enabled || live.Problem != "" {
			return nil, &rpc.Error{Code: codeHTTPBrokerStaleGeneration, Message: "retired extension revision"}
		}
		if rt := b.ps.runtimeAt(p.Record.ID); rt != nil && rt.proc != nil && !rt.proc.OwnsInvocation(ctx) {
			return nil, &rpc.Error{Code: codeHTTPBrokerStaleGeneration, Message: "retired extension process run"}
		}
	}
	req, err := credentialhttp.ParseRequestJSON(params)
	if err != nil {
		return nil, mapHTTPBrokerRPCError(err)
	}
	invID := contract.InvocationID(fmt.Sprintf("httpbroker-%d", b.invSeq.Add(1)))
	invCtx, err := contract.NewContext(
		contract.ExtensionID(p.Record.ID),
		invID,
		contract.Method(method),
		generation,
		contract.Permission(credentialhttp.PermissionUse),
	)
	if err != nil {
		return nil, &rpc.Error{Code: extension.CodePermissionDenied, Message: "invalid host module invocation context"}
	}
	resp, err := b.broker.Execute(ctx, invCtx, p.Record.StorageKey(), run, req)
	if err != nil {
		return nil, mapHTTPBrokerRPCError(err)
	}
	return resp, nil
}

// NewPinnedProxyForExtension returns the shared egress proxy if started, or a
// fresh idle egress.Proxy for standalone pinned dialing without altering egress.
func NewPinnedProxyForExtension(ps *extensions) *egress.Proxy {
	if ps != nil {
		if px := ps.sandboxes.proxyIfStarted(); px != nil {
			return px
		}
	}
	return &egress.Proxy{}
}

func mapHTTPBrokerRPCError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, credentialhttp.ErrNodeSafeForbidden):
		return &rpc.Error{Code: extension.CodePermissionDenied, Message: "credential HTTP broker is hub-side only"}
	case errors.Is(err, credentialhttp.ErrInvalidRequest):
		return &rpc.Error{Code: codeHTTPBrokerInvalidParams, Message: "invalid credential HTTP request"}
	case errors.Is(err, credentialhttp.ErrCredentialFieldCollision):
		return &rpc.Error{Code: extension.CodePermissionDenied, Message: "guest request cannot supply managed credential field"}
	case errors.Is(err, httpbroker.ErrPolicyDenied),
		errors.Is(err, credentialhttp.ErrOriginNotAllowed),
		errors.Is(err, credentialhttp.ErrMethodNotAllowed),
		errors.Is(err, credentialhttp.ErrPathNotAllowed),
		errors.Is(err, guard.ErrPermissionDenied):
		return &rpc.Error{Code: extension.CodePermissionDenied, Message: "request denied by credential HTTP policy"}
	case errors.Is(err, httpbroker.ErrHandleExpired):
		return &rpc.Error{Code: codeHTTPBrokerHandleExpired, Message: "credential handle expired"}
	case errors.Is(err, httpbroker.ErrHandleRevoked), errors.Is(err, guard.ErrRevoked):
		return &rpc.Error{Code: codeHTTPBrokerHandleRevoked, Message: "credential handle revoked"}
	case errors.Is(err, httpbroker.ErrHandleInvalid):
		return &rpc.Error{Code: codeHTTPBrokerHandleInvalid, Message: "credential handle invalid"}
	case errors.Is(err, httpbroker.ErrStaleGeneration), errors.Is(err, guard.ErrStaleGeneration):
		return &rpc.Error{Code: codeHTTPBrokerStaleGeneration, Message: "stale extension generation"}
	case errors.Is(err, httpbroker.ErrRedirectRefused):
		return &rpc.Error{Code: codeHTTPBrokerRedirectRefused, Message: "upstream redirect refused"}
	case errors.Is(err, httpbroker.ErrAddressRefused):
		return &rpc.Error{Code: codeHTTPBrokerAddressRefused, Message: "target address refused"}
	case errors.Is(err, httpbroker.ErrResponseHeadersTooLarge):
		return &rpc.Error{Code: codeHTTPBrokerHeadersTooLarge, Message: "upstream response headers exceed limit"}
	case errors.Is(err, httpbroker.ErrResponseBodyTooLarge):
		return &rpc.Error{Code: codeHTTPBrokerBodyTooLarge, Message: "upstream response body exceeds limit"}
	case errors.Is(err, httpbroker.ErrCredentialRefreshFailed):
		return &rpc.Error{Code: codeHTTPBrokerRefreshFailed, Message: "managed credential refresh failed"}
	case errors.Is(err, httpbroker.ErrCredentialExpired):
		return &rpc.Error{Code: codeHTTPBrokerCredExpired, Message: "managed credential expired"}
	case errors.Is(err, httpbroker.ErrDisabled), errors.Is(err, guard.ErrDisabled), errors.Is(err, guard.ErrAudit):
		return &rpc.Error{Code: extension.CodePermissionDenied, Message: "credential HTTP broker unavailable"}
	case errors.Is(err, context.DeadlineExceeded):
		return &rpc.Error{Code: extension.CodeTimeout, Message: "credential HTTP request timed out"}
	case errors.Is(err, context.Canceled):
		return &rpc.Error{Code: extension.CodeTimeout, Message: "credential HTTP request canceled"}
	default:
		return &rpc.Error{Code: codeHTTPBrokerUpstreamFailed, Message: "upstream HTTP request failed"}
	}
}
