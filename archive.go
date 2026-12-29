// Package staticpack serves seekable archives containing one gzip member per file.
package staticpack

import (
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/sync/semaphore"
)

const (
	archiveMagic                = "TSPACK01"
	footerMagic                 = "TSPIDX01"
	footerSize                  = 24
	formatVersion               = 1
	maxIndexSize                = 16 << 20
	maxFiles                    = 100000
	maxStreams                  = 32
	defaultStreamAcquireTimeout = 10 * time.Second
)

type manifest struct {
	Version int         `json:"version"`
	Files   []fileEntry `json:"files"`
}

type fileEntry struct {
	Path             string `json:"path"`
	Offset           int64  `json:"offset"`
	CompressedSize   int64  `json:"compressedSize"`
	UncompressedSize int64  `json:"uncompressedSize"`
	ContentType      string `json:"contentType"`
}

// Archive serves files from an embedded or filesystem-backed static pack.
// The opened file stays alive for the lifetime of the archive.
type Archive struct {
	file                 fs.File
	reader               io.ReaderAt
	entries              map[string]fileEntry
	streams              *semaphore.Weighted
	streamAcquireTimeout time.Duration
	logger               Logger
}

// Logger receives archive diagnostics. Implementations must be safe for
// concurrent use. The interface is compatible with badger.Logger.
type Logger interface {
	Errorf(format string, args ...interface{})
	Warningf(format string, args ...interface{})
	Infof(format string, args ...interface{})
	Debugf(format string, args ...interface{})
}

// NopLogger discards all log messages.
type NopLogger struct{}

func (NopLogger) Errorf(string, ...interface{})   {}
func (NopLogger) Warningf(string, ...interface{}) {}
func (NopLogger) Infof(string, ...interface{})    {}
func (NopLogger) Debugf(string, ...interface{})   {}

// OpenOption configures an Archive opened by Open.
type OpenOption func(*openConfig) error

type openConfig struct {
	maxStreams           int64
	streamAcquireTimeout time.Duration
	logger               Logger
}

// WithMaxStreams sets the maximum number of resource streams handled
// concurrently by an Archive. The value must be positive.
func WithMaxStreams(maxStreams int64) OpenOption {
	return func(config *openConfig) error {
		if maxStreams <= 0 {
			return fmt.Errorf("maxStreams must be positive: %d", maxStreams)
		}
		config.maxStreams = maxStreams
		return nil
	}
}

// WithStreamAcquireTimeout sets how long a request waits for a resource stream
// slot before it is rejected. The value must be positive.
func WithStreamAcquireTimeout(timeout time.Duration) OpenOption {
	return func(config *openConfig) error {
		if timeout <= 0 {
			return fmt.Errorf("stream acquire timeout must be positive: %s", timeout)
		}
		config.streamAcquireTimeout = timeout
		return nil
	}
}

// WithLogger sets the logger used by an Archive. If omitted, Open uses NopLogger.
func WithLogger(logger Logger) OpenOption {
	return func(config *openConfig) error {
		if logger == nil {
			return errors.New("logger must not be nil")
		}
		config.logger = logger
		return nil
	}
}

// Open opens and validates the archive named by name in fsys.
func Open(fsys fs.FS, name string, options ...OpenOption) (*Archive, error) {
	config := openConfig{
		maxStreams:           maxStreams,
		streamAcquireTimeout: defaultStreamAcquireTimeout,
		logger:               NopLogger{},
	}
	for _, option := range options {
		if option == nil {
			return nil, errors.New("nil archive open option")
		}
		if err := option(&config); err != nil {
			return nil, err
		}
	}
	file, err := fsys.Open(name)
	if err != nil {
		return nil, err
	}
	closeOnError := true
	defer func() {
		if closeOnError {
			_ = file.Close()
		}
	}()

	reader, ok := file.(io.ReaderAt)
	if !ok {
		return nil, fmt.Errorf("archive %q does not support random access", name)
	}
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat archive: %w", err)
	}
	if info.Size() < int64(len(archiveMagic)+footerSize) {
		return nil, errors.New("archive is too small")
	}

	header := make([]byte, len(archiveMagic))
	if _, err := reader.ReadAt(header, 0); err != nil {
		return nil, fmt.Errorf("read archive header: %w", err)
	}
	if string(header) != archiveMagic {
		return nil, errors.New("invalid archive header")
	}

	footer := make([]byte, footerSize)
	if _, err := reader.ReadAt(footer, info.Size()-footerSize); err != nil {
		return nil, fmt.Errorf("read archive footer: %w", err)
	}
	if string(footer[:len(footerMagic)]) != footerMagic {
		return nil, errors.New("invalid archive footer")
	}
	indexOffset := binary.BigEndian.Uint64(footer[len(footerMagic) : len(footerMagic)+8])
	indexLength := binary.BigEndian.Uint64(footer[len(footerMagic)+8:])
	indexEnd := indexOffset + indexLength
	footerOffset := uint64(info.Size() - footerSize)
	if indexOffset < uint64(len(archiveMagic)) || indexEnd < indexOffset || indexEnd != footerOffset || indexLength > maxIndexSize {
		return nil, errors.New("invalid archive index bounds")
	}

	indexData := make([]byte, int(indexLength))
	if _, err := reader.ReadAt(indexData, int64(indexOffset)); err != nil {
		return nil, fmt.Errorf("read archive index: %w", err)
	}
	var index manifest
	if err := json.Unmarshal(indexData, &index); err != nil {
		return nil, fmt.Errorf("decode archive index: %w", err)
	}
	if index.Version != formatVersion {
		return nil, fmt.Errorf("unsupported archive version %d", index.Version)
	}
	if len(index.Files) > maxFiles {
		return nil, fmt.Errorf("archive contains too many files: %d", len(index.Files))
	}

	entries := make(map[string]fileEntry, len(index.Files))
	for _, entry := range index.Files {
		if !fs.ValidPath(entry.Path) || entry.Path == "." {
			return nil, fmt.Errorf("invalid archive path %q", entry.Path)
		}
		if entry.Offset < int64(len(archiveMagic)) || entry.CompressedSize <= 0 || entry.UncompressedSize < 0 ||
			entry.Offset > int64(indexOffset) || entry.CompressedSize > int64(indexOffset)-entry.Offset {
			return nil, fmt.Errorf("invalid archive entry bounds for %q", entry.Path)
		}
		if _, exists := entries[entry.Path]; exists {
			return nil, fmt.Errorf("duplicate archive path %q", entry.Path)
		}
		entries[entry.Path] = entry
	}

	closeOnError = false
	return &Archive{
		file:                 file,
		reader:               reader,
		entries:              entries,
		streams:              semaphore.NewWeighted(config.maxStreams),
		streamAcquireTimeout: config.streamAcquireTimeout,
		logger:               config.logger,
	}, nil
}

// Register adds handlers for all entries under mountPrefix. An empty prefix
// serves the archive at the site root.
func (archive *Archive) Register(router gin.IRoutes, mountPrefix string, registerRoot bool) {
	fullPath := func(name string) string {
		if mountPrefix == "" {
			return "/" + name
		}
		return path.Join(mountPrefix, name)
	}

	topLevel := make(map[string]bool)
	for name := range archive.entries {
		first, _, hasMore := strings.Cut(name, "/")
		if hasMore {
			topLevel[first] = true
		} else if _, exists := topLevel[first]; !exists {
			topLevel[first] = false
		}
	}

	if _, ok := archive.entries["index.html"]; ok {
		archive.registerExact(router, fullPath("index.html"), "index.html")
		if registerRoot {
			archive.registerExact(router, "/", "index.html")
		} else if mountPrefix != "" {
			archive.registerExact(router, mountPrefix, "index.html")
		}
	}

	names := make([]string, 0, len(topLevel))
	for name := range topLevel {
		if name != "index.html" && !(mountPrefix == "" && name == "debug") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		if topLevel[name] {
			prefix := name
			route := fullPath(prefix) + "/*filepath"
			handler := func(c *gin.Context) {
				rel := strings.TrimPrefix(c.Param("filepath"), "/")
				if rel == "" {
					rel = "index.html"
				}
				archive.Serve(c, prefix+"/"+rel)
			}
			router.GET(route, handler)
			router.HEAD(route, handler)
			if _, ok := archive.entries[prefix+"/index.html"]; ok {
				archive.registerExact(router, fullPath(prefix), prefix+"/index.html")
			}
			continue
		}
		archive.registerExact(router, fullPath(name), name)
	}
}

func (archive *Archive) registerExact(router gin.IRoutes, route, entryPath string) {
	handler := func(c *gin.Context) {
		archive.Serve(c, entryPath)
	}
	router.GET(route, handler)
	router.HEAD(route, handler)
}

// Serve writes one archive entry to the response, preserving its precompressed
// gzip representation when the client accepts gzip.
func (archive *Archive) Serve(c *gin.Context, name string) {
	entry, ok := archive.entries[name]
	if !ok {
		c.Status(http.StatusNotFound)
		return
	}

	if c.Request.Method != http.MethodHead {
		if err := acquireStream(c.Request.Context(), archive.streams, archive.streamAcquireTimeout); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				archive.logger.Warningf("timed out waiting for static resource stream path=%q: %v", name, err)
				c.AbortWithStatus(http.StatusServiceUnavailable)
				return
			}
			if !errors.Is(err, context.Canceled) {
				archive.logger.Errorf("failed waiting for static resource stream path=%q: %v", name, err)
			}
			return
		}
		defer archive.streams.Release(1)
	}

	c.Header("Content-Type", entry.ContentType)
	c.Header("Accept-Ranges", "none")
	addVaryHeader(c.Writer.Header(), "Accept-Encoding")
	useGzip := acceptsGzip(c.GetHeader("Accept-Encoding"))
	if useGzip {
		c.Header("Content-Encoding", "gzip")
		c.Header("Content-Length", strconv.FormatInt(entry.CompressedSize, 10))
	} else {
		c.Header("Content-Length", strconv.FormatInt(entry.UncompressedSize, 10))
	}
	if c.Request.Method == http.MethodHead {
		c.Status(http.StatusOK)
		return
	}

	compressed := io.NewSectionReader(archive.reader, entry.Offset, entry.CompressedSize)
	c.Status(http.StatusOK)
	if useGzip {
		if _, err := io.CopyN(c.Writer, compressed, entry.CompressedSize); err != nil {
			archive.logger.Errorf("failed to stream packed static resource path=%q: %v", name, err)
		}
		return
	}
	reader, err := gzip.NewReader(compressed)
	if err != nil {
		archive.logger.Errorf("failed to open packed static resource path=%q: %v", name, err)
		return
	}
	defer reader.Close()
	if _, err := io.Copy(c.Writer, reader); err != nil {
		archive.logger.Errorf("failed to stream packed static resource path=%q: %v", name, err)
	}
}

func addVaryHeader(header http.Header, value string) {
	for _, line := range header.Values("Vary") {
		for _, existing := range strings.Split(line, ",") {
			existing = strings.TrimSpace(existing)
			if existing == "*" || strings.EqualFold(existing, value) {
				return
			}
		}
	}
	header.Add("Vary", value)
}

func acquireStream(ctx context.Context, streams *semaphore.Weighted, timeout time.Duration) error {
	acquireCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := streams.Acquire(acquireCtx, 1); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("acquire static stream semaphore timeout: %w", err)
		}
		return fmt.Errorf("failed to acquire static stream semaphore: %w", err)
	}
	return nil
}

func acceptsGzip(header string) bool {
	wildcardSeen := false
	wildcardAllowed := false
	for _, item := range strings.Split(header, ",") {
		parts := strings.Split(strings.TrimSpace(item), ";")
		coding := strings.TrimSpace(parts[0])
		if !strings.EqualFold(coding, "gzip") && coding != "*" {
			continue
		}
		quality := 1.0
		for _, parameter := range parts[1:] {
			key, value, ok := strings.Cut(strings.TrimSpace(parameter), "=")
			if ok && strings.EqualFold(strings.TrimSpace(key), "q") {
				parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				if err != nil || parsed <= 0 || parsed > 1 {
					quality = 0
				} else {
					quality = parsed
				}
				break
			}
		}
		if strings.EqualFold(coding, "gzip") {
			return quality > 0
		}
		wildcardSeen = true
		wildcardAllowed = quality > 0
	}
	return wildcardSeen && wildcardAllowed
}
