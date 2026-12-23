package agentinstall

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// managedByMarker is the argument pair that identifies a hook command as
// written by pgengram. Every command we write contains it.
const managedByMarker = "--managed-by pgengram"

const (
	recordHookTimeoutSeconds = 10
	briefHookTimeoutSeconds  = 10
	noticeHookTimeoutSeconds = 5
	// sessionEndHookTimeoutSeconds stays within Codex's documented maximum of
	// 3 seconds for SessionEnd, and raises Claude Code's 1.5 second budget.
	sessionEndHookTimeoutSeconds = 3
)

var shellSafeWordPattern = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// shellQuote returns the word as one POSIX shell word: unchanged when it has
// only safe characters, single-quoted otherwise.
func shellQuote(word string) string {
	if shellSafeWordPattern.MatchString(word) {
		return word
	}
	return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
}

// hookCommand returns the shell command a hook runs, for example
// `/usr/local/bin/pgengram record --agent codex --managed-by pgengram`.
func hookCommand(executablePath, subcommand, agentKind string) string {
	return shellQuote(executablePath) + " " + subcommand + " --agent " + agentKind + " " + managedByMarker
}

// mcpServerArguments returns the arguments of the stdio MCP server command.
func mcpServerArguments(agentKind string) []string {
	return []string{"mcp", "--stdio", "--auto", "--agent", agentKind}
}

// hookHandler is one command pgengram registers for an event.
type hookHandler struct {
	command        string
	timeoutSeconds int
	// runInBackground adds `"async": true`, where the agent documents it.
	runInBackground bool
	// matcher limits a tool event to these tools; empty means every one.
	matcher string
}

// hookEvent is one event name with the handlers pgengram registers for it.
type hookEvent struct {
	eventName string
	handlers  []hookHandler
}

// buildHookEvents returns a record handler for each event name, plus a brief
// handler on SessionStart. Record handlers run in the background when
// recordInBackground is set, except on SessionEnd, where a background process
// could be killed as the agent exits.
func buildHookEvents(executablePath, agentKind string, eventNames []string, recordInBackground bool) []hookEvent {
	var events []hookEvent
	for _, eventName := range eventNames {
		recordHandler := hookHandler{
			command:         hookCommand(executablePath, "record", agentKind),
			timeoutSeconds:  recordHookTimeoutSeconds,
			runInBackground: recordInBackground,
		}
		if eventName == "SessionEnd" {
			recordHandler.timeoutSeconds = sessionEndHookTimeoutSeconds
		}
		// Background handlers are numbered in the order they happen to
		// start, so only tool events run that way. Prompts, turn ends and
		// session boundaries run in the foreground to keep their order.
		if eventName != "PostToolUse" && eventName != "PostToolUseFailure" {
			recordHandler.runInBackground = false
		}
		event := hookEvent{eventName: eventName, handlers: []hookHandler{recordHandler}}
		if eventName == "SessionStart" {
			event.handlers = append(event.handlers, hookHandler{
				command:        hookCommand(executablePath, "brief", agentKind),
				timeoutSeconds: briefHookTimeoutSeconds,
			})
		}
		events = append(events, event)
	}
	return events
}

// withNotices adds the handlers that tell an agent about the others: with
// each prompt, and before each edit.
func withNotices(events []hookEvent, executablePath, agentKind, editToolMatcher string) []hookEvent {
	notice := hookHandler{command: hookCommand(executablePath, "notice", agentKind), timeoutSeconds: noticeHookTimeoutSeconds}
	for index := range events {
		// Antigravity has no event for a prompt; PreInvocation comes with it.
		if events[index].eventName == "UserPromptSubmit" || events[index].eventName == "PreInvocation" {
			events[index].handlers = append(events[index].handlers, notice)
		}
	}
	notice.matcher = editToolMatcher
	return append(events, hookEvent{eventName: "PreToolUse", handlers: []hookHandler{notice}})
}

func countHookHandlers(events []hookEvent) int {
	handlerCount := 0
	for _, event := range events {
		handlerCount += len(event.handlers)
	}
	return handlerCount
}

// handlerNode builds `{"type":"command","command":...,"timeout":...}` with
// `"async": true` for background handlers.
func (handler hookHandler) handlerNode() *jsonNode {
	node := newJSONObject(
		newJSONMember("type", newJSONString("command")),
		newJSONMember("command", newJSONString(handler.command)),
		newJSONMember("timeout", newJSONLiteral(strconv.Itoa(handler.timeoutSeconds))),
	)
	if handler.runInBackground {
		node.members = append(node.members, newJSONMember("async", newJSONLiteral("true")))
	}
	return node
}

// isManagedHandlerNode reports whether a handler object's command carries the
// pgengram marker.
func isManagedHandlerNode(handlerNode *jsonNode) bool {
	command, isString := handlerNode.member("command").stringValue()
	return isString && strings.Contains(command, managedByMarker)
}

// collectCommandTexts appends every string found under a "command" member
// anywhere below the node.
func collectCommandTexts(node *jsonNode, commandTexts *[]string) {
	if node == nil {
		return
	}
	for _, member := range node.members {
		if commandText, isString := member.value.stringValue(); isString && member.name == "command" {
			*commandTexts = append(*commandTexts, commandText)
			continue
		}
		collectCommandTexts(member.value, commandTexts)
	}
	for _, element := range node.elements {
		collectCommandTexts(element, commandTexts)
	}
}

// managedCommandsByEventName returns, for each event under the object, the
// pgengram commands registered for it, in document order.
func managedCommandsByEventName(eventsObject *jsonNode) map[string][]string {
	commandsByEventName := map[string][]string{}
	if !eventsObject.isObject() {
		return commandsByEventName
	}
	for _, eventMember := range eventsObject.members {
		var commandTexts []string
		collectCommandTexts(eventMember.value, &commandTexts)
		for _, commandText := range commandTexts {
			if strings.Contains(commandText, managedByMarker) {
				commandsByEventName[eventMember.name] = append(commandsByEventName[eventMember.name], commandText)
			}
		}
	}
	return commandsByEventName
}

// inspectHookCommands compares the pgengram commands found in a hooks file
// with the ones this pgengram would install.
func inspectHookCommands(expectedEvents []hookEvent, foundCommandsByEventName map[string][]string, agentKind string) partStatus {
	status := partStatus{installed: len(foundCommandsByEventName) > 0}
	if !status.installed {
		return status
	}
	fixSuggestion := "run `pgengram install " + agentKind + "` to repair it"
	var missingEventNames []string
	unexpectedCommands := map[string]bool{}
	expectedCommands := map[string]bool{}
	for _, expectedEvent := range expectedEvents {
		foundCommands := foundCommandsByEventName[expectedEvent.eventName]
		if len(foundCommands) == 0 {
			missingEventNames = append(missingEventNames, expectedEvent.eventName)
			continue
		}
		for _, handler := range expectedEvent.handlers {
			expectedCommands[handler.command] = true
			if !containsText(foundCommands, handler.command) {
				unexpectedCommands[expectedEvent.eventName] = true
			}
		}
	}
	for eventName, foundCommands := range foundCommandsByEventName {
		for _, foundCommand := range foundCommands {
			if !expectedCommands[foundCommand] {
				unexpectedCommands[eventName] = true
			}
		}
	}
	if len(missingEventNames) > 0 {
		status.problems = append(status.problems, fmt.Sprintf("pgengram hooks are missing for these events: %s; %s",
			strings.Join(missingEventNames, ", "), fixSuggestion))
	}
	if len(unexpectedCommands) > 0 {
		var eventNames []string
		for eventName := range unexpectedCommands {
			eventNames = append(eventNames, eventName)
		}
		sort.Strings(eventNames)
		status.problems = append(status.problems, fmt.Sprintf(
			"pgengram hooks for %s do not run the expected command (expected executable %s; they may point at a different pgengram executable or come from an older version); %s",
			strings.Join(eventNames, ", "), expectedEvents[0].handlers[0].command[:strings.Index(expectedEvents[0].handlers[0].command, " record ")], fixSuggestion))
	}
	return status
}

func containsText(texts []string, wanted string) bool {
	for _, text := range texts {
		if text == wanted {
			return true
		}
	}
	return false
}

// --- The settings layout shared by Claude Code and Codex -------------------
//
//	{"hooks": {"<Event>": [ {"matcher": "...", "hooks": [ <handler>, ... ]}, ... ]}}

// removeManagedStandardHooks deletes every pgengram handler under
// root.hooks. With pruneEmptied it also deletes the groups, event arrays and
// the "hooks" object that became empty because of it.
func removeManagedStandardHooks(root *jsonNode, pruneEmptied bool) {
	hooksObject := root.member("hooks")
	if !hooksObject.isObject() {
		return
	}
	removedAnything := false
	var keptEventMembers []*jsonMember
	for _, eventMember := range hooksObject.members {
		if !eventMember.value.isArray() {
			keptEventMembers = append(keptEventMembers, eventMember)
			continue
		}
		removedFromEvent := false
		var keptGroups []*jsonNode
		for _, groupNode := range eventMember.value.elements {
			handlersArray := groupNode.member("hooks")
			if !handlersArray.isArray() {
				keptGroups = append(keptGroups, groupNode)
				continue
			}
			var keptHandlers []*jsonNode
			for _, handlerNode := range handlersArray.elements {
				if !isManagedHandlerNode(handlerNode) {
					keptHandlers = append(keptHandlers, handlerNode)
				}
			}
			if len(keptHandlers) == len(handlersArray.elements) {
				keptGroups = append(keptGroups, groupNode)
				continue
			}
			removedFromEvent = true
			handlersArray.elements = keptHandlers
			if len(keptHandlers) > 0 {
				keptGroups = append(keptGroups, groupNode)
			}
		}
		eventMember.value.elements = keptGroups
		removedAnything = removedAnything || removedFromEvent
		if removedFromEvent && pruneEmptied && len(keptGroups) == 0 {
			continue
		}
		keptEventMembers = append(keptEventMembers, eventMember)
	}
	hooksObject.members = keptEventMembers
	if removedAnything && pruneEmptied && len(hooksObject.members) == 0 {
		root.removeMember("hooks")
	}
}

// installStandardHooks makes root.hooks hold exactly the wanted pgengram
// handlers, each in its own group appended to its event, and
// leaves every other hook alone.
func installStandardHooks(root *jsonNode, wantedEvents []hookEvent) error {
	if existing := root.member("hooks"); existing != nil && !existing.isObject() {
		return fmt.Errorf(`its "hooks" value is not an object`)
	}
	if standardHooksAreAsWanted(root, wantedEvents) {
		return nil
	}
	removeManagedStandardHooks(root, false)
	hooksObject := root.member("hooks")
	if hooksObject == nil {
		hooksObject = newJSONObject()
		root.setMember("hooks", hooksObject)
	}
	for _, wantedEvent := range wantedEvents {
		eventArray := hooksObject.member(wantedEvent.eventName)
		if eventArray != nil && !eventArray.isArray() {
			return fmt.Errorf(`its "hooks.%s" value is not an array`, wantedEvent.eventName)
		}
		if eventArray == nil {
			eventArray = newJSONArray()
			hooksObject.setMember(wantedEvent.eventName, eventArray)
		}
		for _, handler := range wantedEvent.handlers {
			groupNode := newJSONObject()
			if handler.matcher != "" {
				groupNode.setMember("matcher", newJSONString(handler.matcher))
			}
			groupNode.setMember("hooks", newJSONArray(handler.handlerNode()))
			eventArray.elements = append(eventArray.elements, groupNode)
		}
	}
	return nil
}

// standardHooksAreAsWanted reports whether the pgengram handlers already in
// root.hooks are exactly the wanted ones, event by event.
func standardHooksAreAsWanted(root *jsonNode, wantedEvents []hookEvent) bool {
	foundHandlerTextsByEventName := map[string][]string{}
	hooksObject := root.member("hooks")
	if hooksObject.isObject() {
		for _, eventMember := range hooksObject.members {
			if !eventMember.value.isArray() {
				continue
			}
			for _, groupNode := range eventMember.value.elements {
				handlersArray := groupNode.member("hooks")
				if !handlersArray.isArray() {
					continue
				}
				matcherText, _ := groupNode.member("matcher").stringValue()
				for _, handlerNode := range handlersArray.elements {
					if isManagedHandlerNode(handlerNode) {
						foundHandlerTextsByEventName[eventMember.name] = append(foundHandlerTextsByEventName[eventMember.name], matcherText+handlerNode.canonicalText())
					}
				}
			}
		}
	}
	if len(foundHandlerTextsByEventName) != len(wantedEvents) {
		return false
	}
	for _, wantedEvent := range wantedEvents {
		foundHandlerTexts := foundHandlerTextsByEventName[wantedEvent.eventName]
		if len(foundHandlerTexts) != len(wantedEvent.handlers) {
			return false
		}
		for handlerIndex, handler := range wantedEvent.handlers {
			if foundHandlerTexts[handlerIndex] != handler.matcher+handler.handlerNode().canonicalText() {
				return false
			}
		}
	}
	return true
}

// standardHooksFile returns the managed hooks file for agents that use the
// Claude Code / Codex settings layout.
func standardHooksFile(path, agentKind string, wantedEvents []hookEvent) managedFile {
	return jsonManagedFile(jsonManagedFileSpecification{
		path:    path,
		purpose: PurposeHooks,
		installInto: func(root *jsonNode) (string, []string, error) {
			return fmt.Sprintf("add %d hook entries that run pgengram on %d events: record, brief at session start, and notice with each prompt and before each edit",
				countHookHandlers(wantedEvents), len(wantedEvents)), nil, installStandardHooks(root, wantedEvents)
		},
		uninstallFrom: func(root *jsonNode) string {
			removeManagedStandardHooks(root, true)
			return "remove the pgengram hook entries"
		},
		inspect: func(root *jsonNode) partStatus {
			status := inspectHookCommands(wantedEvents, managedCommandsByEventName(root.member("hooks")), agentKind)
			if status.installed && len(status.problems) == 0 && !standardHooksAreAsWanted(root, wantedEvents) {
				status.problems = append(status.problems,
					"the pgengram hooks run the right commands but not with the expected matcher or timeout; run `pgengram install "+agentKind+"` to repair them")
			}
			return status
		},
	})
}
