package agentinstall

import (
	"fmt"
	"strconv"
)

// Grok Build reads Cursor's hooks file (its desktop app is built on Cursor,
// and its terminal program reads the same file):
//
//	{"version": 1, "hooks": {"sessionStart": [ {"command": "...", "timeout": 10, "matcher": "..."} ]}}

// grokHooksFileVersion is the only version of the file format there is.
const grokHooksFileVersion = "1"

// grokHookEvents returns the events recorded, the briefing at session start,
// and the notice before an edit. A prompt's hook cannot add context there, so
// no notice goes with it.
func grokHookEvents(executablePath string) []hookEvent {
	record := hookHandler{command: hookCommand(executablePath, "record", agentKindGrok), timeoutSeconds: recordHookTimeoutSeconds}
	var events []hookEvent
	for _, eventName := range []string{"sessionStart", "beforeSubmitPrompt", "postToolUse", "postToolUseFailure",
		"afterAgentResponse", "stop", "preCompact", "subagentStop", "sessionEnd"} {
		event := hookEvent{eventName: eventName, handlers: []hookHandler{record}}
		if eventName == "sessionStart" {
			event.handlers = append(event.handlers, hookHandler{command: hookCommand(executablePath, "brief", agentKindGrok), timeoutSeconds: briefHookTimeoutSeconds})
		}
		events = append(events, event)
	}
	return append(events, hookEvent{eventName: "preToolUse", handlers: []hookHandler{{
		command: hookCommand(executablePath, "notice", agentKindGrok), timeoutSeconds: noticeHookTimeoutSeconds, matcher: "Write|StrReplace|ApplyPatch|Delete"}}})
}

// grokHandlerNode builds one entry of an event's list.
func grokHandlerNode(handler hookHandler) *jsonNode {
	node := newJSONObject(
		newJSONMember("command", newJSONString(handler.command)),
		newJSONMember("timeout", newJSONLiteral(strconv.Itoa(handler.timeoutSeconds))),
	)
	if handler.matcher != "" {
		node.setMember("matcher", newJSONString(handler.matcher))
	}
	return node
}

// removeManagedGrokHooks deletes every pgengram entry. With pruneEmptied it
// also deletes the lists, the "hooks" object and the "version" that are left
// with nothing to say.
func removeManagedGrokHooks(root *jsonNode, pruneEmptied bool) {
	hooksObject := root.member("hooks")
	if !hooksObject.isObject() {
		return
	}
	removedAnything := false
	var keptEvents []*jsonMember
	for _, eventMember := range hooksObject.members {
		if !eventMember.value.isArray() {
			keptEvents = append(keptEvents, eventMember)
			continue
		}
		var keptHandlers []*jsonNode
		for _, handlerNode := range eventMember.value.elements {
			if !isManagedHandlerNode(handlerNode) {
				keptHandlers = append(keptHandlers, handlerNode)
			}
		}
		removedFromEvent := len(keptHandlers) < len(eventMember.value.elements)
		removedAnything = removedAnything || removedFromEvent
		eventMember.value.elements = keptHandlers
		if !removedFromEvent || !pruneEmptied || len(keptHandlers) > 0 {
			keptEvents = append(keptEvents, eventMember)
		}
	}
	hooksObject.members = keptEvents
	if removedAnything && pruneEmptied && len(hooksObject.members) == 0 {
		root.removeMember("hooks")
		if len(root.members) == 1 && root.member("version") != nil {
			root.removeMember("version")
		}
	}
}

// grokHooksAreAsWanted reports whether the pgengram entries in the file are
// exactly the wanted ones, event by event.
func grokHooksAreAsWanted(root *jsonNode, wantedEvents []hookEvent) bool {
	foundTextsByEventName := map[string][]string{}
	if hooksObject := root.member("hooks"); hooksObject.isObject() {
		for _, eventMember := range hooksObject.members {
			if !eventMember.value.isArray() {
				continue
			}
			for _, handlerNode := range eventMember.value.elements {
				if isManagedHandlerNode(handlerNode) {
					foundTextsByEventName[eventMember.name] = append(foundTextsByEventName[eventMember.name], handlerNode.canonicalText())
				}
			}
		}
	}
	if len(foundTextsByEventName) != len(wantedEvents) {
		return false
	}
	for _, wantedEvent := range wantedEvents {
		foundTexts := foundTextsByEventName[wantedEvent.eventName]
		if len(foundTexts) != len(wantedEvent.handlers) {
			return false
		}
		for index, handler := range wantedEvent.handlers {
			if foundTexts[index] != grokHandlerNode(handler).canonicalText() {
				return false
			}
		}
	}
	return true
}

func installGrokHooks(root *jsonNode, wantedEvents []hookEvent) error {
	if existing := root.member("hooks"); existing != nil && !existing.isObject() {
		return fmt.Errorf(`its "hooks" value is not an object`)
	}
	if root.member("version") == nil {
		root.setMember("version", newJSONLiteral(grokHooksFileVersion))
	}
	if grokHooksAreAsWanted(root, wantedEvents) {
		return nil
	}
	removeManagedGrokHooks(root, false)
	hooksObject := root.member("hooks")
	if hooksObject == nil {
		hooksObject = newJSONObject()
		root.setMember("hooks", hooksObject)
	}
	for _, wantedEvent := range wantedEvents {
		handlersArray := hooksObject.member(wantedEvent.eventName)
		if handlersArray == nil {
			handlersArray = newJSONArray()
			hooksObject.setMember(wantedEvent.eventName, handlersArray)
		}
		if !handlersArray.isArray() {
			return fmt.Errorf(`its "hooks.%s" value is not an array`, wantedEvent.eventName)
		}
		for _, handler := range wantedEvent.handlers {
			handlersArray.elements = append(handlersArray.elements, grokHandlerNode(handler))
		}
	}
	return nil
}

// grokHooksFile returns the managed ~/.cursor/hooks.json.
func grokHooksFile(path string, wantedEvents []hookEvent) managedFile {
	return jsonManagedFile(jsonManagedFileSpecification{
		path:    path,
		purpose: PurposeHooks,
		installInto: func(root *jsonNode) (string, []string, error) {
			return fmt.Sprintf("add %d hook entries that run pgengram on %d events: record, brief at session start, and notice before each edit",
				countHookHandlers(wantedEvents), len(wantedEvents)), nil, installGrokHooks(root, wantedEvents)
		},
		uninstallFrom: func(root *jsonNode) string {
			removeManagedGrokHooks(root, true)
			return "remove the pgengram hook entries"
		},
		inspect: func(root *jsonNode) partStatus {
			status := inspectHookCommands(wantedEvents, managedCommandsByEventName(root.member("hooks")), agentKindGrok)
			if status.installed && len(status.problems) == 0 && !grokHooksAreAsWanted(root, wantedEvents) {
				status.problems = append(status.problems,
					"the pgengram hooks run the right commands but not with the expected matcher or timeout; run `pgengram install grok` to repair them")
			}
			return status
		},
	})
}
