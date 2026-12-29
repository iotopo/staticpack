package staticpack

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/sync/semaphore"
)

func TestArchiveRegisterAndServe(t *testing.T) {
	archivePath := writeTestArchive(t, map[string]string{
		"index.html":    "<html>packed home</html>",
		"assets/app.js": "window.packedAsset = true;",
	})
	archive, err := Open(os.DirFS(filepath.Dir(archivePath)), filepath.Base(archivePath))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer archive.file.Close()

	gin.SetMode(gin.TestMode)
	router := gin.New()
	archive.Register(router, "/alert", false)
	router.NoRoute(func(c *gin.Context) {
		if strings.HasPrefix(c.Request.URL.Path, "/alert/") {
			archive.Serve(c, "index.html")
		}
	})

	for _, test := range []struct {
		path string
		want string
	}{
		{path: "/alert", want: "<html>packed home</html>"},
		{path: "/alert/assets/app.js", want: "window.packedAsset = true;"},
		{path: "/alert/settings/users", want: "<html>packed home</html>"},
	} {
		t.Run(test.path, func(t *testing.T) {
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.path, nil))
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", response.Code, http.StatusOK)
			}
			if got := response.Body.String(); got != test.want {
				t.Fatalf("body = %q, want %q", got, test.want)
			}
		})
	}
}

func TestOpenWithMaxStreams(t *testing.T) {
	archivePath := writeTestArchive(t, map[string]string{"index.html": "ok"})
	archive, err := Open(os.DirFS(filepath.Dir(archivePath)), filepath.Base(archivePath), WithMaxStreams(7))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer archive.file.Close()

	if got := archive.streams.TryAcquire(7); !got {
		t.Fatal("configured stream capacity does not allow 7 concurrent streams")
	} else {
		archive.streams.Release(7)
	}
	if got := archive.streams.TryAcquire(8); got {
		archive.streams.Release(8)
		t.Fatal("configured stream capacity unexpectedly allows 8 concurrent streams")
	}
}

func TestOpenWithInvalidMaxStreams(t *testing.T) {
	archivePath := writeTestArchive(t, map[string]string{"index.html": "ok"})
	_, err := Open(os.DirFS(filepath.Dir(archivePath)), filepath.Base(archivePath), WithMaxStreams(0))
	if err == nil {
		t.Fatal("Open() error = nil, want invalid maxStreams error")
	}
}

func TestOpenWithStreamAcquireTimeout(t *testing.T) {
	archivePath := writeTestArchive(t, map[string]string{"index.html": "ok"})
	archive, err := Open(
		os.DirFS(filepath.Dir(archivePath)), filepath.Base(archivePath),
		WithMaxStreams(1), WithStreamAcquireTimeout(5*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer archive.file.Close()
	if err := archive.streams.Acquire(context.Background(), 1); err != nil {
		t.Fatalf("occupy stream slot: %v", err)
	}
	defer archive.streams.Release(1)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	archive.Register(router, "", true)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusServiceUnavailable)
	}
}

func TestOpenWithInvalidStreamAcquireTimeout(t *testing.T) {
	archivePath := writeTestArchive(t, map[string]string{"index.html": "ok"})
	_, err := Open(
		os.DirFS(filepath.Dir(archivePath)), filepath.Base(archivePath),
		WithStreamAcquireTimeout(0),
	)
	if err == nil {
		t.Fatal("Open() error = nil, want invalid stream acquire timeout error")
	}
}

func TestOpenWithLogger(t *testing.T) {
	archivePath := writeTestArchive(t, map[string]string{"index.html": "ok"})
	logger := &testLogger{}
	archive, err := Open(
		os.DirFS(filepath.Dir(archivePath)), filepath.Base(archivePath),
		WithLogger(logger),
	)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer archive.file.Close()
	if archive.logger != logger {
		t.Fatal("Open() did not retain the configured logger")
	}
}

func TestOpenUsesDefaultLogger(t *testing.T) {
	archivePath := writeTestArchive(t, map[string]string{"index.html": "ok"})
	archive, err := Open(os.DirFS(filepath.Dir(archivePath)), filepath.Base(archivePath))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer archive.file.Close()
	if _, ok := archive.logger.(NopLogger); !ok {
		t.Fatalf("Open() logger = %T, want NopLogger", archive.logger)
	}
}

type testLogger struct{}

func (*testLogger) Errorf(string, ...interface{})   {}
func (*testLogger) Warningf(string, ...interface{}) {}
func (*testLogger) Infof(string, ...interface{})    {}
func (*testLogger) Debugf(string, ...interface{})   {}

func TestArchivePreservesPackedGzipRepresentation(t *testing.T) {
	archivePath := writeTestArchive(t, map[string]string{
		"index.html": "<html>packed home</html>",
	})
	archive, err := Open(os.DirFS(filepath.Dir(archivePath)), filepath.Base(archivePath))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer archive.file.Close()

	gin.SetMode(gin.TestMode)
	router := gin.New()
	archive.Register(router, "", true)

	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header.Set("Accept-Encoding", "gzip")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusOK)
	}
	if got := response.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if got := response.Header().Get("Vary"); got != "Accept-Encoding" {
		t.Fatalf("Vary = %q, want Accept-Encoding", got)
	}
	entry := archive.entries["index.html"]
	if got := response.Header().Get("Content-Length"); got != strconv.FormatInt(entry.CompressedSize, 10) {
		t.Fatalf("Content-Length = %q, want %d", got, entry.CompressedSize)
	}
	reader, err := gzip.NewReader(bytes.NewReader(response.Body.Bytes()))
	if err != nil {
		t.Fatalf("open response gzip: %v", err)
	}
	defer reader.Close()
	body, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read response gzip: %v", err)
	}
	if got := string(body); got != "<html>packed home</html>" {
		t.Fatalf("body = %q", got)
	}
}

func TestArchiveAddsAcceptEncodingToExistingVaryForIdentityResponse(t *testing.T) {
	archivePath := writeTestArchive(t, map[string]string{
		"index.html": "<html>packed home</html>",
	})
	archive, err := Open(os.DirFS(filepath.Dir(archivePath)), filepath.Base(archivePath))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer archive.file.Close()

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Header("Vary", "Origin")
		c.Next()
	})
	archive.Register(router, "", true)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if got := strings.Join(response.Header().Values("Vary"), ", "); got != "Origin, Accept-Encoding" {
		t.Fatalf("Vary = %q, want Origin, Accept-Encoding", got)
	}
}

func TestAcquireStreamTimesOut(t *testing.T) {
	streams := semaphore.NewWeighted(1)
	if err := streams.Acquire(context.Background(), 1); err != nil {
		t.Fatalf("occupy stream semaphore: %v", err)
	}
	defer streams.Release(1)

	err := acquireStream(context.Background(), streams, 10*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("acquireStream() error = %v, want deadline exceeded", err)
	}
}

func writeTestArchive(t *testing.T, files map[string]string) string {
	t.Helper()
	buffer := bytes.NewBufferString(archiveMagic)
	entries := make([]fileEntry, 0, len(files))
	for name, content := range files {
		offset := int64(buffer.Len())
		writer := gzip.NewWriter(buffer)
		if _, err := writer.Write([]byte(content)); err != nil {
			t.Fatalf("write gzip member %q: %v", name, err)
		}
		if err := writer.Close(); err != nil {
			t.Fatalf("close gzip member %q: %v", name, err)
		}
		entries = append(entries, fileEntry{
			Path:             name,
			Offset:           offset,
			CompressedSize:   int64(buffer.Len()) - offset,
			UncompressedSize: int64(len(content)),
			ContentType:      mime.TypeByExtension(filepath.Ext(name)),
		})
	}
	indexData, err := json.Marshal(manifest{Version: formatVersion, Files: entries})
	if err != nil {
		t.Fatalf("marshal archive index: %v", err)
	}
	indexOffset := uint64(buffer.Len())
	if _, err := buffer.Write(indexData); err != nil {
		t.Fatalf("write archive index: %v", err)
	}
	footer := make([]byte, footerSize)
	copy(footer, footerMagic)
	binary.BigEndian.PutUint64(footer[len(footerMagic):len(footerMagic)+8], indexOffset)
	binary.BigEndian.PutUint64(footer[len(footerMagic)+8:], uint64(len(indexData)))
	if _, err := buffer.Write(footer); err != nil {
		t.Fatalf("write archive footer: %v", err)
	}
	filename := filepath.Join(t.TempDir(), "static.pack")
	if err := os.WriteFile(filename, buffer.Bytes(), 0o600); err != nil {
		t.Fatalf("write test archive: %v", err)
	}
	return filename
}
