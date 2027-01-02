package mosaic

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func listTarGzMembers(t *testing.T, data []byte) map[string]string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	members := make(map[string]string)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		var body string
		if hdr.Typeflag == tar.TypeReg {
			b, _ := io.ReadAll(tr)
			body = string(b)
		} else if hdr.Typeflag == tar.TypeSymlink {
			body = "->" + hdr.Linkname
		}
		members[hdr.Name] = body
	}
	return members
}

func TestPackDirectoryGitignoreExcludeAndSymlinks(t *testing.T) {
	root := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite(".gitignore", "*.log\n!keep.log\nbuild/\n")
	mustWrite(".git/HEAD", "ref: refs/heads/main\n")
	mustWrite("app.go", "package main\n")
	mustWrite("debug.log", "ignored")
	mustWrite("keep.log", "kept")
	mustWrite("build/out.bin", "ignored dir")
	mustWrite("sub/.gitignore", "*.tmp\n")
	mustWrite("sub/a.tmp", "ignored nested")
	mustWrite("sub/b.txt", "kept nested")
	mustWrite("skipme.dat", "explicit exclude")
	if err := os.Symlink("app.go", filepath.Join(root, "link.go")); err != nil {
		t.Fatal(err)
	}

	packed, err := PackDirectory(root, SyncDirOptions{
		RespectGitignore: BoolPtr(true),
		ExcludeGit:       BoolPtr(true),
		Exclude:          []string{"*.dat"},
		Compression:      DirCompressionGzip,
	})
	if err != nil {
		t.Fatal(err)
	}
	if packed.Format != "tar.gz" {
		t.Fatalf("format = %q", packed.Format)
	}
	members := listTarGzMembers(t, packed.Data)
	for _, want := range []string{"./app.go", "./keep.log", "./sub/b.txt", "./link.go"} {
		if _, ok := members[want]; !ok {
			t.Fatalf("missing expected member %q in %v", want, members)
		}
	}
	for _, unwanted := range []string{"./debug.log", "./build/out.bin", "./sub/a.tmp", "./skipme.dat", "./.git/HEAD"} {
		if _, ok := members[unwanted]; ok {
			t.Fatalf("unexpected excluded member %q in %v", unwanted, members)
		}
	}

	// Reject symlinks escaping the sync root.
	outside := filepath.Join(t.TempDir(), "secret.txt")
	_ = os.WriteFile(outside, []byte("nope"), 0o600)
	if err := os.Symlink(outside, filepath.Join(root, "escape_abs")); err != nil {
		t.Fatal(err)
	}
	if _, err := PackDirectory(root, SyncDirOptions{}); err == nil || !strings.Contains(err.Error(), "unsafe symlink") {
		t.Fatalf("expected unsafe symlink error, got %v", err)
	}
	_ = os.Remove(filepath.Join(root, "escape_abs"))

	if err := os.Symlink("../../etc/passwd", filepath.Join(root, "escape_rel")); err != nil {
		t.Fatal(err)
	}
	if _, err := PackDirectory(root, SyncDirOptions{}); err == nil || !strings.Contains(err.Error(), "unsafe symlink") {
		t.Fatalf("expected relative escaping symlink error, got %v", err)
	}
}

func TestSyncDirFastPathAndFallback(t *testing.T) {
	src := t.TempDir()
	_ = os.WriteFile(filepath.Join(src, "hello.txt"), []byte("hello mosaic"), 0o644)

	var gotPath, gotFormat string
	var gotArchive []byte
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes/sb-1/files/archive" {
			var body struct {
				Path    string `json:"path"`
				Format  string `json:"format"`
				Archive string `json:"archive"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotPath = body.Path
			gotFormat = body.Format
			gotArchive, _ = base64.StdEncoding.DecodeString(body.Archive)
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))

	sb := &Sandbox{ID: "sb-1", client: client}
	res, err := sb.SyncDir(context.Background(), src, "/workspace/proj", SyncDirOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/workspace/proj" || gotFormat != "tar.gz" || res.FilesUploaded != 1 || res.BytesSent != int64(len(gotArchive)) {
		t.Fatalf("SyncDir fast path mismatch: path=%q fmt=%q res=%#v", gotPath, gotFormat, res)
	}
	members := listTarGzMembers(t, gotArchive)
	if members["./hello.txt"] != "hello mosaic" {
		t.Fatalf("archive contents = %v", members)
	}

	// 404 fallback should stage via PUT /files/content, extract via POST /exec, and DELETE staged file.
	var stagedPut, execCalled, stagedDeleted bool
	fallbackClient := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes/sb-1/files/archive":
			http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
		case r.Method == http.MethodPut && r.URL.Path == "/v1/sandboxes/sb-1/files/content":
			stagedPut = true
			_ = json.NewEncoder(w).Encode(map[string]any{"size": 100})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes/sb-1/exec":
			execCalled = true
			_ = json.NewEncoder(w).Encode(ExecutionResult{ExitCode: 0, Success: true})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/sandboxes/sb-1/files/content":
			stagedDeleted = true
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	sbFallback := &Sandbox{ID: "sb-1", client: fallbackClient}
	if _, err := sbFallback.SyncDir(context.Background(), src, "/workspace", SyncDirOptions{}); err != nil {
		t.Fatal(err)
	}
	if !stagedPut || !execCalled || !stagedDeleted {
		t.Fatalf("fallback flags: put=%v exec=%v del=%v", stagedPut, execCalled, stagedDeleted)
	}
}

func TestDownloadDirStreamedAndTraversalProtection(t *testing.T) {
	src := t.TempDir()
	_ = os.WriteFile(filepath.Join(src, "file.txt"), []byte("downloaded content"), 0o644)
	packed, err := PackDirectory(src, SyncDirOptions{})
	if err != nil {
		t.Fatal(err)
	}
	mid := len(packed.Data) / 2
	chunk1 := packed.Data[:mid]
	chunk2 := packed.Data[mid:]

	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/sb-1/files/archive" {
			w.Header().Set("Content-Type", "application/x-ndjson")
			line1, _ := json.Marshal(map[string]any{
				"offset":         0,
				"content_base64": base64.StdEncoding.EncodeToString(chunk1),
				"eof":            false,
			})
			line2, _ := json.Marshal(map[string]any{
				"offset":         len(chunk1),
				"content_base64": base64.StdEncoding.EncodeToString(chunk2),
				"eof":            true,
			})
			_, _ = w.Write(append(line1, '\n'))
			_, _ = w.Write(append(line2, '\n'))
			return
		}
		http.NotFound(w, r)
	}))

	sb := &Sandbox{ID: "sb-1", client: client}
	dest := filepath.Join(t.TempDir(), "out")
	gotDest, err := sb.DownloadDir(context.Background(), "/workspace", dest)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(gotDest, "file.txt"))
	if err != nil || string(data) != "downloaded content" {
		t.Fatalf("downloaded file = (%q, %v)", string(data), err)
	}

	// ValidateRemoteDirPath must reject traversal and relative paths.
	for _, bad := range []string{"", "relative/path", "/workspace/../etc", "/workspace\x00bad", "/workspace\nbad"} {
		if _, err := ValidateRemoteDirPath(bad); err == nil {
			t.Fatalf("expected error for remote path %q", bad)
		}
	}

	// SafeExtractTarGz must reject malicious archives with traversal or escaping symlinks.
	makeMaliciousTarGz := func(hdr *tar.Header, body string) []byte {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		if hdr.Typeflag == tar.TypeReg {
			hdr.Size = int64(len(body))
		}
		_ = tw.WriteHeader(hdr)
		if hdr.Typeflag == tar.TypeReg {
			_, _ = tw.Write([]byte(body))
		}
		_ = tw.Close()
		_ = gz.Close()
		return buf.Bytes()
	}

	badArchives := [][]byte{
		makeMaliciousTarGz(&tar.Header{Name: "../escape.txt", Typeflag: tar.TypeReg, Mode: 0o644}, "evil"),
		makeMaliciousTarGz(&tar.Header{Name: "/etc/evil", Typeflag: tar.TypeReg, Mode: 0o644}, "evil"),
		makeMaliciousTarGz(&tar.Header{Name: "sub/link", Typeflag: tar.TypeSymlink, Linkname: "../../etc/passwd"}, ""),
		makeMaliciousTarGz(&tar.Header{Name: "sub/hard", Typeflag: tar.TypeLink, Linkname: "../outside"}, ""),
	}
	for i, bad := range badArchives {
		if err := SafeExtractTarGz(bytes.NewReader(bad), t.TempDir()); err == nil {
			t.Fatalf("expected SafeExtractTarGz to reject malicious archive #%d", i)
		}
	}

	// SafeExtractTarGz must fail closed on all symlink and hardlink entries on download.
	for _, linkArchive := range [][]byte{
		makeMaliciousTarGz(&tar.Header{Name: "link.txt", Typeflag: tar.TypeSymlink, Linkname: "target.txt"}, ""),
		makeMaliciousTarGz(&tar.Header{Name: "sub/link", Typeflag: tar.TypeSymlink, Linkname: "../lib/tool"}, ""),
		makeMaliciousTarGz(&tar.Header{Name: "hard.txt", Typeflag: tar.TypeLink, Linkname: "target.txt"}, ""),
	} {
		err := SafeExtractTarGz(bytes.NewReader(linkArchive), t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "symlinks and hardlinks are not permitted on download") {
			t.Fatalf("expected SafeExtractTarGz to reject link entry with descriptive error, got %v", err)
		}
	}

	// DownloadDir must merge into existing subdirectories without deleting unrelated local files,
	// allow valid double-dot filenames (report..txt), and handle read-only archived directories.
	mergeSrc := t.TempDir()
	_ = os.MkdirAll(filepath.Join(mergeSrc, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(mergeSrc, "sub", "remote.txt"), []byte("from remote"), 0o644)
	_ = os.WriteFile(filepath.Join(mergeSrc, "sub", "report..txt"), []byte("double dots ok"), 0o644)
	mergePacked, err := PackDirectory(mergeSrc, SyncDirOptions{})
	if err != nil {
		t.Fatal(err)
	}
	mergeDest := t.TempDir()
	_ = os.MkdirAll(filepath.Join(mergeDest, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(mergeDest, "sub", "local.txt"), []byte("keep me"), 0o644)
	stageDir := t.TempDir()
	if err := SafeExtractTarGz(bytes.NewReader(mergePacked.Data), stageDir); err != nil {
		t.Fatal(err)
	}
	// Simulate read-only archived subdirectory before publishDownloadTree.
	_ = os.Chmod(filepath.Join(stageDir, "sub"), 0o555)
	if err := publishDownloadTree(stageDir, mergeDest); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(mergeDest, "sub", "local.txt")); err != nil || string(got) != "keep me" {
		t.Fatalf("expected local.txt to be preserved, got (%q, %v)", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Join(mergeDest, "sub", "remote.txt")); err != nil || string(got) != "from remote" {
		t.Fatalf("expected remote.txt to be written, got (%q, %v)", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Join(mergeDest, "sub", "report..txt")); err != nil || string(got) != "double dots ok" {
		t.Fatalf("expected report..txt to be written, got (%q, %v)", string(got), err)
	}

	// publishDownloadTree must handle unreadable archived subdirectories merging into an existing local directory
	// and preserve read-only permissions on newly moved directories.
	unrDest := t.TempDir()
	_ = os.MkdirAll(filepath.Join(unrDest, "sub"), 0o755)
	unrStage := t.TempDir()
	unrSub := filepath.Join(unrStage, "sub")
	_ = os.MkdirAll(unrSub, 0o755)
	_ = os.WriteFile(filepath.Join(unrSub, "file.txt"), []byte("ok"), 0o644)
	_ = os.Chmod(unrSub, 0o000)
	defer os.Chmod(unrSub, 0o755)
	roNewDir := filepath.Join(unrStage, "z_ro_dir")
	_ = os.MkdirAll(roNewDir, 0o755)
	_ = os.WriteFile(filepath.Join(roNewDir, "target.txt"), []byte("ro"), 0o644)
	_ = os.Chmod(roNewDir, 0o555)
	defer os.Chmod(roNewDir, 0o755)
	if err := publishDownloadTree(unrStage, unrDest); err != nil {
		t.Fatalf("expected unreadable archived dir merge to succeed, got %v", err)
	}
	publishedRO := filepath.Join(unrDest, "z_ro_dir")
	defer os.Chmod(publishedRO, 0o755)
	if info, err := os.Lstat(publishedRO); err != nil || info.Mode().Perm() != 0o555 {
		t.Fatalf("expected newly moved dir to preserve 0555 mode, got (%v, %v)", info, err)
	}
}
