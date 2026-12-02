package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPackageLibraryWritesOneRootEntryAndChecksum(t *testing.T) {
	directory := t.TempDir()
	libraryPath := filepath.Join(directory, "sub2api-balance.so")
	archivePath := filepath.Join(directory, "sub2api-balance_0.1.0_linux_amd64.zip")
	checksumPath := archivePath + ".sha256"
	if err := os.WriteFile(libraryPath, []byte("plugin-binary"), 0o644); err != nil {
		t.Fatalf("write library: %v", err)
	}

	archiveData, err := packageLibrary(libraryPath, archivePath)
	if err != nil {
		t.Fatalf("packageLibrary() error = %v", err)
	}
	if err := writeChecksum(checksumPath, archivePath, archiveData); err != nil {
		t.Fatalf("writeChecksum() error = %v", err)
	}

	reader, err := zip.NewReader(bytes.NewReader(archiveData), int64(len(archiveData)))
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	if len(reader.File) != 1 || reader.File[0].Name != "sub2api-balance.so" {
		t.Fatalf("zip entries = %+v", reader.File)
	}
	if reader.File[0].FileInfo().Mode().Perm() != 0o755 {
		t.Fatalf("zip entry mode = %o, want 755", reader.File[0].FileInfo().Mode().Perm())
	}

	checksumRaw, err := os.ReadFile(checksumPath)
	if err != nil {
		t.Fatalf("read checksum: %v", err)
	}
	sum := sha256.Sum256(archiveData)
	want := hex.EncodeToString(sum[:]) + "  " + filepath.Base(archivePath) + "\n"
	if string(checksumRaw) != want {
		t.Fatalf("checksum = %q, want %q", checksumRaw, want)
	}
	if strings.Contains(string(checksumRaw), string(filepath.Separator)+filepath.Base(archivePath)) {
		t.Fatalf("checksum contains a path: %q", checksumRaw)
	}
}
