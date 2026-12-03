package tests

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Spec 0.107.0 (bs-009 "TLS" and "Outbound HTTPS"):
//
//   - every listener that serves TLS uses the same settings, so only
//     internal/tlspolicy builds a server *tls.Config, and no other code wraps a
//     listener in TLS or serves TLS from certificate files;
//   - an HTTPS client never removes the library's post-quantum hybrid group
//     (no CurvePreferences outside internal/tlspolicy) and never sets a
//     minimum TLS version below the library default of TLS 1.2.
//
// The test reads the non-test Go files of internal/ and cmd/.
func TestTLSConfig0107_OnePolicyForListenersAndClients(t *testing.T) {
	root := repoRoot(t)
	var violations []string
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			if strings.HasPrefix(rel, "internal/tlspolicy/") {
				return nil
			}
			violations = append(violations, tlsViolations0107(t, path, rel)...)
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	if len(violations) > 0 {
		t.Fatalf("TLS settings outside internal/tlspolicy (bs-009 \"TLS\", \"Outbound HTTPS\"):\n  %s",
			strings.Join(violations, "\n  "))
	}
}

// tlsViolations0107 lists the TLS rule violations of one file.
func tlsViolations0107(t *testing.T, path, rel string) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", rel, err)
	}
	tlsName := tlsImportName0107(file)
	var out []string
	report := func(n ast.Node, what string) {
		out = append(out, rel+":"+strconv.Itoa(fset.Position(n.Pos()).Line)+": "+what)
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CompositeLit:
			if tlsName != "" && isSelector0107(node.Type, tlsName, "Config") {
				checkConfigLiteral0107(node, tlsName, report)
			}
		case *ast.AssignStmt:
			checkConfigAssign0107(node, tlsName, report)
		case *ast.CallExpr:
			checkServeCall0107(node, tlsName, report)
		}
		return true
	})
	return out
}

// checkConfigLiteral0107 checks the fields of a tls.Config literal.
func checkConfigLiteral0107(lit *ast.CompositeLit, tlsName string, report func(ast.Node, string)) {
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok {
			continue
		}
		switch key.Name {
		case "Certificates", "GetCertificate", "GetConfigForClient":
			report(kv, "a server tls.Config ("+key.Name+") is built outside internal/tlspolicy")
		case "CurvePreferences":
			report(kv, "CurvePreferences can remove the post-quantum hybrid group")
		case "MinVersion":
			if isLowTLSVersion0107(kv.Value, tlsName) {
				report(kv, "MinVersion is below the library default (TLS 1.2)")
			}
		}
	}
}

// checkConfigAssign0107 checks assignments to the fields of a tls.Config.
func checkConfigAssign0107(assign *ast.AssignStmt, tlsName string, report func(ast.Node, string)) {
	for i, lhs := range assign.Lhs {
		sel, ok := lhs.(*ast.SelectorExpr)
		if !ok {
			continue
		}
		switch sel.Sel.Name {
		case "Certificates", "GetCertificate", "GetConfigForClient":
			// The same fields as in checkConfigLiteral0107: a config built
			// empty and filled field by field is still a server config.
			report(sel, "a server tls.Config ("+sel.Sel.Name+") is built outside internal/tlspolicy")
		case "CurvePreferences":
			report(sel, "CurvePreferences can remove the post-quantum hybrid group")
		case "MinVersion":
			if i < len(assign.Rhs) && isLowTLSVersion0107(assign.Rhs[i], tlsName) {
				report(sel, "MinVersion is below the library default (TLS 1.2)")
			}
		}
	}
}

// checkServeCall0107 checks the calls that serve TLS.
func checkServeCall0107(call *ast.CallExpr, tlsName string, report func(ast.Node, string)) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return
	}
	switch {
	case tlsName != "" && (isSelector0107(sel, tlsName, "NewListener") || isSelector0107(sel, tlsName, "Listen")):
		report(call, "a listener is wrapped in TLS outside internal/tlspolicy")
	case sel.Sel.Name == "ListenAndServeTLS":
		report(call, "ListenAndServeTLS serves TLS without the tlspolicy config")
	case sel.Sel.Name == "ServeTLS":
		// ServeTLS(ln, "", "") serves server.TLSConfig, which only tlspolicy
		// builds; certificate files here would use the library default config.
		if len(call.Args) != 3 || !isEmptyString0107(call.Args[1]) || !isEmptyString0107(call.Args[2]) {
			report(call, "ServeTLS with certificate files serves the library default TLS config")
		}
	}
}

func tlsImportName0107(file *ast.File) string {
	for _, imp := range file.Imports {
		if imp.Path.Value != `"crypto/tls"` {
			continue
		}
		if imp.Name != nil {
			return imp.Name.Name
		}
		return "tls"
	}
	return ""
}

func isSelector0107(expr ast.Expr, pkg, name string) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == pkg
}

func isLowTLSVersion0107(expr ast.Expr, tlsName string) bool {
	for _, name := range []string{"VersionSSL30", "VersionTLS10", "VersionTLS11"} {
		if tlsName != "" && isSelector0107(expr, tlsName, name) {
			return true
		}
	}
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.INT {
		return false
	}
	v, err := strconv.ParseUint(lit.Value, 0, 16)
	return err == nil && v != 0 && v < 0x0303
}

func isEmptyString0107(expr ast.Expr) bool {
	lit, ok := expr.(*ast.BasicLit)
	return ok && lit.Kind == token.STRING && (lit.Value == `""` || lit.Value == "``")
}

// TestTLSConfig0107_GuardCatchesFieldAssignments checks the guard itself: a
// server config built empty and then filled field by field is reported, as a
// literal with the same fields is.
func TestTLSConfig0107_GuardCatchesFieldAssignments(t *testing.T) {
	src := `package x

import "crypto/tls"

func build(cert tls.Certificate) *tls.Config {
	cfg := &tls.Config{}
	cfg.Certificates = []tls.Certificate{cert}
	cfg.GetCertificate = nil
	cfg.GetConfigForClient = nil
	cfg.MinVersion = tls.VersionTLS10
	return cfg
}
`
	path := filepath.Join(t.TempDir(), "x.go")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	got := tlsViolations0107(t, path, "x.go")
	want := []string{
		"x.go:7: a server tls.Config (Certificates) is built outside internal/tlspolicy",
		"x.go:8: a server tls.Config (GetCertificate) is built outside internal/tlspolicy",
		"x.go:9: a server tls.Config (GetConfigForClient) is built outside internal/tlspolicy",
		"x.go:10: MinVersion is below the library default (TLS 1.2)",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("violations:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
