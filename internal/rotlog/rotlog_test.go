package rotlog

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestRotlogPermissionsAndRotation(t *testing.T) {
	t.Parallel()

	t.Run("creates 0700 dir and 0600 file and rotates across 3 files", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		logDir := filepath.Join(root, "Library", "Logs", "doorman")
		logPath := filepath.Join(logDir, "sweep.log")

		// Small maxBytes so every 2nd line triggers rotation.
		w, err := New(logPath, 60, DefaultMaxBackups)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if w.Path() != logPath {
			t.Fatalf("Path = %q, want %q", w.Path(), logPath)
		}

		dirInfo, err := os.Lstat(logDir)
		if err != nil {
			t.Fatalf("Lstat logDir: %v", err)
		}
		if dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("logDir mode = %04o, want 0700", dirInfo.Mode().Perm())
		}

		ts := time.Unix(1700000000, 0).UTC()
		for i := 1; i <= 5; i++ {
			msg := fmt.Sprintf("entry-%d %s", i, strings.Repeat("x", 20))
			if err := w.WriteLine(ts.Add(time.Duration(i)*time.Second), "INFO", msg); err != nil {
				t.Fatalf("WriteLine %d: %v", i, err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		// Repeated Close is idempotent.
		if err := w.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}

		// Expect exactly sweep.log, sweep.log.1, sweep.log.2 — never sweep.log.3.
		for _, p := range []string{logPath, logPath + ".1", logPath + ".2"} {
			info, err := os.Lstat(p)
			if err != nil {
				t.Fatalf("expected rotated file %s: %v", p, err)
			}
			if !info.Mode().IsRegular() {
				t.Fatalf("%s is not a regular file", p)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("%s mode = %04o, want 0600", p, info.Mode().Perm())
			}
		}
		if _, err := os.Lstat(logPath + ".3"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected sweep.log.3 absent, got err=%v", err)
		}

		// Latest entry is in active log, older entries shifted into .1 and .2, oldest dropped.
		activeRaw, _ := os.ReadFile(logPath)
		b1Raw, _ := os.ReadFile(logPath + ".1")
		b2Raw, _ := os.ReadFile(logPath + ".2")
		if !strings.Contains(string(activeRaw), "entry-5") {
			t.Errorf("active log missing entry-5: %q", string(activeRaw))
		}
		if !strings.Contains(string(b1Raw), "entry-4") {
			t.Errorf("backup .1 missing entry-4: %q", string(b1Raw))
		}
		if !strings.Contains(string(b2Raw), "entry-3") {
			t.Errorf("backup .2 missing entry-3: %q", string(b2Raw))
		}
		combined := string(activeRaw) + string(b1Raw) + string(b2Raw)
		if strings.Contains(combined, "entry-1") || strings.Contains(combined, "entry-2") {
			t.Errorf("expected oldest rotated entries pruned beyond 3 files, got %q", combined)
		}
	})

	t.Run("zero backups replaces active log without creating .1", func(t *testing.T) {
		t.Parallel()
		logPath := filepath.Join(t.TempDir(), "logs", "sweep.log")
		w, err := New(logPath, 50, 0)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer w.Close()

		ts := time.Unix(1700000000, 0).UTC()
		if err := w.WriteLine(ts, "INFO", strings.Repeat("a", 30)); err != nil {
			t.Fatalf("first write: %v", err)
		}
		if err := w.WriteLine(ts, "INFO", strings.Repeat("b", 30)); err != nil {
			t.Fatalf("second write: %v", err)
		}
		if _, err := os.Lstat(logPath + ".1"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected no .1 backup when maxBackups=0, got err=%v", err)
		}
		raw, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if strings.Contains(string(raw), "aaaa") || !strings.Contains(string(raw), "bbbb") {
			t.Fatalf("unexpected active content after zero-backup rotation: %q", string(raw))
		}
	})

	t.Run("reopening existing file preserves size and tightens 0644 to 0600", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "logs")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		logPath := filepath.Join(dir, "sweep.log")
		if err := os.WriteFile(logPath, []byte(strings.Repeat("x", 45)+"\n"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}

		w, err := New(logPath, 50, 2)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer w.Close()

		info, err := os.Lstat(logPath)
		if err != nil {
			t.Fatalf("Lstat: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %04o, want 0600", info.Mode().Perm())
		}

		if err := w.WriteLine(time.Unix(1700000000, 0).UTC(), "", "trigger-rotate"); err != nil {
			t.Fatalf("WriteLine: %v", err)
		}
		if _, err := os.Lstat(logPath + ".1"); err != nil {
			t.Fatalf("expected rotation on write after reopen: %v", err)
		}
	})
}

func TestRotlogSanitizationAndWriteCloser(t *testing.T) {
	t.Parallel()

	logPath := filepath.Join(t.TempDir(), "logs", "sweep.log")
	w, err := New(logPath, DefaultMaxBytes, DefaultMaxBackups)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var wc io.WriteCloser = w
	if n, err := wc.Write(nil); err != nil || n != 0 {
		t.Fatalf("Write(nil) = (%d, %v), want (0, nil)", n, err)
	}

	ts := time.Unix(1700000100, 0).UTC()
	dirty := "\x1b[31mred\x1b[0m\x1b]0;title\x07line1\nline2\r\t\u202ebidi\x00nul\x7fdel"
	if err := w.WriteLine(ts, "\x1b[1mWARN\n", dirty); err != nil {
		t.Fatalf("WriteLine: %v", err)
	}
	// Empty level defaults to INFO.
	if err := w.WriteLine(ts, "   ", "default-level"); err != nil {
		t.Fatalf("WriteLine empty level: %v", err)
	}
	rawInput := []byte("\x1b[32mok\x1b[0m\nsecond\r\n")
	if n, err := wc.Write(rawInput); err != nil || n != len(rawInput) {
		t.Fatalf("Write = (%d, %v), want (%d, nil)", n, err, len(rawInput))
	}

	if err := wc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Post-close writes fail with ErrClosed.
	if err := w.WriteLine(ts, "INFO", "after-close"); !errors.Is(err, ErrClosed) {
		t.Fatalf("WriteLine after Close = %v, want ErrClosed", err)
	}
	if _, err := wc.Write([]byte("after-close")); !errors.Is(err, ErrClosed) {
		t.Fatalf("Write after Close = %v, want ErrClosed", err)
	}
	if _, err := wc.Write(nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("Write(nil) after Close = %v, want ErrClosed", err)
	}

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected exactly 3 single-line entries, got %d: %q", len(lines), string(raw))
	}
	if strings.ContainsAny(lines[0], "\x1b\x00\x07\x7f\r") || strings.ContainsRune(lines[0], '\u202e') {
		t.Fatalf("unsanitized control/bidi bytes in line 0: %q", lines[0])
	}
	if !strings.Contains(lines[0], "[WARN] redline1 line2  bidinuldel") {
		t.Fatalf("unexpected sanitized line 0: %q", lines[0])
	}
	if !strings.Contains(lines[1], "[INFO] default-level") {
		t.Fatalf("unexpected default-level line 1: %q", lines[1])
	}
	if lines[2] != "ok second" {
		t.Fatalf("unexpected sanitized Write line 2: %q", lines[2])
	}
}

func TestRotlogNegativeSecurityCases(t *testing.T) {
	t.Parallel()

	t.Run("invalid arguments", func(t *testing.T) {
		t.Parallel()
		validPath := filepath.Join(t.TempDir(), "logs", "sweep.log")
		for _, badPath := range []string{"", "relative/sweep.log", "/tmp/bad\x00/sweep.log", "/tmp/bad\x1b/sweep.log", "/tmp/bad\n/sweep.log", "/"} {
			if _, err := New(badPath, DefaultMaxBytes, DefaultMaxBackups); !errors.Is(err, ErrInvalidArgument) {
				t.Errorf("New(%q): got %v, want ErrInvalidArgument", badPath, err)
			}
		}
		if _, err := New(validPath, 0, DefaultMaxBackups); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("maxBytes=0: got %v, want ErrInvalidArgument", err)
		}
		if _, err := New(validPath, DefaultMaxBytes, -1); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("maxBackups=-1: got %v, want ErrInvalidArgument", err)
		}
		for _, badDir := range []string{"", "relative/dir", "/tmp/bad\x00dir", "/"} {
			if err := EnsureLogDir(badDir); !errors.Is(err, ErrInsecureLogDir) {
				t.Errorf("EnsureLogDir(%q): got %v, want ErrInsecureLogDir", badDir, err)
			}
		}
	})

	t.Run("refuses symlinked log directory", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		realDir := filepath.Join(root, "real")
		if err := os.Mkdir(realDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		symDir := filepath.Join(root, "sym")
		if err := os.Symlink(realDir, symDir); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		_, err := New(filepath.Join(symDir, "sweep.log"), DefaultMaxBytes, DefaultMaxBackups)
		if !errors.Is(err, ErrInsecureLogDir) || !errors.Is(err, ErrSymlink) {
			t.Fatalf("got %v, want ErrInsecureLogDir+ErrSymlink", err)
		}
	})

	t.Run("refuses symlinked parent directory when leaf absent or present", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		realParent := filepath.Join(root, "real-parent")
		if err := os.Mkdir(realParent, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		symParent := filepath.Join(root, "sym-parent")
		if err := os.Symlink(realParent, symParent); err != nil {
			t.Fatalf("symlink: %v", err)
		}

		// Leaf absent under symlink parent.
		_, err := New(filepath.Join(symParent, "doorman", "sweep.log"), DefaultMaxBytes, DefaultMaxBackups)
		if !errors.Is(err, ErrInsecureLogDir) || !errors.Is(err, ErrSymlink) {
			t.Fatalf("absent leaf under symlink parent: got %v, want ErrInsecureLogDir+ErrSymlink", err)
		}

		// Leaf already exists inside symlink target.
		if err := os.Mkdir(filepath.Join(realParent, "doorman"), 0o700); err != nil {
			t.Fatalf("mkdir leaf: %v", err)
		}
		_, err = New(filepath.Join(symParent, "doorman", "sweep.log"), DefaultMaxBytes, DefaultMaxBackups)
		if !errors.Is(err, ErrInsecureLogDir) || !errors.Is(err, ErrSymlink) {
			t.Fatalf("existing leaf under symlink parent: got %v, want ErrInsecureLogDir+ErrSymlink", err)
		}
	})

	t.Run("refuses permissive 0755 log directory and non-directory paths", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		permDir := filepath.Join(root, "open")
		if err := os.Mkdir(permDir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Chmod(permDir, 0o755); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		if _, err := New(filepath.Join(permDir, "sweep.log"), DefaultMaxBytes, DefaultMaxBackups); !errors.Is(err, ErrInsecureLogDir) {
			t.Fatalf("0755 dir: got %v, want ErrInsecureLogDir", err)
		}

		fileAsDir := filepath.Join(root, "not-a-dir")
		if err := os.WriteFile(fileAsDir, []byte("x"), 0o700); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if _, err := New(filepath.Join(fileAsDir, "sweep.log"), DefaultMaxBytes, DefaultMaxBackups); !errors.Is(err, ErrInsecureLogDir) {
			t.Fatalf("file as log dir: got %v, want ErrInsecureLogDir", err)
		}
		if _, err := New(filepath.Join(fileAsDir, "sub", "sweep.log"), DefaultMaxBytes, DefaultMaxBackups); !errors.Is(err, ErrInsecureLogDir) {
			t.Fatalf("file as ancestor dir: got %v, want ErrInsecureLogDir", err)
		}
	})

	t.Run("refuses symlinked or non-regular target log file", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		logDir := filepath.Join(root, "logs")
		if err := os.Mkdir(logDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		target := filepath.Join(root, "outside.log")
		if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		symLog := filepath.Join(logDir, "sweep.log")
		if err := os.Symlink(target, symLog); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, err := New(symLog, DefaultMaxBytes, DefaultMaxBackups); !errors.Is(err, ErrSymlink) {
			t.Fatalf("symlink target: got %v, want ErrSymlink", err)
		}

		dirTarget := filepath.Join(logDir, "dir.log")
		if err := os.Mkdir(dirTarget, 0o700); err != nil {
			t.Fatalf("mkdir dirTarget: %v", err)
		}
		if _, err := New(dirTarget, DefaultMaxBytes, DefaultMaxBackups); !errors.Is(err, ErrNotRegularFile) {
			t.Fatalf("dir target: got %v, want ErrNotRegularFile", err)
		}
	})

	t.Run("refuses symlinked and non-regular backup target during rotation", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		logDir := filepath.Join(root, "logs")
		logPath := filepath.Join(logDir, "sweep.log")

		w, err := New(logPath, 50, DefaultMaxBackups)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer w.Close()

		ts := time.Unix(1700000000, 0).UTC()
		if err := w.WriteLine(ts, "INFO", strings.Repeat("a", 25)); err != nil {
			t.Fatalf("first write: %v", err)
		}

		// Plant symlink at sweep.log.2.
		victim := filepath.Join(root, "victim.txt")
		if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
			t.Fatalf("WriteFile victim: %v", err)
		}
		if err := os.Symlink(victim, logPath+".2"); err != nil {
			t.Fatalf("symlink .2: %v", err)
		}
		if err := w.WriteLine(ts, "INFO", strings.Repeat("b", 25)); !errors.Is(err, ErrSymlink) {
			t.Fatalf("rotate with symlink .2: got %v, want ErrSymlink", err)
		}
		// Victim must remain untouched.
		victimData, _ := os.ReadFile(victim)
		if string(victimData) != "keep" {
			t.Fatalf("victim file was modified: %q", string(victimData))
		}
		_ = os.Remove(logPath + ".2")

		// Plant directory at sweep.log.1.
		if err := os.Mkdir(logPath+".1", 0o700); err != nil {
			t.Fatalf("mkdir .1: %v", err)
		}
		if err := w.WriteLine(ts, "INFO", strings.Repeat("c", 25)); !errors.Is(err, ErrNotRegularFile) {
			t.Fatalf("rotate with dir .1: got %v, want ErrNotRegularFile", err)
		}
		_ = os.Remove(logPath + ".1")

		// Widen log directory permissions before rotation: must refuse.
		if err := os.Chmod(logDir, 0o755); err != nil {
			t.Fatalf("chmod logDir: %v", err)
		}
		if err := w.WriteLine(ts, "INFO", strings.Repeat("d", 25)); !errors.Is(err, ErrInsecureLogDir) {
			t.Fatalf("rotate with widened logDir: got %v, want ErrInsecureLogDir", err)
		}
		if err := os.Chmod(logDir, 0o700); err != nil {
			t.Fatalf("restore logDir: %v", err)
		}

		// Replace active log path with symlink before rotation: must refuse.
		if err := os.Remove(logPath); err != nil {
			t.Fatalf("remove active log: %v", err)
		}
		if err := os.Symlink(victim, logPath); err != nil {
			t.Fatalf("symlink active log: %v", err)
		}
		if err := w.WriteLine(ts, "INFO", strings.Repeat("e", 25)); !errors.Is(err, ErrSymlink) {
			t.Fatalf("rotate with symlinked active log: got %v, want ErrSymlink", err)
		}
	})
}

func TestRotlogConcurrentWritesUnderRace(t *testing.T) {
	t.Parallel()

	logPath := filepath.Join(t.TempDir(), "logs", "sweep.log")
	w, err := New(logPath, 512, DefaultMaxBackups)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	const goroutines = 8
	const writesPerGoroutine = 40
	ts := time.Unix(1700000000, 0).UTC()

	var wg sync.WaitGroup
	errCh := make(chan error, goroutines*writesPerGoroutine)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < writesPerGoroutine; i++ {
				if err := w.WriteLine(ts, "INFO", fmt.Sprintf("worker=%d seq=%d ok", id, i)); err != nil {
					errCh <- err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent WriteLine error: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Verify active and backup files only contain complete, valid lines.
	totalLines := 0
	for _, p := range []string{logPath, logPath + ".1", logPath + ".2"} {
		raw, err := os.ReadFile(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatalf("ReadFile %s: %v", p, err)
		}
		for _, line := range bytes.Split(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			s := string(line)
			if !strings.HasPrefix(s, "2023-11-14T22:13:20Z [INFO] worker=") || !strings.HasSuffix(s, " ok") {
				t.Fatalf("corrupted or interleaved log line in %s: %q", p, s)
			}
			totalLines++
		}
	}
	if totalLines == 0 {
		t.Fatal("expected non-zero log lines written")
	}
}

func TestRotlogSingleLineMaxBytesClamping(t *testing.T) {
	t.Parallel()

	t.Run("oversize line at size 0 and size > 0 preserves maxBytes and UTF-8 boundaries", func(t *testing.T) {
		t.Parallel()
		logPath := filepath.Join(t.TempDir(), "logs", "sweep.log")
		const maxBytes int64 = 48
		w, err := New(logPath, maxBytes, DefaultMaxBackups)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer w.Close()

		ts := time.Unix(1700000000, 0).UTC()
		// Write oversize multi-byte UTF-8 line when w.size == 0.
		if err := w.WriteLine(ts, "INFO", strings.Repeat("日本語", 20)); err != nil {
			t.Fatalf("oversize write at size 0: %v", err)
		}
		raw1, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("ReadFile active 1: %v", err)
		}
		if int64(len(raw1)) > maxBytes {
			t.Fatalf("active size = %d, exceeds maxBytes %d", len(raw1), maxBytes)
		}
		if !utf8.Valid(raw1) {
			t.Fatalf("truncated log is invalid UTF-8: %q", raw1)
		}
		if !strings.HasSuffix(string(raw1), "...\n") {
			t.Fatalf("expected '...\\n' suffix, got %q", string(raw1))
		}

		// Write second oversize line when w.size > 0: must rotate first, then write bounded line.
		if err := w.WriteLine(ts, "WARN", strings.Repeat("é😀", 25)); err != nil {
			t.Fatalf("oversize write at size > 0: %v", err)
		}
		raw2, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("ReadFile active 2: %v", err)
		}
		backup1, err := os.ReadFile(logPath + ".1")
		if err != nil {
			t.Fatalf("expected rotated .1 backup: %v", err)
		}
		if !bytes.Equal(backup1, raw1) {
			t.Fatalf(".1 backup mismatch: got %q, want %q", backup1, raw1)
		}
		if int64(len(raw2)) > maxBytes || !utf8.Valid(raw2) || !strings.HasSuffix(string(raw2), "...\n") {
			t.Fatalf("second active write invalid: len=%d valid=%v content=%q", len(raw2), utf8.Valid(raw2), string(raw2))
		}
	})

	t.Run("clampLine across exact UTF-8 byte offsets and tiny limits", func(t *testing.T) {
		t.Parallel()
		// Contains 1-byte, 2-byte, 3-byte, and 4-byte UTF-8 runes.
		sample := []byte("aé日😀bé日😀\n")
		for limit := int64(1); limit <= int64(len(sample))+2; limit++ {
			got := clampLine(sample, limit)
			if int64(len(got)) > limit {
				t.Errorf("limit=%d: len=%d exceeds limit (%q)", limit, len(got), got)
			}
			if !utf8.Valid(got) {
				t.Errorf("limit=%d: invalid UTF-8 (%x)", limit, got)
			}
			if len(got) == 0 || got[len(got)-1] != '\n' {
				t.Errorf("limit=%d: missing trailing newline (%q)", limit, got)
			}
			if int64(len(sample)) > limit && limit >= 4 && !bytes.HasSuffix(got, []byte("...\n")) {
				t.Errorf("limit=%d: expected '...\\n' suffix, got %q", limit, got)
			}
		}
	})
}

func TestRotlogReopenChecksEnsureLogDir(t *testing.T) {
	t.Parallel()

	logDir := filepath.Join(t.TempDir(), "logs")
	logPath := filepath.Join(logDir, "sweep.log")
	w, err := New(logPath, DefaultMaxBytes, DefaultMaxBackups)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer w.Close()

	// Simulate w.file == nil after a failed rotation and widen directory mode.
	_ = w.file.Close()
	w.file = nil
	if err := os.Chmod(logDir, 0o755); err != nil {
		t.Fatalf("chmod 0755: %v", err)
	}
	if err := w.WriteLine(time.Unix(1700000000, 0).UTC(), "INFO", "reopen-fail"); !errors.Is(err, ErrInsecureLogDir) {
		t.Fatalf("reopen with 0755 dir: got %v, want ErrInsecureLogDir", err)
	}
	// Restoring 0700 lets reopen succeed cleanly.
	if err := os.Chmod(logDir, 0o700); err != nil {
		t.Fatalf("chmod 0700: %v", err)
	}
	if err := w.WriteLine(time.Unix(1700000000, 0).UTC(), "INFO", "reopen-ok"); err != nil {
		t.Fatalf("reopen after restore: %v", err)
	}
}
