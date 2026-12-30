package v1

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"testing"

	"github.com/mstgnz/gopay/provider"
)

// Every provider the API serves runs the shared contract scenarios (providertest.RunContract), or is
// listed here with the reason it does not yet.
func TestEveryServedProviderRunsTheSharedContract(t *testing.T) {
	notYet := map[string]string{
		"akbank":  "3D completion and status are not written",
		"ziraat":  "its status query is not written",
		"iyzico":  "not an active provider",
		"ozanpay": "not an active provider",
		"papara":  "not an active provider",
		"payten":  "not an active provider",
		"paytr":   "not an active provider",
		"payu":    "not an active provider",
		"stripe":  "not an active provider",
	}

	covered := 0
	for _, name := range provider.GetAvailableProviders() {
		runs := runsSharedContract(t, name)
		_, listed := notYet[name]
		switch {
		case runs && listed:
			t.Errorf("%s runs the shared contract; take it off the list", name)
		case !runs && !listed:
			t.Errorf("%s does not run the shared contract", name)
		case runs:
			covered++
		}
		delete(notYet, name)
	}
	for name := range notYet {
		t.Errorf("%s is listed but not served", name)
	}
	if covered < 3 {
		t.Errorf("%d providers run the shared contract, want at least paycell, nkolay and yapikredi", covered)
	}
}

// runsSharedContract looks for a providertest.RunContract call in the adapter's own tests.
func runsSharedContract(t *testing.T, name string) bool {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", "..", "provider", name, "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, path := range files {
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "RunContract" {
					found = true
				}
			}
			return !found
		})
	}
	return found
}
