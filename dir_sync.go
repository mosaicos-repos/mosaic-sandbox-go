package mosaic

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
)

// DirCompression controls compression when packing a directory for upload.
type DirCompression string

const (
	DirCompressionGzip DirCompression = "gzip"
	DirCompressionNone DirCompression = "none"

	maxDownloadArchiveBytes   = 256 * 1024 * 1024
	maxDownloadArchiveEntries = 100_000
)

// SyncDirOptions configures Sandbox.SyncDir, Sandbox.UploadDir, and PackDirectory.
type SyncDirOptions struct {
	Exclude          []string
	ExcludeFunc      func(relPath string) bool
	RespectGitignore *bool
	ExcludeGit       *bool
	Compression      DirCompression
	CompressLevel    int
}

// DirSyncResult summarizes a compressed directory upload into a sandbox.
type DirSyncResult struct {
	RemotePath        string  `json:"remote_path"`
	FilesUploaded     int     `json:"files_uploaded"`
	BytesSent         int64   `json:"bytes_sent"`
	UncompressedBytes int64   `json:"uncompressed_bytes"`
	Format            string  `json:"format"`
	DurationMS        float64 `json:"duration_ms"`
}

// PackedDirectory is the in-memory archive and metadata produced by PackDirectory.
type PackedDirectory struct {
	Data              []byte
	Format            string
	FilesUploaded     int
	UncompressedBytes int64
}

// BoolPtr returns a pointer to v, useful for optional boolean options.
func BoolPtr(v bool) *bool { return &v }

// ValidateRemoteDirPath ensures remotePath is a non-empty absolute path free of
// control characters and ".." traversal segments.
func ValidateRemoteDirPath(remotePath string) (string, error) {
	if remotePath == "" {
		return "", errors.New("remote_path must be a non-empty absolute path")
	}
	if !strings.HasPrefix(remotePath, "/") {
		return "", fmt.Errorf("remote_path must be absolute (got %q)", remotePath)
	}
	if strings.ContainsAny(remotePath, "\x00\n\r") {
		return "", fmt.Errorf("remote_path contains unsafe control characters: %q", remotePath)
	}
	for _, seg := range strings.Split(remotePath, "/") {
		if seg == ".." {
			return "", fmt.Errorf("remote_path must not contain '..' traversal segments: %q", remotePath)
		}
	}
	return remotePath, nil
}

func validateArchiveMemberPath(relPath string) error {
	if relPath == "" || strings.HasPrefix(relPath, "/") || strings.Contains(relPath, "\\") || strings.ContainsRune(relPath, 0) {
		return fmt.Errorf("unsafe archive member path: %q", relPath)
	}
	parts := strings.Split(relPath, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("unsafe archive member path: %q", relPath)
		}
	}
	if len(parts[0]) >= 2 && parts[0][1] == ':' {
		return fmt.Errorf("unsafe archive member path: %q", relPath)
	}
	return nil
}

func isWithinRoot(candidate, rootReal string) bool {
	if candidate == rootReal {
		return true
	}
	prefix := rootReal
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return strings.HasPrefix(candidate, prefix)
}

func validateSymlinkTarget(rootReal, linkPath, relPath string) (string, error) {
	target, err := os.Readlink(linkPath)
	if err != nil {
		return "", err
	}
	if filepath.IsAbs(target) || strings.HasPrefix(target, "/") {
		return "", fmt.Errorf("unsafe symlink %q points to absolute path %q outside sync root", relPath, target)
	}
	linkDirReal, err := filepath.EvalSymlinks(filepath.Dir(linkPath))
	if err != nil {
		return "", err
	}
	lexical := filepath.Clean(filepath.Join(linkDirReal, target))
	if !isWithinRoot(lexical, rootReal) {
		return "", fmt.Errorf("unsafe symlink %q -> %q escapes sync root", relPath, target)
	}
	if resolved, err := filepath.EvalSymlinks(filepath.Join(linkDirReal, target)); err == nil {
		if !isWithinRoot(resolved, rootReal) {
			return "", fmt.Errorf("unsafe symlink %q -> %q resolves outside sync root", relPath, target)
		}
	}
	// Tar link names use POSIX separators even when Readlink returned a
	// native Windows path.
	return filepath.ToSlash(target), nil
}

var posixCharClasses = map[string]string{
	"alnum":  "A-Za-z0-9",
	"alpha":  "A-Za-z",
	"blank":  " \t",
	"cntrl":  `\x00-\x1f\x7f`,
	"digit":  "0-9",
	"graph":  `\x21-\x7e`,
	"lower":  "a-z",
	"print":  `\x20-\x7e`,
	"punct":  `!"#$%&'()*+,\-./:;<=>?@\[\\\]^_` + "`" + `{|}~`,
	"space":  ` \t\n\r\f\v`,
	"upper":  "A-Z",
	"xdigit": "0-9A-Fa-f",
}

func globToRegex(pattern string) string {
	var out strings.Builder
	n := len(pattern)
	for i := 0; i < n; {
		ch := pattern[i]
		switch ch {
		case '\\':
			if i+1 < n {
				out.WriteString(regexp.QuoteMeta(string(pattern[i+1])))
				i += 2
			} else {
				out.WriteString(`\\`)
				i++
			}
		case '*':
			atSegStart := i == 0 || pattern[i-1] == '/'
			if atSegStart && i+1 < n && pattern[i+1] == '*' {
				if i+2 < n && pattern[i+2] == '/' {
					out.WriteString(`(?:.*/)?`)
					i += 3
				} else if i+2 == n {
					out.WriteString(`.*`)
					i += 2
				} else {
					for i < n && pattern[i] == '*' {
						i++
					}
					out.WriteString(`[^/]*`)
				}
			} else {
				for i < n && pattern[i] == '*' {
					i++
				}
				out.WriteString(`[^/]*`)
			}
		case '?':
			out.WriteString(`[^/]`)
			i++
		case '[':
			j := i + 1
			neg := false
			if j < n && (pattern[j] == '!' || pattern[j] == '^') {
				neg = true
				j++
			}
			var body strings.Builder
			if j < n && pattern[j] == ']' {
				body.WriteString(`\]`)
				j++
			}
			closed := false
			for j < n {
				if pattern[j] == '\\' && j+1 < n {
					body.WriteByte('\\')
					body.WriteByte(pattern[j+1])
					j += 2
				} else if j+1 < n && pattern[j] == '[' && pattern[j+1] == ':' {
					endCls := strings.Index(pattern[j+2:], ":]")
					if endCls != -1 {
						clsName := pattern[j+2 : j+2+endCls]
						if mapped, ok := posixCharClasses[clsName]; ok {
							body.WriteString(mapped)
							j = j + 2 + endCls + 2
							continue
						}
					}
					body.WriteString(`\[`)
					j++
				} else if pattern[j] == ']' {
					closed = true
					break
				} else {
					body.WriteByte(pattern[j])
					j++
				}
			}
			if !closed {
				out.WriteString(`\[`)
				i++
			} else {
				if neg {
					out.WriteString(`[^/` + body.String() + `]`)
				} else {
					out.WriteString(`[` + body.String() + `]`)
				}
				i = j + 1
			}
		default:
			out.WriteString(regexp.QuoteMeta(string(ch)))
			i++
		}
	}
	return out.String()
}

type gitIgnoreRule struct {
	baseRel    string
	rootPrefix string
	negated    bool
	dirOnly    bool
	anchored   bool
	regex      *regexp.Regexp
}

func (r gitIgnoreRule) matches(relPath string, isDir bool) bool {
	if r.dirOnly && !isDir {
		return false
	}
	var sub string
	switch {
	case r.rootPrefix != "":
		sub = r.rootPrefix + "/" + relPath
	case r.baseRel != "":
		prefix := r.baseRel + "/"
		if !strings.HasPrefix(relPath, prefix) {
			return false
		}
		sub = strings.TrimPrefix(relPath, prefix)
	default:
		sub = relPath
	}
	if r.anchored {
		return r.regex.MatchString(sub)
	}
	basename := sub
	if idx := strings.LastIndexByte(sub, '/'); idx >= 0 {
		basename = sub[idx+1:]
	}
	return r.regex.MatchString(basename)
}

func stripUnescapedTrailingSpaces(line string) string {
	end := len(line)
	for end > 0 && line[end-1] == ' ' {
		bs := 0
		for k := end - 2; k >= 0 && line[k] == '\\'; k-- {
			bs++
		}
		if bs%2 == 1 {
			break
		}
		end--
	}
	return line[:end]
}

func parseGitIgnoreLines(lines []string, baseRel, rootPrefix string) []gitIgnoreRule {
	var rules []gitIgnoreRule
	for _, raw := range lines {
		line := stripUnescapedTrailingSpaces(strings.TrimRight(raw, "\r\n"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		negated := false
		if strings.HasPrefix(line, "!") {
			negated = true
			line = line[1:]
		} else if strings.HasPrefix(line, `\#`) || strings.HasPrefix(line, `\!`) {
			line = line[1:]
		}
		if line == "" {
			continue
		}
		dirOnly := false
		if strings.HasSuffix(line, "/") && !strings.HasSuffix(line, `\/`) {
			dirOnly = true
			line = line[:len(line)-1]
		}
		if line == "" {
			continue
		}
		anchored := strings.Contains(line, "/")
		line = strings.TrimPrefix(line, "/")
		if line == "" {
			continue
		}
		re, err := regexp.Compile("^" + globToRegex(line) + "$")
		if err != nil {
			continue
		}
		rules = append(rules, gitIgnoreRule{
			baseRel:    baseRel,
			rootPrefix: rootPrefix,
			negated:    negated,
			dirOnly:    dirOnly,
			anchored:   anchored,
			regex:      re,
		})
	}
	return rules
}

func readRegularTextFile(filePath string) (string, bool) {
	info, err := os.Stat(filePath)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		return "", false
	}
	return string(data), true
}

func loadGitIgnore(filePath, baseRel, rootPrefix string) []gitIgnoreRule {
	content, ok := readRegularTextFile(filePath)
	if !ok {
		return nil
	}
	return parseGitIgnoreLines(strings.Split(content, "\n"), baseRel, rootPrefix)
}

func resolveGitCommonDir(repoRoot string) string {
	dotGit := filepath.Join(repoRoot, ".git")
	if info, err := os.Stat(dotGit); err == nil && info.IsDir() {
		return dotGit
	}
	content, ok := readRegularTextFile(dotGit)
	if !ok {
		return ""
	}
	firstLine := strings.TrimSpace(strings.SplitN(content, "\n", 2)[0])
	if !strings.HasPrefix(strings.ToLower(firstLine), "gitdir:") {
		return ""
	}
	gitDirRaw := strings.TrimSpace(firstLine[len("gitdir:"):])
	if gitDirRaw == "" {
		return ""
	}
	gitDir := gitDirRaw
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Clean(filepath.Join(repoRoot, gitDirRaw))
	}
	if commonContent, ok := readRegularTextFile(filepath.Join(gitDir, "commondir")); ok {
		commonRaw := strings.TrimSpace(strings.SplitN(commonContent, "\n", 2)[0])
		if commonRaw != "" {
			if filepath.IsAbs(commonRaw) {
				return filepath.Clean(commonRaw)
			}
			return filepath.Clean(filepath.Join(gitDir, commonRaw))
		}
	}
	return gitDir
}

func loadRepoRootGitIgnoreRules(root string) []gitIgnoreRule {
	var ancestors []string
	cur := root
	var repoRoot string
	for {
		dotGit := filepath.Join(cur, ".git")
		if _, err := os.Stat(dotGit); err == nil {
			repoRoot = cur
			ancestors = append(ancestors, cur)
			break
		}
		ancestors = append(ancestors, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	var rules []gitIgnoreRule
	if repoRoot != "" {
		if commonDir := resolveGitCommonDir(repoRoot); commonDir != "" {
			infoExclude := filepath.Join(commonDir, "info", "exclude")
			if rel, err := filepath.Rel(repoRoot, root); err == nil {
				prefix := ""
				if rel != "." {
					prefix = filepath.ToSlash(rel)
				}
				rules = append(rules, loadGitIgnore(infoExclude, "", prefix)...)
			}
		}
		for i := len(ancestors) - 1; i >= 0; i-- {
			ancestor := ancestors[i]
			gi := filepath.Join(ancestor, ".gitignore")
			if rel, err := filepath.Rel(ancestor, root); err == nil {
				prefix := ""
				if rel != "." {
					prefix = filepath.ToSlash(rel)
				}
				rules = append(rules, loadGitIgnore(gi, "", prefix)...)
			}
		}
	} else {
		rules = append(rules, loadGitIgnore(filepath.Join(root, ".gitignore"), "", "")...)
	}
	return rules
}

func explicitExcluded(name, relPath string, patterns []string) bool {
	if len(patterns) == 0 {
		return false
	}
	segments := strings.Split(relPath, "/")
	for _, raw := range patterns {
		pat := strings.Trim(raw, "/")
		if pat == "" {
			continue
		}
		if strings.Contains(pat, "/") {
			if ok, _ := path.Match(pat, relPath); ok {
				return true
			}
		} else {
			if ok, _ := path.Match(pat, name); ok {
				return true
			}
			for _, seg := range segments {
				if ok, _ := path.Match(pat, seg); ok {
					return true
				}
			}
		}
	}
	return false
}

func gitIgnoreExcluded(relPath string, isDir bool, rules []gitIgnoreRule) bool {
	ignored := false
	for _, rule := range rules {
		if rule.matches(relPath, isDir) {
			ignored = !rule.negated
		}
	}
	return ignored
}

// PackDirectory packs a local directory into a tar or fast gzip-compressed tar
// archive, validating member paths and rejecting symlinks escaping localPath.
func PackDirectory(localPath string, options SyncDirOptions) (*PackedDirectory, error) {
	compression := options.Compression
	if compression == "" {
		compression = DirCompressionGzip
	}
	if compression != DirCompressionGzip && compression != DirCompressionNone {
		return nil, fmt.Errorf("unsupported compression %q; expected 'gzip' or 'none'", compression)
	}
	root, err := filepath.Abs(localPath)
	if err != nil {
		return nil, err
	}
	rootInfo, err := os.Stat(root)
	if err != nil || !rootInfo.IsDir() {
		return nil, fmt.Errorf("there is no directory at %s", root)
	}
	rootReal, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}

	respectGitignore := options.RespectGitignore != nil && *options.RespectGitignore
	excludeGit := options.ExcludeGit != nil && *options.ExcludeGit

	var excludes []string
	hasGit := false
	for _, p := range options.Exclude {
		if p == "" {
			continue
		}
		if p == ".git" {
			hasGit = true
		}
		excludes = append(excludes, p)
	}
	if excludeGit && !hasGit {
		excludes = append(excludes, ".git")
	}

	dirRules := map[string][]gitIgnoreRule{"": nil}
	if respectGitignore {
		dirRules[""] = loadRepoRootGitIgnoreRules(root)
	}

	var buf bytes.Buffer
	var gzWriter *gzip.Writer
	var tarOut io.Writer = &buf
	archiveFormat := "tar"
	if compression == DirCompressionGzip {
		level := options.CompressLevel
		if level == 0 {
			level = gzip.BestSpeed
		}
		gzWriter, err = gzip.NewWriterLevel(&buf, level)
		if err != nil {
			return nil, err
		}
		tarOut = gzWriter
		archiveFormat = "tar.gz"
	}
	tw := tar.NewWriter(tarOut)

	filesUploaded := 0
	var uncompressedBytes int64

	var walkDir func(dirPath, relDir string) error
	walkDir = func(dirPath, relDir string) error {
		var activeRules []gitIgnoreRule
		if respectGitignore {
			if existing, ok := dirRules[relDir]; ok {
				activeRules = existing
			} else {
				parentRel := ""
				if idx := strings.LastIndexByte(relDir, '/'); idx >= 0 {
					parentRel = relDir[:idx]
				}
				activeRules = append([]gitIgnoreRule(nil), dirRules[parentRel]...)
				activeRules = append(activeRules, loadGitIgnore(filepath.Join(dirPath, ".gitignore"), relDir, "")...)
				dirRules[relDir] = activeRules
			}
		}

		entries, err := os.ReadDir(dirPath)
		if err != nil {
			return err
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

		var subdirs []struct {
			full string
			rel  string
		}
		for _, entry := range entries {
			name := entry.Name()
			rel := name
			if relDir != "" {
				rel = relDir + "/" + name
			}
			full := filepath.Join(dirPath, name)
			info, err := os.Lstat(full)
			if err != nil {
				return err
			}
			mode := info.Mode()
			isLink := mode&os.ModeSymlink != 0
			isDir := info.IsDir() && !isLink

			if explicitExcluded(name, rel, excludes) {
				continue
			}
			if options.ExcludeFunc != nil && options.ExcludeFunc(rel) {
				continue
			}
			if respectGitignore && gitIgnoreExcluded(rel, isDir, activeRules) {
				continue
			}
			if err := validateArchiveMemberPath(rel); err != nil {
				return err
			}

			switch {
			case isLink:
				linkTarget, err := validateSymlinkTarget(rootReal, full, rel)
				if err != nil {
					return err
				}
				hdr, err := tar.FileInfoHeader(info, linkTarget)
				if err != nil {
					return err
				}
				hdr.Name = "./" + rel
				if err := tw.WriteHeader(hdr); err != nil {
					return err
				}
				filesUploaded++
			case isDir:
				hdr, err := tar.FileInfoHeader(info, "")
				if err != nil {
					return err
				}
				hdr.Name = "./" + rel + "/"
				if err := tw.WriteHeader(hdr); err != nil {
					return err
				}
				subdirs = append(subdirs, struct {
					full string
					rel  string
				}{full: full, rel: rel})
			case mode.IsRegular():
				hdr, err := tar.FileInfoHeader(info, "")
				if err != nil {
					return err
				}
				hdr.Name = "./" + rel
				if err := tw.WriteHeader(hdr); err != nil {
					return err
				}
				f, err := os.Open(full)
				if err != nil {
					return err
				}
				_, copyErr := io.Copy(tw, f)
				closeErr := f.Close()
				if copyErr != nil {
					return copyErr
				}
				if closeErr != nil {
					return closeErr
				}
				filesUploaded++
				uncompressedBytes += info.Size()
			default:
				// Skip FIFOs, sockets, and device nodes safely.
			}
		}

		for _, sub := range subdirs {
			if err := walkDir(sub.full, sub.rel); err != nil {
				return err
			}
		}
		return nil
	}

	if err := walkDir(root, ""); err != nil {
		_ = tw.Close()
		if gzWriter != nil {
			_ = gzWriter.Close()
		}
		return nil, err
	}
	if err := tw.Close(); err != nil {
		if gzWriter != nil {
			_ = gzWriter.Close()
		}
		return nil, err
	}
	if gzWriter != nil {
		if err := gzWriter.Close(); err != nil {
			return nil, err
		}
	}
	return &PackedDirectory{
		Data:              buf.Bytes(),
		Format:            archiveFormat,
		FilesUploaded:     filesUploaded,
		UncompressedBytes: uncompressedBytes,
	}, nil
}

// SyncDir packs localPath into a compressed tar archive and extracts it into
// remotePath inside the sandbox. Defaults to remotePath="/workspace",
// RespectGitignore=true, ExcludeGit=true, and gzip compression.
func (s *Sandbox) SyncDir(ctx context.Context, localPath, remotePath string, options SyncDirOptions) (*DirSyncResult, error) {
	started := time.Now()
	if remotePath == "" {
		remotePath = "/workspace"
	}
	validatedRemote, err := ValidateRemoteDirPath(remotePath)
	if err != nil {
		return nil, err
	}
	effective := options
	if effective.RespectGitignore == nil {
		effective.RespectGitignore = BoolPtr(true)
	}
	if effective.ExcludeGit == nil {
		effective.ExcludeGit = BoolPtr(true)
	}
	if effective.Compression == "" {
		effective.Compression = DirCompressionGzip
	}
	packed, err := PackDirectory(localPath, effective)
	if err != nil {
		return nil, err
	}
	var bytesSent int64
	if len(packed.Data) > MaxUploadBytes {
		bytesSent, err = s.uploadArchiveFallback(ctx, packed.Data, validatedRemote, packed.Format)
		if err != nil {
			return nil, err
		}
	} else {
		payload := map[string]any{
			"path":    validatedRemote,
			"format":  packed.Format,
			"archive": base64.StdEncoding.EncodeToString(packed.Data),
		}
		err = s.call(ctx, http.MethodPost, "/files/archive", payload, "", nil)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				bytesSent, err = s.uploadArchiveFallback(ctx, packed.Data, validatedRemote, packed.Format)
				if err != nil {
					return nil, err
				}
			} else {
				return nil, err
			}
		} else {
			bytesSent = int64(len(packed.Data))
		}
	}
	elapsed := math.Round(float64(time.Since(started).Microseconds())/10.0) / 100.0
	return &DirSyncResult{
		RemotePath:        validatedRemote,
		FilesUploaded:     packed.FilesUploaded,
		BytesSent:         bytesSent,
		UncompressedBytes: packed.UncompressedBytes,
		Format:            packed.Format,
		DurationMS:        elapsed,
	}, nil
}

// UploadDir uploads localPath to remotePath and returns the bytes sent. Unlike
// SyncDir, RespectGitignore and ExcludeGit default to false unless explicitly set.
func (s *Sandbox) UploadDir(ctx context.Context, localPath, remotePath string, options SyncDirOptions) (int64, error) {
	effective := options
	if effective.RespectGitignore == nil {
		effective.RespectGitignore = BoolPtr(false)
	}
	if effective.ExcludeGit == nil {
		effective.ExcludeGit = BoolPtr(false)
	}
	res, err := s.SyncDir(ctx, localPath, remotePath, effective)
	if err != nil {
		return 0, err
	}
	return res.BytesSent, nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (s *Sandbox) uploadArchiveFallback(ctx context.Context, packed []byte, remotePath, archiveFormat string) (int64, error) {
	suffix := "tar"
	extractFlag := "-xf"
	if archiveFormat == "tar.gz" {
		suffix = "tar.gz"
		extractFlag = "-xzf"
	}
	id, err := s.client.transport.keyGenerator()
	if err != nil {
		return 0, err
	}
	staged := "/workspace/.mosaic-upload-" + strings.ReplaceAll(id, "-", "") + "." + suffix
	target := strings.TrimRight(remotePath, "/")
	if target == "" {
		target = "/"
	}
	defer func() {
		_ = s.Files().Remove(context.WithoutCancel(ctx), staged, false)
	}()
	if _, err := s.Files().Write(ctx, staged, packed); err != nil {
		return 0, err
	}
	cmd := fmt.Sprintf(
		"trap 'rm -f %s' EXIT; mkdir -p %s && tar %s %s -C %s --no-same-permissions --unlink-first",
		shellQuote(staged),
		shellQuote(target),
		extractFlag,
		shellQuote(staged),
		shellQuote(target),
	)
	result, err := s.Exec(ctx, Shell(cmd), ExecOptions{User: "root"})
	if err != nil {
		return 0, err
	}
	if !result.Success {
		detail := strings.TrimSpace(result.Stderr)
		if detail == "" {
			detail = "tar extraction failed"
		}
		return 0, &Error{
			Code:    "directory_upload_failed",
			Message: fmt.Sprintf("directory upload extraction failed at %s: %s", target, detail),
		}
	}
	return int64(len(packed)), nil
}

// DownloadDir downloads remotePath from the sandbox as a compressed tar archive,
// safely validates and extracts every member into a staging directory, and
// publishes the result to localPath. Returns the absolute destination path.
func (s *Sandbox) DownloadDir(ctx context.Context, remotePath, localPath string) (string, error) {
	validatedRemote, err := ValidateRemoteDirPath(remotePath)
	if err != nil {
		return "", err
	}
	destination, err := filepath.Abs(localPath)
	if err != nil {
		return "", err
	}
	parent := filepath.Dir(destination)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}

	archiveData, err := s.fetchArchiveBytes(ctx, validatedRemote)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			archiveData, err = s.downloadArchiveFallback(ctx, validatedRemote)
			if err != nil {
				return "", err
			}
		} else {
			return "", err
		}
	}

	staging, err := os.MkdirTemp(parent, ".mosaic-extract-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(staging) }()

	tree := filepath.Join(staging, "tree")
	if err := SafeExtractTarGz(bytes.NewReader(archiveData), tree); err != nil {
		return "", &Error{
			Code:    "unsafe_archive",
			Message: fmt.Sprintf("the archive contains an unsafe path or link outside its destination: %v", err),
			cause:   err,
		}
	}
	if err := publishDownloadTree(tree, destination); err != nil {
		return "", err
	}
	return destination, nil
}

func (s *Sandbox) fetchArchiveBytes(ctx context.Context, remotePath string) ([]byte, error) {
	query := url.Values{}
	query.Set("path", remotePath)
	query.Set("format", "tar.gz")
	query.Set("stream", "1")
	reqURL := s.baseURL() + "/files/archive?" + query.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/x-ndjson")
	if s.client.transport.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.client.transport.token)
	}
	resp, err := s.client.transport.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, apiError(resp.StatusCode, readBody(resp.Body), s.client.transport.credentialSource)
	}

	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]))
	if ct == "application/json" {
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxDownloadArchiveBytes*2))
		if err != nil {
			return nil, err
		}
		var payload struct {
			Archive string `json:"archive"`
			Format  string `json:"format"`
		}
		if err := json.Unmarshal(body, &payload); err != nil || payload.Archive == "" {
			return nil, &Error{Code: "invalid_file_range", Message: "invalid legacy archive response"}
		}
		if payload.Format != "" && payload.Format != "tar.gz" {
			return nil, &Error{Code: "invalid_file_range", Message: "unsupported archive format: " + payload.Format}
		}
		return base64.StdEncoding.DecodeString(payload.Archive)
	}
	if ct != "application/x-ndjson" {
		return nil, &Error{Code: "invalid_file_range", Message: "server does not support streamed archive ranges"}
	}

	var out bytes.Buffer
	scanner := bufio.NewScanner(resp.Body)
	// Archive streaming emits at most 1 MiB raw ranges. This bounded line
	// buffer allows base64/metadata overhead without accepting unbounded input.
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	var offset int64
	eof := false
	for scanner.Scan() {
		if eof {
			return nil, &Error{Code: "invalid_file_range", Message: "trailing archive range after EOF"}
		}
		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var chunk struct {
			ContentBase64 string `json:"content_base64"`
			Offset        *int64 `json:"offset"`
			EOF           bool   `json:"eof"`
		}
		if err := json.Unmarshal(line, &chunk); err != nil {
			return nil, &Error{Code: "invalid_file_range", Message: fmt.Sprintf("invalid archive range: %v", err)}
		}
		if chunk.Offset != nil && *chunk.Offset != offset {
			return nil, &Error{Code: "invalid_file_range", Message: fmt.Sprintf("unexpected archive range offset %d (expected %d)", *chunk.Offset, offset)}
		}
		decoded, err := base64.StdEncoding.DecodeString(chunk.ContentBase64)
		if err != nil {
			return nil, &Error{Code: "invalid_file_range", Message: fmt.Sprintf("invalid base64 in archive range: %v", err)}
		}
		if int64(out.Len()+len(decoded)) > maxDownloadArchiveBytes {
			return nil, &Error{Code: "invalid_file_range", Message: "archive exceeds maximum download limit"}
		}
		out.Write(decoded)
		offset += int64(len(decoded))
		eof = chunk.EOF
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if !eof {
		return nil, &Error{Code: "invalid_file_range", Message: "archive stream ended before EOF"}
	}
	return out.Bytes(), nil
}

func (s *Sandbox) downloadArchiveFallback(ctx context.Context, remotePath string) ([]byte, error) {
	id, err := s.client.transport.keyGenerator()
	if err != nil {
		return nil, err
	}
	staged := "/workspace/.mosaic-download-" + strings.ReplaceAll(id, "-", "") + ".tar.gz"
	source := strings.TrimRight(remotePath, "/")
	if source == "" {
		source = "/workspace"
	}
	defer func() {
		_ = s.Files().Remove(context.WithoutCancel(ctx), staged, false)
	}()
	excludeRel := strings.TrimPrefix(staged, "/workspace/")
	cmd := fmt.Sprintf(
		"ulimit -f 524288 && tar -czf %s --exclude %s -C %s .",
		shellQuote(staged),
		shellQuote(excludeRel),
		shellQuote(source),
	)
	result, err := s.Exec(ctx, Argv("/bin/sh", "-c", cmd), ExecOptions{User: "root"})
	if err != nil {
		return nil, err
	}
	if !result.Success {
		return nil, &Error{
			Code:    "directory_download_failed",
			Message: fmt.Sprintf("directory download packing failed at %s", source),
		}
	}
	return s.Files().readAll(ctx, staged, maxDownloadArchiveBytes)
}

func safeMemberParts(name string) ([]string, error) {
	return safeMemberPartsForPlatform(name, runtime.GOOS == "windows")
}

func safeMemberPartsForPlatform(name string, windows bool) ([]string, error) {
	if name == "" || strings.ContainsRune(name, 0) || strings.Contains(name, "\\") {
		return nil, fmt.Errorf("unsafe archive path: %q", name)
	}
	if strings.HasPrefix(name, "/") || (len(name) >= 2 && name[1] == ':') {
		return nil, fmt.Errorf("absolute archive path: %q", name)
	}
	var parts []string
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			return nil, fmt.Errorf("archive path escapes its destination: %q", name)
		}
		if windows && strings.Contains(part, ":") {
			return nil, fmt.Errorf("archive path contains a drive or stream separator: %q", name)
		}
		parts = append(parts, part)
	}
	if len(parts) > 0 && len(parts[0]) >= 2 && parts[0][1] == ':' {
		return nil, fmt.Errorf("drive-qualified archive path: %q", name)
	}
	return parts, nil
}

func ensureSafeParents(root string, parts []string, remainingEntries *int) error {
	cleanRoot := filepath.Clean(root)
	rootPrefix := cleanRoot + string(os.PathSeparator)
	current := cleanRoot
	for _, part := range parts {
		current = filepath.Join(current, part)
		if !strings.HasPrefix(filepath.Clean(current), rootPrefix) {
			return fmt.Errorf("archive parent escapes destination: %s", current)
		}
		info, err := os.Lstat(current)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return fmt.Errorf("archive parent is not a safe directory: %s", current)
			}
		} else if errors.Is(err, os.ErrNotExist) {
			if err := consumeArchiveEntry(remainingEntries); err != nil {
				return err
			}
			if err := os.Mkdir(current, 0o700); err != nil {
				return err
			}
		} else {
			return err
		}
		resolved, err := filepath.EvalSymlinks(current)
		if err != nil || !isWithinRoot(resolved, root) {
			return fmt.Errorf("archive parent escapes destination: %s", current)
		}
	}
	return nil
}

// SafeExtractTarGz extracts a gzip-compressed tar archive into destination,
// rejecting path traversal, absolute paths, unsafe symlinks/hardlinks, and
// special device/FIFO files. Expanded bytes and entries (including implicit
// parent directories) are bounded.
func SafeExtractTarGz(r io.Reader, destination string) error {
	return safeExtractTarGz(r, destination, maxDownloadArchiveEntries)
}

func consumeArchiveEntry(remaining *int) error {
	if *remaining <= 0 {
		return errors.New("extracted archive exceeds maximum allowed entry count")
	}
	*remaining--
	return nil
}

func safeExtractTarGz(r io.Reader, destination string, remainingEntries int) error {
	requestedRoot, err := filepath.Abs(destination)
	if err != nil {
		return err
	}
	if info, err := os.Lstat(requestedRoot); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return errors.New("archive destination may not be a symlink")
	}
	if err := os.MkdirAll(requestedRoot, 0o700); err != nil {
		return err
	}
	root, err := filepath.EvalSymlinks(requestedRoot)
	if err != nil {
		return err
	}

	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	type dirMode struct {
		path string
		mode os.FileMode
	}
	var dirModes []dirMode
	var totalWritten int64

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeXHeader || hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeGNULongName || hdr.Typeflag == tar.TypeGNULongLink {
			continue
		}
		if err := consumeArchiveEntry(&remainingEntries); err != nil {
			return err
		}
		parts, err := safeMemberParts(hdr.Name)
		if err != nil {
			return err
		}
		if len(parts) == 0 {
			continue
		}
		if err := ensureSafeParents(root, parts[:len(parts)-1], &remainingEntries); err != nil {
			return err
		}
		target := filepath.Join(append([]string{root}, parts...)...)
		if !strings.HasPrefix(filepath.Clean(target), filepath.Clean(root)+string(os.PathSeparator)) || !isWithinRoot(target, root) {
			return fmt.Errorf("archive path escapes destination: %q", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if info, err := os.Lstat(target); err == nil {
				if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
					return fmt.Errorf("archive directory collides with a file: %q", hdr.Name)
				}
			} else if errors.Is(err, os.ErrNotExist) {
				if err := os.Mkdir(target, 0o700); err != nil {
					return err
				}
			} else {
				return err
			}
			dirModes = append(dirModes, dirMode{path: target, mode: os.FileMode(hdr.Mode & 0o777)})

		case tar.TypeReg, tar.TypeRegA:
			if info, err := os.Lstat(target); err == nil {
				if info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
					return fmt.Errorf("archive file collides with a directory: %q", hdr.Name)
				}
				if err := os.Remove(target); err != nil {
					return err
				}
			}
			mode := os.FileMode(hdr.Mode & 0o777)
			if mode == 0 {
				mode = 0o600
			}
			f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			remaining := maxDownloadArchiveBytes - totalWritten
			n, copyErr := io.Copy(f, io.LimitReader(tr, remaining+1))
			closeErr := f.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			totalWritten += n
			if totalWritten > maxDownloadArchiveBytes {
				return errors.New("extracted archive exceeds maximum allowed size")
			}

		case tar.TypeSymlink, tar.TypeLink:
			return fmt.Errorf("archive contains disallowed link entry %q (type %q): symlinks and hardlinks are not permitted on download", hdr.Name, hdr.Typeflag)

		default:
			return fmt.Errorf("archive contains unsupported special file %q (type %q)", hdr.Name, hdr.Typeflag)
		}
	}

	// Apply directory modes deepest-first so read-only dirs don't block child creation.
	for i := len(dirModes) - 1; i >= 0; i-- {
		if dirModes[i].mode != 0 {
			_ = os.Chmod(dirModes[i].path, dirModes[i].mode)
		}
	}
	return nil
}

func publishDownloadTree(tree, destination string) error {
	absDest, err := filepath.Abs(destination)
	if err != nil {
		return err
	}
	info, err := os.Lstat(absDest)
	if errors.Is(err, os.ErrNotExist) {
		return os.Rename(tree, absDest)
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("destination %q exists and is not a directory", destination)
	}
	rootDest, err := filepath.EvalSymlinks(absDest)
	if err != nil {
		return err
	}
	// Ensure all staged directories are owner-readable/searchable/writable
	// before merging, while recording original modes to restore on newly moved dirs.
	var relaxed []stagedDirMode
	if err := relaxStagedDirModes(tree, "", &relaxed); err != nil {
		return err
	}
	// Check every type conflict before publishing any staged entries, so a
	// later conflict cannot leave an earlier local file overwritten.
	if err := preflightDownloadTree(tree, rootDest); err != nil {
		return err
	}
	var movedDirs []string
	if err := publishDownloadTreeAt(tree, rootDest, "", &movedDirs); err != nil {
		return err
	}
	restoreMovedDirModes(rootDest, relaxed, movedDirs)
	return nil
}

type stagedDirMode struct {
	rel  string
	mode os.FileMode
}

func relaxStagedDirModes(curDir, rel string, recorded *[]stagedDirMode) error {
	info, err := os.Lstat(curDir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	orig := info.Mode().Perm()
	if orig&0o700 != 0o700 {
		if err := os.Chmod(curDir, orig|0o700); err != nil {
			return err
		}
		if rel != "" {
			*recorded = append(*recorded, stagedDirMode{rel: rel, mode: orig})
		}
	}
	entries, err := os.ReadDir(curDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		childPath := filepath.Join(curDir, entry.Name())
		childRel := entry.Name()
		if rel != "" {
			childRel = filepath.Join(rel, entry.Name())
		}
		if err := relaxStagedDirModes(childPath, childRel, recorded); err != nil {
			return err
		}
	}
	return nil
}

func restoreMovedDirModes(rootDest string, recorded []stagedDirMode, movedDirs []string) {
	if len(recorded) == 0 || len(movedDirs) == 0 {
		return
	}
	isMoved := func(rel string) bool {
		for _, prefix := range movedDirs {
			if rel == prefix || strings.HasPrefix(rel, prefix+string(os.PathSeparator)) {
				return true
			}
		}
		return false
	}
	// Restore deepest directories first so tightening a parent doesn't block
	// chmod on its children.
	for i := len(recorded) - 1; i >= 0; i-- {
		if isMoved(recorded[i].rel) {
			_ = os.Chmod(filepath.Join(rootDest, recorded[i].rel), recorded[i].mode)
		}
	}
}

func preflightDownloadTree(tree, destination string) error {
	entries, err := os.ReadDir(tree)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		src := filepath.Join(tree, entry.Name())
		dst := filepath.Join(destination, entry.Name())
		srcInfo, err := os.Lstat(src)
		if err != nil {
			return err
		}
		dstInfo, err := os.Lstat(dst)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		srcIsDir := srcInfo.IsDir() && srcInfo.Mode()&os.ModeSymlink == 0
		dstIsDir := dstInfo.IsDir() && dstInfo.Mode()&os.ModeSymlink == 0
		if srcIsDir != dstIsDir {
			return fmt.Errorf("download path %q conflicts with an existing local file type", dst)
		}
		if srcIsDir {
			if err := preflightDownloadTree(src, dst); err != nil {
				return err
			}
		}
	}
	return nil
}

func publishDownloadTreeAt(tree, destination, rel string, movedDirs *[]string) error {
	info, err := os.Lstat(destination)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("destination %q exists and is not a directory", destination)
	}
	entries, err := os.ReadDir(tree)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		src := filepath.Join(tree, entry.Name())
		dst := filepath.Join(destination, entry.Name())
		childRel := entry.Name()
		if rel != "" {
			childRel = filepath.Join(rel, entry.Name())
		}
		srcInfo, err := os.Lstat(src)
		if err != nil {
			return err
		}
		srcIsDir := srcInfo.IsDir() && srcInfo.Mode()&os.ModeSymlink == 0
		dstInfo, dstErr := os.Lstat(dst)
		if dstErr == nil {
			dstIsDir := dstInfo.IsDir() && dstInfo.Mode()&os.ModeSymlink == 0
			if srcIsDir && dstIsDir {
				if err := publishDownloadTreeAt(src, dst, childRel, movedDirs); err != nil {
					return err
				}
				continue
			}
			// Recheck conflicts in case the destination changed after preflight.
			// Never recursively delete unrelated local descendants.
			if srcIsDir != dstIsDir {
				return fmt.Errorf("download path %q conflicts with an existing local file type", dst)
			}
		} else if !errors.Is(dstErr, os.ErrNotExist) {
			return dstErr
		}
		if err := os.Rename(src, dst); err != nil {
			return err
		}
		if srcIsDir {
			*movedDirs = append(*movedDirs, childRel)
		}
	}
	return nil
}
