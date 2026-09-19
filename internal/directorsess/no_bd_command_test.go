package directorsess

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// bdCommandInvocation matches a bare `bd <subcommand>` command invocation, e.g.
// "bd create" or "bd prime". It intentionally does not match unrelated uses of
// the two letters "bd" such as the legacy config key "bd.path" or the legacy
// DB column name "bd_card_id", which have no trailing space+word.
var bdCommandInvocation = regexp.MustCompile(`\bbd\s+[a-z]`)

// legacyBDCommandExceptions lists the repo-relative file paths allowed to
// contain a bare bd command invocation. Only the deliberate hook-migration
// constant in internal/projecthook (which recognizes the retired `bd prime`
// hook command so it can be migrated away from) is exempt.
var legacyBDCommandExceptions = map[string]bool{
	"internal/projecthook/hook.go": true,
}

// TestNoGoEmbeddedBareBDCommand fails if any Go-embedded string literal in the
// repo (outside _test.go files) contains a bare `bd <subcommand>` invocation
// of the retired bd tracker CLI. Agent-facing prompt strings must direct
// agents at the bdd CLI instead; this guard exists because a prior sweep of
// prompts/ and docs (orcha-kr0w6) missed exactly this class of string, since
// it lives in Go source rather than under prompts/.
func TestNoGoEmbeddedBareBDCommand(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("could not resolve test file path via runtime.Caller")
	}
	// thisFile is .../internal/directorsess/no_bd_command_test.go; repo root
	// is two levels up.
	repoRoot := filepath.Dir(filepath.Dir(filepath.Dir(thisFile)))

	for _, dir := range []string{"internal", "cmd"} {
		root := filepath.Join(repoRoot, dir)
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			if filepath.Ext(path) != ".go" {
				return nil
			}
			if strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(repoRoot, path)
			if err != nil {
				return err
			}
			if legacyBDCommandExceptions[filepath.ToSlash(rel)] {
				return nil
			}

			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(f, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				v, unquoteErr := strconv.Unquote(lit.Value)
				if unquoteErr != nil {
					v = lit.Value
				}
				if bdCommandInvocation.MatchString(v) {
					t.Errorf("%s:%d: Go string literal contains a bare `bd <subcommand>` invocation of the retired bd tracker CLI: %q",
						rel, fset.Position(lit.Pos()).Line, v)
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}
}
