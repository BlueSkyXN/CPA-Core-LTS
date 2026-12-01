package management

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
)

// revisionServe performs a config mutation the way the LTS Panel does: the on-disk
// revision (ETag) is sent as If-Match. Upstream tests issue unconditional writes,
// which the LTS strict revision model refuses with 428 before reading the body.
func revisionServe(router http.Handler, configPath string, res *httptest.ResponseRecorder, method, url, body string) {
	data, errRead := os.ReadFile(configPath)
	if errRead != nil {
		panic(errRead)
	}
	req := httptest.NewRequest(method, url, strings.NewReader(body))
	req.Header.Set("If-Match", configRevision(data))
	router.ServeHTTP(res, req)
}
