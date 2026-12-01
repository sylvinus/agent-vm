package mounts

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sylvinus/agent-vm/internal/paths"
)

// Any volumes file: no panic, and every entry kept is one that may be
// mounted: an existing source, a mode, a place that does not cover the
// project, each place once.
func FuzzEntries(f *testing.F) {
	// ROOT is the sandbox's folder: data/a, data/b, data/file.txt, alink,
	// repo/.git, bare.git, home/proj.
	for _, s := range []string{
		"ROOT/data/a:/mnt/data:rw\n",
		"ROOT/data/b:rel/dir:ro:ROOT/home/*\n",
		"ROOT/data/a:/mnt/a\nROOT/data/b:/mnt/a\n",
		"ROOT/data/a:ROOT/home:rw\n",
		"ROOT/data/a:ROOT/home/proj/../proj:rw\n",
		"ROOT/data/a:..:rw\n",
		"ROOT/data/file.txt:.claude.json:rw\n",
		"ROOT/alink:/mnt/l:rw\n",
		"ROOT/repo/.git:/mnt/g:rw\n",
		"ROOT/data/a:/mnt/x:ro:[\n",
		"# c\n  ROOT/data/b  \r\n",
		"ROOT:/mnt/r:ro\n",
		"ROOT/data/a:~/x:rw\nROOT/data/b:~\nROOT/data/b:~u/y\n",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, content string) {
		s := newSandbox(t)
		content = strings.ReplaceAll(content, "ROOT", s.root)
		file := filepath.Join(s.state, "volumes")
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		refs := Refs(s.home, filepath.Join(s.root, "self"), s.state, filepath.Join(s.state, "lima"))
		seen := map[string]bool{}
		for _, e := range Entries(file, s.proj, s.home, "/home/me.guest", refs, io.Discard) {
			if _, err := os.Stat(e.Src); err != nil {
				t.Fatalf("%q: source %q does not exist", content, e.Src)
			}
			if e.Mode != "ro" && e.Mode != "rw" {
				t.Fatalf("%q: mode %q", content, e.Mode)
			}
			checkSafe(t, content, s, e)
			mp := e.Dst
			if mp == "" {
				mp = e.Src
			}
			if !strings.HasPrefix(mp, "/") {
				mp = s.proj + "/" + mp
			}
			mp = paths.Join("/", mp)
			if _, in := paths.In(s.proj, mp); in {
				t.Fatalf("%q: %q is mounted at %q, which covers the project", content, e.Src, mp)
			}
			if seen[mp] {
				t.Fatalf("%q: two entries at %q", content, mp)
			}
			seen[mp] = true
		}
	})
}

// checkSafe is the oracle for FuzzEntries, written apart from UnsafeLocation
// and GitDirShare: on the physical path of the source, nothing is the home
// folder, above it, or the state folder or inside it, a writable folder is
// not a repository's own or inside one, nor under .git or .hg.
func checkSafe(t *testing.T, content string, s sandbox, e Entry) {
	t.Helper()
	real, err := filepath.EvalSymlinks(e.Src)
	if err != nil {
		t.Fatalf("%q: %q: %v", content, e.Src, err)
	}
	rel := func(base, p string) (string, bool) {
		r, err := filepath.Rel(base, p)
		return r, err == nil && r != ".." && !strings.HasPrefix(r, "../")
	}
	home, _ := filepath.EvalSymlinks(s.home)
	state, _ := filepath.EvalSymlinks(s.state)
	if _, in := rel(real, home); in {
		t.Fatalf("%q: %q is or contains the home folder", content, e.Src)
	}
	if _, in := rel(state, real); in {
		t.Fatalf("%q: %q is the state folder or inside it", content, e.Src)
	}
	if e.Mode != "rw" {
		return
	}
	if fi, err := os.Stat(real); err != nil || !fi.IsDir() {
		return
	}
	for a := real; ; a = filepath.Dir(a) {
		if _, err := os.Stat(a + "/HEAD"); err == nil {
			if _, err := os.Stat(a + "/objects"); err == nil {
				if _, err := os.Stat(a + "/refs"); err == nil {
					t.Fatalf("%q: writable %q is inside the repository folder %q", content, e.Src, a)
				}
			}
		}
		if n := filepath.Base(a); strings.EqualFold(n, ".git") || strings.EqualFold(n, ".hg") {
			t.Fatalf("%q: writable %q is under %s", content, e.Src, n)
		}
		if filepath.Dir(a) == a {
			break
		}
	}
}

// A filter with non-ASCII characters matches as written (0.3 took each byte
// of é for a character before this test). A backslash escapes elsewhere,
// and separates on Windows: both spellings, on every host.
func TestMatchesNonASCII(t *testing.T) {
	for _, win := range []bool{false, true} {
		old := paths.Windows
		paths.Windows = func() bool { return win }
		t.Cleanup(func() { paths.Windows = old })
		wantEscape := !win
		for _, c := range []struct {
			filter, dir string
			want        bool
		}{
			{"/home/café", "/home/café", true},
			{"/home/caf?", "/home/café", true},
			{"/home/caf\\é/*", "/home/café/x", wantEscape},
			{"/home/café", "/home/cafe", false},
		} {
			if got := Matches(c.filter, c.dir, "/home", io.Discard); got != c.want {
				t.Errorf("windows=%v Matches(%q, %q) = %v", win, c.filter, c.dir, got)
			}
		}
	}
}

// Any project filter: no panic, and a filter without pattern characters
// matches the folder it names.
func FuzzMatches(f *testing.F) {
	for _, s := range []string{"/home/*", "~/p", "[", "[!a]*", "[]]", "\\", "a\\*", "/x[a-", "/**/y"} {
		f.Add(s, "/home/u/proj")
	}
	f.Fuzz(func(t *testing.T, filter, dir string) {
		Matches(filter, dir, "/home/u", io.Discard)
		if strings.HasPrefix(dir, "/") && !strings.ContainsAny(dir, "*?[\\") && dir != "/" && !strings.HasSuffix(dir, "/") {
			if !Matches(dir, dir, "/home/u", io.Discard) {
				t.Fatalf("%q does not match itself", dir)
			}
		}
	})
}
