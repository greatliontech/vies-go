// viesgen generates gen_types.go and gen_api.go at the repository root
// from the vendored VIES Swagger 2.0 definition
// (specs/swagger_publicVAT.yaml).
//
// The VIES contract is three operations and a handful of flat schemas, so
// this is a deliberately small, single-pass generator rather than the
// loader/ir/lower/emit pipeline used by the larger greatliontech SDK
// generators: the swagger subset it understands is exactly the subset the
// vendored file uses, and unsupported constructs fail generation loudly
// instead of being silently skipped.
//
// Run via `task gen` or `go generate ./...`.
package main

import (
	"bytes"
	"fmt"
	"go/format"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

func main() {
	files, err := generate("specs/swagger_publicVAT.yaml")
	if err != nil {
		fmt.Fprintln(os.Stderr, "viesgen:", err)
		os.Exit(1)
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := os.WriteFile(name, files[name], 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "viesgen:", err)
			os.Exit(1)
		}
		fmt.Println("wrote", name)
	}
}

// generate parses the swagger file and renders every generated file as
// gofmt-formatted source, keyed by file name.
func generate(specPath string) (map[string][]byte, error) {
	raw, err := os.ReadFile(specPath)
	if err != nil {
		return nil, err
	}
	var doc swaggerDoc
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", specPath, err)
	}
	if doc.Swagger != "2.0" {
		return nil, fmt.Errorf("%s: swagger version %q, generator understands 2.0", specPath, doc.Swagger)
	}
	// The header names the spec by its repo-relative location regardless
	// of the working directory generate was called from.
	g := &generator{doc: &doc, spec: "specs/" + filepath.Base(specPath)}
	files := map[string][]byte{}
	for name, render := range map[string]func() ([]byte, error){
		"gen_types.go": g.renderTypes,
		"gen_api.go":   g.renderAPI,
	} {
		src, err := render()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		formatted, err := format.Source(src)
		if err != nil {
			return nil, fmt.Errorf("%s: gofmt: %w\n%s", name, err, src)
		}
		files[name] = formatted
	}
	return files, nil
}

// --- swagger 2.0 subset ---

// orderedMap preserves the YAML mapping order, which fixes the order of
// generated declarations to the order of the vendored spec.
type orderedMap[V any] struct {
	keys []string
	vals map[string]V
}

func (o *orderedMap[V]) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: expected mapping", n.Line)
	}
	o.vals = make(map[string]V, len(n.Content)/2)
	for i := 0; i+1 < len(n.Content); i += 2 {
		var k string
		if err := n.Content[i].Decode(&k); err != nil {
			return err
		}
		var v V
		if err := n.Content[i+1].Decode(&v); err != nil {
			return err
		}
		o.keys = append(o.keys, k)
		o.vals[k] = v
	}
	return nil
}

type swaggerDoc struct {
	Swagger string
	Info    struct {
		Title       string
		Description string
		Version     string
	}
	Paths       orderedMap[pathItem]
	Definitions orderedMap[*schemaNode]
}

type pathItem struct {
	Get  *operation
	Post *operation
}

type operation struct {
	Summary     string
	OperationID string `yaml:"operationId"`
	Parameters  []param
	Responses   map[string]response
}

type param struct {
	Name     string
	In       string
	Required bool
	Schema   *schemaNode
}

type response struct {
	Description string
	Schema      *schemaNode
}

type schemaNode struct {
	Ref         string `yaml:"$ref"`
	Type        string
	Format      string
	Description string
	Enum        []string
	Properties  *orderedMap[*schemaNode]
	Items       *schemaNode
}

// --- naming ---

// initialisms are word units kept fully upper-case in Go identifiers.
var initialisms = map[string]string{
	"vat": "VAT", "vow": "VOW", "id": "ID", "url": "URL", "api": "API",
}

// goName converts a spec identifier (camelCase, SNAKE_CASE, or spaced
// words) to an exported Go identifier, applying the initialism table.
func goName(s string) string {
	var words []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			words = append(words, cur.String())
			cur.Reset()
		}
	}
	for i, r := range s {
		switch {
		case r == '_' || r == ' ' || r == '-':
			flush()
		case r >= 'A' && r <= 'Z' && i > 0 && !lastUpper(s, i):
			flush()
			cur.WriteRune(r)
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	var b strings.Builder
	for _, w := range words {
		lw := strings.ToLower(w)
		if init, ok := initialisms[lw]; ok {
			b.WriteString(init)
			continue
		}
		b.WriteString(strings.ToUpper(lw[:1]) + lw[1:])
	}
	return b.String()
}

func lastUpper(s string, i int) bool {
	r := s[i-1]
	return r >= 'A' && r <= 'Z'
}

// --- type rendering ---

type generator struct {
	doc      *swaggerDoc
	spec     string
	usesTime bool
	usesJSON bool
}

func (g *generator) header(buf *bytes.Buffer) {
	fmt.Fprintf(buf, "// Code generated by viesgen from %s; DO NOT EDIT.\n\n", g.spec)
}

// goType resolves a schema to a Go type expression. parent and prop name
// inline enum types; extra declarations they require are appended to decls.
func (g *generator) goType(s *schemaNode, parent, prop string, decls *bytes.Buffer) (string, error) {
	switch {
	case s == nil:
		return "", fmt.Errorf("%s.%s: missing schema", parent, prop)
	case s.Ref != "":
		name, ok := strings.CutPrefix(s.Ref, "#/definitions/")
		if !ok {
			return "", fmt.Errorf("%s.%s: unsupported $ref %q", parent, prop, s.Ref)
		}
		return goName(name), nil
	case len(s.Enum) > 0 && s.Type == "string":
		// Inline enum: named after parent type + property.
		name := goName(parent) + goName(prop)
		g.renderEnum(decls, name, s)
		return name, nil
	case s.Type == "string" && s.Format == "date-time":
		g.usesTime = true
		return "time.Time", nil
	case s.Type == "string":
		return "string", nil
	case s.Type == "boolean":
		return "bool", nil
	case s.Type == "integer":
		return "int64", nil
	case s.Type == "number":
		return "float64", nil
	case s.Type == "array":
		elem, err := g.goType(s.Items, parent, prop, decls)
		if err != nil {
			return "", err
		}
		return "[]" + elem, nil
	case s.Type == "object":
		var b strings.Builder
		b.WriteString("struct {\n")
		if err := g.renderFields(&b, s, parent+goName(prop), decls); err != nil {
			return "", err
		}
		b.WriteString("}")
		return b.String(), nil
	}
	return "", fmt.Errorf("%s.%s: unsupported schema (type %q)", parent, prop, s.Type)
}

func (g *generator) renderFields(b *strings.Builder, s *schemaNode, parent string, decls *bytes.Buffer) error {
	if s.Properties == nil {
		return fmt.Errorf("%s: object without properties", parent)
	}
	for _, prop := range s.Properties.keys {
		ps := s.Properties.vals[prop]
		typ, err := g.goType(ps, parent, prop, decls)
		if err != nil {
			return err
		}
		if ps.Description != "" {
			fmt.Fprintf(b, "// %s %s\n", goName(prop), lowerFirst(ps.Description))
		}
		tag := prop
		if typ == "string" || (len(ps.Enum) > 0 && ps.Type == "string") {
			tag += ",omitempty"
		}
		fmt.Fprintf(b, "%s %s `json:%q`\n", goName(prop), typ, tag)
	}
	return nil
}

func (g *generator) renderEnum(buf *bytes.Buffer, name string, s *schemaNode) {
	if s.Description != "" {
		fmt.Fprintf(buf, "// %s %s\n", name, lowerFirst(s.Description))
	}
	fmt.Fprintf(buf, "type %s string\n\n", name)
	fmt.Fprintf(buf, "// %s values defined by the spec.\nconst (\n", name)
	for _, v := range s.Enum {
		fmt.Fprintf(buf, "%s%s %s = %q\n", name, goName(v), name, v)
	}
	fmt.Fprintf(buf, ")\n\n")
}

func (g *generator) renderTypes() ([]byte, error) {
	var buf bytes.Buffer
	g.header(&buf)
	buf.WriteString("package vies\n\n")

	g.usesTime = false
	var body bytes.Buffer
	for _, name := range g.doc.Definitions.keys {
		s := g.doc.Definitions.vals[name]
		goname := goName(name)
		var inline bytes.Buffer
		switch {
		case len(s.Enum) > 0 && s.Type == "string":
			g.renderEnum(&body, goname, s)
		case s.Type == "array":
			elem, err := g.goType(s.Items, goname, "Item", &inline)
			if err != nil {
				return nil, err
			}
			if s.Description != "" {
				fmt.Fprintf(&body, "// %s %s\n", goname, lowerFirst(s.Description))
			}
			fmt.Fprintf(&body, "type %s []%s\n\n", goname, strings.TrimPrefix(elem, "[]"))
		case s.Type == "object":
			var fields strings.Builder
			if err := g.renderFields(&fields, s, goname, &inline); err != nil {
				return nil, err
			}
			if s.Description != "" {
				fmt.Fprintf(&body, "// %s %s\n", goname, lowerFirst(s.Description))
			} else {
				fmt.Fprintf(&body, "// %s mirrors the spec definition of the same name.\n", goname)
			}
			fmt.Fprintf(&body, "type %s struct {\n%s}\n\n", goname, fields.String())
		default:
			return nil, fmt.Errorf("definition %s: unsupported shape (type %q)", name, s.Type)
		}
		body.Write(inline.Bytes())
	}
	if g.usesTime {
		buf.WriteString("import \"time\"\n\n")
	}
	buf.Write(body.Bytes())
	return buf.Bytes(), nil
}

// --- API rendering ---

func (g *generator) renderAPI() ([]byte, error) {
	var buf bytes.Buffer
	g.header(&buf)
	buf.WriteString("package vies\n\n")

	g.usesJSON = false
	var body bytes.Buffer
	for _, path := range g.doc.Paths.keys {
		item := g.doc.Paths.vals[path]
		for _, mo := range []struct {
			method string
			op     *operation
		}{{http.MethodGet, item.Get}, {http.MethodPost, item.Post}} {
			if mo.op == nil {
				continue
			}
			if err := g.renderOperation(&body, mo.method, path, mo.op); err != nil {
				return nil, err
			}
		}
	}
	buf.WriteString("import (\n\t\"context\"\n")
	if g.usesJSON {
		buf.WriteString("\t\"encoding/json\"\n")
	}
	buf.WriteString("\t\"fmt\"\n\t\"net/http\"\n)\n\n")
	buf.Write(body.Bytes())
	return buf.Bytes(), nil
}

func (g *generator) renderOperation(buf *bytes.Buffer, method, path string, op *operation) error {
	name := goName(op.OperationID)
	var bodyType string
	for _, p := range op.Parameters {
		if p.In != "body" {
			return fmt.Errorf("%s: unsupported parameter location %q", op.OperationID, p.In)
		}
		if bodyType != "" {
			return fmt.Errorf("%s: multiple body parameters", op.OperationID)
		}
		var decls bytes.Buffer
		t, err := g.goType(p.Schema, name, "Request", &decls)
		if err != nil {
			return err
		}
		if decls.Len() > 0 {
			return fmt.Errorf("%s: inline declarations in an operation schema are unsupported; use a $ref definition", op.OperationID)
		}
		bodyType = t
	}
	ok, found := op.Responses["200"]
	if !found || ok.Schema == nil {
		return fmt.Errorf("%s: no 200 response schema", op.OperationID)
	}
	var decls bytes.Buffer
	respType, err := g.goType(ok.Schema, name, "Response", &decls)
	if err != nil {
		return err
	}
	if decls.Len() > 0 {
		return fmt.Errorf("%s: inline declarations in an operation schema are unsupported; use a $ref definition", op.OperationID)
	}

	if op.Summary != "" {
		fmt.Fprintf(buf, "// %s %s.\n", name, lowerFirst(strings.TrimRight(op.Summary, ".")))
	}
	fmt.Fprintf(buf, "//\n// %s %s\n", method, path)
	buf.WriteString("//\n// The call always reaches the service (through the client's rate\n// limiter and retry policy); it is never served from the cache.\n")
	if bodyType != "" {
		g.usesJSON = true
		fmt.Fprintf(buf, "func (c *Client) %s(ctx context.Context, req %s) (*%s, error) {\n", name, bodyType, respType)
		buf.WriteString(`	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
`)
		fmt.Fprintf(buf, "\tdata, err := c.doJSON(ctx, %s, %q, body)\n", methodConst(method), path)
	} else {
		fmt.Fprintf(buf, "func (c *Client) %s(ctx context.Context) (*%s, error) {\n", name, respType)
		fmt.Fprintf(buf, "\tdata, err := c.doJSON(ctx, %s, %q, nil)\n", methodConst(method), path)
	}
	fmt.Fprintf(buf, `	if err != nil {
		return nil, err
	}
	out := new(%s)
	if err := out.unmarshalWire(data); err != nil {
		return nil, fmt.Errorf("vies: decoding %s response: %%w", err)
	}
	return out, nil
}

`, respType, name)
	return nil
}

func methodConst(method string) string {
	switch method {
	case http.MethodGet:
		return "http.MethodGet"
	case http.MethodPost:
		return "http.MethodPost"
	}
	panic("unsupported method " + method)
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}
