package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Rethunk-Tech/claude-format-hooks/internal/config"
	"github.com/Rethunk-Tech/claude-format-hooks/internal/dispatch"
	"github.com/go-quicktest/qt"
)

// unformattedJSON needs no external tool: JSON is formatted natively
// in-process, so these tests exercise --check without depending on bunx,
// sqlfluff, or anything else being installed on the runner.
const (
	unformattedJSON = "{\"a\":1,   \"b\":2}\n"
	formattedJSON   = "{\n  \"a\": 1,\n  \"b\": 2\n}\n"
)

// writeCheckFile is writeFile's dir+name form, returning the path so tests
// can assert on it. run_test.go's writeFile takes a full path.
func writeCheckFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	writeFile(t, path, content)
	return path
}

func TestCheckExitsZeroWhenEverythingIsFormatted(t *testing.T) {
	dir := t.TempDir()
	writeCheckFile(t, dir, "ok.json", formattedJSON)

	var out, errOut bytes.Buffer
	qt.Check(t, qt.Equals(runCheck([]string{dir}, &out, &errOut), 0))
}

func TestCheckExitsOneAndNamesTheFile(t *testing.T) {
	dir := t.TempDir()
	path := writeCheckFile(t, dir, "bad.json", unformattedJSON)

	var out, errOut bytes.Buffer
	qt.Assert(t, qt.Equals(runCheck([]string{dir}, &out, &errOut), 1))
	qt.Check(t, qt.StringContains(out.String(), path),
		qt.Commentf("the offending path must be named, or CI output is useless"))
}

func TestCheckNeverModifiesTheFilesItInspects(t *testing.T) {
	// The whole contract: a check that reformats what it inspects is not a
	// check. This is also why the copy is made beside the original rather
	// than the original being formatted and restored.
	dir := t.TempDir()
	path := writeCheckFile(t, dir, "bad.json", unformattedJSON)

	var out, errOut bytes.Buffer
	qt.Assert(t, qt.Equals(runCheck([]string{dir}, &out, &errOut), 1))

	after, err := os.ReadFile(filepath.Clean(path))
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(string(after), unformattedJSON))
}

// Replacing an already formatted file with a copy of itself still changes its
// inode and mtime: hardlinks split, make-style builds rebuild, and an edit a
// sibling lands while the formatter runs is overwritten by the "restore".
func TestCheckDoesNotReplaceAFileTheFormatterLeftAlone(t *testing.T) {
	dir := t.TempDir()
	path := writeCheckFile(t, dir, "ok.json", formattedJSON)
	before, err := os.Stat(path)
	qt.Assert(t, qt.IsNil(err))

	var out, errOut bytes.Buffer
	qt.Assert(t, qt.Equals(runCheck([]string{dir}, &out, &errOut), 0))

	after, err := os.Stat(path)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.IsTrue(os.SameFile(before, after)))
}

func TestCheckLeavesNoScratchFilesBehind(t *testing.T) {
	// The scratch copy lands in the file's own directory (so config
	// discovery still works), which makes cleanup load-bearing -- a leaked
	// .fmtcheck-* file would show up in the operator's git status.
	dir := t.TempDir()
	writeCheckFile(t, dir, "bad.json", unformattedJSON)

	var out, errOut bytes.Buffer
	qt.Assert(t, qt.Equals(runCheck([]string{dir}, &out, &errOut), 1))

	entries, err := os.ReadDir(dir)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(len(entries), 1))
}

func TestCheckAcceptsIndividualFiles(t *testing.T) {
	dir := t.TempDir()
	good := writeCheckFile(t, dir, "ok.json", formattedJSON)
	bad := writeCheckFile(t, dir, "bad.json", unformattedJSON)

	var out, errOut bytes.Buffer
	qt.Check(t, qt.Equals(runCheck([]string{good}, &out, &errOut), 0))

	out.Reset()
	qt.Check(t, qt.Equals(runCheck([]string{bad}, &out, &errOut), 1))
}

func TestWouldReformatComparesFormattedCopies(t *testing.T) {
	dir := t.TempDir()
	registry := dispatch.NewRegistry(config.Default())

	tests := []struct {
		name    string
		content string
		changed bool
	}{
		{name: "already formatted", content: formattedJSON},
		{name: "would change", content: unformattedJSON, changed: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeCheckFile(t, dir, tt.name+".json", tt.content)

			changed, skipped, err := wouldReformat(t.Context(), registry, dir, path, ".json", false)

			qt.Assert(t, qt.IsNil(err))
			qt.Check(t, qt.IsFalse(skipped), qt.Commentf("the native JSON formatter never skips"))
			qt.Check(t, qt.Equals(changed, tt.changed))
			qt.Check(t, qt.Equals(readFile(t, path), tt.content))
		})
	}
}

func TestWouldReformatSkipsInvalidJSONQuietly(t *testing.T) {
	dir := t.TempDir()
	path := writeCheckFile(t, dir, "bad.json", "{\"a\": ")
	registry := dispatch.NewRegistry(config.Default())

	changed, skipped, err := wouldReformat(t.Context(), registry, dir, path, ".json", false)

	qt.Check(t, qt.IsNil(err))
	qt.Check(t, qt.IsFalse(changed))
	qt.Check(t, qt.IsFalse(skipped), qt.Commentf("a syntax decline is not a missing tool"))
}

func TestCheckSkipsInvalidJSONQuietly(t *testing.T) {
	dir := t.TempDir()
	writeCheckFile(t, dir, "bad.json", "{\"a\": ")

	var out, errOut bytes.Buffer
	qt.Check(t, qt.Equals(runCheck([]string{dir}, &out, &errOut), 0))
	qt.Check(t, qt.Not(qt.StringContains(out.String(), "no tool")),
		qt.Commentf("invalid JSON must not be tallied as a missing formatter"))
	qt.Check(t, qt.Equals(errOut.String(), ""))
}

// A read-only checkout (archive mount, chmod 555) offers nowhere to put the
// scratch copy. --check must still answer for files whose formatter has a
// stdin mode, and must report every file it cannot check rather than stopping
// at the first one.
func TestCheckWorksInAReadOnlyTree(t *testing.T) {
	if filepath.Separator == '\\' || os.Geteuid() == 0 {
		t.Skip("POSIX directory modes and a non-root user are required")
	}
	dir := t.TempDir()
	good := writeCheckFile(t, dir, "ok.json", formattedJSON)
	bad := writeCheckFile(t, dir, "bad.json", unformattedJSON)
	plain := writeCheckFile(t, dir, "plain.txt", "text\n")
	qt.Assert(t, qt.IsNil(os.Chmod(dir, 0o555)))   //nolint:gosec // the test needs a directory that refuses new files
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) }) //nolint:gosec // restoring write access so TempDir cleanup can run

	var out, errOut bytes.Buffer
	qt.Check(t, qt.Equals(runCheck([]string{dir}, &out, &errOut), 1),
		qt.Commentf("a JSON file can be judged on stdin, so it is checked, not failed"))
	qt.Check(t, qt.StringContains(out.String(), bad))
	qt.Check(t, qt.Not(qt.StringContains(out.String(), good)))
	qt.Check(t, qt.Equals(errOut.String(), ""))
	qt.Check(t, qt.Equals(readFile(t, plain), "text\n"))
}

// Every failing outcome is reported. Returning at the first one discarded the
// rest of the run's results, so the operator needed a second check to see
// them.
func TestCheckReportsEveryFailure(t *testing.T) {
	dir := t.TempDir()
	first := writeCheckFile(t, dir, "a.json", unformattedJSON)
	second := writeCheckFile(t, dir, "b.json", unformattedJSON)

	var out, errOut strings.Builder
	qt.Check(t, qt.Equals(runCheck([]string{dir}, &out, &errOut), 1))
	qt.Check(t, qt.StringContains(out.String(), first))
	qt.Check(t, qt.StringContains(out.String(), second))
}

// prettier, biome and taplo decide which files are theirs by path, so a
// scratch copy named .fmtcheck-<hex>-<base> was judged by different rules than
// the hook applies on the real file -- in both directions. A .prettierignore
// naming the file made the hook leave it alone while --check reported "would
// reformat", and a .prettierignore globbing dotfiles made --check call a file
// clean that the hook reformats.
func TestCheckAgreesWithTheHookOnPathScopedIgnoreRules(t *testing.T) {
	if filepath.Separator == '\\' {
		t.Skip("fake prettier script is POSIX-shell only")
	}
	const unformatted = "a:   1\n"
	// Shell builtins only: the stub runs with a PATH holding just itself, so
	// basename, ls and friends are not available inside it.
	const script = `#!/bin/sh
for arg in "$@"; do
  case "$arg" in
    ?*.yaml) file="${arg##*/}" ;;
  esac
done
if [ -n "$file" ] && [ -f .prettierignore ]; then
  while IFS= read -r pattern; do
    case "$file" in $pattern) exit 0 ;; esac
  done < .prettierignore
fi
for arg in "$@"; do
  case "$arg" in
    *.yaml) printf 'a: 1\n' > "$arg" ;;
  esac
done
exit 0`

	tests := []struct {
		name     string
		ignore   string
		fileName string
		wantExit int
		want     string
	}{
		{
			name:     "a file prettier is told to ignore is not reformatted",
			ignore:   "f.yaml\n",
			fileName: "f.yaml",
			wantExit: 0,
			want:     unformatted,
		},
		{
			name:     "a dotfile glob does not hide the file from the check",
			ignore:   ".*\n",
			fileName: "f.yaml",
			wantExit: 1,
			want:     unformatted,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			projectRoot := t.TempDir()
			path := writeCheckFile(t, projectRoot, tt.fileName, unformatted)
			writeCheckFile(t, projectRoot, ".prettierrc", "{}\n")
			writeCheckFile(t, projectRoot, ".prettierignore", tt.ignore)

			configPath := filepath.Join(t.TempDir(), "claude-format-hooks.json")
			writeFile(t, configPath, `{}`)
			toolDir := t.TempDir()
			prettier := filepath.Join(toolDir, "prettier")
			qt.Assert(t, qt.IsNil(os.WriteFile(prettier, []byte(script), 0o755))) //nolint:gosec // test formatter fixture must be executable
			t.Setenv("PATH", toolDir)
			t.Setenv("CLAUDE_FORMAT_HOOKS_CACHE", filepath.Join(t.TempDir(), "cache"))
			t.Setenv("CLAUDE_PROJECT_DIR", projectRoot)
			t.Setenv("CLAUDE_FORMAT_HOOKS_CONFIG", configPath)

			var out, errOut strings.Builder
			qt.Check(t, qt.Equals(runCheck([]string{path}, &out, &errOut), tt.wantExit),
				qt.Commentf("out=%q err=%q", out.String(), errOut.String()))
			qt.Check(t, qt.Equals(readFile(t, path), tt.want),
				qt.Commentf("a check must never leave a reformatted file behind"))
		})
	}
}

// The restore is not only for the success path: a formatter that rewrites the
// file and then exits non-zero still has to be undone, or a failed check
// leaves the tree reformatted.
func TestWouldReformatRestoresAfterAFormatterFailure(t *testing.T) {
	if filepath.Separator == '\\' {
		t.Skip("fake prettier script is POSIX-shell only")
	}
	projectRoot := t.TempDir()
	path := writeCheckFile(t, projectRoot, "f.yaml", "a:   1\n")
	writeCheckFile(t, projectRoot, ".prettierrc", "{}\n")
	configPath := filepath.Join(t.TempDir(), "claude-format-hooks.json")
	writeFile(t, configPath, `{}`)
	toolDir := t.TempDir()
	// Rewrites first, then reports a failure: unfixable leftovers look like
	// this to several of the real tools.
	script := "#!/bin/sh\nfor arg in \"$@\"; do\n  case \"$arg\" in\n    *.yaml) printf 'a: 1\\n' > \"$arg\" ;;\n  esac\ndone\necho 'unexpected failure' >&2\nexit 1\n"
	qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(toolDir, "prettier"), []byte(script), 0o755))) //nolint:gosec // test formatter fixture must be executable
	t.Setenv("PATH", toolDir)
	t.Setenv("CLAUDE_FORMAT_HOOKS_CACHE", filepath.Join(t.TempDir(), "cache"))
	t.Setenv("CLAUDE_PROJECT_DIR", projectRoot)
	t.Setenv("CLAUDE_FORMAT_HOOKS_CONFIG", configPath)
	registry := dispatch.NewRegistry(config.Default())

	_, _, err := wouldReformat(t.Context(), registry, projectRoot, path, ".yaml", false)

	qt.Check(t, qt.IsNotNil(err))
	qt.Check(t, qt.Equals(readFile(t, path), "a:   1\n"),
		qt.Commentf("a failed check must put the original bytes back"))
}

func TestWouldReformatReportsReadFileError(t *testing.T) {
	dir := t.TempDir()
	registry := dispatch.NewRegistry(config.Default())
	missing := filepath.Join(dir, "missing.json")

	changed, _, err := wouldReformat(t.Context(), registry, dir, missing, ".json", false)

	qt.Check(t, qt.Equals(changed, false))
	if err == nil {
		t.Fatal("wouldReformat must report a missing source file")
	}
}

func TestWouldReformatReturnsContextCauseAfterDispatch(t *testing.T) {
	dir := t.TempDir()
	path := writeCheckFile(t, dir, "bad.json", unformattedJSON)
	registry := dispatch.NewRegistry(config.Default())
	ctx, cancel := context.WithCancelCause(t.Context())
	cause := context.Canceled
	cancel(cause)

	changed, _, err := wouldReformat(ctx, registry, dir, path, ".json", false)

	qt.Check(t, qt.Equals(changed, false))
	qt.Check(t, qt.Equals(err, cause))
}

func TestWouldReformatReportsFormattedCopyReadError(t *testing.T) {
	if filepath.Separator == '\\' {
		t.Skip("fake formatter script is POSIX-shell only")
	}
	projectRoot := t.TempDir()
	path := writeCheckFile(t, projectRoot, "bad.ts", "const value=42\n")
	configPath := filepath.Join(t.TempDir(), "claude-format-hooks.json")
	writeFile(t, configPath, `{}`)
	toolDir := t.TempDir()
	script := "#!/bin/sh\nfor arg in \"$@\"; do\n  case \"$arg\" in\n    *.ts) rm -f \"$arg\"; exit 0 ;;\n  esac\ndone\nexit 1\n"
	for _, name := range []string{"biome", "bunx"} {
		tool := filepath.Join(toolDir, name)
		qt.Assert(t, qt.IsNil(os.WriteFile(tool, []byte(script), 0o755))) //nolint:gosec // test formatter fixture must be executable
	}
	t.Setenv("CLAUDE_PROJECT_DIR", projectRoot)
	t.Setenv("CLAUDE_FORMAT_HOOKS_CONFIG", configPath)
	t.Setenv("CLAUDE_FORMAT_HOOKS_CACHE", filepath.Join(t.TempDir(), "cache"))
	t.Setenv("PATH", toolDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	registry := dispatch.NewRegistry(config.Default())

	changed, _, err := wouldReformat(t.Context(), registry, projectRoot, path, ".ts", false)

	qt.Check(t, qt.Equals(changed, false))
	if err == nil {
		t.Fatal("wouldReformat must report a formatter that removes its scratch copy")
	}
}

func TestRestoreAllRemovesCheckCopies(t *testing.T) {
	t.Cleanup(func() {
		pendingRestores.mu.Lock()
		pendingRestores.files = map[string][]byte{}
		pendingRestores.copies = map[string]struct{}{}
		pendingRestores.mu.Unlock()
	})
	dir := t.TempDir()
	abs := filepath.Join(dir, "target.json")
	content := []byte(unformattedJSON)
	qt.Assert(t, qt.IsNil(os.WriteFile(abs, content, 0o600)))

	path, cleanup, err := copyBeside(abs, content)
	qt.Assert(t, qt.IsNil(err))
	t.Cleanup(cleanup)
	pendingRestores.addCopy(path)

	pendingRestores.restoreAll()
	_, statErr := os.Stat(path)
	qt.Check(t, qt.IsTrue(os.IsNotExist(statErr)),
		qt.Commentf("SIGINT must remove .fmtcheck-* probes; os.Exit skips copyBeside's defer"))
}

func TestCopyBesideCreatesAndCleansSibling(t *testing.T) {
	dir := t.TempDir()
	abs := filepath.Join(dir, "target.json")
	content := []byte(unformattedJSON)

	path, cleanup, err := copyBeside(abs, content)

	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(filepath.Dir(path), dir))
	qt.Check(t, qt.IsTrue(strings.HasPrefix(filepath.Base(path), ".fmtcheck-")))
	qt.Check(t, qt.Equals(filepath.Ext(path), ".json"))
	qt.Check(t, qt.Equals(readFile(t, path), string(content)))

	cleanup()
	_, statErr := os.Stat(path)
	qt.Check(t, qt.IsTrue(os.IsNotExist(statErr)))
}

func TestCopyBesideReportsFileAsDirectoryWriteFailure(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-directory")
	qt.Assert(t, qt.IsNil(os.WriteFile(blocker, nil, 0o600)))

	path, cleanup, err := copyBeside(filepath.Join(blocker, "target.json"), []byte(unformattedJSON))

	qt.Check(t, qt.Equals(path, ""))
	qt.Check(t, qt.IsNil(cleanup))
	if err == nil {
		t.Fatal("copyBeside must report a sibling write below a regular file")
	}
}

func TestCheckResolvesExtensionlessShellShebang(t *testing.T) {
	dir := t.TempDir()
	path := writeCheckFile(t, dir, "script", "#!/bin/sh\nif true;then echo hi;fi\n")

	var out, errOut bytes.Buffer
	qt.Check(t, qt.Equals(runCheck([]string{path}, &out, &errOut), 1))
	qt.Check(t, qt.StringContains(out.String(), path))
}

func TestCheckResolvesTerraformMultiDotExtensions(t *testing.T) {
	if filepath.Separator == '\\' {
		t.Skip("fake terraform script is POSIX-shell only")
	}
	projectRoot := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "claude-format-hooks.json")
	writeFile(t, configPath, `{}`)

	toolDir := t.TempDir()
	terraform := filepath.Join(toolDir, "terraform")
	script := "#!/bin/sh\nfor arg in \"$@\"; do\n  case \"$arg\" in\n    *.tftest.hcl|*.tfmock.hcl|*.tfquery.hcl) printf 'formatted\\n' > \"$arg\"; exit 0 ;;\n  esac\ndone\nexit 1\n"
	qt.Assert(t, qt.IsNil(os.WriteFile(terraform, []byte(script), 0o755))) //nolint:gosec // test formatter fixture must be executable

	t.Setenv("CLAUDE_PROJECT_DIR", projectRoot)
	t.Setenv("CLAUDE_FORMAT_HOOKS_CONFIG", configPath)
	t.Setenv("PATH", toolDir)

	var paths []string
	for _, suffix := range []string{".tftest.hcl", ".tfmock.hcl", ".tfquery.hcl"} {
		paths = append(paths, writeCheckFile(t, projectRoot, "fixture"+suffix, "unformatted\n"))
	}

	var out, errOut bytes.Buffer
	qt.Check(t, qt.Equals(runCheck(paths, &out, &errOut), 1))
	for _, path := range paths {
		qt.Check(t, qt.StringContains(out.String(), path), qt.Commentf("path=%q", path))
	}
}

func TestCheckHonorsDisableConfig(t *testing.T) {
	// The disable matrix itself is exercised against the hook path in
	// TestRunHonorsDisableConfig; both entrypoints resolve it through the
	// same three helpers in main.go. What is distinct here is --check's
	// own contract: a disabled file is not reported and does not change the
	// exit code, while a still-enabled native formatter does.
	tests := []struct {
		name          string
		files         map[string]string
		projectConfig string
		userConfig    string
		target        string
		wantExit      int
		wantReported  bool
	}{
		{
			name:          "a disabled extension is not reported",
			files:         map[string]string{"bad.json": unformattedJSON},
			projectConfig: `{"disabled": [".json"]}`,
			target:        "bad.json",
		},
		{
			name:         "disabling biome still reports native JSON",
			files:        map[string]string{"bad.json": unformattedJSON, "biome.json": "{}\n"},
			userConfig:   `{"disabledFormatters":["biome"]}`,
			target:       "bad.json",
			wantExit:     1,
			wantReported: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			projectRoot := t.TempDir()
			for name, content := range tc.files {
				writeCheckFile(t, projectRoot, name, content)
			}
			if tc.projectConfig != "" {
				writeCheckFile(t, projectRoot, projectConfigFile, tc.projectConfig)
			}
			userConfig := tc.userConfig
			if userConfig == "" {
				userConfig = `{}`
			}
			configPath := filepath.Join(t.TempDir(), "claude-format-hooks.json")
			writeFile(t, configPath, userConfig)

			t.Setenv("CLAUDE_PROJECT_DIR", projectRoot)
			t.Setenv("CLAUDE_FORMAT_HOOKS_CONFIG", configPath)

			target := filepath.Join(projectRoot, tc.target)
			var out, errOut bytes.Buffer
			qt.Assert(t, qt.Equals(runCheck([]string{target}, &out, &errOut), tc.wantExit))
			if tc.wantReported {
				qt.Check(t, qt.StringContains(out.String(), target))
				return
			}
			qt.Check(t, qt.Equals(readFile(t, target), tc.files[tc.target]),
				qt.Commentf("a disabled formatter must leave the file unreported and untouched"))
		})
	}
}

func TestCheckHonorsProjectConfigDisablesBiomeForGraphQLRouter(t *testing.T) {
	marker := fakeRouterTools(t)

	projectRoot := t.TempDir()
	writeCheckFile(t, projectRoot, "biome.json", "{}\n")
	writeCheckFile(t, projectRoot, ".prettierrc", "{}\n")
	writeCheckFile(t, projectRoot, projectConfigFile, `{"disabledFormatters":["biome"]}`)
	configPath := filepath.Join(t.TempDir(), "claude-format-hooks.json")
	writeFile(t, configPath, `{}`)
	t.Setenv("CLAUDE_PROJECT_DIR", projectRoot)
	t.Setenv("CLAUDE_FORMAT_HOOKS_CONFIG", configPath)

	for _, ext := range []string{".graphql", ".gql"} {
		t.Run(ext, func(t *testing.T) {
			path := writeCheckFile(t, projectRoot, "bad"+ext, "query { user { id } }\n")
			var out, errOut bytes.Buffer
			qt.Check(t, qt.Equals(runCheck([]string{path}, &out, &errOut), 0))
			qt.Check(t, qt.Equals(readFile(t, marker), "prettier"),
				qt.Commentf("project-disabled biome must route %s through prettier", ext))
		})
	}
}

func TestCheckUserDisableMixedWithEnabledExtension(t *testing.T) {
	// Both traversal orders must keep the disabled file silent while still
	// reporting the enabled native shell target — covers the nil-registry
	// to built-registry transition after the early IsDisabled skip.
	const unformattedShell = "#!/bin/sh\nif true;then echo hi;fi\n"

	for _, order := range []string{"disabled-first", "enabled-first"} {
		t.Run(order, func(t *testing.T) {
			projectRoot := t.TempDir()
			jsonPath := writeCheckFile(t, projectRoot, "bad.json", unformattedJSON)
			shellPath := writeCheckFile(t, projectRoot, "script.sh", unformattedShell)
			configPath := filepath.Join(t.TempDir(), "claude-format-hooks.json")
			writeFile(t, configPath, `{"disabled": [".json"]}`)

			t.Setenv("CLAUDE_PROJECT_DIR", projectRoot)
			t.Setenv("CLAUDE_FORMAT_HOOKS_CONFIG", configPath)

			paths := []string{jsonPath, shellPath}
			if order == "enabled-first" {
				paths = []string{shellPath, jsonPath}
			}

			var out, errOut bytes.Buffer
			qt.Check(t, qt.Equals(runCheck(paths, &out, &errOut), 1))
			qt.Check(t, qt.StringContains(out.String(), shellPath))
			qt.Check(t, qt.Equals(strings.Contains(out.String(), jsonPath), false),
				qt.Commentf("disabled json must not appear in --check output"))
			qt.Check(t, qt.Equals(readFile(t, jsonPath), unformattedJSON))
		})
	}
}

// A's skipDirs must not hide B's generated/ when --check walks both.
func TestCheckSkipDirsStayScopedToTheirProject(t *testing.T) {
	a := t.TempDir()
	b := t.TempDir()
	writeCheckFile(t, a, projectConfigFile, "{\n  \"skipDirs\": [\n    \"generated\"\n  ]\n}\n")
	writeCheckFile(t, filepath.Join(a, "generated"), "x.json", unformattedJSON)
	bPath := writeCheckFile(t, filepath.Join(b, "generated"), "x.json", unformattedJSON)
	configPath := filepath.Join(t.TempDir(), "claude-format-hooks.json")
	writeFile(t, configPath, `{}`)

	t.Setenv("CLAUDE_PROJECT_DIR", "")
	t.Setenv("CLAUDE_FORMAT_HOOKS_CONFIG", configPath)

	var out, errOut bytes.Buffer
	qt.Assert(t, qt.Equals(runCheck([]string{a, b}, &out, &errOut), 1))
	qt.Check(t, qt.StringContains(out.String(), bPath),
		qt.Commentf("B/generated must still be checked; A's skipDirs apply only under A"))
	qt.Check(t, qt.Equals(strings.Contains(out.String(), filepath.Join(a, "generated")), false),
		qt.Commentf("A/generated must stay skipped"))
}

func TestCheckResolvesProjectRootPerPathArgument(t *testing.T) {
	firstRoot := t.TempDir()
	secondRoot := t.TempDir()
	firstPath := writeCheckFile(t, firstRoot, "bad.json", unformattedJSON)
	secondPath := writeCheckFile(t, secondRoot, "bad.json", unformattedJSON)
	writeCheckFile(t, firstRoot, projectConfigFile, `{"disabled": [".json"]}`)
	writeCheckFile(t, secondRoot, projectConfigFile, `{"disabled": [".json"]}`)
	configPath := filepath.Join(t.TempDir(), "claude-format-hooks.json")
	writeFile(t, configPath, `{}`)

	t.Setenv("CLAUDE_PROJECT_DIR", "")
	t.Setenv("CLAUDE_FORMAT_HOOKS_CONFIG", configPath)

	var out, errOut bytes.Buffer
	qt.Check(t, qt.Equals(runCheck([]string{firstRoot, secondRoot}, &out, &errOut), 0))
	qt.Check(t, qt.Equals(readFile(t, firstPath), unformattedJSON))
	qt.Check(t, qt.Equals(readFile(t, secondPath), unformattedJSON))
}

func TestCheckProjectConfigMalformedWarnsAndContinues(t *testing.T) {
	projectRoot := t.TempDir()
	path := writeCheckFile(t, projectRoot, "bad.json", unformattedJSON)
	writeCheckFile(t, projectRoot, projectConfigFile, "not valid json")
	configPath := filepath.Join(t.TempDir(), "claude-format-hooks.json")
	writeFile(t, configPath, `{}`)

	t.Setenv("CLAUDE_PROJECT_DIR", projectRoot)
	t.Setenv("CLAUDE_FORMAT_HOOKS_CONFIG", configPath)

	var out, errOut bytes.Buffer
	// The project config is itself a .json file. A syntax decline is a
	// quiet no-op, so --check continues and reports would-reformat on
	// bad.json.
	qt.Check(t, qt.Equals(runCheck([]string{projectRoot}, &out, &errOut), 1))
	qt.Check(t, qt.StringContains(errOut.String(), "project config:"))
	qt.Check(t, qt.Equals(readFile(t, path), unformattedJSON))
}

func TestCheckProjectRoot(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*testing.T) ([]string, string, string)
	}{
		{
			name: "CLAUDE_PROJECT_DIR is absolute normalized",
			setup: func(t *testing.T) ([]string, string, string) {
				t.Helper()
				workingDir := t.TempDir()
				t.Chdir(workingDir)
				projectRoot := filepath.Join(workingDir, "project")
				qt.Assert(t, qt.IsNil(os.Mkdir(projectRoot, 0o750)))
				t.Setenv("CLAUDE_PROJECT_DIR", filepath.Join(".", "project"))
				abs := filepath.Join(projectRoot, "target.json")
				return nil, abs, projectRoot
			},
		},
		{
			name: "longest containing path wins and file paths use their directory",
			setup: func(t *testing.T) ([]string, string, string) {
				t.Helper()
				t.Setenv("CLAUDE_PROJECT_DIR", "")
				projectRoot := t.TempDir()
				nested := filepath.Join(projectRoot, "nested")
				qt.Assert(t, qt.IsNil(os.Mkdir(nested, 0o750)))
				abs := writeCheckFile(t, nested, "target.json", formattedJSON)
				return []string{projectRoot, abs}, abs, nested
			},
		},
		{
			name: "working directory wins when no path contains target",
			setup: func(t *testing.T) ([]string, string, string) {
				t.Helper()
				t.Setenv("CLAUDE_PROJECT_DIR", "")
				workingDir := t.TempDir()
				t.Chdir(workingDir)
				outside := t.TempDir()
				abs := filepath.Join(outside, "target.json")
				return nil, abs, workingDir
			},
		},
		{
			name: "directory fallback when working directory is unavailable",
			setup: func(t *testing.T) ([]string, string, string) {
				t.Helper()
				if filepath.Separator == '\\' {
					t.Skip("removing the current directory is not portable")
				}
				t.Setenv("CLAUDE_PROJECT_DIR", "")
				workingDir := t.TempDir()
				outside := t.TempDir()
				abs := filepath.Join(outside, "target.json")
				t.Chdir(workingDir)
				skipIfCwdSurvivesRemoval(t, workingDir)
				return nil, abs, filepath.Dir(abs)
			},
		},
		{
			name: "configured relative root is returned when working directory is unavailable",
			setup: func(t *testing.T) ([]string, string, string) {
				t.Helper()
				if filepath.Separator == '\\' {
					t.Skip("removing the current directory is not portable")
				}
				workingDir := t.TempDir()
				t.Chdir(workingDir)
				skipIfCwdSurvivesRemoval(t, workingDir)
				t.Setenv("CLAUDE_PROJECT_DIR", ".")
				abs := filepath.Join(t.TempDir(), "target.json")
				return nil, abs, "."
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			paths, abs, want := tc.setup(t)
			qt.Check(t, qt.Equals(checkProjectRoot(checkRootCandidates(paths), abs), want))
		})
	}
}

func TestCheckDispatchesNestedBiomeFromProjectRoot(t *testing.T) {
	if filepath.Separator == '\\' {
		t.Skip("fake formatter script is POSIX-shell only")
	}
	projectRoot := t.TempDir()
	path := writeCheckFile(t, filepath.Join(projectRoot, "nested"), "bad.ts", "const value={answer:42}\n")
	writeCheckFile(t, projectRoot, "biome.json", `{}`)
	configPath := filepath.Join(t.TempDir(), "claude-format-hooks.json")
	writeFile(t, configPath, `{}`)

	toolDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "formatter-cwd")
	script := "#!/bin/sh\nprintf '%s' \"$PWD\" > \"$FMTCHECK_MARKER\"\nfor arg in \"$@\"; do\n  case \"$arg\" in\n    *.ts) printf 'const value = { answer: 42 };\\n' > \"$arg\"; exit 0 ;;\n  esac\ndone\nexit 0\n"
	for _, name := range []string{"biome", "bunx"} {
		tool := filepath.Join(toolDir, name)
		qt.Assert(t, qt.IsNil(os.WriteFile(tool, []byte(script), 0o755))) //nolint:gosec // test formatter fixture must be executable
	}

	t.Setenv("CLAUDE_PROJECT_DIR", projectRoot)
	t.Setenv("CLAUDE_FORMAT_HOOKS_CONFIG", configPath)
	t.Setenv("FMTCHECK_MARKER", marker)
	t.Setenv("PATH", toolDir)

	// No test is t.Parallel, so nothing reads the var concurrently.
	origTimeout := formatterTimeout
	formatterTimeout = 100 * time.Millisecond
	t.Cleanup(func() { formatterTimeout = origTimeout })

	var out, errOut bytes.Buffer
	qt.Check(t, qt.Equals(runCheck([]string{projectRoot}, &out, &errOut), 1))
	qt.Check(t, qt.Equals(readFile(t, marker), projectRoot),
		qt.Commentf("nested checks must dispatch from the project root"))
	qt.Check(t, qt.StringContains(out.String(), path))

	hungPath := writeCheckFile(t, filepath.Join(projectRoot, "nested"), "hung.ts", "const value={answer:42}\n")
	writeFile(t, path, "const value = { answer: 42 };\n")
	timeoutScript := "#!/bin/sh\nprintf 'timeout:%s' \"$PWD\" > \"$FMTCHECK_MARKER\"\nexec /bin/sleep 30\n"
	for _, name := range []string{"biome", "bunx"} {
		tool := filepath.Join(toolDir, name)
		qt.Assert(t, qt.IsNil(os.WriteFile(tool, []byte(timeoutScript), 0o755))) //nolint:gosec // test formatter fixture must be executable
	}
	var timeoutOut, timeoutErrOut bytes.Buffer
	started := time.Now()
	code := runCheck([]string{hungPath}, &timeoutOut, &timeoutErrOut)
	elapsed := time.Since(started)

	qt.Check(t, qt.Equals(code, 2))
	qt.Check(t, qt.IsTrue(elapsed < 10*time.Second),
		qt.Commentf("a single hung formatter must use the per-file timeout, not checkTimeout"))
	qt.Check(t, qt.Equals(readFile(t, marker), "timeout:"+projectRoot))
	qt.Check(t, qt.StringContains(timeoutErrOut.String(), hungPath))
	qt.Check(t, qt.StringContains(timeoutErrOut.String(), errFormatterTimeout.Error()))
}

func TestCollectCheckTargetsSkipsScratchFiles(t *testing.T) {
	dir := t.TempDir()
	keep := writeCheckFile(t, dir, "keep.json", formattedJSON)
	writeCheckFile(t, dir, ".fmtcheck-leftover-keep.json", formattedJSON)

	targets, err := collectCheckTargets([]string{dir}, skipConfig{})
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.DeepEquals(targets, []string{keep}))
}

func TestCheckIgnoresUnsupportedExtensions(t *testing.T) {
	dir := t.TempDir()
	writeCheckFile(t, dir, "notes.xyz", "whatever   \n")
	configPath := filepath.Join(t.TempDir(), "claude-format-hooks.json")
	writeFile(t, configPath, "not valid json")
	t.Setenv("CLAUDE_FORMAT_HOOKS_CONFIG", configPath)

	var out, errOut bytes.Buffer
	qt.Check(t, qt.Equals(runCheck([]string{dir}, &out, &errOut), 0))
	qt.Check(t, qt.Equals(errOut.String(), ""))
}

func TestCheckSkipsVendoredDirectories(t *testing.T) {
	// Formatting is never applied inside node_modules, so failing a build
	// over a dependency's formatting would be unfixable by design.
	dir := t.TempDir()
	vendored := filepath.Join(dir, "node_modules")
	qt.Assert(t, qt.IsNil(os.MkdirAll(vendored, 0o750)))
	writeCheckFile(t, vendored, "dep.json", unformattedJSON)

	var out, errOut bytes.Buffer
	qt.Check(t, qt.Equals(runCheck([]string{dir}, &out, &errOut), 0))
}

func TestCollectCheckTargetsSkipsDirectOutsideAndVendoredFiles(t *testing.T) {
	projectRoot := t.TempDir()
	outsideRoot := t.TempDir()
	vendored := writeCheckFile(t, filepath.Join(projectRoot, "node_modules", "pkg"), "dep.json", unformattedJSON)
	outside := writeCheckFile(t, outsideRoot, "outside.json", unformattedJSON)
	t.Setenv("CLAUDE_PROJECT_DIR", projectRoot)

	targets, err := collectCheckTargets([]string{vendored, outside, outsideRoot}, skipConfig{})
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.DeepEquals(targets, []string{}))
}

func TestCollectCheckTargetsSkipsVendoredDirWithoutAWorkingDirectory(t *testing.T) {
	if filepath.Separator == '\\' {
		t.Skip("removing the current directory is not portable")
	}
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	outside := t.TempDir()
	vendored := filepath.Join(outside, "node_modules")
	writeFile(t, filepath.Join(vendored, "pkg", "f.json"), unformattedJSON)

	workingDir := t.TempDir()
	t.Chdir(workingDir)
	skipIfCwdSurvivesRemoval(t, workingDir)

	// With no project root and no usable cwd there is nothing to make the
	// path relative to, so the directory is judged on its own base name.
	got, err := collectCheckTargets([]string{vendored}, skipConfig{})
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.HasLen(got, 0), qt.Commentf("a vendored directory must be skipped even with no relative root"))
}

func TestCollectCheckTargetsSkipsVendoredDirectoryRoot(t *testing.T) {
	projectRoot := t.TempDir()
	vendored := filepath.Join(projectRoot, "node_modules")
	writeCheckFile(t, vendored, "dep.json", unformattedJSON)
	t.Setenv("CLAUDE_PROJECT_DIR", projectRoot)

	targets, err := collectCheckTargets([]string{vendored}, skipConfig{})

	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.DeepEquals(targets, []string{}))
}

func TestCollectCheckTargetsSkipsNewVendoredCacheDirectories(t *testing.T) {
	projectRoot := t.TempDir()
	keep := writeCheckFile(t, projectRoot, "keep.json", formattedJSON)
	for _, segment := range []string{
		".next",
		".yarn",
		".git",
		".agents",
		"dist",
		"build",
		"coverage",
		"test-results",
		"vendor",
		".venv",
		".terraform",
		"__pycache__",
		".ruff_cache",
		".mypy_cache",
		".pytest_cache",
		".tox",
	} {
		writeCheckFile(t, filepath.Join(projectRoot, segment), "ignored.json", unformattedJSON)
	}

	targets, err := collectCheckTargets([]string{projectRoot}, skipConfig{})
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.DeepEquals(targets, []string{keep}))
}

func TestCollectCheckTargetsSkipsScratchFilesDuringWalk(t *testing.T) {
	projectRoot := t.TempDir()
	nested := filepath.Join(projectRoot, "nested")
	keep := writeCheckFile(t, nested, "keep.json", formattedJSON)
	writeCheckFile(t, nested, ".fmtcheck-leftover.json", formattedJSON)
	t.Setenv("CLAUDE_PROJECT_DIR", projectRoot)

	targets, err := collectCheckTargets([]string{projectRoot}, skipConfig{})

	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.DeepEquals(targets, []string{keep}))
}

func TestCollectCheckTargetsSkipsSymlinkToOutsideTree(t *testing.T) {
	dir := t.TempDir()
	outside := writeCheckFile(t, t.TempDir(), "secret.json", unformattedJSON)
	link := filepath.Join(dir, "x.json")
	if err := os.Symlink(outside, link); err != nil {
		t.Skip(err)
	}
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	t.Chdir(dir)

	targets, err := collectCheckTargets([]string{"."}, skipConfig{})
	qt.Assert(t, qt.IsNil(err))
	for _, got := range targets {
		qt.Check(t, qt.Not(qt.Equals(got, link)))
		resolved, _ := filepath.EvalSymlinks(got)
		qt.Check(t, qt.Not(qt.Equals(resolved, outside)))
	}
}

func TestCheckRejectsNoPaths(t *testing.T) {
	var out, errOut bytes.Buffer
	// 2, not 1: "you invoked me wrong" must be distinguishable from
	// "your files need formatting", or CI cannot tell a broken pipeline
	// from a legitimate failure.
	qt.Check(t, qt.Equals(runCheck(nil, &out, &errOut), 2))
}

func TestCheckReportsAMissingPath(t *testing.T) {
	var out, errOut bytes.Buffer
	missing := filepath.Join(t.TempDir(), "nope")
	qt.Check(t, qt.Equals(runCheck([]string{missing}, &out, &errOut), 2))
}

// The whole point of the tally: a file --check never examined must not be
// counted as one that passed. A tree of types no formatter handles used to
// report "N file(s) already formatted", which in CI reads as a green
// formatting gate over files nothing looked at.
func TestCheckDoesNotCountUnexaminedFilesAsPassing(t *testing.T) {
	dir := t.TempDir()
	writeCheckFile(t, dir, "a.xyz", "whatever\n")
	writeCheckFile(t, dir, "b.zzz", "whatever\n")

	var out, errOut strings.Builder
	qt.Check(t, qt.Equals(runCheck([]string{dir}, &out, &errOut), 0))
	got := out.String()

	qt.Check(t, qt.StringContains(got, "0 file(s) checked"))
	qt.Check(t, qt.StringContains(got, "2 unsupported"))
	qt.Check(t, qt.Not(qt.StringContains(got, "already formatted")))
}

// A config-disabled extension is skipped, not checked, and says so.
func TestCheckReportsDisabledAsSkipped(t *testing.T) {
	dir := t.TempDir()
	writeCheckFile(t, dir, "a.json", unformattedJSON)
	cfg := filepath.Join(t.TempDir(), "config.json")
	qt.Assert(t, qt.IsNil(os.WriteFile(cfg, []byte(`{"disabled":[".json"]}`), 0o600)))
	t.Setenv("CLAUDE_FORMAT_HOOKS_CONFIG", cfg)

	var out, errOut strings.Builder
	qt.Check(t, qt.Equals(runCheck([]string{dir}, &out, &errOut), 0))
	got := out.String()

	qt.Check(t, qt.StringContains(got, "0 file(s) checked"))
	qt.Check(t, qt.StringContains(got, "1 disabled"))
}

// A formatter whose binary is absent names itself, so the operator knows
// what to install rather than trusting a check that never ran.
func TestCheckTallySummary(t *testing.T) {
	var t1 checkTally
	qt.Check(t, qt.Equals(t1.summary(0, false), "0 file(s) checked, 0 need formatting"))

	t2 := checkTally{checked: 90, unsupported: 12, disabled: 2}
	t2.noTool("stylua")
	t2.noTool("ktlint")
	t2.noTool("stylua")
	qt.Check(t, qt.Equals(t2.summary(3, false),
		"90 file(s) checked, 3 need formatting; skipped: 12 unsupported, 2 disabled, 3 no tool (ktlint, stylua)"))
}

// Files are formatted NumCPU at a time but tallied in job order, so two
// runs over one tree must produce byte-identical output. A CI diff of two
// runs is meaningless otherwise.
func TestCheckOutputIsStableUnderParallelism(t *testing.T) {
	dir := t.TempDir()
	for i := range 40 {
		name := fmt.Sprintf("f%02d.json", i)
		content := formattedJSON
		if i%3 == 0 {
			content = unformattedJSON
		}
		writeCheckFile(t, dir, name, content)
	}

	var first, errOut strings.Builder
	qt.Assert(t, qt.Equals(runCheck([]string{dir}, &first, &errOut), 1))

	for range 4 {
		var again, againErr strings.Builder
		qt.Assert(t, qt.Equals(runCheck([]string{dir}, &again, &againErr), 1))
		qt.Check(t, qt.Equals(again.String(), first.String()))
	}
	qt.Check(t, qt.StringContains(first.String(), "40 file(s) checked, 14 need formatting"))
}

// --check reported "would reformat" and nothing in the binary could apply
// it: the only write path was the stdin hook payload. --write closes that,
// so a failed CI check has one command to fix it.
func TestCheckWriteFormatsInPlace(t *testing.T) {
	dir := t.TempDir()
	path := writeCheckFile(t, dir, "a.json", unformattedJSON)

	var out, errOut strings.Builder
	// --write is accepted after the paths, which is how people type it.
	qt.Check(t, qt.Equals(runCheck([]string{dir, "--write"}, &out, &errOut), 0),
		qt.Commentf("--write fixed what it found, so nothing is left to fail over"))
	qt.Check(t, qt.StringContains(out.String(), "reformatted: "+path))
	qt.Check(t, qt.StringContains(out.String(), "1 reformatted"))
	qt.Check(t, qt.Equals(readFile(t, path), formattedJSON))

	// A second pass has nothing to do.
	var again, againErr strings.Builder
	qt.Check(t, qt.Equals(runCheck([]string{dir}, &again, &againErr), 0))
	qt.Check(t, qt.StringContains(again.String(), "0 need formatting"))
}

// Without --write the file must be untouched and the exit non-zero, which
// is the entire point of the CI gate.
func TestCheckWithoutWriteChangesNothing(t *testing.T) {
	dir := t.TempDir()
	path := writeCheckFile(t, dir, "a.json", unformattedJSON)

	var out, errOut strings.Builder
	qt.Check(t, qt.Equals(runCheck([]string{dir}, &out, &errOut), 1))
	qt.Check(t, qt.Equals(readFile(t, path), unformattedJSON))
}

// An executable script must not lose its bit to being formatted.
func TestCheckWritePreservesMode(t *testing.T) {
	if filepath.Separator == '\\' {
		t.Skip("POSIX file modes only")
	}
	dir := t.TempDir()
	path := writeCheckFile(t, dir, "s.sh", "#!/bin/sh\necho    hi\n")
	qt.Assert(t, qt.IsNil(os.Chmod(path, 0o755))) //nolint:gosec // test fixture must retain executable mode

	var out, errOut strings.Builder
	qt.Check(t, qt.Equals(runCheck([]string{dir, "--write"}, &out, &errOut), 0))

	info, err := os.Stat(path)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(info.Mode().Perm(), os.FileMode(0o755)))
	qt.Check(t, qt.Equals(readFile(t, path), "#!/bin/sh\necho hi\n"))
}

// --write must honor the same skip rules as everything else, or it becomes
// the one command that corrupts a lockfile.
func TestCheckWriteSkipsGeneratedFiles(t *testing.T) {
	dir := t.TempDir()
	lock := writeCheckFile(t, dir, "package-lock.json", unformattedJSON)

	var out, errOut strings.Builder
	qt.Check(t, qt.Equals(runCheck([]string{dir, "--write"}, &out, &errOut), 0))
	qt.Check(t, qt.Equals(readFile(t, lock), unformattedJSON))
}

func TestParseCheckArgs(t *testing.T) {
	paths, write, asJSON, err := parseCheckArgs([]string{"a", "--write", "b"})
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.DeepEquals(paths, []string{"a", "b"}))
	qt.Check(t, qt.IsTrue(write))
	qt.Check(t, qt.IsFalse(asJSON))

	paths, write, asJSON, err = parseCheckArgs([]string{"a"})
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.DeepEquals(paths, []string{"a"}))
	qt.Check(t, qt.IsFalse(write))
	qt.Check(t, qt.IsFalse(asJSON))

	paths, write, asJSON, err = parseCheckArgs([]string{"a", "--json"})
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.DeepEquals(paths, []string{"a"}))
	qt.Check(t, qt.IsFalse(write))
	qt.Check(t, qt.IsTrue(asJSON))
}

func TestCheckJSONNamesChangedFiles(t *testing.T) {
	dir := t.TempDir()
	path := writeCheckFile(t, dir, "bad.json", unformattedJSON)
	writeCheckFile(t, dir, "ok.json", formattedJSON)

	var out, errOut bytes.Buffer
	qt.Assert(t, qt.Equals(runCheck([]string{dir, "--json"}, &out, &errOut), 1))
	qt.Check(t, qt.Equals(errOut.String(), ""))
	qt.Check(t, qt.Not(qt.StringContains(out.String(), "would reformat")))

	var got struct {
		Changed []string `json:"changed"`
	}
	qt.Assert(t, qt.IsNil(json.Unmarshal(out.Bytes(), &got)))
	qt.Check(t, qt.DeepEquals(got.Changed, []string{path}))
}

func TestCheckJSONExitsZeroWhenClean(t *testing.T) {
	dir := t.TempDir()
	writeCheckFile(t, dir, "ok.json", formattedJSON)

	var out, errOut bytes.Buffer
	qt.Assert(t, qt.Equals(runCheck([]string{dir, "--json"}, &out, &errOut), 0))
	var got struct {
		Changed []string `json:"changed"`
	}
	qt.Assert(t, qt.IsNil(json.Unmarshal(out.Bytes(), &got)))
	qt.Check(t, qt.DeepEquals(got.Changed, []string{}))
}

func TestCheckRejectsUnknownFlags(t *testing.T) {
	dir := t.TempDir()
	writeCheckFile(t, dir, "ok.json", formattedJSON)

	var out, errOut bytes.Buffer
	qt.Check(t, qt.Equals(runCheck([]string{dir, "--dry-run"}, &out, &errOut), 2))
	qt.Check(t, qt.StringContains(errOut.String(), `unrecognized argument "--dry-run"`))
	errOut.Reset()
	qt.Check(t, qt.Equals(runCheck([]string{"--bogus"}, &out, &errOut), 2))
	qt.Check(t, qt.StringContains(errOut.String(), `unrecognized argument "--bogus"`))
	qt.Check(t, qt.Equals(out.String(), ""))
}
