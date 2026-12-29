package auth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestFileTokenStoreListReturnsAuthFileErrors(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "valid.json"), []byte(`{"type":"custom"}`), 0o600); err != nil {
		t.Fatalf("write valid auth: %v", err)
	}
	brokenPath := filepath.Join(dir, "broken.json")
	if err := os.WriteFile(brokenPath, []byte(`{"type":`), 0o600); err != nil {
		t.Fatalf("write broken auth: %v", err)
	}

	store := NewFileTokenStore()
	store.SetBaseDir(dir)
	entries, err := store.List(context.Background())
	if err == nil {
		t.Fatal("List succeeded, want error for broken auth file")
	}
	if entries != nil {
		t.Fatalf("entries = %#v, want nil on error", entries)
	}
	if !strings.Contains(err.Error(), brokenPath) {
		t.Fatalf("error = %q, want broken file path", err.Error())
	}
}

func TestFileTokenStoreListReturnsPluginParserErrors(t *testing.T) {
	baseDir := t.TempDir()
	path := filepath.Join(baseDir, "plugin.json")
	if err := os.WriteFile(path, []byte(`{"type":"plugin-provider"}`), 0o600); err != nil {
		t.Fatalf("write auth file: %v", err)
	}

	RegisterPluginAuthParser(fileStoreMultiAuthParserFunc(func(context.Context, pluginapi.AuthParseRequest) ([]*cliproxyauth.Auth, bool, error) {
		return nil, true, errors.New("plugin parse failed")
	}))
	t.Cleanup(func() { RegisterPluginAuthParser(nil) })

	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)
	auths, err := store.List(context.Background())
	if err == nil {
		t.Fatal("List succeeded, want plugin parser error")
	}
	if auths != nil {
		t.Fatalf("auths = %#v, want nil on parser error", auths)
	}
	if !strings.Contains(err.Error(), "plugin parse failed") || !strings.Contains(err.Error(), path) {
		t.Fatalf("error = %q, want parser error and file path", err.Error())
	}
}

func TestFileTokenStorePluginModelPolicy(t *testing.T) {
	dir := t.TempDir()
	store := NewFileTokenStore()
	store.SetBaseDir(dir)
	RegisterPluginAuthParser(fileStoreMultiAuthParserFunc(func(context.Context, pluginapi.AuthParseRequest) ([]*cliproxyauth.Auth, bool, error) {
		// 插件只返回凭据，文件级策略由 Core 处理，所有虚拟账号应保持一致。
		return []*cliproxyauth.Auth{{ID: "a", Provider: "ollama-cloud"}, {ID: "b", Provider: "ollama-cloud"}}, true, nil
	}))
	t.Cleanup(func() { RegisterPluginAuthParser(nil) })
	for _, tc := range []struct {
		name, policy        string
		invalid, restricted bool
	}{
		{"allowlist", `{"allowlist":{"enabled":true,"models":["allowed"]}}`, false, true},
		{"denylist", `{"denylist":{"enabled":true,"models":["other"]}}`, false, true},
		{"disabled", `{"allowlist":{"enabled":false,"models":["allowed"]}}`, false, false},
		{"invalid", `{"allowlist":{"enabled":true,"models":[123]}}`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(`{"type":"ollama-cloud","model_policy":` + tc.policy + `}`)
			if err := os.WriteFile(filepath.Join(dir, "plugin.json"), data, 0o600); err != nil {
				t.Fatal(err)
			}
			auths, err := store.List(context.Background())
			if tc.invalid {
				if err == nil || !strings.Contains(err.Error(), "model_policy") || len(auths) != 0 {
					t.Fatalf("invalid policy returned %d accounts, err = %v", len(auths), err)
				}
				return
			}
			if err != nil || len(auths) != 2 {
				t.Fatalf("List() returned %d accounts, err = %v", len(auths), err)
			}
			for _, auth := range auths {
				if !cliproxyauth.EvaluateModelPolicy(nil, auth, auth.Provider, "allowed").Allowed ||
					cliproxyauth.EvaluateModelPolicy(nil, auth, auth.Provider, "other").Allowed == tc.restricted {
					t.Fatalf("wrong policy for %s", auth.ID)
				}
			}
		})
	}
}

func TestFileTokenStorePluginAuthOwnsPrefix(t *testing.T) {
	baseDir := t.TempDir()
	path := filepath.Join(baseDir, "plugin.json")
	if err := os.WriteFile(path, []byte(`{"type":"plugin-provider","prefix":"source-prefix"}`), 0o600); err != nil {
		t.Fatalf("write auth file: %v", err)
	}

	RegisterPluginAuthParser(fileStoreMultiAuthParserFunc(func(context.Context, pluginapi.AuthParseRequest) ([]*cliproxyauth.Auth, bool, error) {
		return []*cliproxyauth.Auth{{ID: "plugin.json", Provider: "plugin-provider", Prefix: "plugin-prefix"}}, true, nil
	}))
	t.Cleanup(func() { RegisterPluginAuthParser(nil) })

	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)
	auths, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error: %v", err)
	}
	if len(auths) != 1 || auths[0].Prefix != "plugin-prefix" {
		t.Fatalf("auths = %#v, want plugin-owned prefix", auths)
	}
}
