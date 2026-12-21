package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func (e *CodexAutoExecutor) CodexLunaReserveUsage(ctx context.Context, a *cliproxyauth.Auth) ([]byte, error) {
	return e.httpExec.CodexLunaReserveUsage(ctx, a)
}

// CodexLunaReserveUsage advertises Reserve support only for an explicit
// inference attempt. Keep incoming client headers out of this OAuth request.
func (e *CodexExecutor) CodexLunaReserveUsage(ctx context.Context, a *cliproxyauth.Auth) ([]byte, error) {
	if e.cfg == nil || !e.cfg.Codex.LunaReserve.Enabled || e.cfg.Home.Enabled || !cliproxyauth.CodexLunaReserveCandidate(a) {
		return nil, errors.New("ineligible Codex credential")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://chatgpt.com/backend-api/wham/usage", nil)
	if err != nil {
		return nil, err
	}
	token, _ := a.Metadata["access_token"].(string)
	account, _ := a.Metadata["account_id"].(string)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Chatgpt-Account-Id", account)
	req.Header.Set("x-openai-codex-luna-reserve", "1")
	req.Header.Set("Accept", "application/json")
	client := *helps.NewUtlsHTTPClient(ctx, e.cfg, a, 6*time.Second)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("Codex usage unavailable")
	}
	const maxUsageBytes = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxUsageBytes+1))
	if err != nil || len(data) > maxUsageBytes {
		return nil, errors.New("invalid Codex usage response")
	}
	return data, nil
}
