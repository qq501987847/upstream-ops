package gateway

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestClientDownloadIndexOnlyListsDeployedArtifacts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ClientLinuxArtifact), []byte("appimage"), 0o644); err != nil {
		t.Fatalf("write artifact: %v", err)
	}

	svc := NewService(nil, nil, nil, nil, nil, nil, nil, nil, nil)
	svc.SetClientDownloadDir(dir)
	r := gin.New()
	RegisterPublicWithoutRoot(r, svc)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/downloads/upstreamops-client", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), ClientLinuxArtifact) {
		t.Fatalf("index does not contain deployed artifact: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), ClientWindowsArtifact) {
		t.Fatalf("index contains missing artifact: %s", rec.Body.String())
	}
	if got := rec.Header().Get("Content-Security-Policy"); !strings.Contains(got, "default-src 'none'") {
		t.Fatalf("content security policy=%q", got)
	}
}

func TestClientDownloadArtifactSupportsRangeAndAttachment(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	content := []byte("0123456789")
	if err := os.WriteFile(filepath.Join(dir, ClientLinuxArtifact), content, 0o644); err != nil {
		t.Fatalf("write artifact: %v", err)
	}

	svc := NewService(nil, nil, nil, nil, nil, nil, nil, nil, nil)
	svc.SetClientDownloadDir(dir)
	r := gin.New()
	RegisterPublicWithoutRoot(r, svc)

	req := httptest.NewRequest(http.MethodGet, "/downloads/upstreamops-client/"+ClientLinuxArtifact, nil)
	req.Header.Set("Range", "bytes=2-5")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "2345" {
		t.Fatalf("range body=%q", rec.Body.String())
	}
	if got := rec.Header().Get("Content-Range"); got != "bytes 2-5/10" {
		t.Fatalf("content range=%q", got)
	}
	if got := rec.Header().Get("Content-Disposition"); !strings.Contains(got, ClientLinuxArtifact) {
		t.Fatalf("content disposition=%q", got)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/octet-stream" {
		t.Fatalf("content type=%q", got)
	}
}

func TestClientDownloadArtifactRejectsUnknownFileNames(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := NewService(nil, nil, nil, nil, nil, nil, nil, nil, nil)
	svc.SetClientDownloadDir(t.TempDir())
	r := gin.New()
	RegisterPublicWithoutRoot(r, svc)

	for _, name := range []string{"secret.txt", "..%2Fsecret.txt"} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/downloads/upstreamops-client/"+name, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("name=%q status=%d body=%q", name, rec.Code, rec.Body.String())
		}
	}
}
