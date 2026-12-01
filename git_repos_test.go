package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Repositories inside the served one: submodules, and clones the parent does
// not track. The parent's own status sees a gitlink or one untracked "dir/"
// there; these tests cover asking the inner repository instead.

// gitIn runs git in dir with a fixed identity and no user or system config.
func gitIn(tb testing.TB, dir string, args ...string) {
	tb.Helper()
	cmd := exec.Command("git", append([]string{"-c", "protocol.file.allow=always", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@example.com")
	if out, err := cmd.CombinedOutput(); err != nil {
		tb.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
}

// gitWrite writes body to rel under root, creating folders as needed.
func gitWrite(tb testing.TB, root, rel, body string) {
	tb.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		tb.Fatal(err)
	}
}

// gitPlainRepo makes a repository at dir holding one committed main.go.
func gitPlainRepo(tb testing.TB, dir string) {
	tb.Helper()
	gitWrite(tb, dir, "main.go", "package main\n")
	gitIn(tb, dir, "init", "-q")
	gitIn(tb, dir, "add", "-A")
	gitIn(tb, dir, "commit", "-qm", "c")
}

// tempRoot is a fresh folder with symlinks resolved, as git reports paths. It
// skips the test where the other git integration tests skip.
func tempRoot(tb testing.TB) string {
	tb.Helper()
	if testing.Short() {
		tb.Skip("skipping git integration test in short mode")
	}
	if !gitInstalled() {
		tb.Skip("git not installed")
	}
	root := tb.TempDir()
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	return root
}

// gitSuperRepo builds a superproject with a submodule at deps/lib that holds a
// nested submodule at deps/lib/nested, all committed and checked out, then
// modifies a file in each and leaves one untracked file in deps/lib. Returns
// the served (superproject) root.
func gitSuperRepo(tb testing.TB) string {
	tb.Helper()
	base := tempRoot(tb)
	commit := func(dir string) {
		gitIn(tb, dir, "add", "-A")
		gitIn(tb, dir, "commit", "-qm", "c")
	}
	gitWrite(tb, base, "inner/i.go", "i\n")
	gitWrite(tb, base, "lib/x.go", "a\nb\nc\n")
	gitWrite(tb, base, "super/top.go", "top\n")
	inner, lib, super := filepath.Join(base, "inner"), filepath.Join(base, "lib"), filepath.Join(base, "super")
	for _, dir := range []string{inner, lib, super} {
		gitIn(tb, dir, "init", "-q")
	}
	commit(inner)
	gitIn(tb, lib, "submodule", "add", inner, "nested")
	commit(lib)
	gitIn(tb, super, "submodule", "add", lib, "deps/lib")
	gitIn(tb, super, "submodule", "update", "--init", "--recursive")
	commit(super)

	gitWrite(tb, base, "super/deps/lib/x.go", "a\nB\nc\n")
	gitWrite(tb, base, "super/deps/lib/new.go", "new\n")
	gitWrite(tb, base, "super/deps/lib/nested/i.go", "changed\n")
	return super
}

// treeNodes returns dir's tree nodes by name.
func treeNodes(ix *Index, dir string) map[string]Node {
	kids, _ := ix.Children(dir)
	m := map[string]Node{}
	for _, k := range kids {
		m[k.Name] = k
	}
	return m
}

// The superproject alone reports only the deps/lib gitlink; the files come
// from asking the submodule, and the one beneath it.
func TestGitSubmoduleStatus(t *testing.T) {
	root := gitSuperRepo(t)

	st := gitStatus(root)
	for path, code := range map[string]string{
		"deps/lib/x.go":        "M",
		"deps/lib/new.go":      "U",
		"deps/lib/nested/i.go": "M",
	} {
		if st[path] != code {
			t.Errorf("status[%q] = %q, want %q (full: %v)", path, st[path], code, st)
		}
	}
	// Content-only changes leave the gitlinks themselves without a status.
	for _, p := range []string{"top.go", "deps/lib", "deps/lib/nested"} {
		if code, ok := st[p]; ok {
			t.Errorf("%s has status %q, want none", p, code)
		}
	}

	ix := NewIndex(root)
	ix.Build()
	lib := treeNodes(ix, "deps/lib")
	if lib["x.go"].Status != "M" || lib["new.go"].Status != "U" {
		t.Errorf("deps/lib nodes: x.go=%q new.go=%q, want M/U", lib["x.go"].Status, lib["new.go"].Status)
	}
	if !lib["nested"].Dirty {
		t.Errorf("deps/lib/nested = %+v, want Dirty", lib["nested"])
	}
	if !treeNodes(ix, "deps")["lib"].Dirty {
		t.Errorf("deps/lib = %+v, want Dirty", treeNodes(ix, "deps")["lib"])
	}
	// A submodule's .git is a file, which the dir-only ".git/" rule misses; it
	// must stay out of both the tree and the index.
	if _, ok := lib[".git"]; ok {
		t.Error("deps/lib/.git is listed in the tree")
	}
	for _, f := range ix.Files() {
		if f.Name == ".git" {
			t.Errorf("%s is indexed", f.Path)
		}
	}
}

// Files inside a submodule diff against that submodule's own HEAD, in the
// file view, the diff view and the gutter. From the superproject root git
// prints nothing for these paths.
func TestGitSubmoduleDiff(t *testing.T) {
	root := gitSuperRepo(t)
	ix := NewIndex(root)
	ix.Build()
	s := NewServer(ix, nil)

	for path, want := range map[string][]string{
		"deps/lib/x.go":        {"\n-b\n", "\n+B\n"},
		"deps/lib/nested/i.go": {"\n-i\n", "\n+changed\n"},
	} {
		_, body := get(t, s, "/api/diff?path="+path)
		if body["available"] != true {
			t.Errorf("%s: available = %v, want true", path, body["available"])
		}
		diff, _ := body["diff"].(string)
		for _, w := range want {
			if !strings.Contains(diff, w) {
				t.Errorf("%s: diff missing %q:\n%s", path, w, diff)
			}
		}
		if _, file := get(t, s, "/api/file?path="+path); file["diffAvailable"] != true {
			t.Errorf("%s: /api/file diffAvailable = %v, want true", path, file["diffAvailable"])
		}
	}
	if _, body := get(t, s, "/api/gutter?path=deps/lib/x.go"); body["available"] != true || fmt.Sprint(body["modified"]) != "[2]" {
		t.Errorf("gutter for deps/lib/x.go = %v, want line 2 modified", body)
	}
	if _, body := get(t, s, "/api/diff?path=top.go"); body["available"] != false {
		t.Errorf("clean top.go: available = %v, want false", body["available"])
	}
}

// A submodule's own gitlink shows whenever it changed itself: newly added (A),
// or its folder deleted (D). Only content changes inside it are left to the
// files they touch.
func TestGitSubmoduleGitlinkChanges(t *testing.T) {
	root := gitSuperRepo(t)
	gitIn(t, root, "submodule", "add", filepath.Join(filepath.Dir(root), "inner"), "deps/extra")
	os.RemoveAll(filepath.Join(root, "deps", "lib"))

	st := gitStatus(root)
	if st["deps/extra"] != "A" {
		t.Errorf("status[deps/extra] = %q, want A for a newly added submodule (full: %v)", st["deps/extra"], st)
	}
	if st["deps/lib"] != "D" {
		t.Errorf("status[deps/lib] = %q, want D for a deleted submodule folder (full: %v)", st["deps/lib"], st)
	}
}

// A deleted file whose folder went with it still diffs against the repository
// that tracked it, a submodule here, not the superproject (which sees nothing).
func TestGitDeletedFileInSubmodule(t *testing.T) {
	root := gitSuperRepo(t)
	lib := filepath.Join(root, "deps", "lib")
	gitWrite(t, lib, "pkg/a.go", "package pkg\n")
	gitIn(t, lib, "add", "-A")
	gitIn(t, lib, "commit", "-qm", "pkg")
	os.RemoveAll(filepath.Join(lib, "pkg"))

	if st := gitStatus(root); st["deps/lib/pkg/a.go"] != "D" {
		t.Errorf("status[deps/lib/pkg/a.go] = %q, want D (full: %v)", st["deps/lib/pkg/a.go"], st)
	}
	if d := gitDiffAgainst(root, "deps/lib/pkg/a.go", "HEAD"); !strings.Contains(d, "-package pkg") {
		t.Errorf("diff of a deleted file in a deleted folder = %q, want the removal", d)
	}
}

// A repository cloned inside the workspace, without being a submodule, is one
// untracked "dir/" to its parent. Its own changes are listed under it instead,
// like a submodule's; a clean clone adds nothing, and a symlink to a clone (as
// pnpm's store keeps them) stays a plain untracked file.
func TestGitNestedRepos(t *testing.T) {
	root := tempRoot(t)
	gitPlainRepo(t, root)
	cli := filepath.Join(root, "tools", "cli")
	gitPlainRepo(t, cli)
	gitPlainRepo(t, filepath.Join(root, "tools", "clean"))
	gitWrite(t, cli, "main.go", "package main\n\nfunc main() {}\n")
	gitWrite(t, cli, "extra.go", "package main\n")
	gitWrite(t, cli, "staged.go", "package main\n")
	gitIn(t, cli, "add", "staged.go")
	linked := os.Symlink(cli, filepath.Join(root, "link-to-cli")) == nil

	st, staged, _, _ := gitStatusAndStagedAgainst(root, "HEAD", "")
	for path, code := range map[string]string{
		"tools/cli/main.go":   "M",
		"tools/cli/extra.go":  "U",
		"tools/cli/staged.go": "A",
	} {
		if st[path] != code {
			t.Errorf("status[%q] = %q, want %q (full: %v)", path, st[path], code, st)
		}
	}
	if !staged["tools/cli/staged.go"] || staged["tools/cli/main.go"] {
		t.Errorf("staged = %v, want only tools/cli/staged.go", staged)
	}
	for p := range st {
		if strings.HasPrefix(p, "tools/clean") || strings.HasSuffix(p, "/") {
			t.Errorf("unexpected entry %q (a clean clone, or a folder row)", p)
		}
	}
	if linked && st["link-to-cli"] != "U" {
		t.Errorf("symlink entry = %q, want U (a plain untracked file)", st["link-to-cli"])
	}

	// The tree badges its files, and they diff against the clone's own HEAD.
	ix := NewIndex(root)
	ix.Build()
	if n := treeNodes(ix, "tools/cli")["main.go"]; n.Status != "M" {
		t.Errorf("tools/cli/main.go node = %+v, want Status M", n)
	}
	if !treeNodes(ix, "tools")["cli"].Dirty || treeNodes(ix, "tools")["clean"].Dirty {
		t.Errorf("tools nodes: cli=%+v clean=%+v, want only cli Dirty", treeNodes(ix, "tools")["cli"], treeNodes(ix, "tools")["clean"])
	}
	s := NewServer(ix, nil)
	_, body := get(t, s, "/api/diff?path=tools/cli/main.go")
	if diff, _ := body["diff"].(string); body["available"] != true || !strings.Contains(diff, "+func main() {}") {
		t.Errorf("diff inside the clone: available=%v\n%s", body["available"], diff)
	}
	// A base that only the served repository has (a PR's merge-base) still
	// diffs the clone's file against the clone's HEAD.
	base := gitHeadCommit(root)
	if d := gitDiffAgainst(root, "tools/cli/main.go", base); !strings.Contains(d, "+func main() {}") {
		t.Errorf("diff against the served repository's commit %s:\n%s", base, d)
	}
}

// More nested repositories than git process slots, two levels deep: every
// change is still found, and the shared cap cannot deadlock, since a slot is
// held only while a process runs.
func TestGitManyNestedRepos(t *testing.T) {
	root := tempRoot(t)
	gitPlainRepo(t, root)
	const clones = 10
	for i := 0; i < clones; i++ {
		clone := filepath.Join(root, fmt.Sprintf("c%d", i))
		gitPlainRepo(t, clone)
		inner := filepath.Join(clone, "inner")
		gitPlainRepo(t, inner)
		gitWrite(t, inner, "main.go", "package main\n\n// changed\n")
	}
	done := make(chan map[string]string, 1)
	go func() { done <- gitStatus(root) }()
	select {
	case st := <-done:
		for i := 0; i < clones; i++ {
			if p := fmt.Sprintf("c%d/inner/main.go", i); st[p] != "M" {
				t.Errorf("status[%q] = %q, want M (full: %v)", p, st[p], st)
			}
		}
		if len(st) != clones {
			t.Errorf("%d entries, want %d (full: %v)", len(st), clones, st)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("gitStatus did not finish: nested statuses deadlocked on the process cap")
	}
}

// A nested repository whose own status fails (a corrupt index; in the wild
// safe.directory or a moved worktree) still shows as the untracked folder its
// parent sees, instead of vanishing as if clean.
func TestGitNestedRepoStatusFails(t *testing.T) {
	root := tempRoot(t)
	gitPlainRepo(t, root)
	broken := filepath.Join(root, "broken")
	gitPlainRepo(t, broken)
	if err := os.WriteFile(filepath.Join(broken, ".git", "index"), []byte("not an index"), 0o644); err != nil {
		t.Fatal(err)
	}
	if st := gitStatus(root); st["broken/"] != "U" || len(st) != 1 {
		t.Errorf("status = %v, want only broken/ as U", st)
	}
}

// A stray empty .git folder does not make its folder a repository: git keeps
// tracking the files there in the served repository, and so does px0, for
// status, diff, staging and the commit guard alike.
func TestGitStrayGitFolder(t *testing.T) {
	root := tempRoot(t)
	gitWrite(t, root, "pkg/a.go", "package pkg\n")
	gitPlainRepo(t, root)
	if err := os.Mkdir(filepath.Join(root, "pkg", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitWrite(t, root, "pkg/a.go", "package pkg\n\n// edited\n")

	if st := gitStatus(root); st["pkg/a.go"] != "M" || len(st) != 1 {
		t.Errorf("status = %v, want only pkg/a.go as M", st)
	}
	if d := gitDiffAgainst(root, "pkg/a.go", "HEAD"); !strings.Contains(d, "+// edited") {
		t.Errorf("diff = %q, want the edit", d)
	}
	if err := gitStage(root, "pkg/a.go"); err != nil {
		t.Fatal(err)
	}
	if got := gitStagedFiles(root); len(got) != 1 || got[0] != "pkg/a.go" {
		t.Errorf("staged in the served repository = %v, want pkg/a.go", got)
	}
	if got := gitInnerStaged(root); got != "" {
		t.Errorf("gitInnerStaged = %q, want none", got)
	}
}

// Status of a nested repository never rewrites its index, where an agent may
// be committing at that moment.
func TestGitNestedStatusLeavesIndexAlone(t *testing.T) {
	root := tempRoot(t)
	gitPlainRepo(t, root)
	clone := filepath.Join(root, "tools", "cli")
	gitPlainRepo(t, clone)
	gitWrite(t, clone, "extra.go", "package main\n") // something for the clone to report
	// Touch a tracked file (same content, later mtime): its stat data in the
	// index is now stale, which a refreshing status would write back.
	later := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(filepath.Join(clone, "main.go"), later, later); err != nil {
		t.Fatal(err)
	}
	idx := filepath.Join(clone, ".git", "index")
	before, err := os.ReadFile(idx)
	if err != nil {
		t.Fatal(err)
	}
	if st := gitStatus(root); st["tools/cli/extra.go"] != "U" {
		t.Fatalf("status[tools/cli/extra.go] = %q, want U (full: %v)", st["tools/cli/extra.go"], st)
	}
	if after, _ := os.ReadFile(idx); !bytes.Equal(before, after) {
		t.Error("status rewrote a nested repository's index")
	}
}

// Stage, unstage and single-hunk actions on a file inside a nested repository
// act on that repository; the served one would silently ignore the path.
func TestGitNestedStageUnstage(t *testing.T) {
	root := tempRoot(t)
	gitPlainRepo(t, root)
	cli := filepath.Join(root, "tools", "cli")
	gitPlainRepo(t, cli)
	gitWrite(t, cli, "main.go", "package main\n\nfunc main() {}\n")

	stagedIn := func(dir string) string {
		out, err := exec.Command("git", "-C", dir, "diff", "--cached", "--name-only").Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	if err := gitStage(root, "tools/cli/main.go"); err != nil {
		t.Fatal(err)
	}
	if got := stagedIn(cli); got != "main.go" {
		t.Errorf("staged in the clone = %q, want main.go", got)
	}
	if got := stagedIn(root); got != "" {
		t.Errorf("staged in the served repository = %q, want nothing", got)
	}
	if _, staged, _, _ := gitStatusAndStagedAgainst(root, "HEAD", ""); !staged["tools/cli/main.go"] {
		t.Errorf("staged = %v, want tools/cli/main.go", staged)
	}
	if got := gitInnerStaged(root); got != "tools/cli" {
		t.Errorf("gitInnerStaged = %q, want tools/cli", got)
	}
	if err := gitUnstage(root, "tools/cli/main.go"); err != nil {
		t.Fatal(err)
	}
	if got := stagedIn(cli); got != "" {
		t.Errorf("after unstage, staged in the clone = %q, want nothing", got)
	}
	if got := gitInnerStaged(root); got != "" {
		t.Errorf("gitInnerStaged after unstage = %q, want none", got)
	}

	hunk := "@@ -1 +1,3 @@\n package main\n+\n+func main() {}"
	if err := gitApplyHunk(root, "tools/cli/main.go", hunk, "stage"); err != nil {
		t.Fatal(err)
	}
	if got := stagedIn(cli); got != "main.go" {
		t.Errorf("after staging a hunk, staged in the clone = %q, want main.go", got)
	}
}

// Commit covers the served repository only. When the only staged changes sit in
// a nested repository it refuses, instead of falling through to "nothing
// staged: stage everything in the served repository and commit that".
func TestGitCommitRefusesNestedStaged(t *testing.T) {
	root := tempRoot(t)
	gitPlainRepo(t, root)
	cli := filepath.Join(root, "tools", "cli")
	gitPlainRepo(t, cli)
	gitWrite(t, cli, "main.go", "package main\n\nfunc main() {}\n")
	gitWrite(t, root, "main.go", "package main\n\n// not staged\n")
	if err := gitStage(root, "tools/cli/main.go"); err != nil {
		t.Fatal(err)
	}
	head := gitHeadCommit(root)

	ix := NewIndex(root)
	ix.Build()
	s := NewServer(ix, nil)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/git/commit", bytes.NewBufferString(`{"message":"m"}`))
	req.Host = "127.0.0.1:7777"
	req.Header.Set("Origin", "http://127.0.0.1:7777")
	s.handleGitCommit(w, req)

	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "tools/cli") {
		t.Errorf("commit = %d %s, want 400 naming tools/cli", w.Code, w.Body.String())
	}
	if now := gitHeadCommit(root); now != head {
		t.Errorf("the served repository got a commit (%s -> %s)", head, now)
	}
	if got := gitStagedFiles(root); len(got) != 0 {
		t.Errorf("the served repository has %v staged, want nothing", got)
	}
}
