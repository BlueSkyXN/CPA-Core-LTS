package helps

import (
	"bytes"
	"context"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// PayloadFinalizer applies user rules to a fully prepared business payload.
// Each rebuilt attempt must start from the unconfigured body, not a previous result.
type PayloadFinalizer func([]byte) []byte

var (
	payloadDocProbes        sync.Map
	builtinFinalizerCodePtr atomic.Uintptr
)

func payloadFinalizerKeyPtr(f PayloadFinalizer) uintptr {
	if f == nil {
		return 0
	}
	return reflect.ValueOf(f).Pointer()
}

// FinalizeDoc applies the finalizer to doc in place without probing custom wrappers.
func (f PayloadFinalizer) FinalizeDoc(doc *ojson.Doc) {
	if f == nil || doc == nil {
		return
	}
	if ptr := payloadFinalizerKeyPtr(f); ptr != 0 && ptr == builtinFinalizerCodePtr.Load() {
		var probe [1]byte
		key := &probe[0]
		payloadDocProbes.Store(key, doc)
		_ = f(probe[:0])
		if _, remaining := payloadDocProbes.LoadAndDelete(key); !remaining {
			return
		}
	}
	updated := f(doc.Bytes())
	*doc = *ojson.NewDoc(updated)
}

// NewPayloadFinalizer snapshots matching context before built-in request mutations.
// LTS: the optional trailing auth scopes auth-kind payload rules to the selected credential.
func NewPayloadFinalizer(cfg *config.Config, executor, model, protocol, root string, original []byte, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, auths ...*cliproxyauth.Auth) PayloadFinalizer {
	var auth *cliproxyauth.Auth
	if len(auths) > 0 {
		auth = auths[0]
	}
	return newPayloadFinalizer(cfg, executor, model, protocol, root, original, req, opts, auth, nil)
}

// NewPayloadFinalizerWithSourceModels includes intermediate resolved model IDs
// when a provider makes a second model selection after alias resolution.
func NewPayloadFinalizerWithSourceModels(cfg *config.Config, executor, model, protocol, root string, original []byte, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, sourceModels ...string) PayloadFinalizer {
	return newPayloadFinalizer(cfg, executor, model, protocol, root, original, req, opts, nil, append([]string(nil), sourceModels...))
}

// NewPayloadFinalizerForAuthWithSourceModels combines both scopes: the selected
// credential for auth-kind rules and the intermediate resolved model IDs.
func NewPayloadFinalizerForAuthWithSourceModels(cfg *config.Config, executor, model, protocol, root string, original []byte, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, auth *cliproxyauth.Auth, sourceModels []string) PayloadFinalizer {
	return newPayloadFinalizer(cfg, executor, model, protocol, root, original, req, opts, auth, sourceModels)
}

func newPayloadFinalizer(cfg *config.Config, executor, model, protocol, root string, original []byte, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, auth *cliproxyauth.Auth, sourceModels []string) PayloadFinalizer {
	requestedModel := PayloadRequestedModel(opts, req.Model)
	requestPath := PayloadRequestPath(opts)
	headers := opts.Headers.Clone()
	source := append([]byte(nil), original...)
	var formatCallback func(string)
	if opts.Metadata != nil {
		formatCallback, _ = opts.Metadata[cliproxyexecutor.FinalizedResponseFormatCallbackMetadataKey].(func(string))
	}
	// The finalizer may legitimately run on both the pre-wire doc and the wire
	// bytes (LTS staged finalize); the observability callback still reports one
	// finalized payload per request.
	var formatCallbackOnce sync.Once
	reportFormat := func(value string) {
		if formatCallback != nil {
			formatCallbackOnce.Do(func() { formatCallback(value) })
		}
	}
	fn := PayloadFinalizer(func(body []byte) []byte {
		if len(body) == 0 && cap(body) == 1 {
			key := &body[:1][0]
			if v, ok := payloadDocProbes.LoadAndDelete(key); ok {
				if doc, okDoc := v.(*ojson.Doc); okDoc && doc != nil {
					// LTS: re-assert the reasoning-effort policy after generic
					// payload rules (ledger reasoning-effort-policy). The engine
					// derives auth-kind scoping from the selected auth.
					before := doc.Bytes()
					applyPayloadConfigWithTrackedPathsForExecutorAndAuthDoc(cfg, executor, "", model, protocol, opts.SourceFormat.String(), root, doc, source, requestedModel, requestPath, headers, auth, sourceModels)
					out := doc.Bytes()
					if protected := ProtectConfiguredEffort(cfg, before, out, protocol, executor, req, opts); !bytes.Equal(protected, out) {
						*doc = *ojson.NewDoc(protected)
					}
					reportFormat(strings.Clone(strings.TrimSpace(doc.Get(buildPayloadPath(root, "response_format")).String())))
				}
				return nil
			}
		}
		doc := ojson.NewDoc(body)
		_, mutated := applyPayloadConfigWithTrackedPathsForExecutorAndAuthDoc(cfg, executor, "", model, protocol, opts.SourceFormat.String(), root, doc, source, requestedModel, requestPath, headers, auth, sourceModels)
		out := body
		if mutated {
			out = doc.Bytes()
		}
		if protected := ProtectConfiguredEffort(cfg, body, out, protocol, executor, req, opts); !bytes.Equal(protected, out) {
			out = protected
		}
		reportFormat(strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(out, buildPayloadPath(root, "response_format")).String())))
		return out
	})
	builtinFinalizerCodePtr.Store(payloadFinalizerKeyPtr(fn))
	return fn
}

type payloadFinalizerKey struct{}

// WithPayloadFinalizer carries the final barrier through shared request builders.
func WithPayloadFinalizer(ctx context.Context, finalize PayloadFinalizer) context.Context {
	return context.WithValue(ctx, payloadFinalizerKey{}, finalize)
}

// FinalizePayload runs immediately before serialization or transport framing.
func FinalizePayload(ctx context.Context, body []byte) []byte {
	if finalize, ok := ctx.Value(payloadFinalizerKey{}).(PayloadFinalizer); ok && finalize != nil {
		return finalize(body)
	}
	return body
}

// FinalizePayloadDoc runs immediately before serialization or transport framing,
// mutating doc in place.
func FinalizePayloadDoc(ctx context.Context, doc *ojson.Doc) {
	if doc == nil {
		return
	}
	if finalize, ok := ctx.Value(payloadFinalizerKey{}).(PayloadFinalizer); ok && finalize != nil {
		finalize.FinalizeDoc(doc)
	}
}
