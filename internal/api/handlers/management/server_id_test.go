package management

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

const (
	previousServerID = "e8bd1fce-3d81-4e40-9589-17b8709159eb"
	updatedServerID  = "8237fe4a-1419-4a20-8b39-77dbc44168cc"
)

func TestManagementIdentityRemainsBoundToAuthenticatedRequest(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "test-management-key")
	h := NewHandlerWithoutConfigFilePath(&config.Config{ServerID: previousServerID}, nil)
	authenticated, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release)
	router := gin.New()
	router.GET("/identity", h.Middleware(), func(c *gin.Context) {
		if c.Query("pause") == "true" {
			close(authenticated)
			<-resume
		}
	}, h.GetServerID)
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer test-management-key")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		return res
	}
	check := func(res *httptest.ResponseRecorder, id string) {
		t.Helper()
		if got := res.Header().Get(ServerIDHeader); res.Code != http.StatusOK || got != id || res.Body.String() != fmt.Sprintf(`{"server-id":%q}`, id) {
			t.Fatalf("response = %d, %q, %s; want ID %q", res.Code, got, res.Body, id)
		}
	}
	inFlight := make(chan *httptest.ResponseRecorder, 1)
	go func() { inFlight <- get("/identity?pause=true") }()
	select {
	case <-authenticated:
	case <-time.After(5 * time.Second):
		t.Fatal("request did not authenticate")
	}
	// Publish a replacement between authentication and the endpoint's read.
	h.SetConfig(&config.Config{ServerID: updatedServerID})
	check(get("/identity"), updatedServerID)
	release()
	select {
	case res := <-inFlight:
		check(res, previousServerID)
	case <-time.After(5 * time.Second):
		t.Fatal("authenticated request did not resume")
	}
}

func TestConfigV8ConcurrentFileWriterDoesNotLoseNewSnapshot(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "test-management-key")
	// LTS revision model: a mutation without If-Match is refused before its body is
	// read, so a concurrent writer only gets a chance once the request is conditional.
	for _, conditional := range []bool{false, true} {
		t.Run(fmt.Sprintf("If-Match=%t", conditional), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			original := []byte("server: {server-id: " + previousServerID + "}\n---\noperator: original\n")
			if errCreate := config.CreateConfigFile(path, original); errCreate != nil {
				t.Fatal(errCreate)
			}
			initial, errInitial := config.ReadConfigFileSnapshot(path)
			if errInitial != nil {
				t.Fatal(errInitial)
			}
			h := NewHandler(&config.Config{ServerID: previousServerID}, path, nil)
			router := gin.New()
			router.Use(h.Middleware())
			router.PATCH("/config", h.ConfigV8)
			router.GET("/config/*path", h.ConfigV8)
			latest := []byte("server: {server-id: " + updatedServerID + "}\n---\noperator: updated\n")
			committed := false
			body := &commitConfigOnRead{
				Reader: strings.NewReader(`{"server":{"server-id":null}}`),
				commit: func() {
					committed = true
					if _, errWrite := config.WriteConfigFileCAS(path, initial, latest); errWrite != nil {
						t.Fatal(errWrite)
					}
				},
			}
			req := httptest.NewRequest(http.MethodPatch, "/config", body)
			req.Header.Set("Authorization", "Bearer test-management-key")
			status := http.StatusPreconditionRequired
			wantDisk, wantServerID := initial.Bytes(), previousServerID
			if conditional {
				req.Header.Set("If-Match", configRevision(initial.Bytes()))
				status = http.StatusPreconditionFailed
				wantDisk, wantServerID = latest, updatedServerID
			}
			res := httptest.NewRecorder()
			router.ServeHTTP(res, req)
			if res.Code != status || res.Header().Get(ServerIDHeader) != previousServerID || committed != conditional || res.Header().Get("ETag") != configRevision(wantDisk) {
				t.Fatalf("response = %d, %v, committed=%t, %s", res.Code, res.Header(), committed, res.Body)
			}
			data, errRead := config.ReadConfigFile(path)
			if errRead != nil || string(data) != string(wantDisk) {
				t.Fatalf("concurrent writer's config lost: %v, %s", errRead, data)
			}
			// The identity in the config GET comes from its disk snapshot,
			// even before the watcher publishes that snapshot as runtime config.
			get := httptest.NewRequest(http.MethodGet, "/config/server/server-id", nil)
			get.Header.Set("Authorization", "Bearer test-management-key")
			got := httptest.NewRecorder()
			router.ServeHTTP(got, get)
			if got.Code != http.StatusOK || got.Header().Get(ServerIDHeader) != wantServerID || got.Body.String() != fmt.Sprintf("%q", wantServerID) {
				t.Fatalf("config GET = %d, %v, %s", got.Code, got.Header(), got.Body)
			}
		})
	}
}

type commitConfigOnRead struct {
	io.Reader
	commit func()
}

func (r *commitConfigOnRead) Read(b []byte) (int, error) {
	if commit := r.commit; commit != nil {
		r.commit = nil
		commit()
	}
	return r.Reader.Read(b)
}

func TestFirstConfigEditPersistsRuntimeServerID(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "test-management-key")
	path := filepath.Join(t.TempDir(), "config.yaml")
	original := []byte("server: {port: 8317}\n")
	if err := config.CreateConfigFile(path, original); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(cfg, path, nil)
	router := gin.New()
	router.Use(h.Middleware())
	router.GET("/identity", h.GetServerID)
	router.PATCH("/config", h.ConfigV8)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-management-key")
		req.Header.Set("If-Match", configRevision(original))
		out := httptest.NewRecorder()
		router.ServeHTTP(out, req)
		return out
	}
	get := request(http.MethodGet, "/identity", "")
	id := get.Header().Get(ServerIDHeader)
	if get.Code != http.StatusOK || id == "" || id != cfg.ServerID {
		t.Fatalf("initial identity: HTTP %d ID=%q", get.Code, id)
	}
	save := request(http.MethodPatch, "/config", `{"server":{"port":9317}}`)
	if save.Code != http.StatusOK || save.Header().Get(ServerIDHeader) != id {
		t.Fatalf("save: HTTP %d body=%s", save.Code, save.Body)
	}
	reloaded, err := config.LoadConfig(path)
	if err != nil || reloaded.ServerID != id || reloaded.Port != 9317 {
		t.Fatalf("persisted config lost the edit or original identity: %v", err)
	}
}

func TestConfigV8RawYAMLServerIDMatchesDiskSnapshot(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "test-management-key")

	for _, tc := range []struct {
		name   string
		disk   string
		wantID string
	}{
		{
			name:   "explicit disk identity overrides stale runtime identity",
			disk:   "# External update\nport: 8317\nserver:\n    server-id: ' " + strings.ToUpper(updatedServerID) + " '\n",
			wantID: updatedServerID,
		},
		{
			name:   "missing disk identity preserves runtime identity",
			disk:   "port: 8317\n",
			wantID: previousServerID,
		},
		{
			name:   "invalid disk identity preserves runtime identity without failing raw read",
			disk:   "server: {server-id: 'not-a-uuid'}\n",
			wantID: previousServerID,
		},
		{
			name:   "invalid yaml preserves runtime identity without failing raw read",
			disk:   "server: [unclosed\n",
			wantID: previousServerID,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if errCreate := config.CreateConfigFile(path, []byte(tc.disk)); errCreate != nil {
				t.Fatal(errCreate)
			}
			h := NewHandler(&config.Config{ServerID: previousServerID}, path, nil)
			router := gin.New()
			router.Use(h.Middleware())
			router.GET("/v8/management/config.yaml", h.ConfigV8)

			req := httptest.NewRequest(http.MethodGet, "/v8/management/config.yaml?raw=true", nil)
			req.Header.Set("Authorization", "Bearer test-management-key")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 body=%s", rec.Code, rec.Body.String())
			}
			if rec.Body.String() != tc.disk {
				t.Fatalf("raw body mismatch:\ngot:  %q\nwant: %q", rec.Body.String(), tc.disk)
			}
			if gotETag, wantETag := rec.Header().Get("ETag"), configV8ETag(config.ComputeSourceHash([]byte(tc.disk))); gotETag != wantETag {
				t.Fatalf("ETag = %q, want %q", gotETag, wantETag)
			}
			if gotID := rec.Header().Get(ServerIDHeader); gotID != tc.wantID {
				t.Fatalf("%s = %q, want %q", ServerIDHeader, gotID, tc.wantID)
			}
		})
	}
}
