// Package arch fails the build when the dependency rule is broken.
//
//	internal/<context>/{domain,app,adapters/...}   internal/platform/<pkg>
//
// domain   -> stdlib, internal/platform, its own domain
// app      -> stdlib, internal/platform, its own domain/app, other contexts' app only
// adapters -> its own context, internal/platform, any third party; never another context's adapters
// platform -> stdlib and third parties; never a context
// domain and app never call time.Now and never import net/http, math/rand or a database driver.
package arch

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const module = "github.com/kwegofx/kwegofx"

var bannedInCore = []string{"net/http", "math/rand", "database/sql", "github.com/jackc/", "github.com/lib/pq"}

// check returns the violations for one file. pkgPath is the file's package
// import path (without the module prefix), e.g. "internal/ledger/domain".
func check(pkgPath string, f *ast.File) []string {
	parts := strings.Split(pkgPath, "/")
	if len(parts) < 3 || parts[0] != "internal" {
		return nil
	}
	ctx, layer := parts[1], parts[2]
	var out []string
	bad := func(format string, a ...any) { out = append(out, pkgPath+": "+fmt.Sprintf(format, a...)) }

	for _, imp := range f.Imports {
		path, _ := strconv.Unquote(imp.Path.Value)
		std := !strings.Contains(strings.SplitN(path, "/", 2)[0], ".")
		own := strings.HasPrefix(path, module+"/")
		rel := strings.TrimPrefix(path, module+"/")

		if ctx == "platform" {
			if own && strings.HasPrefix(rel, "internal/") && !strings.HasPrefix(rel, "internal/platform/") {
				bad("platform must not import a context (%s)", path)
			}
			continue
		}
		if layer == "domain" || layer == "app" {
			for _, b := range bannedInCore {
				if path == b || (strings.HasSuffix(b, "/") && strings.HasPrefix(path, b)) {
					bad("%s may not import %s", layer, path)
				}
			}
		}
		domainMayImport := std || (own && (strings.HasPrefix(rel, "internal/platform/") || strings.HasPrefix(rel, "internal/"+ctx+"/domain")))
		if layer == "domain" && !domainMayImport {
			bad("domain may import only stdlib, platform and its own domain (%s)", path)
		}
		if own && strings.HasPrefix(rel, "internal/") {
			rp := strings.Split(rel, "/")
			if len(rp) >= 3 && rp[1] != "platform" && rp[1] != ctx {
				// another context: only its app package is public
				if rp[2] != "app" {
					bad("may import another context only through its app package (%s)", path)
				}
				if layer == "adapters" && rp[2] == "adapters" {
					bad("adapters must not import another context's adapters (%s)", path)
				}
			}
			if len(rp) >= 3 && rp[1] == ctx && layer != "adapters" && rp[2] == "adapters" {
				bad("%s must not import its own adapters (%s)", layer, path)
			}
		}
	}
	if layer == "domain" || layer == "app" {
		ast.Inspect(f, func(n ast.Node) bool {
			if s, ok := n.(*ast.SelectorExpr); ok && s.Sel.Name == "Now" {
				if x, ok := s.X.(*ast.Ident); ok && x.Name == "time" {
					bad("%s must not call time.Now; inject a clock", layer)
				}
			}
			return true
		})
	}
	return out
}

func TestDependencyRule(t *testing.T) {
	root := filepath.Join("..", "..", "internal")
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return err
		}
		f, err := parser.ParseFile(fset, p, nil, parser.ImportsOnly|parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		// ImportsOnly skips bodies; re-parse fully only for core layers (time.Now check).
		rel, _ := filepath.Rel(filepath.Join("..", ".."), filepath.Dir(p))
		pkg := filepath.ToSlash(rel)
		if strings.Contains(pkg, "/domain") || strings.Contains(pkg, "/app") {
			if f, err = parser.ParseFile(fset, p, nil, 0); err != nil {
				return err
			}
		}
		for _, v := range check(pkg, f) {
			t.Error(v)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The rule is only worth having if it can fail: prove it catches each breach.
func TestRuleCatchesViolations(t *testing.T) {
	cases := []struct{ name, pkg, src string }{
		{"domain imports third party", "internal/ledger/domain", `package d; import _ "github.com/jackc/pgx/v5"`},
		{"domain imports adapters", "internal/ledger/domain", `package d; import _ "` + module + `/internal/ledger/adapters/postgres"`},
		{"domain calls time.Now", "internal/ledger/domain", `package d; import "time"; var _ = time.Now`},
		{"app imports net/http", "internal/ledger/app", `package a; import _ "net/http"`},
		{"app imports its adapters", "internal/ledger/app", `package a; import _ "` + module + `/internal/ledger/adapters/postgres"`},
		{"app imports other context domain", "internal/payout/app", `package a; import _ "` + module + `/internal/ledger/domain"`},
		{"adapter imports other adapter", "internal/payout/adapters/pg", `package a; import _ "` + module + `/internal/ledger/adapters/postgres"`},
		{"platform imports a context", "internal/platform/money", `package m; import _ "` + module + `/internal/ledger/app"`},
	}
	for _, tc := range cases {
		f, err := parser.ParseFile(token.NewFileSet(), "x.go", tc.src, 0)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(check(tc.pkg, f)) == 0 {
			t.Errorf("%s: violation not detected", tc.name)
		}
	}
	ok, _ := parser.ParseFile(token.NewFileSet(), "x.go", `package a; import _ "`+module+`/internal/ledger/app"; import _ "`+module+`/internal/platform/money"`, 0)
	if v := check("internal/payout/app", ok); len(v) != 0 {
		t.Errorf("legal imports flagged: %v", v)
	}
}
