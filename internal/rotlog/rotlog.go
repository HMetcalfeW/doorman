// Package rotlog provides a thread-safe, symlink-hardened, size-rotating log
// writer that sanitizes every line into single-line body-free UTF-8 output.
package rotlog

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/HMetcalfeW/doorman/internal/externalwire"
)

const (
	// DefaultMaxBytes is the default 1 MiB rotation threshold per log file.
	DefaultMaxBytes int64 = 1 << 20
	// DefaultMaxBackups retains two rotated archives alongside the active file (3 files total).
	DefaultMaxBackups = 2
)

var (
	// ErrInvalidArgument indicates an invalid path or rotation parameter.
	ErrInvalidArgument = errors.New("invalid rotlog argument")
	// ErrInsecureLogDir indicates the log directory failed symlink, mode, or ownership checks.
	ErrInsecureLogDir = errors.New("insecure log directory")
	// ErrSymlink indicates a symlink was encountered where a real directory or regular file is required.
	ErrSymlink = errors.New("symbolic link not permitted")
	// ErrNotRegularFile indicates a log file or backup target is not a regular file.
	ErrNotRegularFile = errors.New("not a regular file")
	// ErrClosed indicates a write was attempted after Close.
	ErrClosed = errors.New("log writer closed")
)

// Writer is a concurrency-safe size-rotating log writer implementing io.WriteCloser.
type Writer struct {
	mu         sync.Mutex
	path       string
	dir        string
	maxBytes   int64
	maxBackups int
	file       *os.File
	size       int64
	closed     bool
}

// New verifies or initializes the parent directory (0700, owned by current UID,
// non-symlink), opens path safely without following symlinks, and returns a Writer.
func New(path string, maxBytes int64, maxBackups int) (*Writer, error) {
	clean, err := validateLogPath(path)
	if err != nil {
		return nil, err
	}
	if maxBytes <= 0 {
		return nil, fmt.Errorf("%w: maxBytes must be positive", ErrInvalidArgument)
	}
	if maxBackups < 0 {
		return nil, fmt.Errorf("%w: maxBackups must be non-negative", ErrInvalidArgument)
	}

	dir := filepath.Dir(clean)
	if err := EnsureLogDir(dir); err != nil {
		return nil, err
	}

	f, size, err := openLogFile(clean)
	if err != nil {
		return nil, err
	}
	return &Writer{
		path:       clean,
		dir:        dir,
		maxBytes:   maxBytes,
		maxBackups: maxBackups,
		file:       f,
		size:       size,
	}, nil
}

// Path returns the cleaned absolute path of the active log file.
func (w *Writer) Path() string { return w.path }

// WriteLine sanitizes level and msg into a single clean UTF-8 log line prefixed
// with an RFC3339 UTC timestamp and writes it with size-based rotation.
func (w *Writer) WriteLine(ts time.Time, level, msg string) error {
	cleanLevel := strings.TrimSpace(externalwire.Filter(level))
	if cleanLevel == "" {
		cleanLevel = "INFO"
	}
	cleanMsg := externalwire.Filter(msg)
	line := ts.UTC().Format(time.RFC3339) + " [" + cleanLevel + "] " + cleanMsg + "\n"
	return w.writeLineBytes([]byte(line))
}

// Write sanitizes p into a single clean UTF-8 line and writes it with size-based
// rotation, implementing io.Writer.
func (w *Writer) Write(p []byte) (int, error) {
	if len(p) == 0 {
		w.mu.Lock()
		closed := w.closed
		w.mu.Unlock()
		if closed {
			return 0, ErrClosed
		}
		return 0, nil
	}
	trimmed := strings.TrimRight(string(p), "\r\n")
	line := externalwire.Filter(trimmed) + "\n"
	if err := w.writeLineBytes([]byte(line)); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Close closes the underlying log file. Repeated calls are idempotent.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

func (w *Writer) writeLineBytes(line []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return ErrClosed
	}
	if w.file == nil {
		if err := EnsureLogDir(w.dir); err != nil {
			return err
		}
		f, size, err := openLogFile(w.path)
		if err != nil {
			return err
		}
		w.file = f
		w.size = size
	}
	line = clampLine(line, w.maxBytes)
	if w.size > 0 && w.size+int64(len(line)) > w.maxBytes {
		if err := w.rotateLocked(); err != nil {
			return err
		}
	}
	n, err := w.file.Write(line)
	w.size += int64(n)
	return err
}

// clampLine bounds a single '\n'-terminated UTF-8 log line to at most maxBytes
// while preserving UTF-8 rune boundaries and the trailing newline.
func clampLine(line []byte, maxBytes int64) []byte {
	if int64(len(line)) <= maxBytes {
		return line
	}
	limit := int(maxBytes)
	if limit <= 1 {
		return []byte{'\n'}
	}
	content := bytes.TrimSuffix(line, []byte{'\n'})
	suffix := []byte{'\n'}
	if limit >= 4 {
		suffix = []byte("...\n")
	}
	end := limit - len(suffix)
	if end > len(content) {
		end = len(content)
	}
	for end > 0 && end < len(content) && !utf8.RuneStart(content[end]) {
		end--
	}
	out := make([]byte, 0, end+len(suffix))
	out = append(out, content[:end]...)
	out = append(out, suffix...)
	return out
}

func (w *Writer) rotateLocked() error {
	if err := EnsureLogDir(w.dir); err != nil {
		return err
	}
	if err := verifyRegularOrAbsent(w.path); err != nil {
		return err
	}
	for i := 1; i <= w.maxBackups; i++ {
		if err := verifyRegularOrAbsent(backupPath(w.path, i)); err != nil {
			return err
		}
	}

	if w.file != nil {
		if err := w.file.Close(); err != nil {
			w.file = nil
			return fmt.Errorf("close log file for rotation: %w", err)
		}
		w.file = nil
	}

	if w.maxBackups == 0 {
		if err := os.Remove(w.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove rotated log file: %w", err)
		}
	} else {
		oldest := backupPath(w.path, w.maxBackups)
		if err := os.Remove(oldest); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove oldest log backup: %w", err)
		}
		for i := w.maxBackups - 1; i >= 1; i-- {
			src := backupPath(w.path, i)
			dst := backupPath(w.path, i+1)
			if err := os.Rename(src, dst); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("rotate log backup %d: %w", i, err)
			}
		}
		if err := os.Rename(w.path, backupPath(w.path, 1)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("rotate active log file: %w", err)
		}
	}

	f, size, err := openLogFile(w.path)
	if err != nil {
		return err
	}
	w.file = f
	w.size = size
	return nil
}

// EnsureLogDir creates or verifies dir with mode 0700, owned by the current UID,
// refusing symlinks at dir or any user-controlled ancestor directory.
func EnsureLogDir(dir string) error {
	if dir == "" || strings.ContainsRune(dir, 0) || !filepath.IsAbs(dir) {
		return fmt.Errorf("%w: log directory must be a NUL-free absolute path", ErrInsecureLogDir)
	}
	clean := filepath.Clean(dir)
	if filepath.Dir(clean) == clean {
		return fmt.Errorf("%w: log directory cannot be filesystem root", ErrInsecureLogDir)
	}

	var missing []string
	cur := clean
	for {
		_, err := os.Lstat(cur)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %v", ErrInsecureLogDir, err)
		}
		missing = append(missing, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}

	ancestorStart := cur
	if ancestorStart == clean {
		ancestorStart = filepath.Dir(clean)
	}
	if err := verifyAncestorDirs(ancestorStart); err != nil {
		return err
	}

	for i := len(missing) - 1; i >= 0; i-- {
		target := missing[i]
		mkErr := os.Mkdir(target, 0o700)
		if mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return fmt.Errorf("%w: %v", ErrInsecureLogDir, mkErr)
		}
		// Tighten only freshly created leaf dirs via an O_NOFOLLOW directory FD.
		if target == clean && mkErr == nil {
			if err := chmodDirNoFollow(clean, 0o700); err != nil {
				return fmt.Errorf("%w: %w", ErrInsecureLogDir, err)
			}
			continue
		}
		info, err := os.Lstat(target)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInsecureLogDir, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %w: %s", ErrInsecureLogDir, ErrSymlink, target)
		}
		if !info.IsDir() {
			return fmt.Errorf("%w: path %s is not a directory", ErrInsecureLogDir, target)
		}
	}

	info, err := os.Lstat(clean)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInsecureLogDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %w: %s", ErrInsecureLogDir, ErrSymlink, clean)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: path is not a directory", ErrInsecureLogDir)
	}
	if info.Mode().Perm() != 0o700 {
		return fmt.Errorf("%w: expected mode 0700, got %04o", ErrInsecureLogDir, info.Mode().Perm())
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%w: unable to verify directory ownership", ErrInsecureLogDir)
	}
	if int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%w: directory owner uid %d does not match uid %d", ErrInsecureLogDir, st.Uid, os.Getuid())
	}
	return nil
}

func chmodDirNoFollow(dir string, perm os.FileMode) error {
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return fmt.Errorf("%w: %s", ErrSymlink, dir)
		}
		return err
	}
	f := os.NewFile(uintptr(fd), dir)
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("path is not a directory")
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("directory owner does not match current uid")
	}
	return f.Chmod(perm)
}

func verifyAncestorDirs(start string) error {
	cur := filepath.Clean(start)
	for {
		if filepath.Dir(cur) == cur {
			return nil
		}
		info, err := os.Lstat(cur)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInsecureLogDir, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if isRootSystemSymlink(cur, info) {
				cur = filepath.Dir(cur)
				continue
			}
			return fmt.Errorf("%w: %w: parent directory %s", ErrInsecureLogDir, ErrSymlink, cur)
		}
		if !info.IsDir() {
			return fmt.Errorf("%w: parent %s is not a directory", ErrInsecureLogDir, cur)
		}
		cur = filepath.Dir(cur)
	}
}

// isRootSystemSymlink permits root-owned top-level OS symlinks such as /var and
// /tmp on macOS while refusing every user-owned or nested symlink ancestor.
func isRootSystemSymlink(path string, info os.FileInfo) bool {
	if filepath.Dir(path) != string(filepath.Separator) {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == 0
}

func validateLogPath(path string) (string, error) {
	if path == "" || !filepath.IsAbs(path) {
		return "", fmt.Errorf("%w: log path must be a non-empty absolute path", ErrInvalidArgument)
	}
	for _, r := range path {
		if r < 0x20 || r == 0x7F {
			return "", fmt.Errorf("%w: log path contains NUL or control character", ErrInvalidArgument)
		}
	}
	clean := filepath.Clean(path)
	base := filepath.Base(clean)
	if base == "" || base == "." || base == ".." || base == string(filepath.Separator) {
		return "", fmt.Errorf("%w: log path must name a regular file", ErrInvalidArgument)
	}
	return clean, nil
}

func verifyRegularOrAbsent(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s", ErrSymlink, filepath.Base(path))
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s", ErrNotRegularFile, filepath.Base(path))
	}
	return nil
}

func openLogFile(path string) (*os.File, int64, error) {
	if err := verifyRegularOrAbsent(path); err != nil {
		return nil, 0, err
	}
	flags := os.O_WRONLY | os.O_CREATE | os.O_APPEND | syscall.O_NOFOLLOW | syscall.O_CLOEXEC
	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, 0, fmt.Errorf("%w: %s", ErrSymlink, filepath.Base(path))
		}
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, 0, fmt.Errorf("%w: %s", ErrNotRegularFile, filepath.Base(path))
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		_ = f.Close()
		return nil, 0, fmt.Errorf("%w: log file owner mismatch", ErrInsecureLogDir)
	}
	if info.Mode().Perm() != 0o600 {
		if err := f.Chmod(0o600); err != nil {
			_ = f.Close()
			return nil, 0, err
		}
	}
	return f, info.Size(), nil
}

func backupPath(base string, idx int) string {
	return base + "." + strconv.Itoa(idx)
}
