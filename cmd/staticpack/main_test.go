package main

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestPackModulesCreatesOneArchivePerDirectory(t *testing.T) {
	root := t.TempDir()
	for module, content := range map[string]string{
		"main":  "main index",
		"alert": "alert index",
	} {
		moduleDir := filepath.Join(root, module)
		if err := os.MkdirAll(moduleDir, 0o755); err != nil {
			t.Fatalf("create %s directory: %v", module, err)
		}
		if err := os.WriteFile(filepath.Join(moduleDir, "index.html"), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s index: %v", module, err)
		}
	}

	if err := packModules(root); err != nil {
		t.Fatalf("packModules() error = %v", err)
	}

	for _, module := range []string{"main", "alert"} {
		archivePath := filepath.Join(root, module+".pack")
		data, err := os.ReadFile(archivePath)
		if err != nil {
			t.Fatalf("read %s archive: %v", module, err)
		}
		if string(data[:len(archiveMagic)]) != archiveMagic {
			t.Fatalf("%s archive has invalid header", module)
		}
		footer := data[len(data)-footerSize:]
		indexOffset := binary.BigEndian.Uint64(footer[len(footerMagic) : len(footerMagic)+8])
		indexLength := binary.BigEndian.Uint64(footer[len(footerMagic)+8:])
		var index manifest
		if err := json.Unmarshal(data[indexOffset:indexOffset+indexLength], &index); err != nil {
			t.Fatalf("decode %s archive index: %v", module, err)
		}
		if len(index.Files) != 1 || index.Files[0].Path != "index.html" {
			t.Fatalf("%s archive files = %#v, want index.html", module, index.Files)
		}
	}
}
