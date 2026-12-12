// browsertypes generates the browser's response types and runtime shape
// checks from the Go structs the service encodes. Run it from the repository
// root: go run ./tools/browsertypes. The package test fails when the
// committed output is stale.
package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

const modulePath = "github.com/FireController-FireDevOps/FireController"

func main() {
	out, err := generate(".")
	if err != nil {
		fmt.Fprintln(os.Stderr, "browsertypes:", err)
		os.Exit(1)
	}
	if err := os.MkdirAll(filepath.Dir(output), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "browsertypes:", err)
		os.Exit(1)
	}
	if err := os.WriteFile(output, out, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "browsertypes:", err)
		os.Exit(1)
	}
}

// Type model. Kinds: string, int, number, bool, unknown, ref, array, map,
// param (a generic type parameter) and object (an inline struct).
type typ struct {
	kind     string
	ref      string
	args     []*typ
	elem     *typ
	fields   []field
	external string
}

type field struct {
	name     string
	t        *typ
	optional bool
	nullable bool
	override string
}

type decl struct {
	ts     string
	params []string
	fields []field
}

type typeSpec struct {
	spec    *ast.TypeSpec
	imports map[string]string
	pkg     string
}

type scope struct {
	pkg     string
	imports map[string]string
	params  map[string]*typ
}

type generator struct {
	root     string
	packages map[string]map[string]typeSpec
	byGo     map[string]root
	decls    map[string]*decl
	pending  []string
	usedExt  map[string]external
}

func generate(repo string) ([]byte, error) {
	g := &generator{root: repo, packages: map[string]map[string]typeSpec{}, byGo: map[string]root{}, decls: map[string]*decl{}, usedExt: map[string]external{}}
	seen := map[string]bool{}
	for _, r := range roots {
		key := r.Pkg + "." + r.Go
		if _, dup := g.byGo[key]; dup || seen[r.TS] {
			return nil, fmt.Errorf("duplicate root %s / %s", key, r.TS)
		}
		g.byGo[key], seen[r.TS] = r, true
	}
	for _, r := range roots {
		if err := g.declare(r); err != nil {
			return nil, err
		}
	}
	return g.emit()
}

func (g *generator) load(pkg string) (map[string]typeSpec, error) {
	if specs, ok := g.packages[pkg]; ok {
		return specs, nil
	}
	dir := filepath.Join(g.root, filepath.FromSlash(pkg))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	specs := map[string]typeSpec{}
	fset := token.NewFileSet()
	ctx := build.Default
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if ok, err := ctx.MatchFile(dir, name); err != nil || !ok {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		imports := map[string]string{}
		for _, spec := range file.Imports {
			path, _ := strconv.Unquote(spec.Path.Value)
			local := path[strings.LastIndex(path, "/")+1:]
			if spec.Name != nil {
				local = spec.Name.Name
			}
			imports[local] = path
		}
		for _, d := range file.Decls {
			gen, ok := d.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, s := range gen.Specs {
				spec := s.(*ast.TypeSpec)
				specs[spec.Name.Name] = typeSpec{spec: spec, imports: imports, pkg: pkg}
			}
		}
	}
	g.packages[pkg] = specs
	return specs, nil
}

func (g *generator) lookup(pkg, name string) (typeSpec, error) {
	specs, err := g.load(pkg)
	if err != nil {
		return typeSpec{}, err
	}
	spec, ok := specs[name]
	if !ok {
		return typeSpec{}, fmt.Errorf("type %s.%s not found", pkg, name)
	}
	return spec, nil
}

func (g *generator) declare(r root) error {
	spec, err := g.lookup(r.Pkg, r.Go)
	if err != nil {
		return err
	}
	st, ok := spec.spec.Type.(*ast.StructType)
	if !ok {
		return fmt.Errorf("%s.%s is not a struct", r.Pkg, r.Go)
	}
	d := &decl{ts: r.TS}
	sc := scope{pkg: spec.pkg, imports: spec.imports, params: map[string]*typ{}}
	if spec.spec.TypeParams != nil {
		for _, p := range spec.spec.TypeParams.List {
			for _, n := range p.Names {
				d.params = append(d.params, n.Name)
				sc.params[n.Name] = &typ{kind: "param", ref: n.Name}
			}
		}
	}
	fields, err := g.structFields(st, sc, r.Pkg+"."+r.Go)
	if err != nil {
		return err
	}
	used := map[string]bool{}
	for i := range fields {
		used[fields[i].name] = true
		if override, ok := r.Fields[fields[i].name]; ok {
			if strings.HasPrefix(override, "?") {
				fields[i].optional = true
				override = override[1:]
			}
			fields[i].override = override
		}
	}
	for name := range r.Fields {
		if !used[name] {
			return fmt.Errorf("%s override names missing field %q", r.TS, name)
		}
	}
	d.fields = fields
	g.decls[r.TS] = d
	return nil
}

// structFields follows encoding/json: untagged embedded structs promote their
// fields, shallower fields win, "-" and unexported fields are skipped.
func (g *generator) structFields(st *ast.StructType, sc scope, owner string) ([]field, error) {
	var promoted, direct []field
	for _, f := range st.Fields.List {
		name, opts, skip := jsonTag(f)
		if skip {
			continue
		}
		if len(f.Names) == 0 && name == "" {
			embedded, pointer := f.Type, false
			if star, ok := embedded.(*ast.StarExpr); ok {
				embedded, pointer = star.X, true
			}
			inner, innerScope, err := g.embeddedStruct(embedded, sc)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", owner, err)
			}
			fields, err := g.structFields(inner, innerScope, owner)
			if err != nil {
				return nil, err
			}
			for _, field := range fields {
				field.optional = field.optional || pointer
				promoted = append(promoted, field)
			}
			continue
		}
		goName := ""
		if len(f.Names) > 0 {
			goName = f.Names[0].Name
		} else {
			goName = typeName(f.Type)
		}
		if !ast.IsExported(goName) {
			continue
		}
		if name == "" {
			name = goName
		}
		t, pointer, err := g.resolve(f.Type, sc)
		if err != nil {
			return nil, fmt.Errorf("%s.%s: %w", owner, goName, err)
		}
		if opts["string"] {
			t = &typ{kind: "string"}
		}
		omit := opts["omitempty"] || opts["omitzero"]
		// omitempty never omits a non-pointer struct.
		optional := omit && (pointer || t.kind != "ref" && t.kind != "object" || opts["omitzero"])
		direct = append(direct, field{name: name, t: t, optional: optional, nullable: pointer && !omit})
	}
	var fields []field
	index := map[string]int{}
	for _, list := range [][]field{promoted, direct} {
		for _, f := range list {
			if i, ok := index[f.name]; ok {
				fields[i] = f
				continue
			}
			index[f.name] = len(fields)
			fields = append(fields, f)
		}
	}
	return fields, nil
}

func (g *generator) embeddedStruct(expr ast.Expr, sc scope) (*ast.StructType, scope, error) {
	pkg, name := sc.pkg, ""
	switch e := expr.(type) {
	case *ast.Ident:
		name = e.Name
	case *ast.SelectorExpr:
		path, ok := sc.imports[e.X.(*ast.Ident).Name]
		if !ok || !strings.HasPrefix(path, modulePath+"/") {
			return nil, sc, fmt.Errorf("embedded %s is outside this module", typeName(expr))
		}
		pkg, name = strings.TrimPrefix(path, modulePath+"/"), e.Sel.Name
	default:
		return nil, sc, fmt.Errorf("unsupported embedded type %T", expr)
	}
	spec, err := g.lookup(pkg, name)
	if err != nil {
		return nil, sc, err
	}
	st, ok := spec.spec.Type.(*ast.StructType)
	if !ok {
		return nil, sc, fmt.Errorf("embedded %s is not a struct", name)
	}
	return st, scope{pkg: spec.pkg, imports: spec.imports, params: map[string]*typ{}}, nil
}

func (g *generator) resolve(expr ast.Expr, sc scope) (*typ, bool, error) {
	switch e := expr.(type) {
	case *ast.StarExpr:
		t, _, err := g.resolve(e.X, sc)
		return t, true, err
	case *ast.Ident:
		if p, ok := sc.params[e.Name]; ok {
			return p, false, nil
		}
		if t := basic(e.Name); t != nil {
			return t, false, nil
		}
		t, err := g.named(sc.pkg, e.Name, nil)
		return t, false, err
	case *ast.SelectorExpr:
		path := sc.imports[e.X.(*ast.Ident).Name]
		switch path + "." + e.Sel.Name {
		case "encoding/json.RawMessage":
			return &typ{kind: "unknown"}, false, nil
		case "time.Time":
			return &typ{kind: "string"}, false, nil
		}
		if !strings.HasPrefix(path, modulePath+"/") {
			return nil, false, fmt.Errorf("unsupported type %s.%s", path, e.Sel.Name)
		}
		t, err := g.named(strings.TrimPrefix(path, modulePath+"/"), e.Sel.Name, nil)
		return t, false, err
	case *ast.ArrayType:
		if id, ok := e.Elt.(*ast.Ident); ok && id.Name == "byte" {
			return &typ{kind: "string"}, false, nil
		}
		elem, pointer, err := g.resolve(e.Elt, sc)
		if err != nil {
			return nil, false, err
		}
		if pointer {
			return nil, false, fmt.Errorf("slices of pointers are unsupported")
		}
		return &typ{kind: "array", elem: elem}, false, nil
	case *ast.MapType:
		elem, pointer, err := g.resolve(e.Value, sc)
		if err != nil || pointer {
			return nil, false, fmt.Errorf("unsupported map value: %v", err)
		}
		return &typ{kind: "map", elem: elem}, false, nil
	case *ast.InterfaceType:
		return &typ{kind: "unknown"}, false, nil
	case *ast.StructType:
		fields, err := g.structFields(e, sc, "inline struct")
		return &typ{kind: "object", fields: fields}, false, err
	case *ast.IndexExpr, *ast.IndexListExpr:
		var base ast.Expr
		var list []ast.Expr
		if ix, ok := e.(*ast.IndexExpr); ok {
			base, list = ix.X, []ast.Expr{ix.Index}
		} else {
			ixl := e.(*ast.IndexListExpr)
			base, list = ixl.X, ixl.Indices
		}
		id, ok := base.(*ast.Ident)
		if !ok {
			return nil, false, fmt.Errorf("unsupported generic base %T", base)
		}
		var args []*typ
		for _, a := range list {
			t, pointer, err := g.resolve(a, sc)
			if err != nil || pointer {
				return nil, false, fmt.Errorf("unsupported type argument: %v", err)
			}
			args = append(args, t)
		}
		t, err := g.named(sc.pkg, id.Name, args)
		return t, false, err
	}
	return nil, false, fmt.Errorf("unsupported type expression %T", expr)
}

func basic(name string) *typ {
	switch name {
	case "string":
		return &typ{kind: "string"}
	case "bool":
		return &typ{kind: "bool"}
	case "int", "int8", "int16", "int32", "int64", "uint", "uint8", "uint16", "uint32", "uint64":
		return &typ{kind: "int"}
	case "float32", "float64":
		return &typ{kind: "number"}
	case "any":
		return &typ{kind: "unknown"}
	}
	return nil
}

func (g *generator) named(pkg, name string, args []*typ) (*typ, error) {
	key := pkg + "." + name
	if r, ok := g.byGo[key]; ok {
		return &typ{kind: "ref", ref: r.TS, args: args}, nil
	}
	if ext, ok := externals[key]; ok {
		g.usedExt[ext.TS] = ext
		return &typ{kind: "unknown", external: ext.TS}, nil
	}
	spec, err := g.lookup(pkg, name)
	if err != nil {
		return nil, err
	}
	if _, ok := spec.spec.Type.(*ast.StructType); ok {
		return nil, fmt.Errorf("struct %s has no browser type; add it to tools/browsertypes/config.go", key)
	}
	t, pointer, err := g.resolve(spec.spec.Type, scope{pkg: spec.pkg, imports: spec.imports})
	if pointer {
		return nil, fmt.Errorf("pointer type alias %s is unsupported", key)
	}
	return t, err
}

func jsonTag(f *ast.Field) (string, map[string]bool, bool) {
	opts := map[string]bool{}
	if f.Tag == nil {
		return "", opts, false
	}
	raw, _ := strconv.Unquote(f.Tag.Value)
	tag, ok := reflect.StructTag(raw).Lookup("json")
	if !ok {
		return "", opts, false
	}
	if tag == "-" {
		return "", opts, true
	}
	parts := strings.Split(tag, ",")
	for _, p := range parts[1:] {
		opts[p] = true
	}
	return parts[0], opts, false
}

func typeName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	case *ast.StarExpr:
		return typeName(e.X)
	case *ast.IndexExpr:
		return typeName(e.X)
	case *ast.IndexListExpr:
		return typeName(e.X)
	}
	return ""
}

// Emission.

func (g *generator) emit() ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("// Code generated by go run ./tools/browsertypes; DO NOT EDIT.\n")
	b.WriteString("// Source: the Go structs listed in tools/browsertypes/config.go.\n\n")
	fmt.Fprintf(&b, "import type { %s } from '%s';\n", strings.Join(enumNames, ", "), enumsModule)
	var exts []string
	for name := range g.usedExt {
		exts = append(exts, name)
	}
	sort.Strings(exts)
	for _, name := range exts {
		fmt.Fprintf(&b, "import type { %s } from '%s';\n", name, g.usedExt[name].From)
	}
	b.WriteString("\n")
	for _, r := range roots {
		d := g.decls[r.TS]
		params := ""
		if len(d.params) > 0 {
			params = "<" + strings.Join(d.params, ", ") + ">"
		}
		fmt.Fprintf(&b, "export interface %s%s {\n", d.ts, params)
		for _, f := range d.fields {
			fmt.Fprintf(&b, "  %s%s: %s;\n", f.name, optionalMark(f), fieldTS(f))
		}
		b.WriteString("}\n\n")
	}

	// Runtime shapes: one per non-generic root and per generic instantiation.
	shapes := map[string][]field{}
	var order []string
	var queue []*typ
	for _, r := range roots {
		if d := g.decls[r.TS]; len(d.params) == 0 {
			queue = append(queue, &typ{kind: "ref", ref: r.TS})
		}
	}
	for len(queue) > 0 {
		t := queue[0]
		queue = queue[1:]
		key := tsType(t)
		if _, ok := shapes[key]; ok {
			continue
		}
		d := g.decls[t.ref]
		if len(d.params) != len(t.args) {
			return nil, fmt.Errorf("%s needs %d type arguments", t.ref, len(d.params))
		}
		subst := map[string]*typ{}
		for i, p := range d.params {
			subst[p] = t.args[i]
		}
		var fields []field
		for _, f := range d.fields {
			f.t = substitute(f.t, subst)
			fields = append(fields, f)
			collectRefs(f.t, &queue)
		}
		shapes[key] = fields
		order = append(order, key)
	}
	sort.Strings(order)
	b.WriteString("// Runtime shape checks: required fields and JSON types only. Unknown fields\n")
	b.WriteString("// are accepted. Field codes: ? optional, ~ nullable, s string, i safe integer,\n")
	b.WriteString("// n number, b boolean, u any value, @Name nested shape, []X array, {}X object map.\n")
	b.WriteString("export const apiShapes = {\n")
	for _, key := range order {
		fmt.Fprintf(&b, "  %s: {", quoteKey(key))
		for i, f := range shapes[key] {
			if i > 0 {
				b.WriteString(",")
			}
			code := shapeCode(f.t)
			if f.nullable {
				code = "~" + code
			}
			if f.optional {
				code = "?" + code
			}
			fmt.Fprintf(&b, " %s: '%s'", f.name, code)
		}
		b.WriteString(" },\n")
	}
	b.WriteString("} as const;\n\n")
	b.WriteString("export interface ApiShapeTypes {\n")
	for _, key := range order {
		fmt.Fprintf(&b, "  %s: %s;\n", quoteKey(key), key)
	}
	b.WriteString("}\n")
	return b.Bytes(), nil
}

func optionalMark(f field) string {
	if f.optional {
		return "?"
	}
	return ""
}

func fieldTS(f field) string {
	if f.override != "" {
		return f.override
	}
	t := tsType(f.t)
	if f.nullable {
		t += " | null"
	}
	return t
}

func tsType(t *typ) string {
	switch t.kind {
	case "string":
		return "string"
	case "int", "number":
		return "number"
	case "bool":
		return "boolean"
	case "unknown":
		if t.external != "" {
			return t.external
		}
		return "unknown"
	case "param":
		return t.ref
	case "ref":
		if len(t.args) == 0 {
			return t.ref
		}
		var args []string
		for _, a := range t.args {
			args = append(args, tsType(a))
		}
		return t.ref + "<" + strings.Join(args, ", ") + ">"
	case "array":
		return tsType(t.elem) + "[]"
	case "map":
		return "Record<string, " + tsType(t.elem) + ">"
	case "object":
		var parts []string
		for _, f := range t.fields {
			parts = append(parts, f.name+optionalMark(f)+": "+fieldTS(f))
		}
		return "{" + strings.Join(parts, "; ") + "}"
	}
	panic("unknown kind " + t.kind)
}

func shapeCode(t *typ) string {
	switch t.kind {
	case "string":
		return "s"
	case "int":
		return "i"
	case "number":
		return "n"
	case "bool":
		return "b"
	case "unknown", "object":
		// Inline objects are rare and stay with their hand-written check.
		return "u"
	case "ref":
		return "@" + tsType(t)
	case "array":
		return "[]" + shapeCode(t.elem)
	case "map":
		return "{}" + shapeCode(t.elem)
	}
	panic("unsubstituted " + t.kind)
}

func substitute(t *typ, subst map[string]*typ) *typ {
	switch t.kind {
	case "param":
		return subst[t.ref]
	case "array", "map":
		c := *t
		c.elem = substitute(t.elem, subst)
		return &c
	case "ref":
		c := *t
		c.args = nil
		for _, a := range t.args {
			c.args = append(c.args, substitute(a, subst))
		}
		return &c
	}
	return t
}

func collectRefs(t *typ, queue *[]*typ) {
	switch t.kind {
	case "ref":
		*queue = append(*queue, t)
	case "array", "map":
		collectRefs(t.elem, queue)
	}
}

func quoteKey(key string) string {
	if strings.ContainsAny(key, "<>, ") {
		return "'" + key + "'"
	}
	return key
}
