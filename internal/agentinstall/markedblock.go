package agentinstall

import (
	"fmt"
	"strings"
)

// markedBlockStyle describes the marker lines that wrap a block of text
// pgengram owns inside a file it does not own (Markdown or TOML).
//
// A block is written as: start marker line, optionally the no-trailing-newline
// note line, the body, the end marker line. The note line records that the
// file did not end with a line break before the block was appended, so that
// removing the block restores the file byte for byte.
type markedBlockStyle struct {
	startMarkerLine           string
	endMarkerLine             string
	noTrailingNewlineNoteLine string
}

// locatedMarkedBlock is where a block sits in a file's content.
type locatedMarkedBlock struct {
	startOffset          int // offset of the start marker
	endOffset            int // offset just past the end marker and its line break
	body                 string
	hasNoTrailingNewline bool
	endsWithLineBreak    bool
}

// locate finds the block. It returns nil when there is none, and an error
// when a start marker has no end marker after it.
func (style markedBlockStyle) locate(content string) (*locatedMarkedBlock, error) {
	startOffset := -1
	for searchFrom := 0; ; {
		relativeOffset := strings.Index(content[searchFrom:], style.startMarkerLine)
		if relativeOffset < 0 {
			break
		}
		candidateOffset := searchFrom + relativeOffset
		if candidateOffset == 0 || content[candidateOffset-1] == '\n' {
			startOffset = candidateOffset
			break
		}
		searchFrom = candidateOffset + len(style.startMarkerLine)
	}
	if startOffset < 0 {
		return nil, nil
	}
	innerOffset := startOffset + len(style.startMarkerLine)
	relativeEndOffset := strings.Index(content[innerOffset:], style.endMarkerLine)
	if relativeEndOffset < 0 {
		return nil, fmt.Errorf("found the start marker %q but no end marker %q after it", style.startMarkerLine, style.endMarkerLine)
	}
	located := &locatedMarkedBlock{startOffset: startOffset}
	inner := strings.TrimPrefix(content[innerOffset:innerOffset+relativeEndOffset], "\n")
	if strings.HasPrefix(inner, style.noTrailingNewlineNoteLine+"\n") {
		located.hasNoTrailingNewline = true
		inner = strings.TrimPrefix(inner, style.noTrailingNewlineNoteLine+"\n")
	}
	located.body = strings.TrimSuffix(inner, "\n")
	located.endOffset = innerOffset + relativeEndOffset + len(style.endMarkerLine)
	if strings.HasPrefix(content[located.endOffset:], "\n") {
		located.endOffset++
		located.endsWithLineBreak = true
	}
	return located, nil
}

func (style markedBlockStyle) render(body string, withNoTrailingNewlineNote bool) string {
	blockText := style.startMarkerLine + "\n"
	if withNoTrailingNewlineNote {
		blockText += style.noTrailingNewlineNoteLine + "\n"
	}
	return blockText + body + "\n" + style.endMarkerLine + "\n"
}

// upsert returns the content with the block holding exactly body: appended at
// the end when absent, replaced in place when present.
func (style markedBlockStyle) upsert(content, body string) (string, error) {
	located, err := style.locate(content)
	if err != nil {
		return "", err
	}
	if located != nil {
		if located.body == body {
			return content, nil
		}
		replacement := style.render(body, located.hasNoTrailingNewline)
		if !located.endsWithLineBreak {
			replacement = strings.TrimSuffix(replacement, "\n")
		}
		return content[:located.startOffset] + replacement + content[located.endOffset:], nil
	}
	switch {
	case content == "":
		return style.render(body, false), nil
	case strings.HasSuffix(content, "\n"):
		return content + "\n" + style.render(body, false), nil
	default:
		return content + "\n\n" + style.render(body, true), nil
	}
}

// remove returns the content without the block and without the separator that
// upsert put in front of it. found is false when there was no block.
func (style markedBlockStyle) remove(content string) (remaining string, found bool, err error) {
	located, err := style.locate(content)
	if err != nil || located == nil {
		return content, false, err
	}
	textBefore := content[:located.startOffset]
	switch {
	case located.hasNoTrailingNewline:
		textBefore = strings.TrimSuffix(textBefore, "\n\n")
	case strings.HasSuffix(textBefore, "\n\n"):
		textBefore = strings.TrimSuffix(textBefore, "\n")
	}
	return textBefore + content[located.endOffset:], true, nil
}
