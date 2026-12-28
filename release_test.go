package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests run meta/scripts/deploy unchanged in a scratch repository whose
// origin is a local bare repository. gh, go and npm are stand-ins: gh records
// its arguments and creates the tag in that bare repository, the way GitHub
// does. Nothing leaves the temp directory.
type releaseRepo struct {
	t                         *testing.T
	dir, origin, bin, log     string
	main, feature, tag, patch string
}

const fakeGH = `#!/bin/bash
echo "$*" >> "$GH_LOG"
[ "$1 $2" = "release create" ] || exit 0
tag=$3; target=
while [ $# -gt 0 ]; do [ "$1" = "--target" ] && target=$2; shift; done
# without --target GitHub tags the default branch
[ -n "$target" ] || target=$(git --git-dir="$ORIGIN" rev-parse main)
[ -z "$GH_WRONG_TARGET" ] || target=$(git --git-dir="$ORIGIN" rev-parse main)
git --git-dir="$ORIGIN" cat-file -e "$target^{commit}" 2>/dev/null || { echo "HTTP 422: target_commitish is invalid" >&2; exit 1; }
git --git-dir="$ORIGIN" rev-parse -q --verify "refs/tags/$tag" >/dev/null || git --git-dir="$ORIGIN" update-ref "refs/tags/$tag" "$target"
`

const fakeGo = `#!/bin/bash
[ -z "$BUILD_HOOK" ] || eval "$BUILD_HOOK"
while [ $# -gt 0 ]; do [ "$1" = "-o" ] && echo binary > "$2"; shift; done
exit 0
`

func newReleaseRepo(t *testing.T) *releaseRepo {
	t.Helper()
	t.Parallel()
	for _, tool := range []string{"bash", "git", "md5sum", "tar"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not available", tool)
		}
	}
	root := t.TempDir()
	r := &releaseRepo{t: t, dir: filepath.Join(root, "work"), origin: filepath.Join(root, "origin.git"),
		bin: filepath.Join(root, "bin"), log: filepath.Join(root, "gh.log"), patch: "rc"}
	r.tag = time.Now().Format("2006.01.02") + r.patch

	r.write(filepath.Join(r.bin, "gh"), fakeGH, 0o755)
	r.write(filepath.Join(r.bin, "go"), fakeGo, 0o755)
	r.write(filepath.Join(r.bin, "npm"), "#!/bin/bash\n", 0o755)
	r.write(r.log, "", 0o644)
	r.write(filepath.Join(r.dir, "ui", "keep"), "", 0o644)
	if out, err := exec.Command("cp", "-R", "meta", r.dir).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	for _, generated := range []string{"meta/plugin/VERSION", "meta/plugin/unbalanced"} {
		os.Remove(filepath.Join(r.dir, generated))
	}
	ignore, err := os.ReadFile(".gitignore")
	if err != nil {
		t.Fatal(err)
	}
	r.write(filepath.Join(r.dir, ".gitignore"), string(ignore), 0o644)

	r.git("init", "-q", "-b", "main")
	r.git("add", "-A")
	r.commit("base")
	r.git("tag", "2000.01.01")
	r.main = r.git("rev-parse", "HEAD")
	r.git("checkout", "-q", "-b", "integration")
	r.write(filepath.Join(r.dir, "ui", "change"), "x", 0o644)
	r.git("add", "-A")
	r.commit("feature work")
	r.feature = r.git("rev-parse", "HEAD")
	if out, err := exec.Command("git", "clone", "-q", "--bare", r.dir, r.origin).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	r.git("remote", "add", "origin", r.origin)
	return r
}

func (r *releaseRepo) write(path, content string, mode os.FileMode) {
	r.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		r.t.Fatal(err)
	}
}

func (r *releaseRepo) env(extra ...string) []string {
	env := []string{}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT") && !strings.HasPrefix(kv, "PRERELEASE") && !strings.HasPrefix(kv, "SKIP_RELEASE") {
			env = append(env, kv)
		}
	}
	return append(env, append([]string{"PATH=" + r.bin + ":" + os.Getenv("PATH"), "GH_LOG=" + r.log, "ORIGIN=" + r.origin,
		"GITHUB_REPOSITORY=example/repo", "TAG_CHECK_DELAY=0", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}, extra...)...)
}

func (r *releaseRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = r.dir, r.env()
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *releaseRepo) commit(message string) {
	r.t.Helper()
	r.git("-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", message)
}

func (r *releaseRepo) deploy(extra ...string) (output string, calls []string, err error) {
	cmd := exec.Command("bash", "./meta/scripts/deploy", r.patch)
	cmd.Dir, cmd.Env = r.dir, r.env(extra...)
	out, err := cmd.CombinedOutput()
	log, _ := os.ReadFile(r.log)
	if trimmed := strings.TrimSpace(string(log)); trimmed != "" {
		calls = strings.Split(trimmed, "\n")
	}
	return string(out), calls, err
}

func (r *releaseRepo) originTag() string {
	out, _ := exec.Command("git", "--git-dir="+r.origin, "rev-parse", "-q", "--verify", "refs/tags/"+r.tag+"^{commit}").Output()
	return strings.TrimSpace(string(out))
}

func TestReleaseTagNamesTheBuiltCommit(t *testing.T) {
	for _, branch := range []string{"integration", "main"} {
		for _, prerelease := range []string{"true", "false"} {
			t.Run(branch+", prerelease "+prerelease, func(t *testing.T) {
				r := newReleaseRepo(t)
				r.git("checkout", "-q", branch)
				head := r.git("rev-parse", "HEAD")
				out, calls, err := r.deploy("PRERELEASE=" + prerelease)
				if err != nil || len(calls) != 3 {
					t.Fatalf("%v calls=%q\n%s", err, calls, out)
				}
				if got := r.originTag(); got != head {
					t.Fatalf("tag names %s, built %s", got, head)
				}
				create := calls[0]
				if !strings.Contains(create, "--target "+head) || strings.Contains(create, "--prerelease") != (prerelease == "true") {
					t.Fatalf("release create: %s", create)
				}
				for _, call := range calls {
					if !strings.Contains(call, "--repo example/repo") {
						t.Fatalf("every call names the repository: %q", call)
					}
				}
			})
		}
	}
}

func TestReleaseRefused(t *testing.T) {
	annotated := []string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "tag", "-a", "-m", "x"}
	cases := map[string]struct {
		prepare func(r *releaseRepo)
		env     string
		want    string
	}{
		"tag on origin names another commit": {func(r *releaseRepo) {
			r.git("tag", r.tag, r.main)
			r.git("push", "-q", "origin", r.tag)
			r.git("tag", "-d", r.tag)
		}, "", "already names"},
		"annotated tag names another commit": {func(r *releaseRepo) {
			r.git(append(annotated, r.tag, r.main)...)
			r.git("push", "-q", "origin", r.tag)
			r.git("tag", "-d", r.tag)
		}, "", "already names"},
		"local tag names another commit": {func(r *releaseRepo) { r.git("tag", r.tag, r.main) }, "", "local tag"},
		"tag appears during the build": {nil,
			`BUILD_HOOK=git --git-dir="$ORIGIN" update-ref "refs/tags/` + time.Now().Format("2006.01.02") + `rc" main`, "already names"},
		"commit changes during the build": {nil, "BUILD_HOOK=git checkout -q main", "HEAD moved"},
		"source edited during the build":  {nil, "BUILD_HOOK=echo y > ui/change", "uncommitted changes"},
		"uncommitted change":              {func(r *releaseRepo) { r.write(filepath.Join(r.dir, "ui", "change"), "y", 0o644) }, "", "uncommitted changes"},
		"untracked source file":           {func(r *releaseRepo) { r.write(filepath.Join(r.dir, "extra.go"), "y", 0o644) }, "", "uncommitted changes"},
		"origin cannot be read":           {func(r *releaseRepo) { r.git("remote", "set-url", "origin", r.origin+".missing") }, "", "unable to read the tags"},
		"another repository configured":   {func(r *releaseRepo) { r.git("remote", "set-url", "origin", "https://github.com/other/repo.git") }, "", "but origin is other/repo"},
		"repository cannot be determined": {nil, "GITHUB_REPOSITORY=", "which GitHub repository"},
		"invalid pre-release value":       {nil, "PRERELEASE=yes", "PRERELEASE must be"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := newReleaseRepo(t)
			if tc.prepare != nil {
				tc.prepare(r)
			}
			env := []string{}
			if tc.env != "" {
				env = append(env, tc.env)
			}
			out, calls, err := r.deploy(env...)
			if err == nil || !strings.Contains(out, tc.want) || len(calls) != 0 {
				t.Fatalf("must stop before any gh call: err=%v calls=%q\n%s", err, calls, out)
			}
		})
	}
}

func TestReleaseStopsBeforeUploadWhenTagLandsElsewhere(t *testing.T) {
	r := newReleaseRepo(t)
	out, calls, err := r.deploy("GH_WRONG_TARGET=1")
	if err == nil || len(calls) != 1 || !strings.Contains(out, "nothing was uploaded") {
		t.Fatalf("err=%v calls=%q\n%s", err, calls, out)
	}
}

func TestReleaseOfUnpushedCommitFails(t *testing.T) {
	r := newReleaseRepo(t)
	r.write(filepath.Join(r.dir, "ui", "change"), "local only", 0o644)
	r.git("add", "-A")
	r.commit("not pushed")
	out, calls, err := r.deploy()
	if err == nil || len(calls) != 1 || r.originTag() != "" {
		t.Fatalf("err=%v calls=%q\n%s", err, calls, out)
	}
}

func TestReleaseReusesTagOnSameCommitAndDryRunIsUnrestricted(t *testing.T) {
	r := newReleaseRepo(t)
	r.git("tag", r.tag, r.feature)
	r.git("push", "-q", "origin", r.tag)
	if out, calls, err := r.deploy(); err != nil || len(calls) != 3 {
		t.Fatalf("a tag on the same commit is fine, also with the files of an earlier build: %v %q\n%s", err, calls, out)
	}
	if err := os.Truncate(r.log, 0); err != nil {
		t.Fatal(err)
	}
	r.write(filepath.Join(r.dir, "ui", "change"), "work in progress", 0o644)
	if out, calls, err := r.deploy("SKIP_RELEASE=1"); err != nil || len(calls) != 0 || !strings.Contains(out, "not publishing") {
		t.Fatalf("a local packaging run publishes nothing and has no restrictions: %v %q\n%s", err, calls, out)
	}
}
