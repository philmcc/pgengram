package agentinstall

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

// jsonNodeKind says whether a jsonNode is an object, an array or a scalar.
type jsonNodeKind int

const (
	jsonNodeScalar jsonNodeKind = iota
	jsonNodeObject
	jsonNodeArray
)

// jsonNode is one JSON value kept in document order. Scalars (strings,
// numbers, true, false, null) keep their original source text, so escapes and
// number formats survive a round trip unchanged.
type jsonNode struct {
	kind          jsonNodeKind
	rawScalarText string
	members       []*jsonMember
	elements      []*jsonNode
	// start and end are the value's position in the text it was parsed
	// from; both zero for a value built here.
	start, end int
}

// jsonMember is one name/value pair of an object, in document order.
type jsonMember struct {
	name        string
	rawNameText string
	value       *jsonNode
	// start is the position of the name in the text it was parsed from.
	start int
}

// jsonDocument is a parsed JSON file whose top-level value is an object,
// together with what is needed to write it back the way it was formatted.
type jsonDocument struct {
	root         *jsonNode
	indentUnit   string
	trailingText string
}

var (
	errJSONInvalid       = errors.New("the file is not strict JSON (it may contain comments, trailing commas or a syntax error)")
	errJSONRootNotObject = errors.New("the top-level JSON value is not an object")

	jsonIndentPattern = regexp.MustCompile(`\n([ \t]+)"`)
)

// newEmptyJSONDocument returns the document used for a file that does not
// exist yet: an empty object, two-space indentation, one trailing newline.
func newEmptyJSONDocument() *jsonDocument {
	return &jsonDocument{root: newJSONObject(), indentUnit: "  ", trailingText: "\n"}
}

// parseJSONDocument parses strict JSON whose top-level value is an object.
// Content that is empty or only whitespace is treated as an empty object.
func parseJSONDocument(content []byte) (*jsonDocument, error) {
	if len(bytes.TrimSpace(content)) == 0 {
		return newEmptyJSONDocument(), nil
	}
	if !json.Valid(content) {
		return nil, errJSONInvalid
	}
	scanner := &jsonScanner{content: content}
	root := scanner.parseValue()
	if root.kind != jsonNodeObject {
		return nil, errJSONRootNotObject
	}
	document := &jsonDocument{root: root, indentUnit: "  ", trailingText: string(content[scanner.position:])}
	if match := jsonIndentPattern.FindSubmatch(content); match != nil {
		document.indentUnit = string(match[1])
	}
	return document, nil
}

// jsonScanner walks content that json.Valid has already accepted, so it does
// not need to report syntax errors.
type jsonScanner struct {
	content  []byte
	position int
}

func (scanner *jsonScanner) skipWhitespace() {
	for scanner.position < len(scanner.content) {
		switch scanner.content[scanner.position] {
		case ' ', '\t', '\n', '\r':
			scanner.position++
		default:
			return
		}
	}
}

func (scanner *jsonScanner) parseValue() *jsonNode {
	scanner.skipWhitespace()
	start := scanner.position
	node := scanner.parseValueHere()
	node.start, node.end = start, scanner.position
	return node
}

func (scanner *jsonScanner) parseValueHere() *jsonNode {
	switch scanner.content[scanner.position] {
	case '{':
		scanner.position++
		node := newJSONObject()
		for {
			scanner.skipWhitespace()
			if scanner.content[scanner.position] == '}' {
				scanner.position++
				return node
			}
			if scanner.content[scanner.position] == ',' {
				scanner.position++
				continue
			}
			nameStart := scanner.position
			rawNameText := scanner.scanStringText()
			var name string
			_ = json.Unmarshal([]byte(rawNameText), &name)
			scanner.skipWhitespace()
			scanner.position++ // the colon
			node.members = append(node.members, &jsonMember{name: name, rawNameText: rawNameText, value: scanner.parseValue(), start: nameStart})
		}
	case '[':
		scanner.position++
		node := newJSONArray()
		for {
			scanner.skipWhitespace()
			if scanner.content[scanner.position] == ']' {
				scanner.position++
				return node
			}
			if scanner.content[scanner.position] == ',' {
				scanner.position++
				continue
			}
			node.elements = append(node.elements, scanner.parseValue())
		}
	case '"':
		return &jsonNode{kind: jsonNodeScalar, rawScalarText: scanner.scanStringText()}
	default:
		start := scanner.position
		for scanner.position < len(scanner.content) && !strings.ContainsRune(",]} \t\n\r", rune(scanner.content[scanner.position])) {
			scanner.position++
		}
		return &jsonNode{kind: jsonNodeScalar, rawScalarText: string(scanner.content[start:scanner.position])}
	}
}

// scanStringText returns the source text of the string literal at the current
// position, quotes included, and moves past it.
func (scanner *jsonScanner) scanStringText() string {
	start := scanner.position
	scanner.position++
	for scanner.content[scanner.position] != '"' {
		if scanner.content[scanner.position] == '\\' {
			scanner.position++
		}
		scanner.position++
	}
	scanner.position++
	return string(scanner.content[start:scanner.position])
}

// bytes writes the document with its detected indentation: one member or
// element per line, `"name": value`, and `{}` / `[]` for empty containers
// (the layout JSON.stringify and json.MarshalIndent both produce).
func (document *jsonDocument) bytes() []byte {
	var builder strings.Builder
	writeJSONNode(&builder, document.root, document.indentUnit, 0)
	builder.WriteString(document.trailingText)
	return []byte(builder.String())
}

func writeJSONNode(builder *strings.Builder, node *jsonNode, indentUnit string, depth int) {
	switch node.kind {
	case jsonNodeScalar:
		builder.WriteString(node.rawScalarText)
	case jsonNodeObject:
		if len(node.members) == 0 {
			builder.WriteString("{}")
			return
		}
		builder.WriteString("{\n")
		for memberIndex, member := range node.members {
			builder.WriteString(strings.Repeat(indentUnit, depth+1))
			builder.WriteString(member.rawNameText)
			builder.WriteString(": ")
			writeJSONNode(builder, member.value, indentUnit, depth+1)
			if memberIndex < len(node.members)-1 {
				builder.WriteString(",")
			}
			builder.WriteString("\n")
		}
		builder.WriteString(strings.Repeat(indentUnit, depth) + "}")
	case jsonNodeArray:
		if len(node.elements) == 0 {
			builder.WriteString("[]")
			return
		}
		builder.WriteString("[\n")
		for elementIndex, element := range node.elements {
			builder.WriteString(strings.Repeat(indentUnit, depth+1))
			writeJSONNode(builder, element, indentUnit, depth+1)
			if elementIndex < len(node.elements)-1 {
				builder.WriteString(",")
			}
			builder.WriteString("\n")
		}
		builder.WriteString(strings.Repeat(indentUnit, depth) + "]")
	}
}

// canonicalText returns the node written with two-space indentation; two nodes
// with the same canonical text are the same value for our purposes.
func (node *jsonNode) canonicalText() string {
	var builder strings.Builder
	writeJSONNode(&builder, node, "  ", 0)
	return builder.String()
}

func newJSONObject(members ...*jsonMember) *jsonNode {
	return &jsonNode{kind: jsonNodeObject, members: members}
}

func newJSONArray(elements ...*jsonNode) *jsonNode {
	return &jsonNode{kind: jsonNodeArray, elements: elements}
}

// newJSONString encodes text as a JSON string without HTML escaping, so paths
// stay readable.
func newJSONString(text string) *jsonNode {
	return &jsonNode{kind: jsonNodeScalar, rawScalarText: encodeJSONString(text)}
}

// newJSONLiteral wraps source text that is already valid JSON, such as `10` or `true`.
func newJSONLiteral(literalText string) *jsonNode {
	return &jsonNode{kind: jsonNodeScalar, rawScalarText: literalText}
}

func newJSONStringArray(texts ...string) *jsonNode {
	array := newJSONArray()
	for _, text := range texts {
		array.elements = append(array.elements, newJSONString(text))
	}
	return array
}

func newJSONMember(name string, value *jsonNode) *jsonMember {
	return &jsonMember{name: name, rawNameText: encodeJSONString(name), value: value}
}

func encodeJSONString(text string) string {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(text)
	return strings.TrimSuffix(buffer.String(), "\n")
}

// isObject reports whether the node exists and is an object.
func (node *jsonNode) isObject() bool { return node != nil && node.kind == jsonNodeObject }

// isArray reports whether the node exists and is an array.
func (node *jsonNode) isArray() bool { return node != nil && node.kind == jsonNodeArray }

// member returns the value of the named member, or nil when the node is not
// an object or has no such member.
func (node *jsonNode) member(name string) *jsonNode {
	if !node.isObject() {
		return nil
	}
	for _, member := range node.members {
		if member.name == name {
			return member.value
		}
	}
	return nil
}

// setMember replaces the named member in place, or appends it.
func (node *jsonNode) setMember(name string, value *jsonNode) {
	for _, member := range node.members {
		if member.name == name {
			member.value = value
			return
		}
	}
	node.members = append(node.members, newJSONMember(name, value))
}

// removeMember deletes the named member and reports whether it was present.
func (node *jsonNode) removeMember(name string) bool {
	if !node.isObject() {
		return false
	}
	for memberIndex, member := range node.members {
		if member.name == name {
			node.members = append(node.members[:memberIndex], node.members[memberIndex+1:]...)
			return true
		}
	}
	return false
}

// stringValue returns the decoded text of a string scalar.
func (node *jsonNode) stringValue() (string, bool) {
	if node == nil || node.kind != jsonNodeScalar || !strings.HasPrefix(node.rawScalarText, `"`) {
		return "", false
	}
	var text string
	if err := json.Unmarshal([]byte(node.rawScalarText), &text); err != nil {
		return "", false
	}
	return text, true
}
