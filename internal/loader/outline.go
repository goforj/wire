// Copyright 2026 The Wire Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package loader

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"slices"
	"strconv"
	"time"
)

// readDeclarations retains imported types, method sets and initializers for
// checking local code. Only the local packages can contribute injector bodies.
func (l *customTypedGraphLoader) readDeclarations(n *sourcePackage) ([]*ast.File, error) {
	start := time.Now()
	m := n.meta
	names := metaFiles(m)
	files := make([]*ast.File, 0, len(names))
	for _, path := range names {
		before := time.Now()
		src, err := l.discovery.readSource(path)
		n.read += time.Since(before)
		if err != nil {
			return nil, err
		}
		if len(names) == 1 {
			src = outlineByteData(src)
		}
		file, err := parser.ParseFile(l.fset, path, src, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				fn.Body.List = nil
			}
		}
		files = append(files, file)
	}
	l.selectPublic(m, files)
	n.parse = time.Since(start) - n.read
	return files, nil
}

// pruneImports drops imports used only by omitted declarations. Dot imports
// may supply unqualified names and must remain in scope.
func (l *customTypedGraphLoader) pruneImports(m *packageMeta, f *ast.File) {
	needed := make(map[string]bool)
	ast.Inspect(f, func(n ast.Node) bool {
		if expr, ok := n.(*ast.SelectorExpr); ok {
			if id, ok := expr.X.(*ast.Ident); ok {
				needed[id.Name] = true
			}
		}
		return true
	})
	f.Imports = nil
	for _, decl := range f.Decls {
		g, ok := decl.(*ast.GenDecl)
		if !ok || g.Tok != token.IMPORT {
			continue
		}
		selected := g.Specs[:0]
		for _, s := range g.Specs {
			imp := s.(*ast.ImportSpec)
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			name := path
			if imp.Name != nil {
				name = imp.Name.Name
			} else if dep := l.meta[resolvedImportTarget(m, path)]; dep != nil {
				name = dep.Name
			}
			if name == "." || needed[name] {
				selected = append(selected, s)
				f.Imports = append(f.Imports, imp)
			}
		}
		g.Specs = selected
	}
	kept := f.Decls[:0]
	for _, decl := range f.Decls {
		if g, ok := decl.(*ast.GenDecl); ok && g.Tok == token.IMPORT && len(g.Specs) == 0 {
			continue
		}
		kept = append(kept, decl)
	}
	f.Decls = kept
}

// receiverName returns the local base type and whether it has type arguments.
// Box[T] can declare a method, but an alias of Box[int] cannot.
func receiverName(expr ast.Expr) (name string, indexed bool) {
	for {
		switch t := ast.Unparen(expr).(type) {
		case *ast.Ident:
			return t.Name, indexed
		case *ast.StarExpr:
			expr = t.X
		case *ast.IndexExpr:
			expr, indexed = t.X, true
		case *ast.IndexListExpr:
			expr, indexed = t.X, true
		default:
			return "", false
		}
	}
}

// selectPublic retains declarations reachable from exported package objects.
// A diagnostic retry also needs the named package's private declarations.
func (l *customTypedGraphLoader) selectPublic(m *packageMeta, files []*ast.File) {
	includePrivate := l.requiredSource[m.ImportPath]
	index := map[string][]ast.Node{}
	todo := []ast.Node{}
	seen := map[ast.Node]bool{}
	add := func(node ast.Node) {
		if !seen[node] {
			todo = append(todo, node)
			seen[node] = true
		}
	}
	catalog := func(name string, node ast.Node) {
		if name != "_" {
			index[name] = append(index[name], node)
			if includePrivate || ast.IsExported(name) {
				add(node)
			}
		}
	}
	for _, f := range files {
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				for _, sp := range d.Specs {
					switch v := sp.(type) {
					case *ast.ValueSpec:
						// Constants share iota and can inherit expressions
						// from earlier lines. Variables are independent.
						var node ast.Node = v
						if d.Tok == token.CONST {
							node = d
						}
						for _, id := range v.Names {
							catalog(id.Name, node)
						}
					case *ast.TypeSpec:
						catalog(v.Name.Name, v)
						// A reachable receiver needs its aliases too. Keeping
						// every private alias would pull in net's C bindings.
						if v.Assign.IsValid() && v.TypeParams == nil {
							if name, indexed := receiverName(v.Type); name != "" && !indexed {
								index[name] = append(index[name], v)
							}
						}
					}
				}
			case *ast.FuncDecl:
				if d.Recv == nil {
					catalog(d.Name.Name, decl)
					continue
				}
				if len(d.Recv.List) > 0 {
					if name, _ := receiverName(d.Recv.List[0].Type); name != "" {
						catalog(name, decl)
						continue
					}
				}
				add(decl)
			default:
				add(decl)
			}
		}
	}
	stack := make([]ast.Node, 0, 16)
	for i := 0; i < len(todo); i++ {
		ast.PreorderStack(todo[i], stack, func(n ast.Node, parents []ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok || len(parents) == 0 || !canReferencePackageName(id, parents[len(parents)-1]) {
				return true
			}
			// A receiver can have hundreds of methods. Follow each name once.
			decls := index[id.Name]
			delete(index, id.Name)
			for _, decl := range decls {
				add(decl)
			}
			return true
		})
	}
	for _, f := range files {
		pruneDeclarations(f, seen)
		l.pruneImports(m, f)
	}
}

// canReferencePackageName keeps a field, parameter or method name from
// pulling in an unrelated declaration. In "count count" only the type matters.
func canReferencePackageName(id *ast.Ident, parent ast.Node) bool {
	switch p := parent.(type) {
	case *ast.Field:
		return p.Type == id
	case *ast.FuncDecl:
		return false
	case *ast.SelectorExpr:
		return p.X == id
	}
	return true
}

// pruneDeclarations keeps functions and constant blocks as a unit. A type
// or variable block can mix public declarations with unrelated C bindings.
func pruneDeclarations(f *ast.File, seen map[ast.Node]bool) {
	unused := func(s ast.Spec) bool { return !seen[s] }
	f.Decls = slices.DeleteFunc(f.Decls, func(d ast.Decl) bool {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok == token.CONST {
			return !seen[d]
		}
		if g.Tok == token.IMPORT {
			return false
		}
		g.Specs = slices.DeleteFunc(g.Specs, unused)
		return len(g.Specs) == 0
	})
}

// outlineByteData skips large generated assets only for a single []byte
// variable with literal byte values. Array lengths and other initializers
// can affect types, so unrecognized source must go through the parser.
func outlineByteData(src []byte) []byte {
	if len(src) < 65536 || bytes.Contains(src, []byte("//go:")) || bytes.Contains(src, []byte("//line ")) || bytes.Contains(src, []byte("/*line ")) {
		return src
	}
	file := token.NewFileSet().AddFile("", -1, len(src))
	var s scanner.Scanner
	s.Init(file, src, func(token.Position, string) {}, 0)
	var start int
	for i, want := range []token.Token{token.PACKAGE, token.IDENT, token.SEMICOLON, token.VAR, token.IDENT, token.ASSIGN, token.LBRACK, token.RBRACK, token.IDENT, token.LBRACE} {
		pos, tok, name := s.Scan()
		if tok != want || i == 8 && name != "byte" || i == 4 && name == "byte" {
			return src
		}
		start = file.Offset(pos) + 1
	}
	if s.ErrorCount != 0 {
		return src
	}
	skip := func(i int) int {
		for i < len(src) {
			switch src[i] {
			case ' ', '\n', '\r', '\t':
				i++
			default:
				return i
			}
		}
		return i
	}
	hex := func(c byte) bool { return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F' }
	i := skip(start)
	for i+5 <= len(src) && src[i] == '0' && src[i+1] == 'x' && hex(src[i+2]) && hex(src[i+3]) && src[i+4] == ',' {
		i = skip(i + 5)
	}
	if i >= len(src) || src[i] != '}' || skip(i+1) != len(src) {
		return src
	}
	// The diagnostic loader may need the original bytes from this snapshot.
	return append(src[:start:start], src[i:]...)
}
