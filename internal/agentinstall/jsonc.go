package agentinstall

import (
	"bytes"
	"encoding/json"
	"errors"
	"sort"
	"strings"
)

var (
	errJSONCInvalid    = errors.New("the file has a syntax error (comments and trailing commas are allowed)")
	errJSONCEditUnsafe = errors.New("the file's comments and layout leave no safe place for the change")
)

// commentedJSON is a JSON file that may hold comments and trailing commas.
// It is edited in place, piece by piece, so everything pgengram does not own
// keeps its bytes.
type commentedJSON struct {
	content []byte
	// withoutComments has the same length as content, with every comment
	// replaced by spaces, so positions in one are positions in the other.
	withoutComments []byte
	document        *jsonDocument
}

// textSplice replaces content[start:end] with text.
type textSplice struct {
	start, end int
	text       string
}

// parseCommentedJSON parses JSON that may hold // and /* */ comments and one
// trailing comma per object or array.
func parseCommentedJSON(content []byte) (*commentedJSON, error) {
	withoutComments := bytes.Clone(content)
	strict := bytes.Clone(content)
	blank := func(from, to int) {
		for position := from; position < to; position++ {
			withoutComments[position], strict[position] = ' ', ' '
		}
	}
	// lastComma is the position of a comma with nothing but space after it so
	// far, or -1. A comma counts only after a value.
	lastComma, previous := -1, byte(0)
	for position := 0; position < len(content); {
		switch character := content[position]; {
		case character == '"':
			end := position + 1
			for end < len(content) && content[end] != '"' {
				if content[end] == '\\' {
					end++
				}
				end++
			}
			position, lastComma, previous = end+1, -1, '"'
		case bytes.HasPrefix(content[position:], []byte("//")):
			end := position
			for end < len(content) && content[end] != '\n' && content[end] != '\r' {
				end++
			}
			blank(position, end)
			position = end
		case bytes.HasPrefix(content[position:], []byte("/*")):
			length := bytes.Index(content[position+2:], []byte("*/"))
			if length < 0 {
				return nil, errJSONCInvalid
			}
			blank(position, position+length+4)
			position += length + 4
		case character == ' ' || character == '\t' || character == '\n' || character == '\r':
			position++
		default:
			if (character == '}' || character == ']') && lastComma >= 0 {
				strict[lastComma] = ' '
			}
			lastComma = -1
			if character == ',' && previous != 0 && !strings.ContainsRune("{[,:", rune(previous)) {
				lastComma = position
			}
			previous = character
			position++
		}
	}
	if !json.Valid(strict) {
		return nil, errJSONCInvalid
	}
	document, err := parseJSONDocument(strict)
	if err != nil {
		return nil, err
	}
	return &commentedJSON{content: content, withoutComments: withoutComments, document: document}, nil
}

// edited returns the file with the differences between its document and
// wanted applied. The result is parsed again and refused unless it says
// exactly what wanted says.
func (file *commentedJSON) edited(wanted *jsonNode) ([]byte, error) {
	var splices []textSplice
	file.collectSplices(file.document.root, wanted, 0, &splices)
	sort.SliceStable(splices, func(first, second int) bool { return splices[first].start < splices[second].start })
	var result bytes.Buffer
	position := 0
	for _, splice := range splices {
		if splice.start < position {
			return nil, errJSONCEditUnsafe
		}
		result.Write(file.content[position:splice.start])
		result.WriteString(splice.text)
		position = splice.end
	}
	result.Write(file.content[position:])
	check, err := parseCommentedJSON(result.Bytes())
	if err != nil || check.document.root.canonicalText() != wanted.canonicalText() {
		return nil, errJSONCEditUnsafe
	}
	return result.Bytes(), nil
}

func (file *commentedJSON) collectSplices(original, wanted *jsonNode, depth int, splices *[]textSplice) {
	if original.canonicalText() == wanted.canonicalText() {
		return
	}
	if !original.isObject() || !wanted.isObject() {
		*splices = append(*splices, textSplice{original.start, original.end, file.render(wanted, depth)})
		return
	}
	var removedIndexes []int
	var added []*jsonMember
	for index, member := range original.members {
		if wantedValue := wanted.member(member.name); wantedValue != nil {
			file.collectSplices(member.value, wantedValue, depth+1, splices)
		} else {
			removedIndexes = append(removedIndexes, index)
		}
	}
	for _, member := range wanted.members {
		if original.member(member.name) == nil {
			added = append(added, member)
		}
	}
	// A member that makes way for another gives it its place.
	for len(removedIndexes) > 0 && len(added) > 0 {
		replaced := original.members[removedIndexes[0]]
		*splices = append(*splices, textSplice{replaced.start, replaced.value.end, file.renderMember(added[0], depth+1)})
		removedIndexes, added = removedIndexes[1:], added[1:]
	}
	for _, index := range removedIndexes {
		file.removeMember(original, index, splices)
	}
	if len(added) > 0 {
		file.addMembers(original, added, depth, splices)
	}
}

func (file *commentedJSON) addMembers(object *jsonNode, added []*jsonMember, depth int, splices *[]textSplice) {
	lineStart := file.newline() + strings.Repeat(file.document.indentUnit, depth+1)
	var texts []string
	for _, member := range added {
		texts = append(texts, lineStart+file.renderMember(member, depth+1))
	}
	text := strings.Join(texts, ",")
	if len(object.members) == 0 {
		position := object.start + 1
		rest := bytes.TrimLeft(file.content[position:], " \t")
		if len(rest) > 0 && rest[0] != '\n' && rest[0] != '\r' {
			text += file.newline() + strings.Repeat(file.document.indentUnit, depth)
		}
		*splices = append(*splices, textSplice{position, position, text})
		return
	}
	lastValueEnd := object.members[len(object.members)-1].value.end
	if comma := file.commaAfter(lastValueEnd); comma >= 0 {
		position := file.endOfLineIfBlank(comma + 1)
		*splices = append(*splices, textSplice{position, position, text + ","})
		return
	}
	position := file.endOfLineIfBlank(lastValueEnd)
	*splices = append(*splices, textSplice{lastValueEnd, lastValueEnd, ","}, textSplice{position, position, text})
}

func (file *commentedJSON) removeMember(object *jsonNode, index int, splices *[]textSplice) {
	member := object.members[index]
	start, end := member.start, member.value.end
	for start > 0 && (file.content[start-1] == ' ' || file.content[start-1] == '\t') {
		start--
	}
	if start > 0 && file.content[start-1] == '\n' {
		start--
		if start > 0 && file.content[start-1] == '\r' {
			start--
		}
	}
	if comma := file.commaAfter(end); comma >= 0 {
		end = comma + 1
	} else if index > 0 {
		if comma := file.commaAfter(object.members[index-1].value.end); comma >= 0 {
			*splices = append(*splices, textSplice{comma, comma + 1, ""})
		}
	}
	*splices = append(*splices, textSplice{start, end, ""})
}

// commaAfter returns the position of the comma that follows a value, or -1.
func (file *commentedJSON) commaAfter(position int) int {
	for ; position < len(file.withoutComments); position++ {
		switch file.withoutComments[position] {
		case ' ', '\t', '\n', '\r':
		case ',':
			return position
		default:
			return -1
		}
	}
	return -1
}

// endOfLineIfBlank returns the end of the line when only space and comments
// follow the position, so a comment stays with the value it is about;
// otherwise the position itself.
func (file *commentedJSON) endOfLineIfBlank(position int) int {
	for end := position; end < len(file.withoutComments); end++ {
		switch file.withoutComments[end] {
		case ' ', '\t':
		case '\n', '\r':
			return end
		default:
			return position
		}
	}
	return position
}

func (file *commentedJSON) newline() string {
	if bytes.Contains(file.content, []byte("\r\n")) {
		return "\r\n"
	}
	return "\n"
}

func (file *commentedJSON) render(node *jsonNode, depth int) string {
	var builder strings.Builder
	writeJSONNode(&builder, node, file.document.indentUnit, depth)
	return strings.ReplaceAll(builder.String(), "\n", file.newline())
}

func (file *commentedJSON) renderMember(member *jsonMember, depth int) string {
	return member.rawNameText + ": " + file.render(member.value, depth)
}
