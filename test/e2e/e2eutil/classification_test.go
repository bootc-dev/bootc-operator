// SPDX-License-Identifier: Apache-2.0

package e2eutil

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
)

// e2eTestGlob matches the e2e suite's test files, relative to this
// package's directory.
const e2eTestGlob = "../*_test.go"

// Names of the functions of this package that declare a class.
const (
	helperParallelSafe = "ParallelSafe"
	helperDisruptive   = "Disruptive"
	helperExclusive    = "Exclusive"
)

// classHelpers are the functions of this package that declare a class.
var classHelpers = []string{helperParallelSafe, helperDisruptive, helperExclusive}

// unclassifiedTests lists the e2e test functions that may omit a class,
// with the reason. They run in every lane. Everything else must call a
// class helper, so that a new test cannot end up serial, or in every
// lane, by accident.
var unclassifiedTests = map[string]string{
	"TestReleasedControllerArgs":        "needs no cluster",
	"TestEffectivePullSecretNamespaces": "needs no cluster",
	"TestSoftReboot":                    "not classified yet",
}

// TestE2ETestsDeclareClass checks that every test in the e2e suite
// calls ParallelSafe, Disruptive or Exclusive, apart from the ones
// listed in unclassifiedTests.
func TestE2ETestsDeclareClass(t *testing.T) {
	g := NewWithT(t)

	paths, err := filepath.Glob(e2eTestGlob)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(paths).NotTo(BeEmpty(), "no e2e test files match %s", e2eTestGlob)

	tests := map[string]testInfo{}
	fset := token.NewFileSet()
	for _, path := range paths {
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		g.Expect(err).NotTo(HaveOccurred())
		for name, info := range inspectTests(file) {
			tests[name] = info
		}
	}

	for name, info := range tests {
		_, exempt := unclassifiedTests[name]
		switch {
		case exempt && info.declaresClass:
			t.Errorf("%s declares a class: remove it from unclassifiedTests", name)
		case exempt:
		case !info.declaresClass:
			t.Errorf(
				"%s declares no class: call e2eutil.ParallelSafe, Disruptive "+
					"or Exclusive, or list it in unclassifiedTests if it needs "+
					"no cluster",
				name,
			)
		case info.callsParallel:
			t.Errorf(
				"%s calls Parallel() itself: use e2eutil.ParallelSafe, so "+
					"that its class says how it runs",
				name,
			)
		}
	}
	for name := range unclassifiedTests {
		if _, found := tests[name]; !found {
			t.Errorf("%s no longer exists: remove it from unclassifiedTests", name)
		}
	}
}

// testInfo says what a top-level e2e test function does about its class.
type testInfo struct {
	// declaresClass is set if it calls one of classHelpers.
	declaresClass bool
	// callsParallel is set if it calls t.Parallel() directly.
	callsParallel bool
}

// inspectTests returns the top-level Test functions in file. Calls made
// inside closures such as subtests are ignored: they do not decide how
// the test itself is scheduled.
func inspectTests(file *ast.File) map[string]testInfo {
	tests := map[string]testInfo{}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Body == nil ||
			!strings.HasPrefix(fn.Name.Name, "Test") {
			continue
		}
		var info testInfo
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if _, ok := n.(*ast.FuncLit); ok {
				return false
			}
			switch on, name := calledSelector(n); {
			case on == "e2eutil" && slices.Contains(classHelpers, name):
				info.declaresClass = true
			case on != "" && name == "Parallel":
				info.callsParallel = true
			}
			return true
		})
		tests[fn.Name.Name] = info
	}
	return tests
}

// calledSelector returns ("e2eutil", "ParallelSafe") for a call such as
// e2eutil.ParallelSafe(t), and empty strings if n is not a call of that
// form.
func calledSelector(n ast.Node) (on, name string) {
	call, ok := n.(*ast.CallExpr)
	if !ok {
		return "", ""
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", ""
	}
	ident, ok := sel.X.(*ast.Ident)
	if !ok {
		return "", ""
	}
	return ident.Name, sel.Sel.Name
}
