package provider

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Every SQL text in the provider packages that names a payment id (payment_id, or 'paymentId' in a
// logged request) also names tenant_id, so a lookup by an id a caller sends reads that caller's rows
// only. A text that needs no tenant is listed here with the reason; a new one fails until decided.
func TestEverySQLByPaymentIDNamesTheTenant(t *testing.T) {
	noTenant := map[string]string{
		"logger.go SET response = $1":                      "updates the row its log id names",
		"logger.go AND (payment_id = $%d OR request::text": "appended to SearchLogs, whose query opens with tenant_id = $1",
		"provider.go SET payment_id = $2::text":            "updates the callbacks row its token hash names",
		"payment_operation.go payment_operations":          "payment_id there is a payments row id, handed out only by the tenant-scoped payments lookup",
		"payment_store.go payment_events":                  "updates a payments row by its id and records the event under that id",
	}

	dirs := []string{"."}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}

	fset := token.NewFileSet()
	walked := 0
	for _, dir := range dirs {
		files, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		for _, f := range files {
			name := f.Name()
			if f.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			path := filepath.Join(dir, name)
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}
			ast.Inspect(file, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				sql, err := strconv.Unquote(lit.Value)
				// A placeholder marks SQL; a map key or log field named payment_id has none.
				if err != nil || !strings.Contains(sql, "$") || (!strings.Contains(sql, "payment_id") && !strings.Contains(sql, "'paymentId'")) {
					return true
				}
				walked++
				if strings.Contains(sql, "tenant_id") {
					return true
				}
				for key := range noTenant {
					listedFile, snippet, _ := strings.Cut(key, " ")
					if name == listedFile && strings.Contains(sql, snippet) {
						return true
					}
				}
				t.Errorf("%s: SQL names a payment id but not tenant_id:\n%s", fset.Position(lit.Pos()), strings.TrimSpace(sql))
				return true
			})
		}
	}
	t.Logf("walked %d SQL texts naming a payment id", walked)
	if walked < 19 {
		t.Fatalf("walked %d SQL texts naming a payment id, want at least 19; the walk no longer sees the packages", walked)
	}
}
