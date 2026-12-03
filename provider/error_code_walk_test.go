package provider

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"strings"
	"testing"
)

// Every LogError call in the package must record PROVIDER_UNREACHABLE when the provider was never
// reached, so its code goes through providerErrorCode or logErrorCode. A site that logs a failure
// with no provider call behind it is listed here with the reason.
func TestEveryLogErrorSiteNamesAnUnreachableProvider(t *testing.T) {
	noProviderCall := map[string]string{
		`service.go "PAYMENT_RECORD_ERROR"`: "the payments row was not written, so the provider was not called",
		`service.go "WEBHOOK_ERROR"`:        "an incoming webhook, GoPay calls no provider",
		`operation_guard.go code`:           "a cancel or refund the guard refused before any provider call",
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	fset := token.NewFileSet()
	walked := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "LogError" || len(call.Args) != 5 {
				return true
			}
			walked++
			code := call.Args[2]
			if inner, ok := code.(*ast.CallExpr); ok {
				if fn, ok := inner.Fun.(*ast.Ident); ok && (fn.Name == "providerErrorCode" || fn.Name == "logErrorCode") {
					return true
				}
			}
			if _, listed := noProviderCall[name+" "+types.ExprString(code)]; !listed {
				t.Errorf("%s: LogError code %s does not go through providerErrorCode", fset.Position(call.Pos()), types.ExprString(code))
			}
			return true
		})
	}
	// 9 in service.go and one each in card_service.go, operation_log.go and operation_guard.go.
	if walked < 12 {
		t.Fatalf("walked %d LogError calls, want at least 12; the walk no longer sees the package", walked)
	}
}
