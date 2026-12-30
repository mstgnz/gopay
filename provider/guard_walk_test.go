package provider

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strings"
	"testing"
)

// Every service function that asks a provider to move money first takes the lock for it: a cancel or
// refund through beginOperation and finishOperation, a charge through the payments row of open.
func TestEveryMoneyMovingCallIsGuarded(t *testing.T) {
	guards := map[string][]string{
		"CancelPayment":       {"beginOperation", "finishOperation"},
		"RefundPayment":       {"beginOperation", "finishOperation"},
		"CancelHostedPayment": {"beginOperation", "finishOperation"},
		"RefundHostedItem":    {"beginOperation", "finishOperation"},
		"CreatePayment":       {"open"},
		"Create3DPayment":     {"open"},
		"PayWithSavedCard":    {"open"},

		"Create3DPaymentWithSavedCard": {"open"},
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	fset := token.NewFileSet()
	seen := map[string]bool{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			var calls []string
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
						calls = append(calls, sel.Sel.Name)
					}
				}
				return true
			})
			for i, called := range calls {
				for _, guard := range guards[called] {
					seen[called] = true
					at := slices.Index(calls, guard)
					if at < 0 || (guard != "finishOperation" && at > i) {
						t.Errorf("%s: %s calls %s without %s before it", name, fn.Name.Name, called, guard)
					}
				}
			}
		}
	}
	for call := range guards {
		if !seen[call] {
			t.Errorf("no service calls %s; the walk no longer sees it", call)
		}
	}
}
