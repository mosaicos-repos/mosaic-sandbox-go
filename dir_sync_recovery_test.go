package mosaic

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDownloadTypeConflictPreservesAllLocalFiles(t *testing.T) {
	stage, destination := t.TempDir(), t.TempDir()
	for _, root := range []string{stage, destination} {
		if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte(root), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(destination, "reports"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, "reports", "draft.txt"), []byte("local draft"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "reports"), []byte("remote report"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := publishDownloadTree(stage, destination); err == nil {
		t.Fatal("expected a directory/file conflict")
	}
	for rel, want := range map[string]string{"a.txt": destination, "reports/draft.txt": "local draft"} {
		got, err := os.ReadFile(filepath.Join(destination, filepath.FromSlash(rel)))
		if err != nil || string(got) != want {
			t.Fatalf("local %s changed: %q, %v", rel, got, err)
		}
	}
}

func TestArchiveLargerThanScannerLimitUsesBoundedRanges(t *testing.T) {
	archive := make([]byte, 9*1024*1024+17)
	for i := range archive {
		archive[i] = byte(i % 251)
	}
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("stream") != "1" {
			t.Error("archive request did not select streaming")
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		encoder := json.NewEncoder(w)
		// Match edge/src/archives.ts: each range is at most 1 MiB raw.
		const chunkBytes = 1024 * 1024
		for offset := 0; offset < len(archive); offset += chunkBytes {
			end := min(offset+chunkBytes, len(archive))
			if err := encoder.Encode(map[string]any{
				"content_base64": base64.StdEncoding.EncodeToString(archive[offset:end]),
				"offset":         offset, "size": end - offset, "total_size": len(archive),
				"version": "ordinary-fixture", "eof": end == len(archive),
			}); err != nil {
				return
			}
		}
	}))
	got, err := (&Sandbox{ID: "sb", client: client}).fetchArchiveBytes(context.Background(), "/workspace")
	if err != nil || !bytes.Equal(got, archive) {
		t.Fatalf("multi-range archive: bytes=%d, err=%v", len(got), err)
	}
}

func testEmptyFileArchive(t *testing.T, names ...string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	gz := gzip.NewWriter(&buffer)
	tw := tar.NewWriter(gz)
	for _, name := range names {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func TestExtractEntryBudgetIncludesFilesAndImplicitParents(t *testing.T) {
	for _, names := range [][]string{{"one", "two", "three"}, {"one/two/three"}} {
		t.Run(fmt.Sprint(names), func(t *testing.T) {
			archive := testEmptyFileArchive(t, names...)
			if err := safeExtractTarGz(bytes.NewReader(archive), t.TempDir(), 2); err == nil || !strings.Contains(err.Error(), "entry count") {
				t.Fatalf("expected entry budget error, got %v", err)
			}
			if err := safeExtractTarGz(bytes.NewReader(archive), t.TempDir(), 3); err != nil {
				t.Fatalf("archive fitting entry budget: %v", err)
			}
		})
	}
}

func TestArchiveMembersRejectStreamSeparators(t *testing.T) {
	for _, name := range []string{"report:metadata", "sub/report:metadata", "sub/a:b/file"} {
		if _, err := safeMemberPartsForPlatform(name, true); err == nil {
			t.Errorf("stream separator accepted in %q", name)
		}
	}
	if _, err := safeMemberParts("sub/report..txt"); err != nil {
		t.Fatal(err)
	}
}

func TestUnixDownloadAllowsLiteralColonNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("colons are stream separators on Windows")
	}
	destination := t.TempDir()
	archive := testEmptyFileArchive(t, "logs/build-12:34.txt")
	if err := SafeExtractTarGz(bytes.NewReader(archive), destination); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(destination, "logs", "build-12:34.txt")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("literal Unix filename: %v, %v", info, err)
	}
}

func TestPackDirectoryNormalizesNativeSymlinkTarget(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "target.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.FromSlash("../target.txt"), filepath.Join(root, "sub", "link")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	archive, err := PackDirectory(root, SyncDirOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := listTarGzMembers(t, archive.Data)["./sub/link"]; got != "->../target.txt" {
		t.Fatalf("archive link target = %q", got)
	}
}
