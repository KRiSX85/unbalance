package lib

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"unbalance/daemon/domain"
)

// officialFiles is a stand-in for the official instance: its files must be
// byte-for-byte unchanged after every attempt to reach them.
type officialFiles struct {
	data, run string
	content   map[string]string
}

func newOfficialFiles(t *testing.T) *officialFiles {
	t.Helper()
	root := t.TempDir()
	o := &officialFiles{data: filepath.Join(root, "boot"), run: filepath.Join(root, "run")}
	o.content = map[string]string{
		filepath.Join(o.data, "unbalanced.env"):      "AUTH_PASSWORD_HASH=PRODUCTION\n",
		filepath.Join(o.data, "unbalanced.sessions"): `{"items":{"production":{}}}`,
		filepath.Join(o.run, "setup-code"):           "PROD-CODE\n",
	}
	mkdir(t, o.data)
	mkdir(t, o.run)
	for path, content := range o.content {
		write(t, path, content)
	}
	ProtectDirs(o.data, o.run)
	t.Cleanup(func() { ProtectDirs(); o.unchanged(t) })
	return o
}

func (o *officialFiles) unchanged(t *testing.T) {
	t.Helper()
	for path, want := range o.content {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("official %s changed: %q %v", filepath.Base(path), got, err)
		}
	}
	for _, dir := range []string{o.data, o.run} {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if _, known := o.content[filepath.Join(dir, e.Name())]; !known {
				t.Errorf("unexpected %s created in the official directory", e.Name())
			}
		}
	}
}

func mkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func link(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func isCode(data []byte) bool { return len(data) == 10 && data[4] == '-' }

func assertPrivate(t *testing.T, path, want string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != want || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("%s holds %q with mode %v", path, got, info.Mode())
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") && strings.HasPrefix(e.Name(), ".unbalanced-") {
			t.Fatalf("temporary file %s left behind", e.Name())
		}
	}
}

// Links planted at the final name or at the old predictable temporary name are
// never written through.
func TestCredentialWritesDoNotFollowPlantedLinks(t *testing.T) {
	o := newOfficialFiles(t)
	env, code := filepath.Join(o.data, "unbalanced.env"), filepath.Join(o.run, "setup-code")
	plants := map[string]func(t *testing.T, final string){
		"symlink at the old temporary name": func(t *testing.T, final string) { link(t, env, final+".tmp") },
		"symlink at the final name":         func(t *testing.T, final string) { link(t, env, final) },
		"dangling symlink":                  func(t *testing.T, final string) { link(t, filepath.Join(o.data, "new-file"), final) },
		"hard link at the final name": func(t *testing.T, final string) {
			if err := os.Link(env, final); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, plant := range plants {
		t.Run(name, func(t *testing.T) {
			final := filepath.Join(t.TempDir(), "unbalanced.env")
			plant(t, final)
			if err := WriteAuthFile(final, []byte("candidate")); err != nil {
				t.Fatal(err)
			}
			assertPrivate(t, final, "candidate")
			o.unchanged(t)
		})
		t.Run(name+", setup code", func(t *testing.T) {
			final := filepath.Join(t.TempDir(), "setup", "setup-code")
			mkdir(t, filepath.Dir(final))
			plant(t, final)
			err := WritePrivateFile(final, []byte("ABCD-EFGH\n"), isCode)
			if refused := name != "symlink at the old temporary name"; refused != (err != nil) {
				t.Fatalf("unrecognized entries must be left alone: %v", err)
			}
			if err := RemovePrivateFile(final, isCode); name != "symlink at the old temporary name" && err == nil {
				t.Fatal("an unrecognized entry must not be removed")
			}
			o.unchanged(t)
		})
	}
	t.Run("hard link to the official code", func(t *testing.T) {
		final := filepath.Join(t.TempDir(), "setup", "setup-code")
		mkdir(t, filepath.Dir(final))
		if err := os.Link(code, final); err != nil {
			t.Fatal(err)
		}
		if err := WritePrivateFile(final, []byte("ABCD-EFGH\n"), isCode); err != nil {
			t.Fatal(err)
		}
		assertPrivate(t, final, "ABCD-EFGH\n")
		o.unchanged(t)
		if err := RemovePrivateFile(final, isCode); err != nil {
			t.Fatal(err)
		}
	})
}

func TestCredentialWritesRefuseOfficialDirectories(t *testing.T) {
	o := newOfficialFiles(t)
	mkdir(t, filepath.Join(t.TempDir(), "x"))
	alias := filepath.Join(t.TempDir(), "alias")
	link(t, filepath.Dir(o.data), alias) // another path to the same directories
	for name, path := range map[string]string{
		"direct":                filepath.Join(o.data, "unbalanced.env"),
		"through dot dot":       filepath.Join(o.data) + "/../boot/unbalanced.env",
		"through an alias":      filepath.Join(alias, "boot", "unbalanced.env"),
		"new file in it":        filepath.Join(alias, "boot", "other"),
		"official code":         filepath.Join(o.run, "setup-code"),
		"official code, alias":  filepath.Join(alias, "run", "setup-code"),
		"new directory beneath": filepath.Join(alias, "boot", "setup", "setup-code"),
	} {
		t.Run(name, func(t *testing.T) {
			if err := WriteAuthFile(path, []byte("candidate")); err == nil {
				t.Error("WriteAuthFile must be refused")
			}
			if err := WritePrivateFile(path, []byte("ABCD-EFGH\n"), isCode); err == nil {
				t.Error("WritePrivateFile must be refused")
			}
			if err := RemovePrivateFile(path, func([]byte) bool { return true }); err == nil && name != "new directory beneath" {
				t.Error("RemovePrivateFile must be refused")
			}
			o.unchanged(t)
		})
	}
}

// The paths were valid at start-up and are redirected later.
func TestCredentialWritesSurviveRedirectedDirectories(t *testing.T) {
	o := newOfficialFiles(t)
	redirect := func(t *testing.T, dir, target string) {
		if err := os.Rename(dir, dir+".moved"); err != nil {
			t.Fatal(err)
		}
		link(t, target, dir)
	}
	t.Run("before the write", func(t *testing.T) {
		root := t.TempDir()
		data := filepath.Join(root, "data")
		mkdir(t, data)
		if err := WriteAuthFile(filepath.Join(data, "unbalanced.env"), []byte("one")); err != nil {
			t.Fatal(err)
		}
		redirect(t, data, o.data)
		if err := WriteAuthFile(filepath.Join(data, "unbalanced.env"), []byte("two")); err == nil {
			t.Fatal("a redirected data directory must be refused")
		}
		redirect(t, root, filepath.Dir(o.data)) // now an ancestor
		if err := WriteAuthFile(filepath.Join(root, "boot", "unbalanced.env"), []byte("two")); err == nil {
			t.Fatal("a redirected ancestor must be refused")
		}
		o.unchanged(t)
	})
	t.Run("during the write", func(t *testing.T) {
		data := filepath.Join(t.TempDir(), "data")
		mkdir(t, data)
		authFileHook = func(string) { redirect(t, data, o.data) }
		t.Cleanup(func() { authFileHook = nil })
		if err := WriteAuthFile(filepath.Join(data, "unbalanced.env"), []byte("mine")); err != nil {
			t.Fatal(err)
		}
		assertPrivate(t, filepath.Join(data+".moved", "unbalanced.env"), "mine") // the opened directory
		o.unchanged(t)
	})
	t.Run("during a removal", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "setup")
		mkdir(t, dir)
		write(t, filepath.Join(dir, "setup-code"), "ABCD-EFGH\n")
		authFileHook = func(string) { redirect(t, dir, o.run) }
		t.Cleanup(func() { authFileHook = nil })
		if err := RemovePrivateFile(filepath.Join(dir, "setup-code"), isCode); err != nil {
			t.Fatal(err)
		}
		o.unchanged(t)
	})
}

func TestPrivateDirectoryBoundary(t *testing.T) {
	put := func(dir string) error {
		return WritePrivateFile(filepath.Join(dir, "setup-code"), []byte("ABCD-EFGH\n"), isCode)
	}
	t.Run("created closed to others", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "setup")
		if err := put(dir); err != nil {
			t.Fatal(err)
		}
		if info, _ := os.Stat(dir); info.Mode().Perm() != 0o700 {
			t.Fatalf("mode %v", info.Mode())
		}
		assertPrivate(t, filepath.Join(dir, "setup-code"), "ABCD-EFGH\n")
	})
	for _, mode := range []os.FileMode{0o755, 0o777, 0o770, 0o701} {
		dir := filepath.Join(t.TempDir(), "setup")
		mkdir(t, dir)
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		if err := put(dir); err == nil || !strings.Contains(err.Error(), "closed to others") {
			t.Fatalf("mode %o must be refused: %v", mode, err)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Fatal("nothing may be written")
		}
	}
	t.Run("directory is a link", func(t *testing.T) {
		target, dir := filepath.Join(t.TempDir(), "real"), filepath.Join(t.TempDir(), "setup")
		mkdir(t, target)
		link(t, target, dir)
		if err := put(dir); err == nil {
			t.Fatal("must be refused")
		}
		if entries, _ := os.ReadDir(target); len(entries) != 0 {
			t.Fatal("nothing may be written through it")
		}
	})
	t.Run("directory of another user", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("needs an unprivileged user")
		}
		if err := put("/usr"); err == nil || !strings.Contains(err.Error(), "belong to this user") {
			t.Fatalf("must be refused: %v", err)
		}
	})
	t.Run("missing parent is not created", func(t *testing.T) {
		root := t.TempDir()
		if err := put(filepath.Join(root, "a", "b")); err == nil {
			t.Fatal("must be refused")
		}
		if _, err := os.Stat(filepath.Join(root, "a")); !os.IsNotExist(err) {
			t.Fatal("no directory tree may be created")
		}
	})
	t.Run("removing nothing", func(t *testing.T) {
		if err := RemovePrivateFile(filepath.Join(t.TempDir(), "none", "setup-code"), isCode); err != nil {
			t.Fatal(err)
		}
	})
}

func TestFailedWriteKeepsPreviousFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs an unprivileged user")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "unbalanced.env")
	write(t, path, "previous")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	if err := WriteAuthFile(path, []byte("next")); err == nil {
		t.Fatal("expected a failure")
	}
	assertPrivate(t, path, "previous")
}

func TestSaveEnvDoesNotWriteThroughPlantedLink(t *testing.T) {
	o := newOfficialFiles(t)
	path := filepath.Join(t.TempDir(), "unbalanced.env")
	link(t, filepath.Join(o.data, "unbalanced.env"), path+".tmp")
	if err := SaveEnv(path, domain.Config{AuthPassword: "candidate"}); err != nil {
		t.Fatal(err)
	}
	if hash, err := LoadAuthHash(path); err != nil || hash != "candidate" {
		t.Fatalf("own settings: %q %v", hash, err)
	}
	o.unchanged(t)
}
