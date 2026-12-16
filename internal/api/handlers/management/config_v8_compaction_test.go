package management

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestConfigV8CodexCompaction(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	raw := "config-version: 8\n"
	if errWrite := os.WriteFile(file, []byte(raw), 0600); errWrite != nil {
		t.Fatal(errWrite)
	}
	cfg, errLoad := config.LoadConfig(file)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	h := &Handler{cfg: cfg, configFilePath: file}
	router := gin.New()
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		router.Handle(method, "/v8/management/config/*path", h.configV8WithCurrentRevisionForTest(t))
	}
	request := func(method, path, body string, want int) string {
		t.Helper()
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(method, "/v8/management/config/"+path, strings.NewReader(body)))
		if method == http.MethodGet && response.Header().Get("X-CPA-Codex-Compaction") != "1" {
			t.Fatal("missing configuration capability")
		}
		if response.Code != want {
			t.Fatalf("%s %s: status %d, want %d: %s", method, path, response.Code, want, response.Body.String())
		}
		return response.Body.String()
	}
	path := "client/codex/compaction"
	request(http.MethodPut, path, `{"prompt-profile":"legacy","summary-prompt":"line 1\nline 2"}`, http.StatusOK)
	if got := request(http.MethodGet, path+"/prompt-profile", "", 200); got != `"legacy"` {
		t.Fatal(got)
	}
	request(http.MethodPut, path+"/prompt-profile", `"invalid"`, http.StatusUnprocessableEntity)
	after, err := config.LoadConfig(file)
	if err != nil || after.Client.Codex.Compaction.PromptProfile != "legacy" || after.Client.Codex.Compaction.SummaryPrompt != "line 1\nline 2" {
		t.Fatal("invalid update persisted or custom prompt lost", err)
	}
}
