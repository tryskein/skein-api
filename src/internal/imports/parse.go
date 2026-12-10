package imports

// parse.go — the strict parsing of a manifest (FR-001…FR-005): the bytes are
// read token by token, so a member name repeated within one object and the
// position of a syntax error are seen, which a decode into a struct hides;
// every member is checked against the closed set of the format and every
// value against the rules skein_create applies to the same field. All
// findings are collected at once, in the order of INV-22.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/text/unicode/norm"

	"skein-api/internal/errcode"
	"skein-api/internal/issues"
)

// Manifest is a version 1 manifest as parsed. A member that failed its check
// holds its zero value; the diagnostics of the parse name it.
type Manifest struct {
	ImportID string
	Project  string
	// RootParentID is root.parentId, empty when absent.
	RootParentID string
	Items        []Item
	Edges        []Edge
	// Unchecked marks the manifest of a file refused before its members
	// were read (items or edges past their limit): it holds only the
	// importId, and nothing is checked or written from it.
	Unchecked bool

	// atTop, atItems and atEdges are the offsets in the file of the
	// members of the top level and of each element of items and edges, by
	// member name; they order the findings of later checks (place).
	atTop   map[string]int
	atItems []map[string]int
	atEdges []map[string]int
}

// Item is one element of items. A text member that is absent or null is nil.
type Item struct {
	// Index is the position of the item in items.
	Index int
	// Key is the key in NFC; empty when the key failed its check.
	Key string
	// Parent is the key of the parent item in NFC, empty when absent.
	Parent             string
	ID                 string
	Type               string
	Title              string
	Description        *string
	AcceptanceCriteria *string
	Design             *string
	Notes              *string
	Labels             []string
	Priority           *int
	// Assignee is trimmed, nil when absent, null or blank.
	Assignee      *string
	Unassigned    bool
	Kind          string
	SourceContext *string
	// WantsReview is the manifest member reviewRequired. It is not named
	// after the field of the issue card: only the review-visibility gate of
	// internal/issues fills fields of that name.
	WantsReview  *bool
	ComponentIDs []uuid.UUID
	Status       string
	CloseOutcome string
	ClosedReason *string
	// CloseTarget is the key of the close target in NFC, empty when absent.
	CloseTarget   string
	CloseTargetID string
	ExternalRef   *string
}

// Edge is one element of edges.
type Edge struct {
	// Index is the position of the edge in edges.
	Index int
	// From and To are keys in NFC; To is empty when the edge names ToID.
	From string
	To   string
	ToID string
	Type string
	Gate string
}

// Diagnostic is one finding about a manifest (INV-22): a code of the
// catalogue, the path to the member, the key of the item when there is one,
// a short reason that never quotes the content of the manifest, the position
// of a syntax error, and the keys of a cycle.
type Diagnostic struct {
	Code   string
	Path   string
	Key    string
	Reason string
	// Line and Column locate a syntax error, both counted from 1; zero for
	// every other finding.
	Line   int
	Column int
	// Cycle is the whole path of a cycle, by keys.
	Cycle []string
	// Existing are ids of issues of the target project a warning points
	// at: the issue with the same externalRef, the similar issues.
	Existing []string

	// section and index order the findings: the top level (0), then items
	// (1) and edges (2) by index. offset orders the findings of one element
	// by the place of their member in the file (INV-22); a finding about the
	// element as a whole comes first, one about a missing member last
	// (missingOffset), in the order the checks found them.
	section int
	index   int
	offset  int
}

// missingOffset places a finding about a member the file does not have
// after the findings about the members it has.
const missingOffset = math.MaxInt

// The parts of a manifest the order of findings follows (INV-22).
const (
	sectionTop = iota
	sectionItems
	sectionEdges
)

// Limits of the content of a manifest (FR-012). A manifest past any of them
// is refused with import_too_large before its graph is checked.
const (
	// MaxManifestBytes is the largest manifest file.
	MaxManifestBytes = 10 << 20
	// MaxItems is the most elements of items.
	MaxItems = 1000
	// MaxEdges is the most elements of edges.
	MaxEdges = 3000
	// MaxDepth is the most levels of the tree of items by parent: an item
	// without a parent is level 1.
	MaxDepth = 16
)

// Limits of the identifiers (FR-004).
const (
	importIDMaxLength = 64
	keyMaxLength      = 100
)

// The edge types of a manifest: those of skein_dep_add without parent-child
// (FR-003).
var edgeTypes = map[string]bool{
	"blocks": true, "related": true, "discovered-from": true,
	"supersedes": true, "duplicates": true, "waits-for": true,
}

var gates = map[string]bool{"all-children": true, "any-children": true}

var kinds = map[string]bool{"directed": true, "autonomous": true}

var closeOutcomes = map[string]bool{"done": true, "duplicate": true, "superseded": true, "wont_do": true}

// Parse checks the bytes of a manifest strictly and returns what it read
// with every finding, ordered by SortDiagnostics. The manifest is nil when
// the bytes are not a version 1 manifest: past MaxManifestBytes, not JSON,
// or without schema skein-import/v1 — then the one finding says which.
//
// A file of malformed JSON gets exactly one finding, invalid_json with the
// position. A missing or unknown schema gets exactly one finding,
// schema_unsupported: the rest of a file in a format the server does not
// know is not checked. items or edges past their limit get import_too_large
// without the elements being checked; the manifest is then Unchecked and
// holds only the importId.
func Parse(data []byte) (*Manifest, []Diagnostic) {
	if len(data) > MaxManifestBytes {
		return nil, []Diagnostic{{Code: errcode.ImportTooLarge.String(),
			Reason: fmt.Sprintf("the file is larger than %d bytes", MaxManifestBytes)}}
	}
	p := &parser{}
	root, syntaxErr := p.readDocument(data)
	if syntaxErr != nil {
		return nil, []Diagnostic{*syntaxErr}
	}
	if root.kind != kindObject {
		return nil, []Diagnostic{{Code: errcode.SchemaUnsupported.String(), Path: "schema",
			Reason: "the manifest is not a JSON object"}}
	}
	if s := root.member("schema"); s == nil || s.kind != kindString || s.str != SchemaV1 {
		return nil, []Diagnostic{{Code: errcode.SchemaUnsupported.String(), Path: "schema",
			Reason: "schema must be " + SchemaV1}}
	}

	if tooLarge := checkCounts(root); len(tooLarge) > 0 {
		return headOf(root), tooLarge
	}

	m := &Manifest{}
	p.readTop(root, m)
	p.checkKeys(m)
	p.checkDepth(m)
	SortDiagnostics(p.diags)
	return m, p.diags
}

// headOf is the manifest of a file refused for the count of its items or
// edges: only its importId, when that is valid, so the report of the
// refusal names it. Nothing else of the file is read or checked; Unchecked
// marks it.
func headOf(root *node) *Manifest {
	m := &Manifest{Unchecked: true}
	if s := root.member("importId"); s != nil && s.kind == kindString && importIDDefect(s.str) == "" {
		m.ImportID = s.str
	}
	return m
}

// checkCounts refuses items or edges past their limit (INV-14).
func checkCounts(root *node) []Diagnostic {
	var out []Diagnostic
	if items := root.member("items"); items != nil && items.kind == kindArray && len(items.elems) > MaxItems {
		out = append(out, Diagnostic{Code: errcode.ImportTooLarge.String(), Path: "items",
			Reason: fmt.Sprintf("items has more than %d elements", MaxItems)})
	}
	if edges := root.member("edges"); edges != nil && edges.kind == kindArray && len(edges.elems) > MaxEdges {
		out = append(out, Diagnostic{Code: errcode.ImportTooLarge.String(), Path: "edges",
			Reason: fmt.Sprintf("edges has more than %d elements", MaxEdges)})
	}
	return out
}

// SortDiagnostics orders findings as INV-22 says: the top level, then items
// by index, then edges by index, and within one of them by the place of the
// member in the file. Findings at the same place keep the order they were
// found in, so one file and one state of data give one list.
func SortDiagnostics(d []Diagnostic) {
	sort.SliceStable(d, func(i, j int) bool {
		if d[i].section != d[j].section {
			return d[i].section < d[j].section
		}
		if d[i].index != d[j].index {
			return d[i].index < d[j].index
		}
		return d[i].offset < d[j].offset
	})
}

// place sets the offset of findings made from a parsed manifest by their
// path: the member of the top level, or of the element of items or edges,
// the path names. A path of the element itself places the finding first; a
// member the file does not have places it last.
func (m *Manifest) place(d []Diagnostic) {
	for i := range d {
		x := &d[i]
		var at map[string]int
		rest := x.Path
		switch x.section {
		case sectionItems:
			if x.index < len(m.atItems) {
				at = m.atItems[x.index]
			}
			rest = strings.TrimPrefix(rest, itemPath(x.index))
		case sectionEdges:
			if x.index < len(m.atEdges) {
				at = m.atEdges[x.index]
			}
			rest = strings.TrimPrefix(rest, edgePath(x.index))
		default:
			at = m.atTop
		}
		rest = strings.TrimPrefix(rest, ".")
		if rest == "" {
			x.offset = 0
			continue
		}
		x.offset = offsetIn(at, memberName(rest))
	}
}

// memberName is the name of the member a path inside an object starts
// with: up to the first "." or "[".
func memberName(path string) string {
	if i := strings.IndexAny(path, ".["); i >= 0 {
		return path[:i]
	}
	return path
}

func offsetIn(at map[string]int, name string) int {
	if off, ok := at[name]; ok {
		return off
	}
	return missingOffset
}

// offsets maps the names of the members of an object to their offsets.
func offsets(obj *node) map[string]int {
	at := make(map[string]int, len(obj.members))
	for _, mb := range obj.members {
		at[mb.name] = mb.at
	}
	return at
}

// ---- reading the tokens ----

type nodeKind int

const (
	kindNull nodeKind = iota
	kindBool
	kindNumber
	kindString
	kindArray
	kindObject
)

// node is one JSON value; an object keeps its members in file order, with
// the first of repeated names.
type node struct {
	kind    nodeKind
	str     string
	num     json.Number
	boolean bool
	members []member
	elems   []*node
}

type member struct {
	name  string
	value *node
	// at is the offset of the member in the value Parse reads.
	at int
}

func (n *node) member(name string) *node {
	for _, m := range n.members {
		if m.name == name {
			return m.value
		}
	}
	return nil
}

type parser struct {
	dec   *json.Decoder
	data  []byte
	diags []Diagnostic
}

// readDocument reads exactly one JSON value; a syntax error, truncated
// input or data after the value is the one invalid_json finding.
//
// The syntax is checked first by Decode, whose syntax error names the
// offset of the byte that broke it (the token reader names the start of the
// value it was reading); the tree is then read token by token from bytes
// known to be one valid value.
func (p *parser) readDocument(data []byte) (*node, *Diagnostic) {
	p.data = data
	raw, syntaxAt, syntaxReason := checkSyntax(data)
	// encoding/json replaces bytes that are not UTF-8 with U+FFFD without
	// an error; RFC 8259 (8.1) requires UTF-8, so such a byte is a syntax
	// defect of its own. Of the two defects the one earlier in the file is
	// the finding.
	if bad := firstInvalidUTF8(data); bad >= 0 && (syntaxReason == "" || bad < syntaxAt) {
		return nil, p.positioned(bad, "the file is not valid UTF-8")
	}
	if syntaxReason != "" {
		return nil, p.positioned(syntaxAt, syntaxReason)
	}

	p.dec = json.NewDecoder(bytes.NewReader(raw))
	p.dec.UseNumber()
	root, err := p.readValue(nil)
	if err != nil {
		// Bytes Decode accepted read as tokens too; the same finding
		// stands for an error of the reader.
		return nil, p.positioned(len(data), "the file is not valid JSON")
	}
	return root, nil
}

// checkSyntax reads exactly one JSON value from data. On a defect it returns
// the byte offset of the defect and its reason; reason is empty when the
// value is valid.
func checkSyntax(data []byte) (json.RawMessage, int, string) {
	check := json.NewDecoder(bytes.NewReader(data))
	var raw json.RawMessage
	if err := check.Decode(&raw); err != nil {
		var syntax *json.SyntaxError
		if errors.As(err, &syntax) {
			// Offset counts the bytes read including the one that broke
			// the syntax.
			return nil, int(syntax.Offset) - 1, "the file is not valid JSON"
		}
		return nil, len(data), "the file ends before its JSON value does"
	}
	end := int(check.InputOffset())
	if rest := bytes.TrimLeft(data[end:], " \t\r\n"); len(rest) > 0 {
		return nil, len(data) - len(rest), "the file has data after its JSON value"
	}
	return raw, 0, ""
}

// firstInvalidUTF8 is the offset of the first byte of data that does not
// start a valid UTF-8 sequence, or -1 when data is valid UTF-8. An encoded
// U+FFFD is valid.
func firstInvalidUTF8(data []byte) int {
	for i := 0; i < len(data); {
		r, size := utf8.DecodeRune(data[i:])
		if r == utf8.RuneError && size <= 1 {
			return i
		}
		i += size
	}
	return -1
}

// positioned is an invalid_json finding at the byte offset, as a line and a
// column of characters, both from 1.
func (p *parser) positioned(offset int, reason string) *Diagnostic {
	offset = min(max(offset, 0), len(p.data))
	before := p.data[:offset]
	line := bytes.Count(before, []byte{'\n'}) + 1
	lineStart := bytes.LastIndexByte(before, '\n') + 1
	column := utf8.RuneCount(before[lineStart:]) + 1
	return &Diagnostic{Code: errcode.InvalidJSON.String(), Reason: reason, Line: line, Column: column}
}

// readValue reads one value; a member name repeated within an object is a
// duplicate_json_field finding at path, and its later value is dropped.
func (p *parser) readValue(path []string) (*node, error) {
	tok, err := p.dec.Token()
	if err != nil {
		return nil, err
	}
	switch v := tok.(type) {
	case json.Delim:
		switch v {
		case '{':
			n := &node{kind: kindObject}
			seen := map[string]bool{}
			for p.dec.More() {
				at := int(p.dec.InputOffset())
				nameTok, err := p.dec.Token()
				if err != nil {
					return nil, err
				}
				name, _ := nameTok.(string)
				child, err := p.readValue(append(path, "."+name))
				if err != nil {
					return nil, err
				}
				if seen[name] {
					// The key of the element is filled in once the element
					// is read (keyDuplicates).
					p.add(sectionOf(path), at, errcode.DuplicateJSONField.String(), joinPath(append(path, "."+name)), "",
						"the member appears more than once in the object")
					continue
				}
				seen[name] = true
				n.members = append(n.members, member{name: name, value: child, at: at})
			}
			if _, err := p.dec.Token(); err != nil {
				return nil, err
			}
			return n, nil
		case '[':
			n := &node{kind: kindArray}
			keyMember := elementKeyMember(path)
			for p.dec.More() {
				found := len(p.diags)
				child, err := p.readValue(append(path, "["+strconv.Itoa(len(n.elems))+"]"))
				if err != nil {
					return nil, err
				}
				if keyMember != "" {
					p.keyDuplicates(found, elementKey(child, keyMember))
				}
				n.elems = append(n.elems, child)
			}
			if _, err := p.dec.Token(); err != nil {
				return nil, err
			}
			return n, nil
		}
		return nil, fmt.Errorf("unexpected delimiter %q", v)
	case string:
		return &node{kind: kindString, str: v}, nil
	case json.Number:
		return &node{kind: kindNumber, num: v}, nil
	case bool:
		return &node{kind: kindBool, boolean: v}, nil
	case nil:
		return &node{kind: kindNull}, nil
	}
	return nil, fmt.Errorf("unexpected token %T", tok)
}

// position is where in the manifest a finding belongs, for its order.
type position struct {
	section int
	index   int
}

// sectionOf places a finding inside the value at path in the order of
// INV-22: an element of items or edges, or the top level.
func sectionOf(path []string) position {
	if len(path) == 0 {
		return position{section: sectionTop}
	}
	if len(path) >= 2 && strings.HasPrefix(path[1], "[") {
		idx, _ := strconv.Atoi(strings.Trim(path[1], "[]"))
		switch path[0] {
		case ".items":
			return position{section: sectionItems, index: idx}
		case ".edges":
			return position{section: sectionEdges, index: idx}
		}
	}
	return position{section: sectionTop}
}

func joinPath(path []string) string {
	return strings.TrimPrefix(strings.Join(path, ""), ".")
}

func (p *parser) add(at position, offset int, code, path, key, reason string) {
	p.diags = append(p.diags, Diagnostic{Code: code, Path: path, Key: key, Reason: reason,
		section: at.section, index: at.index, offset: offset})
}

// ---- checking the members ----

var topMembers = map[string]bool{"schema": true, "importId": true, "project": true, "root": true, "items": true, "edges": true}

var itemMembers = map[string]bool{
	"key": true, "parent": true, "id": true, "type": true, "title": true,
	"description": true, "acceptanceCriteria": true, "design": true, "notes": true,
	"labels": true, "priority": true, "assignee": true, "unassigned": true, "kind": true,
	"sourceContext": true, "reviewRequired": true, "componentIds": true, "status": true,
	"closeOutcome": true, "closedReason": true, "closeTarget": true, "closeTargetId": true,
	"externalRef": true,
}

var edgeMembers = map[string]bool{"from": true, "to": true, "toId": true, "type": true, "gate": true}

// field reads the members of one object: present returns a member unless it
// is absent or null (FR-002: null counts as absent).
type field struct {
	p    *parser
	obj  *node
	path string
	at   position
	key  string
}

func (f field) sub(name string) string {
	if f.path == "" {
		return name
	}
	return f.path + "." + name
}

func (f field) present(name string) *node {
	v := f.obj.member(name)
	if v == nil || v.kind == kindNull {
		return nil
	}
	return v
}

// fail reports a defect of the member name, or of an element of it
// ("labels[2]"), at the place of the member in the file.
func (f field) fail(name, reason string) {
	f.p.add(f.at, f.offsetOf(memberName(name)), errcode.ValidationError.String(), f.sub(name), f.key, reason)
}

// offsetOf is the place of the member name in the file, missingOffset when
// the object does not have it.
func (f field) offsetOf(name string) int {
	for _, m := range f.obj.members {
		if m.name == name {
			return m.at
		}
	}
	return missingOffset
}

func (f field) unknown(allowed map[string]bool) {
	for _, m := range f.obj.members {
		if !allowed[m.name] {
			f.p.add(f.at, m.at, errcode.UnknownField.String(), f.sub(m.name), f.key, "the format has no such member")
		}
	}
}

// str reads a string member; required reports its absence.
func (f field) str(name string, required bool) (string, bool) {
	v := f.present(name)
	if v == nil {
		if required {
			f.fail(name, "the member is required")
		}
		return "", false
	}
	if v.kind != kindString {
		f.fail(name, "the member must be a string")
		return "", false
	}
	if strings.ContainsRune(v.str, 0) {
		f.fail(name, "the value must not contain U+0000")
		return "", false
	}
	return v.str, true
}

// nonEmpty reads a string member that must not be empty.
func (f field) nonEmpty(name string, required bool) string {
	s, ok := f.str(name, required)
	if !ok {
		return ""
	}
	if s == "" {
		f.fail(name, "the value must not be empty")
		return ""
	}
	return s
}

// prose reads a free-text member with the checks skein_create gives it.
func (f field) prose(name string) *string {
	s, ok := f.str(name, false)
	if !ok {
		return nil
	}
	if err := issues.ValidateProse(name, s); err != nil {
		f.fail(name, "the value contains tool-call syntax")
		return nil
	}
	return &s
}

func (f field) boolean(name string) *bool {
	v := f.present(name)
	if v == nil {
		return nil
	}
	if v.kind != kindBool {
		f.fail(name, "the member must be true or false")
		return nil
	}
	b := v.boolean
	return &b
}

// enum reads a string member from a closed set.
func (f field) enum(name string, set map[string]bool, required bool, reason string) string {
	s, ok := f.str(name, required)
	if !ok {
		return ""
	}
	if !set[s] {
		f.fail(name, reason)
		return ""
	}
	return s
}

// key reads a key member (FR-004): 1 to 100 characters after NFC, without
// control characters, without whitespace at either end. The returned key is
// in NFC, so two spellings of one text are one key.
func (f field) keyMember(name string, required bool) string {
	s, ok := f.str(name, required)
	if !ok {
		return ""
	}
	if reason := keyDefect(s); reason != "" {
		f.fail(name, reason)
		return ""
	}
	return norm.NFC.String(s)
}

func keyDefect(s string) string {
	if s == "" {
		return "the key must not be empty"
	}
	if !utf8.ValidString(s) {
		return "the key must be valid UTF-8"
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return "the key must not contain control characters"
		}
	}
	first, _ := utf8.DecodeRuneInString(s)
	last, _ := utf8.DecodeLastRuneInString(s)
	if unicode.IsSpace(first) || unicode.IsSpace(last) {
		return "the key must not start or end with whitespace"
	}
	if utf8.RuneCountInString(norm.NFC.String(s)) > keyMaxLength {
		return fmt.Sprintf("the key must be at most %d characters", keyMaxLength)
	}
	return ""
}

func importIDDefect(s string) string {
	if s == "" || len(s) > importIDMaxLength {
		return fmt.Sprintf("importId must be 1 to %d characters", importIDMaxLength)
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' ||
			c == '.' || c == '_' || c == ':' || c == '-'
		if !ok {
			return "importId may hold only A-Z, a-z, 0-9 and . _ : -"
		}
	}
	return ""
}

func (p *parser) readTop(root *node, m *Manifest) {
	m.atTop = offsets(root)
	f := field{p: p, obj: root, at: position{section: sectionTop}}
	if s, ok := f.str("importId", true); ok {
		if reason := importIDDefect(s); reason != "" {
			f.fail("importId", reason)
		} else {
			m.ImportID = s
		}
	}
	m.Project = f.nonEmpty("project", true)
	if r := f.present("root"); r != nil {
		if r.kind != kindObject {
			f.fail("root", "the member must be an object")
		} else {
			rf := field{p: p, obj: r, path: "root", at: f.at}
			rf.unknown(map[string]bool{"parentId": true})
			m.RootParentID = rf.nonEmpty("parentId", false)
		}
	}
	items := f.present("items")
	switch {
	case items == nil:
		f.fail("items", "the member is required")
	case items.kind != kindArray:
		f.fail("items", "the member must be an array")
	case len(items.elems) == 0:
		f.fail("items", "items must not be empty")
	}
	edges := f.present("edges")
	if edges != nil && edges.kind != kindArray {
		f.fail("edges", "the member must be an array")
		edges = nil
	}
	f.unknown(topMembers)

	if items != nil && items.kind == kindArray {
		for i, el := range items.elems {
			m.Items = append(m.Items, p.readItem(i, el))
			m.atItems = append(m.atItems, objectOffsets(el))
		}
	}
	if edges != nil {
		for i, el := range edges.elems {
			m.Edges = append(m.Edges, p.readEdge(i, el))
			m.atEdges = append(m.atEdges, objectOffsets(el))
		}
	}
}

// objectOffsets is offsets of an element, nil when it is not an object.
func objectOffsets(el *node) map[string]int {
	if el.kind != kindObject {
		return nil
	}
	return offsets(el)
}

// elementKeyMember is the member that keys an element of the array at
// path: key for top-level items, from for top-level edges, none elsewhere.
// A repeated top-level items or edges array is keyed the same way, by its
// own elements.
func elementKeyMember(path []string) string {
	if len(path) != 1 {
		return ""
	}
	switch path[0] {
	case ".items":
		return "key"
	case ".edges":
		return "from"
	}
	return ""
}

// elementKey is the key of an element as readItem and readEdge read it: the
// first value of member, when it is a string without a defect; "" when it
// is not readable.
func elementKey(el *node, member string) string {
	if el.kind != kindObject {
		return ""
	}
	for _, m := range el.members {
		if m.name != member {
			continue
		}
		if m.value.kind != kindString || keyDefect(m.value.str) != "" {
			return ""
		}
		return norm.NFC.String(m.value.str)
	}
	return ""
}

// keyDuplicates gives the duplicate_json_field findings made since found —
// while one element was read — the key of that element (INV-22).
func (p *parser) keyDuplicates(found int, key string) {
	if key == "" {
		return
	}
	for i := found; i < len(p.diags); i++ {
		if d := &p.diags[i]; d.Code == errcode.DuplicateJSONField.String() && d.Key == "" {
			d.Key = key
		}
	}
}

func (p *parser) readItem(i int, el *node) Item {
	path := "items[" + strconv.Itoa(i) + "]"
	at := position{section: sectionItems, index: i}
	it := Item{Index: i}
	if el.kind != kindObject {
		p.add(at, 0, errcode.ValidationError.String(), path, "", "an item must be an object")
		return it
	}
	f := field{p: p, obj: el, path: path, at: at}
	it.Key = f.keyMember("key", true)
	f.key = it.Key
	it.Parent = f.keyMember("parent", false)
	it.ID = f.nonEmpty("id", false)
	it.Type = f.enum("type", typeSet, true, "type must be one of bug, feature, task, epic, chore, decision, idea, note")
	if s, ok := f.str("title", true); ok {
		if t, err := issues.ValidateTitle(s); err != nil {
			f.fail("title", titleReason(err))
		} else {
			it.Title = t
		}
	}
	it.Description = f.prose("description")
	it.AcceptanceCriteria = f.prose("acceptanceCriteria")
	it.Design = f.prose("design")
	it.Notes = f.prose("notes")
	it.Labels = f.labels("labels")
	it.Priority = f.priority("priority")
	// assignee and unassigned as skein_create reads them
	// (issueops.AssigneeFromArgs, issueops.AssignCreatorByDefault): a
	// blank assignee is no assignee, and unassigned:true refuses one.
	if s, ok := f.str("assignee", false); ok {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			it.Assignee = &trimmed
		}
	}
	if b := f.boolean("unassigned"); b != nil {
		it.Unassigned = *b
		if it.Unassigned && it.Assignee != nil {
			f.fail("unassigned", "unassigned:true cannot be combined with a non-empty assignee")
		}
	}
	it.Kind = f.enum("kind", kinds, false, "kind must be directed or autonomous")
	it.SourceContext = f.prose("sourceContext")
	it.WantsReview = f.boolean("reviewRequired")
	it.ComponentIDs = f.componentIDs("componentIds")
	if s, ok := f.str("status", false); ok {
		if st, err := issues.ValidateStatus(s); err != nil || st != s {
			f.fail("status", "status must be one of open, in_progress, deferred, closed, standing")
		} else {
			it.Status = st
		}
	}
	it.CloseOutcome = f.enum("closeOutcome", closeOutcomes, false, "closeOutcome must be one of done, duplicate, superseded, wont_do")
	it.ClosedReason = f.prose("closedReason")
	it.CloseTarget = f.keyMember("closeTarget", false)
	it.CloseTargetID = f.nonEmpty("closeTargetId", false)
	it.ExternalRef = f.prose("externalRef")
	f.unknown(itemMembers)
	return it
}

var typeSet = map[string]bool{
	issues.TypeBug: true, issues.TypeFeature: true, issues.TypeTask: true, issues.TypeEpic: true,
	issues.TypeChore: true, issues.TypeDecision: true, issues.TypeIdea: true, issues.TypeNote: true,
}

func titleReason(err error) string {
	if ve, ok := issues.IsValidationError(err); ok && ve.Code == "invalid_title" {
		return fmt.Sprintf("title must have 1 to %d characters besides leading and trailing whitespace", issues.TitleMaxLength)
	}
	return "the value contains tool-call syntax"
}

func (f field) labels(name string) []string {
	v := f.present(name)
	if v == nil {
		return nil
	}
	if v.kind != kindArray {
		f.fail(name, "the member must be an array of strings")
		return nil
	}
	out := make([]string, 0, len(v.elems))
	for i, el := range v.elems {
		elName := name + "[" + strconv.Itoa(i) + "]"
		if el.kind != kindString || strings.ContainsRune(el.str, 0) {
			f.fail(elName, "a label must be a string")
			continue
		}
		l, err := issues.ValidateLabel(el.str)
		if err != nil {
			f.fail(elName, fmt.Sprintf("a label must have 1 to %d characters", issues.LabelMaxLength))
			continue
		}
		out = append(out, l)
	}
	return out
}

func (f field) priority(name string) *int {
	v := f.present(name)
	if v == nil {
		return nil
	}
	if v.kind != kindNumber {
		f.fail(name, "priority must be an integer from 0 to 4")
		return nil
	}
	n, ok := integral(v.num)
	if !ok || issues.ValidatePriority(n) != nil {
		f.fail(name, "priority must be an integer from 0 to 4")
		return nil
	}
	return &n
}

// integral reads a JSON number with an integer value, 2 or 2.0 alike (JSON
// Schema's integer).
func integral(num json.Number) (int, bool) {
	if i, err := num.Int64(); err == nil {
		return int(i), int64(int(i)) == i
	}
	fl, err := num.Float64()
	if err != nil || fl != float64(int64(fl)) {
		return 0, false
	}
	return int(fl), true
}

func (f field) componentIDs(name string) []uuid.UUID {
	v := f.present(name)
	if v == nil {
		return nil
	}
	if v.kind != kindArray {
		f.fail(name, "the member must be an array of UUIDs")
		return nil
	}
	out := make([]uuid.UUID, 0, len(v.elems))
	for i, el := range v.elems {
		elName := name + "[" + strconv.Itoa(i) + "]"
		if el.kind != kindString || !canonicalUUID(el.str) {
			f.fail(elName, "a component id must be a UUID")
			continue
		}
		out = append(out, uuid.MustParse(el.str))
	}
	return out
}

// canonicalUUID accepts the 36-character form 8-4-4-4-12 only, like the
// pattern of the schema.
func canonicalUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	_, err := uuid.Parse(s)
	return err == nil
}

func (p *parser) readEdge(i int, el *node) Edge {
	path := "edges[" + strconv.Itoa(i) + "]"
	at := position{section: sectionEdges, index: i}
	e := Edge{Index: i}
	if el.kind != kindObject {
		p.add(at, 0, errcode.ValidationError.String(), path, "", "an edge must be an object")
		return e
	}
	f := field{p: p, obj: el, path: path, at: at}
	e.From = f.keyMember("from", true)
	f.key = e.From
	hasTo, hasToID := f.present("to") != nil, f.present("toId") != nil
	e.To = f.keyMember("to", false)
	e.ToID = f.nonEmpty("toId", false)
	switch {
	case hasTo && hasToID:
		// The defect shows at the later of the two members.
		p.add(at, max(f.offsetOf("to"), f.offsetOf("toId")), errcode.ValidationError.String(), path, e.From,
			"an edge names exactly one of to and toId, not both")
	case !hasTo && !hasToID:
		p.add(at, missingOffset, errcode.ValidationError.String(), path, e.From, "an edge names exactly one of to and toId")
	}
	e.Type = f.enum("type", edgeTypes, true, "type must be one of blocks, related, discovered-from, supersedes, duplicates, waits-for")
	e.Gate = f.enum("gate", gates, false, "gate must be all-children or any-children")
	f.unknown(edgeMembers)
	return e
}

// checkKeys reports a key used by two items (FR-004): the later item, with
// its key in NFC, so two spellings of one text collide.
func (p *parser) checkKeys(m *Manifest) {
	first := map[string]bool{}
	for _, it := range m.Items {
		if it.Key == "" {
			continue
		}
		if first[it.Key] {
			p.add(position{section: sectionItems, index: it.Index}, offsetIn(m.atItems[it.Index], "key"),
				errcode.DuplicateKey.String(), "items["+strconv.Itoa(it.Index)+"].key", it.Key,
				"another item has the same key")
			continue
		}
		first[it.Key] = true
	}
}

// checkDepth refuses a tree of items deeper than MaxDepth (INV-14): the
// first item, by index, below the limit. A parent that is not a key of the
// manifest ends the chain, and so does a cycle: both are findings of the
// check of the graph.
func (p *parser) checkDepth(m *Manifest) {
	parentOf := map[string]string{}
	for _, it := range m.Items {
		if it.Key != "" {
			if _, dup := parentOf[it.Key]; !dup {
				parentOf[it.Key] = it.Parent
			}
		}
	}
	for _, it := range m.Items {
		if it.Key == "" {
			continue
		}
		depth := 1
		seen := map[string]bool{it.Key: true}
		for cur := it.Parent; cur != "" && !seen[cur]; cur = parentOf[cur] {
			if _, ok := parentOf[cur]; !ok {
				break
			}
			seen[cur] = true
			depth++
		}
		if depth > MaxDepth {
			p.add(position{section: sectionItems, index: it.Index}, offsetIn(m.atItems[it.Index], "parent"),
				errcode.ImportTooLarge.String(), "items["+strconv.Itoa(it.Index)+"].parent", it.Key,
				fmt.Sprintf("the tree of items is deeper than %d levels", MaxDepth))
			return
		}
	}
}

// ---- the forms of a finding ----

// Limits of the forms of findings (INV-22, FR-011).
const (
	// MaxReportDiagnostics is the most findings a report carries whole; the
	// report counts all of them.
	MaxReportDiagnostics = 200
	// MaxResponseDiagnostics is the most findings an MCP response carries:
	// the first of the order of INV-22.
	MaxResponseDiagnostics = 5
	// MaxBriefBytes is the most bytes of one finding in an MCP response, as
	// compact JSON.
	MaxBriefBytes = 200
	// maxCycleLinks is the most keys of a cycle a finding shows.
	maxCycleLinks = 10
)

// ReportDiagnostic is a finding in a report: every part present and keys
// whole; a cycle shows its first maxCycleLinks keys and how many more it
// has.
type ReportDiagnostic struct {
	// Code is the code of the finding in the catalogue of import codes.
	Code string `json:"code"`
	// Path is the path of the member of the manifest the finding is about
	// (items[3].parent, edges[0].toId); empty for the file as a whole.
	Path string `json:"path"`
	// Key is the key of the item the finding is about, when there is one.
	Key string `json:"key,omitempty"`
	// Reason says what is wrong; it never quotes the manifest.
	Reason string `json:"reason"`
	// Line is the line of a syntax error, from 1; absent for every other
	// finding.
	Line int `json:"line,omitempty"`
	// Column is the column of a syntax error, from 1; absent for every
	// other finding.
	Column int `json:"column,omitempty"`
	// Cycle is a cycle by keys: its first keys, at most 10.
	Cycle []string `json:"cycle,omitempty"`
	// CycleMore counts the keys of the cycle past Cycle.
	CycleMore int `json:"cycleMore,omitempty"`
	// Existing are the ids of issues of the project a warning points at:
	// the issue with the same externalRef, the similar issues.
	Existing []string `json:"existing,omitempty"`
}

// BriefDiagnostic is a finding in an MCP response: at most MaxBriefBytes
// of compact JSON. Long keys end with "…"; a shortened cycle counts the keys
// it does not show in CycleMore; Truncated marks that anything was cut.
type BriefDiagnostic struct {
	Code      string   `json:"code"`
	Path      string   `json:"path"`
	Key       string   `json:"key,omitempty"`
	Reason    string   `json:"reason"`
	Line      int      `json:"line,omitempty"`
	Column    int      `json:"column,omitempty"`
	Cycle     []string `json:"cycle,omitempty"`
	CycleMore int      `json:"cycleMore,omitempty"`
	Truncated bool     `json:"truncated,omitempty"`
}

// Report is the finding in a report.
func (d Diagnostic) Report() ReportDiagnostic {
	r := ReportDiagnostic{Code: d.Code, Path: d.Path, Key: d.Key, Reason: d.Reason, Line: d.Line, Column: d.Column,
		Existing: d.Existing}
	if len(d.Cycle) > 0 {
		shown := min(len(d.Cycle), maxCycleLinks)
		r.Cycle = append([]string(nil), d.Cycle[:shown]...)
		r.CycleMore = len(d.Cycle) - shown
	}
	return r
}

// ReportErrors is the errors of a report (FR-011): the first
// MaxReportDiagnostics findings whole, and the number of all of them.
func ReportErrors(d []Diagnostic) ([]ReportDiagnostic, int) {
	out := make([]ReportDiagnostic, 0, min(len(d), MaxReportDiagnostics))
	for _, x := range d[:min(len(d), MaxReportDiagnostics)] {
		out = append(out, x.Report())
	}
	return out, len(d)
}

// BriefErrors is the errors of an MCP response: the first
// MaxResponseDiagnostics findings in their brief form.
func BriefErrors(d []Diagnostic) []BriefDiagnostic {
	out := make([]BriefDiagnostic, 0, min(len(d), MaxResponseDiagnostics))
	for _, x := range d[:min(len(d), MaxResponseDiagnostics)] {
		out = append(out, x.Brief())
	}
	return out
}

// Brief is the finding of a report (a rendered result) in an MCP response,
// as Diagnostic.Brief makes it: the keys of the cycle the report does not
// show still count in CycleMore and in the size.
func (r ReportDiagnostic) Brief() BriefDiagnostic {
	cycle := r.Cycle
	if r.CycleMore > 0 {
		cycle = append(append(make([]string, 0, len(r.Cycle)+r.CycleMore), r.Cycle...), make([]string, r.CycleMore)...)
	}
	return Diagnostic{Code: r.Code, Path: r.Path, Key: r.Key, Reason: r.Reason, Line: r.Line, Column: r.Column,
		Cycle: cycle}.Brief()
}

// briefRunes are the lengths, in characters, a brief finding tries for the
// key and each key of a cycle, longest first.
var briefRunes = []int{keyMaxLength, 48, 24, 12, 6, 3, 1, 0}

// briefPathRunes are the lengths, in characters, a brief finding tries for
// its path, longest first; -1 keeps the path whole. A path holds names of
// members of the file (unknown_field, duplicate_json_field), which have no
// length limit of their own.
var briefPathRunes = []int{-1, 96, 64, 40, 24, 12, 0}

// Brief is the finding in an MCP response, at most MaxBriefBytes of compact
// JSON. The path, the key and each key of a cycle are cut at a character
// boundary: the path is kept whole while a cut key and a shorter cycle can
// make the finding fit, then cut to the longest length of briefPathRunes
// that fits with them. The reason is cut only when nothing else is left to
// cut. Any cut sets Truncated.
func (d Diagnostic) Brief() BriefDiagnostic {
	links := min(len(d.Cycle), maxCycleLinks)
	for _, pathRunes := range briefPathRunes {
		for _, runes := range briefRunes {
			for l := links; l >= 0; l-- {
				b := d.brief(pathRunes, runes, l)
				if briefSize(b) <= MaxBriefBytes {
					return b
				}
			}
		}
	}
	b := d.brief(0, 0, 0)
	b.Truncated = true
	for r := utf8.RuneCountInString(b.Reason); r > 0 && briefSize(b) > MaxBriefBytes; r-- {
		b.Reason, _ = cutRunes(d.Reason, r-1)
	}
	return b
}

func (d Diagnostic) brief(pathRunes, runes, links int) BriefDiagnostic {
	b := BriefDiagnostic{Code: d.Code, Path: d.Path, Reason: d.Reason, Line: d.Line, Column: d.Column}
	if pathRunes >= 0 {
		var cut bool
		b.Path, cut = cutKey(d.Path, pathRunes)
		b.Truncated = cut
	}
	var cut bool
	b.Key, cut = cutKey(d.Key, runes)
	b.Truncated = b.Truncated || cut
	if len(d.Cycle) > 0 {
		b.Cycle = make([]string, 0, links)
		for _, k := range d.Cycle[:links] {
			s, c := cutKey(k, runes)
			b.Cycle = append(b.Cycle, s)
			b.Truncated = b.Truncated || c
		}
		b.CycleMore = len(d.Cycle) - links
		b.Truncated = b.Truncated || b.CycleMore > 0
	}
	return b
}

// cutKey keeps the first runes characters of a key and marks a cut with
// "…".
func cutKey(s string, runes int) (string, bool) {
	prefix, cut := cutRunes(s, runes)
	if cut {
		return prefix + "…", true
	}
	return s, false
}

// cutRunes returns the first n characters of s and whether anything was
// dropped; it never splits a character.
func cutRunes(s string, n int) (string, bool) {
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos], true
		}
		i++
	}
	return s, false
}

func briefSize(b BriefDiagnostic) int {
	raw, err := json.Marshal(b)
	if err != nil {
		return MaxBriefBytes + 1
	}
	return len(raw)
}
