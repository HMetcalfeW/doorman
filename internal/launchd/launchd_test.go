package launchd

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

type fakeExitErr struct {
	code int
	msg  string
}

func (e fakeExitErr) Error() string { return e.msg }
func (e fakeExitErr) ExitCode() int { return e.code }

type recordedCall struct {
	args []string
}

type fakeRunner struct {
	calls []recordedCall
	runFn func(ctx context.Context, args ...string) (string, string, error)
}

func (r *fakeRunner) Run(ctx context.Context, args ...string) (string, string, error) {
	cp := append([]string(nil), args...)
	r.calls = append(r.calls, recordedCall{args: cp})
	if r.runFn != nil {
		return r.runFn(ctx, args...)
	}
	return "", "", nil
}

func makeFakeExecutable(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write fake binary: %v", err)
	}
	return p
}

// plistBinary returns ProgramArguments[0] of the plist at path.
func plistBinary(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read plist: %v", err)
	}
	args, ok := parsePlistDict(t, raw)["ProgramArguments"].([]any)
	if !ok || len(args) == 0 {
		t.Fatalf("plist has no ProgramArguments: %s", raw)
	}
	bin, ok := args[0].(string)
	if !ok {
		t.Fatalf("ProgramArguments[0] = %#v, want a string", args[0])
	}
	return bin
}

func mustMkdir(t *testing.T, dir string, mode os.FileMode) string {
	t.Helper()
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// Chmod, not the Mkdir mode, so the umask cannot narrow the permissions.
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	return dir
}

// privateTempDir returns a symlink-free temporary directory that only its owner
// can write, whatever the umask.
func privateTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	return dir
}

// untrustedGID returns the process group, which tests can always assign.
func untrustedGID(t *testing.T) int {
	t.Helper()
	gid := os.Getgid()
	if gid == 0 || gid == 80 {
		t.Skipf("process group %d is trusted", gid)
	}
	return gid
}

// mustGroup sets the group and then the mode of path, since a new entry may
// inherit either group. It skips when this user cannot assign the group.
func mustGroup(t *testing.T, path string, gid int, mode os.FileMode) string {
	t.Helper()
	if err := os.Chown(path, -1, gid); err != nil {
		if errors.Is(err, os.ErrPermission) {
			t.Skipf("cannot assign group %d: %v", gid, err)
		}
		t.Fatalf("chown: %v", err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	return path
}

func mustSymlink(t *testing.T, target, link string) string {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	return link
}

// Not parallel: it runs a script it has just written, and on Linux a fork in
// another test while the file is open for writing fails the exec with ETXTBSY.
func TestInstalledPathSurvivesUpgrade(t *testing.T) {
	root := privateTempDir(t)
	home := mustMkdir(t, filepath.Join(root, "home"), 0o700)
	bin := mustMkdir(t, filepath.Join(root, "bin"), 0o755)
	cask := mustMkdir(t, filepath.Join(root, "Caskroom"), 0o755)

	release := func(version string) string {
		dir := mustMkdir(t, filepath.Join(cask, version), 0o755)
		p := filepath.Join(dir, "doorman")
		if err := os.WriteFile(p, []byte("#!/bin/sh\necho "+version+"\n"), 0o755); err != nil {
			t.Fatalf("write fake binary: %v", err)
		}
		return p
	}
	oldBin := release("old")
	link := mustSymlink(t, oldBin, filepath.Join(bin, "doorman"))

	res, err := Install(context.Background(), InstallOptions{
		HomeDir: home, BinaryPath: link, UID: 501, Runner: &fakeRunner{},
	})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}

	newBin := release("new")
	if err := os.Remove(link); err != nil {
		t.Fatalf("remove link: %v", err)
	}
	mustSymlink(t, newBin, link)
	if err := os.RemoveAll(filepath.Dir(oldBin)); err != nil {
		t.Fatalf("remove old version: %v", err)
	}

	recorded := plistBinary(t, res.PlistPath)
	if recorded != link || res.BinaryPath != link {
		t.Fatalf("recorded plist=%q result=%q, want %q", recorded, res.BinaryPath, link)
	}
	out, err := exec.Command(recorded).Output()
	if err != nil {
		t.Fatalf("run recorded path after upgrade: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != "new" {
		t.Errorf("recorded path ran version %q, want new", got)
	}
}

// linkChain returns the last of n links that lead, one to the next, to a binary.
func linkChain(t *testing.T, root string, n int) string {
	t.Helper()
	path := makeFakeExecutable(t, root, "doorman")
	for i := range n {
		path = mustSymlink(t, path, filepath.Join(root, "link"+strconv.Itoa(i)))
	}
	return path
}

func TestInstallBinaryPathChecks(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		// setup builds the binary under root, which contains no symlinks.
		setup   func(t *testing.T, root string) string
		wantErr []error
		// insecure, relative to root, is the path the error must name.
		insecure string
		// reason follows that path in the error; empty means the chmod advice.
		reason string
	}{
		{
			name: "link in a directory writable by an untrusted group",
			setup: func(t *testing.T, root string) string {
				target := makeFakeExecutable(t, root, "doorman")
				dir := mustMkdir(t, filepath.Join(root, "bin"), 0o755)
				mustGroup(t, dir, untrustedGID(t), 0o775)
				return mustSymlink(t, target, filepath.Join(dir, "doorman"))
			},
			wantErr:  []error{ErrInvalidBinary, ErrInsecurePath},
			insecure: "bin",
		},
		{
			name: "link in a directory writable by the admin group",
			setup: func(t *testing.T, root string) string {
				target := makeFakeExecutable(t, root, "doorman")
				dir := mustMkdir(t, filepath.Join(root, "bin"), 0o755)
				mustGroup(t, dir, 80, 0o775)
				return mustSymlink(t, target, filepath.Join(dir, "doorman"))
			},
		},
		{
			name: "unlinked file in a world-writable directory",
			setup: func(t *testing.T, root string) string {
				dir := mustMkdir(t, filepath.Join(root, "bin"), 0o777)
				return makeFakeExecutable(t, dir, "doorman")
			},
			wantErr:  []error{ErrInvalidBinary, ErrInsecurePath},
			insecure: "bin",
		},
		{
			name: "unlinked file in a directory writable by an untrusted group",
			setup: func(t *testing.T, root string) string {
				dir := mustMkdir(t, filepath.Join(root, "bin"), 0o755)
				mustGroup(t, dir, untrustedGID(t), 0o775)
				return makeFakeExecutable(t, dir, "doorman")
			},
			wantErr:  []error{ErrInvalidBinary, ErrInsecurePath},
			insecure: "bin",
		},
		{
			name: "unlinked file in a sticky world-writable directory",
			setup: func(t *testing.T, root string) string {
				dir := mustMkdir(t, filepath.Join(root, "bin"), os.ModeSticky|0o777)
				return makeFakeExecutable(t, dir, "doorman")
			},
			wantErr:  []error{ErrInvalidBinary, ErrInsecurePath},
			insecure: "bin/doorman",
			reason:   " is directly in ",
		},
		{
			name: "unlinked file in a sticky directory writable by an untrusted group",
			setup: func(t *testing.T, root string) string {
				dir := mustMkdir(t, filepath.Join(root, "bin"), 0o755)
				mustGroup(t, dir, untrustedGID(t), os.ModeSticky|0o775)
				return makeFakeExecutable(t, dir, "doorman")
			},
			wantErr:  []error{ErrInvalidBinary, ErrInsecurePath},
			insecure: "bin/doorman",
			reason:   " is directly in ",
		},
		{
			name: "link to a file directly in a sticky world-writable directory",
			setup: func(t *testing.T, root string) string {
				dir := mustMkdir(t, filepath.Join(root, "shared"), os.ModeSticky|0o777)
				target := makeFakeExecutable(t, dir, "doorman")
				return mustSymlink(t, target, filepath.Join(root, "doorman"))
			},
			wantErr:  []error{ErrInvalidBinary, ErrInsecurePath},
			insecure: "shared/doorman",
			reason:   " is directly in ",
		},
		{
			name: "file in an own folder in a sticky world-writable directory",
			setup: func(t *testing.T, root string) string {
				shared := mustMkdir(t, filepath.Join(root, "tmp"), os.ModeSticky|0o777)
				dir := mustMkdir(t, filepath.Join(shared, "own"), 0o700)
				return makeFakeExecutable(t, dir, "doorman")
			},
		},
		{
			name: "link in a sticky directory writable by an untrusted group",
			setup: func(t *testing.T, root string) string {
				target := makeFakeExecutable(t, root, "doorman")
				dir := mustMkdir(t, filepath.Join(root, "bin"), 0o755)
				mustGroup(t, dir, untrustedGID(t), os.ModeSticky|0o775)
				return mustSymlink(t, target, filepath.Join(dir, "doorman"))
			},
			wantErr:  []error{ErrInvalidBinary, ErrInsecurePath},
			insecure: "bin/doorman",
			reason:   " is a link in ",
		},
		{
			name: "link to a world-writable file",
			setup: func(t *testing.T, root string) string {
				target := makeFakeExecutable(t, root, "real")
				if err := os.Chmod(target, 0o777); err != nil {
					t.Fatalf("chmod: %v", err)
				}
				return mustSymlink(t, target, filepath.Join(root, "doorman"))
			},
			wantErr:  []error{ErrInvalidBinary, ErrInsecurePath},
			insecure: "real",
		},
		{
			name: "unlinked world-writable file",
			setup: func(t *testing.T, root string) string {
				target := makeFakeExecutable(t, root, "doorman")
				if err := os.Chmod(target, 0o757); err != nil {
					t.Fatalf("chmod: %v", err)
				}
				return target
			},
			wantErr:  []error{ErrInvalidBinary, ErrInsecurePath},
			insecure: "doorman",
		},
		{
			name: "link to a file writable by an untrusted group",
			setup: func(t *testing.T, root string) string {
				target := makeFakeExecutable(t, root, "real")
				mustGroup(t, target, untrustedGID(t), 0o775)
				return mustSymlink(t, target, filepath.Join(root, "doorman"))
			},
			wantErr:  []error{ErrInvalidBinary, ErrInsecurePath},
			insecure: "real",
		},
		{
			name: "link to a file writable by the admin group",
			setup: func(t *testing.T, root string) string {
				target := makeFakeExecutable(t, root, "real")
				mustGroup(t, target, 80, 0o775)
				return mustSymlink(t, target, filepath.Join(root, "doorman"))
			},
		},
		{
			name: "dangling link",
			setup: func(t *testing.T, root string) string {
				return mustSymlink(t, filepath.Join(root, "gone"), filepath.Join(root, "doorman"))
			},
			wantErr: []error{ErrInvalidBinary},
		},
		{
			name: "link to a non-executable file",
			setup: func(t *testing.T, root string) string {
				target := filepath.Join(root, "data")
				if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
					t.Fatalf("write: %v", err)
				}
				return mustSymlink(t, target, filepath.Join(root, "doorman"))
			},
			wantErr: []error{ErrInvalidBinary},
		},
		{
			name: "link to a directory",
			setup: func(t *testing.T, root string) string {
				dir := mustMkdir(t, filepath.Join(root, "dir"), 0o755)
				return mustSymlink(t, dir, filepath.Join(root, "doorman"))
			},
			wantErr: []error{ErrInvalidBinary},
		},
		{
			name: "link in a world-writable directory",
			setup: func(t *testing.T, root string) string {
				target := makeFakeExecutable(t, root, "doorman")
				dir := mustMkdir(t, filepath.Join(root, "bin"), 0o777)
				return mustSymlink(t, target, filepath.Join(dir, "doorman"))
			},
			wantErr: []error{ErrInvalidBinary, ErrInsecurePath},
		},
		{
			name: "link in a sticky world-writable directory",
			setup: func(t *testing.T, root string) string {
				target := makeFakeExecutable(t, root, "doorman")
				dir := mustMkdir(t, filepath.Join(root, "bin"), os.ModeSticky|0o777)
				return mustSymlink(t, target, filepath.Join(dir, "doorman"))
			},
			wantErr:  []error{ErrInvalidBinary, ErrInsecurePath},
			insecure: "bin/doorman",
			reason:   " is a link in ",
		},
		{
			// Each ".." is right only from the directory the links lead to.
			name: "chain of relative targets through a linked directory",
			setup: func(t *testing.T, root string) string {
				deep := mustMkdir(t, filepath.Join(root, "deep"), 0o755)
				nest := mustMkdir(t, filepath.Join(deep, "nest"), 0o755)
				makeFakeExecutable(t, deep, "real")
				mustSymlink(t, "../real", filepath.Join(nest, "doorman"))
				bin := mustMkdir(t, filepath.Join(root, "bin"), 0o755)
				current := mustSymlink(t, "../deep/nest", filepath.Join(bin, "current"))
				return filepath.Join(current, "doorman")
			},
		},
		{
			name: "link below a sticky world-writable directory",
			setup: func(t *testing.T, root string) string {
				shared := mustMkdir(t, filepath.Join(root, "tmp"), os.ModeSticky|0o777)
				dir := mustMkdir(t, filepath.Join(shared, "own"), 0o700)
				target := makeFakeExecutable(t, dir, "real")
				return mustSymlink(t, target, filepath.Join(dir, "doorman"))
			},
		},
		{
			name: "parent directory linked from a world-writable directory",
			setup: func(t *testing.T, root string) string {
				safe := mustMkdir(t, filepath.Join(root, "safe"), 0o755)
				makeFakeExecutable(t, safe, "doorman")
				shared := mustMkdir(t, filepath.Join(root, "shared"), 0o777)
				current := mustSymlink(t, safe, filepath.Join(shared, "current"))
				return filepath.Join(current, "doorman")
			},
			wantErr: []error{ErrInvalidBinary, ErrInsecurePath},
		},
		{
			name: "chain through a link in a world-writable directory",
			setup: func(t *testing.T, root string) string {
				safe := mustMkdir(t, filepath.Join(root, "safe"), 0o755)
				target := makeFakeExecutable(t, safe, "doorman")
				shared := mustMkdir(t, filepath.Join(root, "shared"), 0o777)
				middle := mustSymlink(t, target, filepath.Join(shared, "doorman"))
				bin := mustMkdir(t, filepath.Join(root, "bin"), 0o755)
				return mustSymlink(t, middle, filepath.Join(bin, "doorman"))
			},
			wantErr: []error{ErrInvalidBinary, ErrInsecurePath},
		},
		{
			name: "target below a world-writable directory without the sticky bit",
			setup: func(t *testing.T, root string) string {
				open := mustMkdir(t, filepath.Join(root, "open"), 0o777)
				sub := mustMkdir(t, filepath.Join(open, "sub"), 0o755)
				makeFakeExecutable(t, sub, "doorman")
				bin := mustMkdir(t, filepath.Join(root, "bin"), 0o755)
				return mustSymlink(t, "../open/sub/doorman", filepath.Join(bin, "doorman"))
			},
			wantErr: []error{ErrInvalidBinary, ErrInsecurePath},
		},
		{
			name: "as many links as macOS follows",
			setup: func(t *testing.T, root string) string {
				return linkChain(t, root, maxLinkHops)
			},
		},
		{
			name: "more links than macOS follows",
			setup: func(t *testing.T, root string) string {
				return linkChain(t, root, maxLinkHops+1)
			},
			wantErr: []error{ErrInvalidBinary},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := privateTempDir(t)
			home := mustMkdir(t, filepath.Join(root, "home"), 0o700)
			binPath := tc.setup(t, root)
			runner := &fakeRunner{}

			res, err := Install(context.Background(), InstallOptions{
				HomeDir: home, BinaryPath: binPath, UID: 501, Runner: runner,
			})

			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("Install: %v", err)
				}
				if res.BinaryPath != binPath {
					t.Errorf("BinaryPath = %q, want %q", res.BinaryPath, binPath)
				}
				return
			}
			for _, want := range tc.wantErr {
				if !errors.Is(err, want) {
					t.Errorf("Install: got %v, want %v", err, want)
				}
			}
			if tc.insecure != "" && err != nil {
				reason := tc.reason
				if reason == "" {
					reason = " is writable by other users; run chmod go-w"
				}
				want := filepath.Join(root, tc.insecure) + reason
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Install: got %q, want it to contain %q", err, want)
				}
			}
			if len(runner.calls) != 0 {
				t.Errorf("refused binary must not invoke launchctl, got %+v", runner.calls)
			}
			paths, err := Paths(home)
			if err != nil {
				t.Fatalf("Paths: %v", err)
			}
			if _, err := os.Lstat(paths.PlistPath); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("refused binary must leave no plist, got err=%v", err)
			}
		})
	}
}

// firstSharedEntry returns the first entry on the way to the symlink-free path
// that a sticky directory writableByOthers holds, or "" when there is none. A
// temporary directory can itself be below such a directory.
func firstSharedEntry(t *testing.T, path string) string {
	t.Helper()
	found := ""
	for entry := path; filepath.Dir(entry) != entry; entry = filepath.Dir(entry) {
		info, err := os.Stat(filepath.Dir(entry))
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		if info.Mode()&os.ModeSticky != 0 && writableByOthers(info) {
			found = entry
		}
	}
	return found
}

// standInUser makes the path checks see the files of the test user as belonging
// to someone else. A test that calls it must not be parallel.
func standInUser(t *testing.T) {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("files made by root are trusted for every user")
	}
	other := os.Getuid() + 1
	orig := currentUID
	currentUID = func() int { return other }
	t.Cleanup(func() { currentUID = orig })
}

// binaryInFolder makes the folder dir holding a binary, and returns the binary.
func binaryInFolder(t *testing.T, dir string) string {
	t.Helper()
	return makeFakeExecutable(t, mustMkdir(t, dir, 0o755), "doorman")
}

// binaryAt makes a binary at path.
func binaryAt(t *testing.T, path string) string {
	t.Helper()
	return makeFakeExecutable(t, filepath.Dir(path), filepath.Base(path))
}

// Not parallel: standInUser replaces a package variable.
func TestSharedDirectoryEntryOwner(t *testing.T) {
	cases := []struct {
		name string
		// entry, relative to root, is held in the sticky directory root/tmp.
		entry     string
		setupFile func(t *testing.T, entry string) string
		group     bool
	}{
		{name: "folder in a sticky world-writable directory", entry: "tmp/theirs", setupFile: binaryInFolder},
		{name: "folder in a sticky directory writable by an untrusted group", entry: "tmp/theirs", setupFile: binaryInFolder, group: true},
		{name: "file in a sticky world-writable directory", entry: "tmp/doorman", setupFile: binaryAt},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := privateTempDir(t)
			shared := mustMkdir(t, filepath.Join(root, "tmp"), os.ModeSticky|0o777)
			if tc.group {
				mustGroup(t, shared, untrustedGID(t), os.ModeSticky|0o775)
			}
			entry := filepath.Join(root, tc.entry)
			bin := tc.setupFile(t, entry)
			standInUser(t)

			_, err := validateExecutableBinary(bin)
			if !errors.Is(err, ErrInvalidBinary) || !errors.Is(err, ErrInsecurePath) {
				t.Fatalf("got %v, want %v and %v", err, ErrInvalidBinary, ErrInsecurePath)
			}
			if above := firstSharedEntry(t, root); above != "" {
				entry = above
			}
			want := entry + " is owned by another user and is in " + filepath.Dir(entry) + ", "
			if !strings.Contains(err.Error(), want) {
				t.Errorf("got %q, want it to contain %q", err, want)
			}
		})
	}

	t.Run("owner is not checked outside a shared directory", func(t *testing.T) {
		root := privateTempDir(t)
		if above := firstSharedEntry(t, root); above != "" {
			t.Skipf("temporary directory is below a shared directory: %s", above)
		}
		prefix := mustMkdir(t, filepath.Join(root, "prefix"), 0o755)
		mustGroup(t, prefix, 80, 0o775)
		bin := makeFakeExecutable(t, prefix, "doorman")
		standInUser(t)

		if _, err := validateExecutableBinary(bin); err != nil {
			t.Fatalf("validateExecutableBinary: %v", err)
		}
	})
}

// fakeOwner is a FileInfo that only reports the system data it holds.
type fakeOwner struct {
	os.FileInfo
	sys any
}

func (f fakeOwner) Sys() any { return f.sys }

func TestOwnedBySelfOrRoot(t *testing.T) {
	t.Parallel()

	self := uint32(os.Getuid())
	cases := []struct {
		name string
		sys  any
		want bool
	}{
		{"current user", &syscall.Stat_t{Uid: self}, true},
		{"root", &syscall.Stat_t{Uid: 0}, true},
		{"another user", &syscall.Stat_t{Uid: self + 1}, false},
		{"unreadable owner", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := ownedBySelfOrRoot(fakeOwner{sys: tc.sys}); got != tc.want {
				t.Errorf("ownedBySelfOrRoot(%+v) = %v, want %v", tc.sys, got, tc.want)
			}
		})
	}
}

func TestModeWritableByOthers(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		mode os.FileMode
		gid  uint32
		want bool
	}{
		{"owner write only", 0o755, 20, false},
		{"group write, wheel", 0o775, 0, false},
		{"group write, admin", 0o775, 80, false},
		{"group write, staff", 0o775, 20, true},
		{"group write, user group", 0o775, 1000, true},
		{"group write alone", 0o020, 1000, true},
		{"world write, wheel", 0o757, 0, true},
		{"world write, admin", 0o777, 80, true},
		{"sticky world write", os.ModeSticky | 0o777, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := modeWritableByOthers(tc.mode, tc.gid); got != tc.want {
				t.Errorf("modeWritableByOthers(%v, %d) = %v, want %v", tc.mode, tc.gid, got, tc.want)
			}
		})
	}
}

// parsePlistDict parses a flat/nested Apple plist <dict> into a Go map for test assertions.
func parsePlistDict(t *testing.T, data []byte) map[string]any {
	t.Helper()
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err != nil {
			t.Fatalf("invalid XML before <dict>: %v", err)
		}
		if se, ok := tok.(xml.StartElement); ok && se.Name.Local == "dict" {
			return decodePlistDict(t, dec)
		}
	}
}

func decodePlistDict(t *testing.T, dec *xml.Decoder) map[string]any {
	t.Helper()
	out := make(map[string]any)
	for {
		tok, err := dec.Token()
		if err != nil {
			t.Fatalf("unexpected XML error in <dict>: %v", err)
		}
		switch el := tok.(type) {
		case xml.EndElement:
			if el.Name.Local == "dict" {
				return out
			}
		case xml.StartElement:
			if el.Name.Local != "key" {
				t.Fatalf("expected <key> inside <dict>, got <%s>", el.Name.Local)
			}
			var key string
			if err := dec.DecodeElement(&key, &el); err != nil {
				t.Fatalf("decode <key>: %v", err)
			}
			out[key] = decodePlistValue(t, dec)
		}
	}
}

func decodePlistValue(t *testing.T, dec *xml.Decoder) any {
	t.Helper()
	for {
		tok, err := dec.Token()
		if err != nil {
			t.Fatalf("unexpected XML error reading plist value: %v", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "string":
			var s string
			if err := dec.DecodeElement(&s, &se); err != nil {
				t.Fatalf("decode <string>: %v", err)
			}
			return s
		case "integer":
			var n int
			if err := dec.DecodeElement(&n, &se); err != nil {
				t.Fatalf("decode <integer>: %v", err)
			}
			return n
		case "true":
			if err := dec.Skip(); err != nil {
				t.Fatalf("skip <true/>: %v", err)
			}
			return true
		case "false":
			if err := dec.Skip(); err != nil {
				t.Fatalf("skip <false/>: %v", err)
			}
			return false
		case "dict":
			return decodePlistDict(t, dec)
		case "array":
			var arr []any
			for {
				innerTok, err := dec.Token()
				if err != nil {
					t.Fatalf("unexpected XML error in <array>: %v", err)
				}
				switch iel := innerTok.(type) {
				case xml.EndElement:
					if iel.Name.Local == "array" {
						return arr
					}
				case xml.StartElement:
					if iel.Name.Local != "string" {
						t.Fatalf("unexpected array element <%s>", iel.Name.Local)
					}
					var s string
					if err := dec.DecodeElement(&s, &iel); err != nil {
						t.Fatalf("decode array <string>: %v", err)
					}
					arr = append(arr, s)
				}
			}
		default:
			t.Fatalf("unexpected plist tag <%s>", se.Name.Local)
		}
	}
}

func TestPaths(t *testing.T) {
	t.Parallel()

	p, err := Paths("/tmp/dm-home")
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}
	if p.PlistPath != "/tmp/dm-home/Library/LaunchAgents/dev.doorman.sweep.plist" {
		t.Errorf("PlistPath = %q", p.PlistPath)
	}
	if p.LogDir != "/tmp/dm-home/Library/Logs/doorman" {
		t.Errorf("LogDir = %q", p.LogDir)
	}
	if p.LogPath != "/tmp/dm-home/Library/Logs/doorman/sweep.log" {
		t.Errorf("LogPath = %q", p.LogPath)
	}
	if p.StderrLogPath != "/tmp/dm-home/Library/Logs/doorman/sweep.log.stderr" {
		t.Errorf("StderrLogPath = %q", p.StderrLogPath)
	}

	for _, bad := range []string{"", "relative/home", "/tmp/bad\x00home", "/tmp/bad\nhome"} {
		if _, err := Paths(bad); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("Paths(%q): got %v, want ErrInvalidConfig", bad, err)
		}
	}
}

func TestRenderPlistValidityEscapingAndValidation(t *testing.T) {
	t.Parallel()

	t.Run("valid XML with XML-special characters escaped and zero secrets", func(t *testing.T) {
		t.Parallel()
		binPath := "/opt/tools/a&b/<doorman>/bin"
		logPath := "/tmp/h&m/Library/Logs/doorman/sweep<1>.log"
		homeDir := "/tmp/h&m/<home>"

		raw, err := RenderPlist(PlistConfig{
			BinaryPath: binPath,
			Interval:   60 * time.Second,
			LogPath:    logPath,
			HomeDir:    homeDir,
		})
		if err != nil {
			t.Fatalf("RenderPlist: %v", err)
		}

		// Verify raw bytes contain escaped entities and no secret variable names.
		rawStr := string(raw)
		if !strings.Contains(rawStr, "&amp;") || !strings.Contains(rawStr, "&lt;") || !strings.Contains(rawStr, "&gt;") {
			t.Fatalf("expected XML entities in rendered plist: %s", rawStr)
		}
		if strings.Contains(rawStr, "GH_TOKEN") || strings.Contains(rawStr, "GITHUB_TOKEN") {
			t.Fatalf("plist must never reference token env vars: %s", rawStr)
		}

		// Parse full XML stream cleanly to EOF.
		dec := xml.NewDecoder(bytes.NewReader(raw))
		for {
			_, err := dec.Token()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("XML parse error: %v", err)
			}
		}

		dict := parsePlistDict(t, raw)
		if dict["Label"] != Label {
			t.Errorf("Label = %v, want %q", dict["Label"], Label)
		}
		wantArgs := []any{binPath, "sweep", "run", "--interval", "60s", "--log-file", logPath}
		if !reflect.DeepEqual(dict["ProgramArguments"], wantArgs) {
			t.Errorf("ProgramArguments = %#v, want %#v", dict["ProgramArguments"], wantArgs)
		}
		keepAlive, ok := dict["KeepAlive"].(map[string]any)
		if !ok || keepAlive["SuccessfulExit"] != false {
			t.Errorf("KeepAlive = %#v, want SuccessfulExit=false", dict["KeepAlive"])
		}
		if dict["RunAtLoad"] != true {
			t.Errorf("RunAtLoad = %v, want true", dict["RunAtLoad"])
		}
		if dict["ThrottleInterval"] != DefaultThrottleInterval {
			t.Errorf("ThrottleInterval = %v, want %d", dict["ThrottleInterval"], DefaultThrottleInterval)
		}
		if dict["ProcessType"] != "Background" {
			t.Errorf("ProcessType = %v, want Background", dict["ProcessType"])
		}
		if dict["StandardErrorPath"] != logPath+".stderr" {
			t.Errorf("StandardErrorPath = %v, want %q", dict["StandardErrorPath"], logPath+".stderr")
		}
		envVars, ok := dict["EnvironmentVariables"].(map[string]any)
		if !ok || len(envVars) != 2 || envVars["HOME"] != homeDir || envVars["PATH"] != plistPathEnv {
			t.Errorf("EnvironmentVariables = %#v, want HOME+PATH only", dict["EnvironmentVariables"])
		}
	})

	t.Run("custom throttle and fractional interval", func(t *testing.T) {
		t.Parallel()
		raw, err := RenderPlist(PlistConfig{
			BinaryPath:       "/usr/local/bin/doorman",
			Interval:         45*time.Second + 500*time.Millisecond,
			LogPath:          "/tmp/logs/sweep.log",
			HomeDir:          "/tmp/home",
			ThrottleInterval: 45,
		})
		if err != nil {
			t.Fatalf("RenderPlist: %v", err)
		}
		dict := parsePlistDict(t, raw)
		if dict["ThrottleInterval"] != 45 {
			t.Errorf("ThrottleInterval = %v, want 45", dict["ThrottleInterval"])
		}
		args := dict["ProgramArguments"].([]any)
		if args[4] != "45.5s" {
			t.Errorf("interval arg = %v, want 45.5s", args[4])
		}
	})

	t.Run("rejects invalid plist configs", func(t *testing.T) {
		t.Parallel()
		base := PlistConfig{
			BinaryPath: "/usr/local/bin/doorman",
			Interval:   60 * time.Second,
			LogPath:    "/tmp/logs/sweep.log",
			HomeDir:    "/tmp/home",
		}
		cases := []struct {
			name string
			mut  func(*PlistConfig)
		}{
			{"invalid label", func(c *PlistConfig) { c.Label = "bad label!" }},
			{"empty binary", func(c *PlistConfig) { c.BinaryPath = "" }},
			{"relative binary", func(c *PlistConfig) { c.BinaryPath = "bin/doorman" }},
			{"nul binary", func(c *PlistConfig) { c.BinaryPath = "/bin/a\x00b" }},
			{"interval too small", func(c *PlistConfig) { c.Interval = 29 * time.Second }},
			{"interval too large", func(c *PlistConfig) { c.Interval = 3601 * time.Second }},
			{"relative log", func(c *PlistConfig) { c.LogPath = "logs/sweep.log" }},
			{"relative home", func(c *PlistConfig) { c.HomeDir = "home" }},
			{"negative throttle", func(c *PlistConfig) { c.ThrottleInterval = -1 }},
		}
		for _, tc := range cases {
			cfg := base
			tc.mut(&cfg)
			if _, err := RenderPlist(cfg); !errors.Is(err, ErrInvalidConfig) {
				t.Errorf("%s: got %v, want ErrInvalidConfig", tc.name, err)
			}
		}
	})
}

func TestExecRunnerAllowlistEnvAndTimeout(t *testing.T) {
	// Not parallel because t.Setenv mutates process env to verify isolation.
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	t.Setenv("HOME", home)
	t.Setenv("GH_TOKEN", "ghp_should_never_leak")
	t.Setenv("DOORMAN_TEST_LEAK", "secret-value")

	fakeBin := filepath.Join(dir, "fake-launchctl")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"sleep\" ]; then exec sleep 5; fi\n" +
		"echo \"ARGS:$*\"\n" +
		"env\n" +
		"echo \"err-line\" >&2\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake launchctl: %v", err)
	}

	// Default HomeDir (os.UserHomeDir) and default Timeout.
	runner := ExecRunner{BinaryPath: fakeBin}
	stdout, stderr, err := runner.Run(context.Background(), "print", "gui/501")
	if err != nil {
		t.Fatalf("ExecRunner.Run: %v (stderr=%q)", err, stderr)
	}
	if !strings.Contains(stdout, "ARGS:print gui/501") {
		t.Errorf("missing args in stdout: %q", stdout)
	}
	if !strings.Contains(stdout, "HOME="+home) {
		t.Errorf("missing HOME in stdout: %q", stdout)
	}
	if !strings.Contains(stdout, "PATH="+launchctlPathEnv) {
		t.Errorf("missing strict PATH in stdout: %q", stdout)
	}
	if !strings.Contains(stdout, "NO_COLOR=1") {
		t.Errorf("missing NO_COLOR=1 in stdout: %q", stdout)
	}
	if strings.Contains(stdout, "GH_TOKEN") || strings.Contains(stdout, "DOORMAN_TEST_LEAK") {
		t.Fatalf("leaked ambient env vars into launchctl: %q", stdout)
	}
	if strings.TrimSpace(stderr) != "err-line" {
		t.Errorf("stderr = %q, want err-line", stderr)
	}

	// Verify default BinaryPath path with already-canceled context never launches launchctl.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := (ExecRunner{HomeDir: home}).Run(canceledCtx, "print"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled default runner: got %v, want context.Canceled", err)
	}

	// Verify bounded timeout kills hung child AND non-exec background grandchild holding stdout open.
	pidFile := filepath.Join(dir, "grandchild.pid")
	subshellBin := filepath.Join(dir, "fake-subshell")
	subshellScript := fmt.Sprintf("#!/bin/sh\n"+
		"(sleep 10) &\n"+
		"gpid=$!\n"+
		"echo \"$gpid\" > %q\n"+
		"echo \"started\"\n"+
		"wait\n", pidFile)
	if err := os.WriteFile(subshellBin, []byte(subshellScript), 0o755); err != nil {
		t.Fatalf("write fake subshell: %v", err)
	}
	shortRunner := ExecRunner{
		BinaryPath: subshellBin,
		HomeDir:    home,
		Timeout:    150 * time.Millisecond,
	}
	start := time.Now()
	if _, _, err := shortRunner.Run(context.Background(), "sleep"); err == nil {
		t.Fatal("expected timeout error from slow fake launchctl")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("timeout took %s, expected fast process-group teardown", elapsed)
	}
	if rawPID, err := os.ReadFile(pidFile); err == nil {
		if gpid, parseErr := strconv.Atoi(strings.TrimSpace(string(rawPID))); parseErr == nil && gpid > 0 {
			// Verify grandchild in killed process group is gone (reaping may take a few ms).
			deadline := time.Now().Add(500 * time.Millisecond)
			for time.Now().Before(deadline) {
				if err := syscall.Kill(gpid, 0); errors.Is(err, syscall.ESRCH) {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if err := syscall.Kill(gpid, 0); !errors.Is(err, syscall.ESRCH) {
				_ = syscall.Kill(gpid, syscall.SIGKILL)
				t.Fatalf("grandchild pid %d survived process-group teardown (kill(0) err=%v)", gpid, err)
			}
		}
	}

	// Reject invalid runner binary or home.
	if _, _, err := (ExecRunner{BinaryPath: "relative/launchctl", HomeDir: home}).Run(context.Background()); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("relative binary: got %v, want ErrInvalidConfig", err)
	}
	if _, _, err := (ExecRunner{BinaryPath: fakeBin, HomeDir: "relative/home"}).Run(context.Background()); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("relative home: got %v, want ErrInvalidConfig", err)
	}
}

func TestInstallAndUninstallLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("fresh install, reinstall, and idempotent uninstall", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		binDir := privateTempDir(t)
		realBin := makeFakeExecutable(t, binDir, "doorman")
		symBin := filepath.Join(binDir, "doorman-link")
		if err := os.Symlink(realBin, symBin); err != nil {
			t.Fatalf("symlink binary: %v", err)
		}

		// Fresh install: bootout returns exit 3 ("No such process") which must be ignored.
		runner := &fakeRunner{
			runFn: func(_ context.Context, args ...string) (string, string, error) {
				if len(args) > 0 && args[0] == "bootout" {
					return "", "Boot-out failed: 3: No such process", fakeExitErr{code: 3, msg: "exit status 3"}
				}
				return "", "", nil
			},
		}

		res, err := Install(context.Background(), InstallOptions{
			HomeDir:    home,
			BinaryPath: symBin,
			Interval:   90 * time.Second,
			UID:        501,
			Runner:     runner,
		})
		if err != nil {
			t.Fatalf("Install fresh: %v", err)
		}
		if !res.Installed || res.Label != Label || res.Domain != "gui/501" || res.Service != "gui/501/"+Label || res.IntervalSeconds != 90 {
			t.Fatalf("unexpected InstallResult: %+v", res)
		}

		if res.BinaryPath != symBin {
			t.Errorf("BinaryPath = %q, want the link path %q", res.BinaryPath, symBin)
		}
		if got := plistBinary(t, res.PlistPath); got != symBin {
			t.Errorf("ProgramArguments[0] = %q, want the link path %q", got, symBin)
		}
		if len(runner.calls) != 2 ||
			!reflect.DeepEqual(runner.calls[0].args, []string{"bootout", "gui/501/dev.doorman.sweep"}) ||
			!reflect.DeepEqual(runner.calls[1].args, []string{"bootstrap", "gui/501", res.PlistPath}) {
			t.Fatalf("unexpected launchctl calls: %+v", runner.calls)
		}

		// Verify plist mode 0600 and log dir mode 0700.
		plistInfo, err := os.Lstat(res.PlistPath)
		if err != nil || plistInfo.Mode().Perm() != 0o600 {
			t.Fatalf("plist stat: err=%v mode=%04o", err, plistInfo.Mode().Perm())
		}
		logDirInfo, err := os.Lstat(filepath.Dir(res.LogPath))
		if err != nil || logDirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("logDir stat: err=%v mode=%04o", err, logDirInfo.Mode().Perm())
		}

		// Reinstall when job is already loaded (bootout exit 0) and default interval 60s.
		runner2 := &fakeRunner{}
		res2, err := Install(context.Background(), InstallOptions{
			HomeDir:    home,
			BinaryPath: realBin,
			UID:        501,
			Runner:     runner2,
		})
		if err != nil {
			t.Fatalf("Install reinstall: %v", err)
		}
		if res2.IntervalSeconds != 60 {
			t.Errorf("default IntervalSeconds = %d, want 60", res2.IntervalSeconds)
		}

		// Active uninstall: bootout succeeds and removes plist.
		unRunner := &fakeRunner{}
		uRes, err := Uninstall(context.Background(), UninstallOptions{
			HomeDir: home,
			UID:     501,
			Runner:  unRunner,
		})
		if err != nil {
			t.Fatalf("Uninstall active: %v", err)
		}
		if !uRes.Uninstalled || !uRes.Unloaded || !uRes.RemovedPlist {
			t.Fatalf("unexpected UninstallResult: %+v", uRes)
		}
		if _, err := os.Lstat(res.PlistPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected plist removed, err=%v", err)
		}

		// Second uninstall is idempotent when job is not loaded (exit 113) and plist is absent.
		unRunner2 := &fakeRunner{
			runFn: func(_ context.Context, args ...string) (string, string, error) {
				return "", "Could not find service \"dev.doorman.sweep\" in domain for user gui: 501", fakeExitErr{code: 113, msg: "exit status 113"}
			},
		}
		uRes2, err := Uninstall(context.Background(), UninstallOptions{
			HomeDir: home,
			UID:     501,
			Runner:  unRunner2,
		})
		if err != nil {
			t.Fatalf("Uninstall idempotent: %v", err)
		}
		if !uRes2.Uninstalled || uRes2.Unloaded || uRes2.RemovedPlist {
			t.Fatalf("expected unloaded=false removed_plist=false uninstalled=true, got %+v", uRes2)
		}
	})

	t.Run("install and uninstall negative cases", func(t *testing.T) {
		t.Parallel()
		binDir := privateTempDir(t)
		validBin := makeFakeExecutable(t, binDir, "doorman")
		nonExecBin := filepath.Join(binDir, "nonexec")
		if err := os.WriteFile(nonExecBin, []byte("data"), 0o644); err != nil {
			t.Fatalf("write nonexec: %v", err)
		}

		// Fresh install: bootstrap failure fails closed and removes newly created plist (no orphan!).
		home1 := t.TempDir()
		p1, _ := Paths(home1)
		failBootstrap := &fakeRunner{
			runFn: func(_ context.Context, args ...string) (string, string, error) {
				if args[0] == "bootout" {
					return "", "not loaded", errors.New("not loaded")
				}
				return "", "\x1b[31mBootstrap failed: 5: Input/output error\x1b[0m", fakeExitErr{code: 5, msg: "exit status 5"}
			},
		}
		_, err := Install(context.Background(), InstallOptions{
			HomeDir:    home1,
			BinaryPath: validBin,
			UID:        501,
			Runner:     failBootstrap,
		})
		if !errors.Is(err, ErrLaunchctlFailed) || strings.Contains(err.Error(), "\x1b") {
			t.Fatalf("bootstrap failure: got %v, want sanitized ErrLaunchctlFailed", err)
		}
		if _, statErr := os.Lstat(p1.PlistPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("fresh install bootstrap failure must leave no orphaned plist, got err=%v", statErr)
		}

		// Fresh install: unexpected bootout failure leaves no plist on disk.
		homeBootoutFail := t.TempDir()
		pBF, _ := Paths(homeBootoutFail)
		unexpectedBootout := &fakeRunner{
			runFn: func(_ context.Context, _ ...string) (string, string, error) {
				return "", "permission denied", fakeExitErr{code: 1, msg: "exit status 1"}
			},
		}
		if _, err := Install(context.Background(), InstallOptions{
			HomeDir:    homeBootoutFail,
			BinaryPath: validBin,
			UID:        501,
			Runner:     unexpectedBootout,
		}); !errors.Is(err, ErrLaunchctlFailed) {
			t.Fatalf("unexpected bootout in Install: got %v, want ErrLaunchctlFailed", err)
		}
		if _, statErr := os.Lstat(pBF.PlistPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("fresh install bootout failure must not write plist, got err=%v", statErr)
		}

		// Reinstall: failed bootstrap preserves pre-existing plist on disk.
		homeReinstFail := t.TempDir()
		pRF, _ := Paths(homeReinstFail)
		if _, err := Install(context.Background(), InstallOptions{
			HomeDir:    homeReinstFail,
			BinaryPath: validBin,
			UID:        501,
			Runner:     &fakeRunner{},
		}); err != nil {
			t.Fatalf("initial install for reinstall test: %v", err)
		}
		if _, err := Install(context.Background(), InstallOptions{
			HomeDir:    homeReinstFail,
			BinaryPath: validBin,
			UID:        501,
			Runner:     failBootstrap,
		}); !errors.Is(err, ErrLaunchctlFailed) {
			t.Fatalf("reinstall bootstrap failure: got %v, want ErrLaunchctlFailed", err)
		}
		if _, statErr := os.Lstat(pRF.PlistPath); statErr != nil {
			t.Fatalf("failed reinstall must preserve pre-existing plist, got err=%v", statErr)
		}

		// Unexpected bootout error fails closed in Uninstall.
		if _, err := Uninstall(context.Background(), UninstallOptions{
			HomeDir: home1,
			UID:     501,
			Runner:  unexpectedBootout,
		}); !errors.Is(err, ErrLaunchctlFailed) {
			t.Fatalf("unexpected bootout in Uninstall: got %v, want ErrLaunchctlFailed", err)
		}

		// Non-3/113 errnos sharing prefix "3" (35, 36) MUST fail closed on Install and Uninstall.
		for _, tc := range []struct {
			code   int
			stderr string
		}{
			{36, "Boot-out failed: 36: Operation now in progress"},
			{35, "Boot-out failed: 35: Resource temporarily unavailable"},
		} {
			errnoRunner := &fakeRunner{
				runFn: func(_ context.Context, _ ...string) (string, string, error) {
					return "", tc.stderr, fakeExitErr{code: tc.code, msg: fmt.Sprintf("exit status %d", tc.code)}
				},
			}
			if _, err := Install(context.Background(), InstallOptions{
				HomeDir:    home1,
				BinaryPath: validBin,
				UID:        501,
				Runner:     errnoRunner,
			}); !errors.Is(err, ErrLaunchctlFailed) {
				t.Errorf("Install errno %d: got %v, want ErrLaunchctlFailed", tc.code, err)
			}
			if _, err := Uninstall(context.Background(), UninstallOptions{
				HomeDir: home1,
				UID:     501,
				Runner:  errnoRunner,
			}); !errors.Is(err, ErrLaunchctlFailed) {
				t.Errorf("Uninstall errno %d: got %v, want ErrLaunchctlFailed", tc.code, err)
			}
		}

		// Symlinked HomeDir refused by Install (zero dirs created in target) and Uninstall (target plist untouched).
		rootSymHome := t.TempDir()
		realHome := filepath.Join(rootSymHome, "real-home")
		_ = os.Mkdir(realHome, 0o700)
		symHome := filepath.Join(rootSymHome, "sym-home")
		_ = os.Symlink(realHome, symHome)
		if _, err := Install(context.Background(), InstallOptions{
			HomeDir: symHome, BinaryPath: validBin, Runner: &fakeRunner{},
		}); !errors.Is(err, ErrSymlink) {
			t.Fatalf("symlink HomeDir Install: got %v, want ErrSymlink", err)
		}
		if _, statErr := os.Lstat(filepath.Join(realHome, "Library")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("symlink HomeDir Install must create zero Library dirs in target, got err=%v", statErr)
		}
		targetLA := filepath.Join(realHome, "Library", "LaunchAgents")
		_ = os.MkdirAll(targetLA, 0o700)
		targetPlist := filepath.Join(targetLA, Label+".plist")
		_ = os.WriteFile(targetPlist, []byte("keep"), 0o600)
		if _, err := Uninstall(context.Background(), UninstallOptions{
			HomeDir: symHome, Runner: &fakeRunner{},
		}); !errors.Is(err, ErrSymlink) {
			t.Fatalf("symlink HomeDir Uninstall: got %v, want ErrSymlink", err)
		}
		if raw, _ := os.ReadFile(targetPlist); string(raw) != "keep" {
			t.Fatalf("symlink HomeDir Uninstall modified target plist: %q", string(raw))
		}

		// Symlinked ancestor of HomeDir refused by Install.
		nestedUnderSym := filepath.Join(symHome, "nested")
		_ = os.Mkdir(filepath.Join(realHome, "nested"), 0o700)
		if _, err := Install(context.Background(), InstallOptions{
			HomeDir: nestedUnderSym, BinaryPath: validBin, Runner: &fakeRunner{},
		}); !errors.Is(err, ErrSymlink) {
			t.Fatalf("symlink ancestor HomeDir Install: got %v, want ErrSymlink", err)
		}

		// Pre-existing symlink at sweep.log.stderr or sweep.log refused before bootstrap.
		for _, logName := range []string{"sweep.log.stderr", "sweep.log"} {
			homeSymLog := t.TempDir()
			pSL, _ := Paths(homeSymLog)
			_ = os.MkdirAll(pSL.LogDir, 0o700)
			victimLog := filepath.Join(homeSymLog, "victim.log")
			_ = os.WriteFile(victimLog, []byte("keep"), 0o600)
			_ = os.Symlink(victimLog, filepath.Join(pSL.LogDir, logName))
			calledRunner := &fakeRunner{}
			if _, err := Install(context.Background(), InstallOptions{
				HomeDir: homeSymLog, BinaryPath: validBin, UID: 501, Runner: calledRunner,
			}); !errors.Is(err, ErrSymlink) {
				t.Errorf("symlink %s Install: got %v, want ErrSymlink", logName, err)
			}
			if len(calledRunner.calls) != 0 {
				t.Errorf("symlink %s Install must not invoke launchctl, got %+v", logName, calledRunner.calls)
			}
		}

		// Post-bootout parent dir swap to symlink during Uninstall refuses removal safely.
		homeSwap := t.TempDir()
		pSwap, _ := Paths(homeSwap)
		_ = os.MkdirAll(pSwap.LaunchAgentsDir, 0o700)
		_ = os.WriteFile(pSwap.PlistPath, []byte("orig"), 0o600)
		victimLA := filepath.Join(homeSwap, "victim-la")
		_ = os.Mkdir(victimLA, 0o700)
		victimPlist := filepath.Join(victimLA, Label+".plist")
		_ = os.WriteFile(victimPlist, []byte("keep-victim"), 0o600)
		swapRunner := &fakeRunner{
			runFn: func(_ context.Context, _ ...string) (string, string, error) {
				_ = os.RemoveAll(pSwap.LaunchAgentsDir)
				_ = os.Symlink(victimLA, pSwap.LaunchAgentsDir)
				return "", "", nil
			},
		}
		if _, err := Uninstall(context.Background(), UninstallOptions{
			HomeDir: homeSwap, UID: 501, Runner: swapRunner,
		}); !errors.Is(err, ErrSymlink) {
			t.Fatalf("post-bootout swapped LaunchAgents Uninstall: got %v, want ErrSymlink", err)
		}
		if raw, _ := os.ReadFile(victimPlist); string(raw) != "keep-victim" {
			t.Fatalf("swapped LaunchAgents Uninstall touched victim plist: %q", string(raw))
		}

		// Non-executable, directory, and missing binaries rejected.
		for _, badBin := range []string{"", "relative/doorman", nonExecBin, binDir, filepath.Join(binDir, "missing")} {
			if _, err := Install(context.Background(), InstallOptions{
				HomeDir:    home1,
				BinaryPath: badBin,
				UID:        501,
				Runner:     &fakeRunner{},
			}); !errors.Is(err, ErrInvalidBinary) {
				t.Errorf("bad binary %q: got %v, want ErrInvalidBinary", badBin, err)
			}
		}

		// Invalid interval, negative throttle, negative UID.
		if _, err := Install(context.Background(), InstallOptions{
			HomeDir: home1, BinaryPath: validBin, Interval: 10 * time.Second, Runner: &fakeRunner{},
		}); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("interval 10s: got %v, want ErrInvalidConfig", err)
		}
		if _, err := Install(context.Background(), InstallOptions{
			HomeDir: home1, BinaryPath: validBin, ThrottleInterval: -5, Runner: &fakeRunner{},
		}); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("negative throttle: got %v, want ErrInvalidConfig", err)
		}
		if _, err := Install(context.Background(), InstallOptions{
			HomeDir: home1, BinaryPath: validBin, UID: -1, Runner: &fakeRunner{},
		}); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("negative UID in Install: got %v, want ErrInvalidConfig", err)
		}
		if _, err := Uninstall(context.Background(), UninstallOptions{
			HomeDir: home1, UID: -1, Runner: &fakeRunner{},
		}); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("negative UID in Uninstall: got %v, want ErrInvalidConfig", err)
		}

		// Symlinked LaunchAgents dir refused by Install and Uninstall.
		homeSymDir := t.TempDir()
		realLA := filepath.Join(homeSymDir, "real-la")
		_ = os.Mkdir(realLA, 0o700)
		_ = os.Mkdir(filepath.Join(homeSymDir, "Library"), 0o700)
		_ = os.Symlink(realLA, filepath.Join(homeSymDir, "Library", "LaunchAgents"))
		if _, err := Install(context.Background(), InstallOptions{
			HomeDir: homeSymDir, BinaryPath: validBin, Runner: &fakeRunner{},
		}); !errors.Is(err, ErrSymlink) {
			t.Errorf("symlink LaunchAgents Install: got %v, want ErrSymlink", err)
		}
		if _, err := Uninstall(context.Background(), UninstallOptions{
			HomeDir: homeSymDir, Runner: &fakeRunner{},
		}); !errors.Is(err, ErrSymlink) {
			t.Errorf("symlink LaunchAgents Uninstall: got %v, want ErrSymlink", err)
		}

		// Symlinked plist refused by Install and Uninstall.
		homeSymPlist := t.TempDir()
		laDir := filepath.Join(homeSymPlist, "Library", "LaunchAgents")
		_ = os.MkdirAll(laDir, 0o700)
		victim := filepath.Join(homeSymPlist, "victim.plist")
		_ = os.WriteFile(victim, []byte("keep"), 0o600)
		plistPath := filepath.Join(laDir, Label+".plist")
		_ = os.Symlink(victim, plistPath)

		if _, err := Install(context.Background(), InstallOptions{
			HomeDir: homeSymPlist, BinaryPath: validBin, Runner: &fakeRunner{},
		}); !errors.Is(err, ErrSymlink) {
			t.Errorf("symlink plist Install: got %v, want ErrSymlink", err)
		}
		if _, err := Uninstall(context.Background(), UninstallOptions{
			HomeDir: homeSymPlist, Runner: &fakeRunner{},
		}); !errors.Is(err, ErrSymlink) {
			t.Errorf("symlink plist Uninstall: got %v, want ErrSymlink", err)
		}
		// Victim file untouched.
		if raw, _ := os.ReadFile(victim); string(raw) != "keep" {
			t.Fatalf("victim file modified: %q", string(raw))
		}

		// Directory at plist path refused.
		_ = os.Remove(plistPath)
		_ = os.Mkdir(plistPath, 0o700)
		if _, err := Uninstall(context.Background(), UninstallOptions{
			HomeDir: homeSymPlist, Runner: &fakeRunner{},
		}); !errors.Is(err, ErrNotRegularFile) {
			t.Errorf("dir at plist Uninstall: got %v, want ErrNotRegularFile", err)
		}

		// Context cancellation propagates cleanly.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		cancelRunner := &fakeRunner{
			runFn: func(c context.Context, _ ...string) (string, string, error) {
				return "", "", c.Err()
			},
		}
		homeCancel := t.TempDir()
		if _, err := Install(ctx, InstallOptions{
			HomeDir: homeCancel, BinaryPath: validBin, Runner: cancelRunner,
		}); !errors.Is(err, context.Canceled) {
			t.Errorf("canceled Install: got %v, want context.Canceled", err)
		}
		if _, err := Uninstall(ctx, UninstallOptions{
			HomeDir: homeCancel, Runner: cancelRunner,
		}); !errors.Is(err, context.Canceled) {
			t.Errorf("canceled Uninstall: got %v, want context.Canceled", err)
		}
		if _, err := Uninstall(context.Background(), UninstallOptions{
			HomeDir: "relative/home", Runner: &fakeRunner{},
		}); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("relative home Uninstall: got %v, want ErrInvalidConfig", err)
		}
		// Missing LaunchAgents dir on Uninstall is cleanly idempotent.
		homeEmpty := t.TempDir()
		uRes, err := Uninstall(context.Background(), UninstallOptions{
			HomeDir: homeEmpty,
			Runner: &fakeRunner{
				runFn: func(_ context.Context, _ ...string) (string, string, error) {
					return "", "No such process", fakeExitErr{code: 3, msg: "exit status 3"}
				},
			},
		})
		if err != nil || !uRes.Uninstalled || uRes.Unloaded || uRes.RemovedPlist {
			t.Fatalf("empty home Uninstall: res=%+v err=%v", uRes, err)
		}
	})
}

func TestLimitedBufferTruncation(t *testing.T) {
	t.Parallel()
	b := &limitedBuffer{limit: 5}
	n, err := b.Write([]byte("hello world"))
	if err != nil || n != 11 || b.String() != "hello" {
		t.Fatalf("Write = (%d, %v, %q), want (11, nil, %q)", n, err, b.String(), "hello")
	}
	n2, err2 := b.Write([]byte("more"))
	if err2 != nil || n2 != 4 || b.String() != "hello" {
		t.Fatalf("second Write = (%d, %v, %q), want (4, nil, %q)", n2, err2, b.String(), "hello")
	}
	if !isNotLoadedError("Could not find service", "", fmt.Errorf("failed")) {
		t.Fatal("expected stdout not-loaded match")
	}
	if !isNotLoadedError("", "Boot-out failed: 3: error", fmt.Errorf("failed")) {
		t.Fatal("expected exact errno 3 match")
	}
	if !isNotLoadedError("", "Boot-out failed: 113", fmt.Errorf("failed")) {
		t.Fatal("expected exact errno 113 EOF match")
	}
	for _, nonMatch := range []string{
		"Boot-out failed: 36: Operation now in progress",
		"Boot-out failed: 35: Resource temporarily unavailable",
		"Boot-out failed: 30: Read-only file system",
		"Boot-out failed: 1130: unknown",
	} {
		if isNotLoadedError("", nonMatch, fmt.Errorf("failed")) {
			t.Errorf("must NOT treat %q as not-loaded", nonMatch)
		}
	}
	if isNotLoadedError("", "", nil) {
		t.Fatal("nil error must not match not-loaded")
	}

	// Scalar-safe UTF-8 truncation in wrapLaunchctlError never splits multi-byte runes.
	longUTF8 := strings.Repeat("é日😀", 80) // 240 scalars, 720 bytes
	wrapped := wrapLaunchctlError("bootstrap", longUTF8, errors.New("exit status 5"))
	if !utf8.ValidString(wrapped.Error()) {
		t.Fatalf("wrapLaunchctlError produced invalid UTF-8: %q", wrapped.Error())
	}
	if !strings.Contains(wrapped.Error(), "...") {
		t.Fatalf("expected truncated ellipsis in wrapped error: %q", wrapped.Error())
	}
}
