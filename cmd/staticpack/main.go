// Command staticpack packs a directory into a seekable archive containing one
// gzip member per file. The index is stored at the end of the archive so the
// payload offsets can be written without buffering compressed files in memory.
package main

import (
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	archiveMagic  = "TSPACK01"
	footerMagic   = "TSPIDX01"
	footerSize    = len(footerMagic) + 8 + 8
	formatVersion = 1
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

func main() {
	src := flag.String("src", "", "directory containing static files")
	dst := flag.String("out", "", "output archive path")
	root := flag.String("root", "", "pack every direct child directory as <name>.pack")
	flag.Parse()

	if *root != "" {
		if *src != "" || *dst != "" {
			flag.Usage()
			os.Exit(2)
		}
		if err := packModules(*root); err != nil {
			fmt.Fprintln(os.Stderr, "staticpack:", err)
			os.Exit(1)
		}
		return
	}
	if *src == "" || *dst == "" {
		flag.Usage()
		os.Exit(2)
	}

	count, rawSize, packedSize, err := pack(*src, *dst)
	if err != nil {
		fmt.Fprintln(os.Stderr, "staticpack:", err)
		os.Exit(1)
	}
	fmt.Printf("packed %d files: %s -> %s (%.1f%% smaller)\n", count,
		formatBytes(rawSize), formatBytes(packedSize),
		percentSmaller(rawSize, packedSize))
}

func packModules(root string) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("resolve module root: %w", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("read module root: %w", err)
	}
	modules := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			modules = append(modules, entry.Name())
		}
	}
	if len(modules) == 0 {
		return fmt.Errorf("no module directories found in %s", root)
	}
	for _, module := range modules {
		source := filepath.Join(root, module)
		destination := filepath.Join(root, module+".pack")
		count, rawSize, packedSize, err := pack(source, destination)
		if err != nil {
			return fmt.Errorf("pack module %q: %w", module, err)
		}
		fmt.Printf("packed %s: %d files, %s -> %s (%.1f%% smaller)\n", module,
			count, formatBytes(rawSize), formatBytes(packedSize), percentSmaller(rawSize, packedSize))
	}
	return nil
}

func pack(src, dst string) (count int, rawSize, packedSize int64, err error) {
	sourceDir, err := filepath.Abs(src)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("resolve source directory: %w", err)
	}
	info, err := os.Stat(sourceDir)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("stat source directory: %w", err)
	}
	if !info.IsDir() {
		return 0, 0, 0, fmt.Errorf("source is not a directory: %s", sourceDir)
	}

	destination, err := filepath.Abs(dst)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("resolve output path: %w", err)
	}
	if rel, relErr := filepath.Rel(sourceDir, destination); relErr == nil &&
		rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return 0, 0, 0, errors.New("output archive must be outside the source directory")
	}

	paths := make([]string, 0)
	err = filepath.WalkDir(sourceDir, func(filename string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if filename == sourceDir {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symbolic links are not supported: %s", filename)
		}
		if entry.IsDir() {
			return nil
		}
		fileInfo, err := entry.Info()
		if err != nil {
			return err
		}
		if !fileInfo.Mode().IsRegular() {
			return fmt.Errorf("only regular files are supported: %s", filename)
		}
		rel, err := filepath.Rel(sourceDir, filename)
		if err != nil {
			return err
		}
		paths = append(paths, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return 0, 0, 0, fmt.Errorf("scan source directory: %w", err)
	}
	sort.Strings(paths)
	if len(paths) == 0 {
		return 0, 0, 0, errors.New("source directory contains no files")
	}

	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return 0, 0, 0, fmt.Errorf("create output directory: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(destination), ".staticpack-*.tmp")
	if err != nil {
		return 0, 0, 0, fmt.Errorf("create temporary archive: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err := tmp.WriteString(archiveMagic); err != nil {
		_ = tmp.Close()
		return 0, 0, 0, fmt.Errorf("write archive header: %w", err)
	}

	entries := make([]fileEntry, 0, len(paths))
	for _, rel := range paths {
		fullPath := filepath.Join(sourceDir, filepath.FromSlash(rel))
		input, err := os.Open(fullPath)
		if err != nil {
			_ = tmp.Close()
			return 0, 0, 0, fmt.Errorf("open %s: %w", rel, err)
		}
		fileInfo, err := input.Stat()
		if err != nil {
			_ = input.Close()
			_ = tmp.Close()
			return 0, 0, 0, fmt.Errorf("stat %s: %w", rel, err)
		}

		offset, err := tmp.Seek(0, io.SeekCurrent)
		if err != nil {
			_ = input.Close()
			_ = tmp.Close()
			return 0, 0, 0, fmt.Errorf("get archive position: %w", err)
		}
		gz, err := gzip.NewWriterLevel(tmp, gzip.BestCompression)
		if err != nil {
			_ = input.Close()
			_ = tmp.Close()
			return 0, 0, 0, fmt.Errorf("create gzip writer for %s: %w", rel, err)
		}
		// Leave optional gzip metadata empty and fixed for reproducible output.
		gz.Name = ""
		gz.Comment = ""
		gz.ModTime = time.Time{}
		_, copyErr := io.Copy(gz, input)
		closeGzipErr := gz.Close()
		closeInputErr := input.Close()
		if copyErr != nil {
			_ = tmp.Close()
			return 0, 0, 0, fmt.Errorf("compress %s: %w", rel, copyErr)
		}
		if closeGzipErr != nil {
			_ = tmp.Close()
			return 0, 0, 0, fmt.Errorf("finish gzip member for %s: %w", rel, closeGzipErr)
		}
		if closeInputErr != nil {
			_ = tmp.Close()
			return 0, 0, 0, fmt.Errorf("close %s: %w", rel, closeInputErr)
		}
		end, err := tmp.Seek(0, io.SeekCurrent)
		if err != nil {
			_ = tmp.Close()
			return 0, 0, 0, fmt.Errorf("get archive position: %w", err)
		}

		contentType := mime.TypeByExtension(strings.ToLower(filepath.Ext(rel)))
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		entries = append(entries, fileEntry{
			Path:             rel,
			Offset:           offset,
			CompressedSize:   end - offset,
			UncompressedSize: fileInfo.Size(),
			ContentType:      contentType,
		})
		rawSize += fileInfo.Size()
	}

	indexOffset, err := tmp.Seek(0, io.SeekCurrent)
	if err != nil {
		_ = tmp.Close()
		return 0, 0, 0, fmt.Errorf("get index position: %w", err)
	}
	indexData, err := json.Marshal(manifest{Version: formatVersion, Files: entries})
	if err != nil {
		_ = tmp.Close()
		return 0, 0, 0, fmt.Errorf("encode archive index: %w", err)
	}
	if _, err := tmp.Write(indexData); err != nil {
		_ = tmp.Close()
		return 0, 0, 0, fmt.Errorf("write archive index: %w", err)
	}
	footer := make([]byte, footerSize)
	copy(footer, footerMagic)
	binary.BigEndian.PutUint64(footer[len(footerMagic):len(footerMagic)+8], uint64(indexOffset))
	binary.BigEndian.PutUint64(footer[len(footerMagic)+8:], uint64(len(indexData)))
	if _, err := tmp.Write(footer); err != nil {
		_ = tmp.Close()
		return 0, 0, 0, fmt.Errorf("write archive footer: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return 0, 0, 0, fmt.Errorf("sync archive: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return 0, 0, 0, fmt.Errorf("close archive: %w", err)
	}
	if err := os.Rename(tmpName, destination); err != nil {
		return 0, 0, 0, fmt.Errorf("install archive: %w", err)
	}
	packedInfo, err := os.Stat(destination)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("stat completed archive: %w", err)
	}
	return len(entries), rawSize, packedInfo.Size(), nil
}

func formatBytes(size int64) string {
	return fmt.Sprintf("%.2f MiB", float64(size)/(1024*1024))
}

func percentSmaller(rawSize, packedSize int64) float64 {
	if rawSize == 0 {
		return 0
	}
	return (1 - float64(packedSize)/float64(rawSize)) * 100
}
