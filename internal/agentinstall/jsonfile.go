package agentinstall

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// jsonManagedFileSpecification describes how pgengram edits one JSON file.
type jsonManagedFileSpecification struct {
	path    string
	purpose string
	// allowsComments says the agent reads // and /* */ comments and trailing
	// commas in this file. Such a file is edited in place.
	allowsComments bool
	// installInto adds or refreshes pgengram's entries in the document root.
	installInto func(root *jsonNode) (description string, notes []string, err error)
	// uninstallFrom removes pgengram's entries from the document root.
	uninstallFrom func(root *jsonNode) (description string)
	// inspect reports on pgengram's entries in the document root.
	inspect func(root *jsonNode) partStatus
}

// jsonManagedFile turns the specification into a managedFile that parses the
// file into an ordered document, edits only pgengram's entries, and writes it
// back with the original indentation. A file the agent itself could not read is never
// rewritten: installing returns an error carrying the snippet to add by hand.
func jsonManagedFile(specification jsonManagedFileSpecification) managedFile {
	// commented is set when the file holds comments or trailing commas.
	parse := func(before []byte, exists bool) (document *jsonDocument, commented *commentedJSON, err error) {
		if !exists {
			return newEmptyJSONDocument(), nil, nil
		}
		document, err = parseJSONDocument(before)
		if !specification.allowsComments || !errors.Is(err, errJSONInvalid) {
			return document, nil, err
		}
		if commented, err = parseCommentedJSON(before); err != nil {
			return nil, nil, err
		}
		// A second tree is edited; the first keeps the positions.
		edited, err := parseCommentedJSON(before)
		if err != nil {
			return nil, nil, err
		}
		return edited.document, commented, nil
	}
	return managedFile{
		path:    specification.path,
		purpose: specification.purpose,
		install: func(before []byte, exists bool) (fileEdit, error) {
			document, commented, err := parse(before, exists)
			if err != nil {
				return fileEdit{}, fmt.Errorf("%w. pgengram never rewrites a file it cannot parse; add this by hand instead, merging it into the existing top-level object:\n%s",
					err, manualJSONSnippet(specification))
			}
			textBeforeEdit := document.bytes()
			description, notes, err := specification.installInto(document.root)
			if err != nil {
				return fileEdit{}, fmt.Errorf("%w. Add this by hand instead:\n%s", err, manualJSONSnippet(specification))
			}
			if commented != nil {
				edit, err := finishCommentedJSONEdit(commented, document.root, description, notes)
				if err != nil {
					return fileEdit{}, fmt.Errorf("%w. Add this by hand instead:\n%s", err, manualJSONSnippet(specification))
				}
				return edit, nil
			}
			return finishJSONEdit(specification.path, document, before, exists, textBeforeEdit, description, notes), nil
		},
		uninstall: func(before []byte, exists bool) (fileEdit, error) {
			if !exists {
				return fileEdit{unchanged: true}, nil
			}
			document, commented, err := parse(before, exists)
			if err != nil {
				return fileEdit{}, fmt.Errorf("%w. pgengram never rewrites a file it cannot parse; remove the pgengram entries from it by hand", err)
			}
			textBeforeEdit := document.bytes()
			description := specification.uninstallFrom(document.root)
			if commented != nil {
				// Never removed when empty: the owner's comments are in it.
				edit, err := finishCommentedJSONEdit(commented, document.root, description, nil)
				if err != nil {
					return fileEdit{}, fmt.Errorf("%w; remove the pgengram entries from it by hand", err)
				}
				return edit, nil
			}
			edit := finishJSONEdit(specification.path, document, before, exists, textBeforeEdit, description, nil)
			if !edit.unchanged && len(document.root.members) == 0 {
				return fileEdit{removeFile: true, description: description + "; nothing else is in the file, so remove it"}, nil
			}
			return edit, nil
		},
		inspect: func(before []byte, exists bool) partStatus {
			if !exists {
				return partStatus{}
			}
			document, _, err := parse(before, exists)
			if err != nil {
				return partStatus{problems: []string{fmt.Sprintf("cannot be checked: %v; fix the file, then run `pgengram install` again", err)}}
			}
			return specification.inspect(document.root)
		},
	}
}

// finishCommentedJSONEdit writes the edited tree into a file with comments.
func finishCommentedJSONEdit(commented *commentedJSON, edited *jsonNode, description string, notes []string) (fileEdit, error) {
	after, err := commented.edited(edited)
	if err != nil {
		return fileEdit{}, err
	}
	if bytes.Equal(after, commented.content) {
		return fileEdit{unchanged: true}, nil
	}
	return fileEdit{after: after, description: description, notes: notes}, nil
}

// finishJSONEdit compares the document before and after an edit. When the
// edit changed nothing the file is left exactly as it is, whatever its
// formatting.
func finishJSONEdit(path string, document *jsonDocument, before []byte, exists bool, textBeforeEdit []byte, description string, notes []string) fileEdit {
	textAfterEdit := document.bytes()
	if exists && bytes.Equal(textBeforeEdit, textAfterEdit) {
		return fileEdit{unchanged: true}
	}
	if exists && !bytes.Equal(textBeforeEdit, before) {
		notes = append(notes, fmt.Sprintf("%s is not formatted one value per line, so pgengram will reformat it while editing; its content stays the same and the backup keeps the original layout", path))
	}
	return fileEdit{after: textAfterEdit, description: description, notes: notes}
}

// manualJSONSnippet returns what installing would write into an empty file.
func manualJSONSnippet(specification jsonManagedFileSpecification) string {
	document := newEmptyJSONDocument()
	if _, _, err := specification.installInto(document.root); err != nil {
		return "(could not build the snippet: " + err.Error() + ")"
	}
	return string(document.bytes())
}

// jsonMCPServerFile returns the managed file that registers the pgengram MCP
// server as the member "pgengram" of the object at containerPath (for example
// ["mcpServers"]).
func jsonMCPServerFile(path, agentKind string, containerPath []string, serverNode *jsonNode) managedFile {
	return jsonManagedFile(jsonManagedFileSpecification{
		path:    path,
		purpose: PurposeMCPServer,
		installInto: func(root *jsonNode) (string, []string, error) {
			return "register the pgengram MCP server (stdio)", nil, setMemberAtPath(root, containerPath, mcpServerName, serverNode)
		},
		uninstallFrom: func(root *jsonNode) string {
			removeMemberAtPath(root, containerPath, mcpServerName)
			return "remove the pgengram MCP server registration"
		},
		inspect: func(root *jsonNode) partStatus {
			return inspectMCPServerNode(memberAtPath(root, append(append([]string{}, containerPath...), mcpServerName)), serverNode, agentKind)
		},
	})
}

// mcpServerName is the name pgengram registers its MCP server under.
const mcpServerName = "pgengram"

func inspectMCPServerNode(foundServerNode, wantedServerNode *jsonNode, agentKind string) partStatus {
	if foundServerNode == nil {
		return partStatus{}
	}
	status := partStatus{installed: true}
	if foundServerNode.canonicalText() != wantedServerNode.canonicalText() {
		status.problems = append(status.problems, fmt.Sprintf(
			"the pgengram MCP server is registered differently from what this pgengram would write (expected %s); run `pgengram install %s` to repair it",
			compactJSONText(wantedServerNode), agentKind))
	}
	return status
}

// compactJSONText returns the node as JSON on one line.
func compactJSONText(node *jsonNode) string {
	var compacted bytes.Buffer
	text := node.canonicalText()
	if err := json.Compact(&compacted, []byte(text)); err != nil {
		return text
	}
	return compacted.String()
}

// memberAtPath follows member names down from the node; nil when any is missing.
func memberAtPath(node *jsonNode, memberNames []string) *jsonNode {
	for _, memberName := range memberNames {
		node = node.member(memberName)
		if node == nil {
			return nil
		}
	}
	return node
}

// setMemberAtPath sets container[memberName] = value, where container is the
// object at containerPath, creating missing objects along the way. It leaves
// the document untouched when the member already has that value.
func setMemberAtPath(root *jsonNode, containerPath []string, memberName string, value *jsonNode) error {
	container := root
	for pathIndex, containerName := range containerPath {
		next := container.member(containerName)
		if next == nil {
			next = newJSONObject()
			container.setMember(containerName, next)
		}
		if !next.isObject() {
			return fmt.Errorf("its %q value is not an object", joinPath(containerPath[:pathIndex+1]))
		}
		container = next
	}
	if existing := container.member(memberName); existing != nil && existing.canonicalText() == value.canonicalText() {
		return nil
	}
	container.setMember(memberName, value)
	return nil
}

// removeMemberAtPath deletes container[memberName] and then every object on
// the path that the deletion left empty.
func removeMemberAtPath(root *jsonNode, containerPath []string, memberName string) {
	containers := []*jsonNode{root}
	for _, containerName := range containerPath {
		next := containers[len(containers)-1].member(containerName)
		if !next.isObject() {
			return
		}
		containers = append(containers, next)
	}
	if !containers[len(containers)-1].removeMember(memberName) {
		return
	}
	for depth := len(containers) - 1; depth > 0 && len(containers[depth].members) == 0; depth-- {
		containers[depth-1].removeMember(containerPath[depth-1])
	}
}

func joinPath(memberNames []string) string { return strings.Join(memberNames, ".") }
