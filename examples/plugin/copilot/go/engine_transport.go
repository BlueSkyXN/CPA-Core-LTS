package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
)

// engineTransport keeps the shared Copilot protocol implementation on the plugin host's HTTP transport.
type engineTransport struct {
	caller       hostCaller
	callback     string
	cfg          pluginConfig
	exec         *nativeExecution
	homeOrigin   string
	accountToken func(rejected string) (copilotTokenState, error)
}

const sharedCopilotOrigin = "https://api.githubcopilot.com"

func (t engineTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	var base string
	switch {
	case req.URL.Scheme == "https" && req.URL.Host == "api.githubcopilot.com":
		base = t.cfg.CopilotAPIEndpoint
	case t.homeOrigin != "" && req.URL.Scheme+"://"+req.URL.Host == t.homeOrigin:
		base = t.cfg.CopilotAPIEndpoint
	case t.exec == nil && req.Method == http.MethodGet && req.URL.Scheme == "https" && req.URL.Host == "api.github.com" && req.URL.Path == "/copilot_internal/user":
		base = t.cfg.GitHubAPIEndpoint
	default:
		return nil, errors.New("unexpected Copilot request origin")
	}
	wire := hostHTTPRequest{HostCallbackID: t.callback, DisableRedirects: true, Method: req.Method, URL: strings.TrimRight(base, "/") + req.URL.RequestURI(), Headers: req.Header.Clone()}
	if req.Body != nil {
		var err error
		wire.Body, err = io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
	}
	if t.accountToken == nil || req.URL.Host != "api.githubcopilot.com" {
		return t.send(req, wire)
	}
	// Only replay an HTTP request rejected before inference. Other Fusion phases have already settled.
	token, err := t.accountToken("")
	if err != nil {
		return nil, err
	}
	wire.Headers.Set("Authorization", "Bearer "+token.Token)
	resp, err := t.send(req, wire)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	resp.Body.Close()
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	token, err = t.accountToken(token.Token)
	if err != nil {
		return nil, err
	}
	wire.Headers.Set("Authorization", "Bearer "+token.Token)
	return t.send(req, wire)
}

func (t engineTransport) send(req *http.Request, wire hostHTTPRequest) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	resp := &http.Response{Request: req}
	if t.exec == nil || req.Method == http.MethodGet || req.URL.Path == "/auto" || req.URL.Path == "/model/fusion" {
		result, err := doHostHTTP(t.caller, wire)
		if err != nil {
			return nil, err
		}
		resp.StatusCode, resp.Header, resp.Body = result.StatusCode, result.Headers, io.NopCloser(bytes.NewReader(result.Body))
		return resp, nil
	}
	result, err := openHostHTTPStream(t.caller, wire)
	if err != nil {
		return nil, err
	}
	if !t.exec.bind(t.caller, result.StreamID) {
		return nil, nativeCanceled()
	}
	resp.StatusCode, resp.Header = result.StatusCode, result.Headers
	resp.Body = &engineResponseBody{caller: t.caller, exec: t.exec, id: result.StreamID}
	return resp, nil
}

type engineResponseBody struct {
	caller  hostCaller
	exec    *nativeExecution
	id      string
	pending []byte
	done    bool
	once    sync.Once
}

func (b *engineResponseBody) Read(dst []byte) (int, error) {
	for len(b.pending) == 0 {
		if b.exec.isCanceled() {
			return 0, nativeCanceled()
		}
		if b.done {
			return 0, io.EOF
		}
		chunk, err := readHostHTTPStream(b.caller, b.id)
		if err != nil {
			return 0, err
		}
		if chunk.Error != "" {
			return 0, errors.New("Copilot upstream stream read failed")
		}
		b.pending, b.done = chunk.Payload, chunk.Done
	}
	n := copy(dst, b.pending)
	b.pending = b.pending[n:]
	return n, nil
}

func (b *engineResponseBody) Close() error {
	b.once.Do(func() {
		b.exec.mu.Lock()
		owned := b.exec.upstream == b.id
		if owned {
			b.exec.upstream = ""
		}
		b.exec.mu.Unlock()
		if owned {
			closeHostHTTPStream(b.caller, b.id)
		}
	})
	return nil
}
