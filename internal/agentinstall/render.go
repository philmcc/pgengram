package agentinstall

import (
	"fmt"
	"strings"
)

const (
	renderedContextLineCount = 2
	// maximumDiffTableCells bounds the memory of the line comparison; larger
	// changed regions are shown as all lines removed, then all lines added.
	maximumDiffTableCells = 4_000_000
)

// RenderPlan returns the plan as plain text for the terminal: each file with
// its purpose and description, where its backup will be saved, and a
// unified-style before/after of only the changed region, followed by the
// manual steps and notes.
func RenderPlan(plan *Plan) string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "pgengram changes for %s\n", plan.AgentKind)
	if len(plan.Changes) == 0 {
		builder.WriteString("\nNo file changes are needed.\n")
	}
	for _, change := range plan.Changes {
		fmt.Fprintf(&builder, "\n%s  [%s]\n", change.Path, change.Purpose)
		fmt.Fprintf(&builder, "  %s\n", change.Description)
		switch {
		case !change.Exists:
			builder.WriteString("  New file (mode 0600); there is nothing to back up.\n")
		case change.After == nil:
			fmt.Fprintf(&builder, "  The file will be removed; a backup copy is saved first as %s%s<UTC timestamp>\n", change.Path, backupFileNameInfix)
		default:
			fmt.Fprintf(&builder, "  A backup copy is saved first as %s%s<UTC timestamp>\n", change.Path, backupFileNameInfix)
		}
		builder.WriteString(renderChangedRegion(string(change.Before), string(change.After)))
	}
	if len(plan.ManualSteps) > 0 {
		builder.WriteString("\nSteps you must do yourself:\n")
		for stepIndex, manualStep := range plan.ManualSteps {
			fmt.Fprintf(&builder, "  %d. %s\n", stepIndex+1, manualStep)
		}
	}
	if len(plan.Notes) > 0 {
		builder.WriteString("\nNotes:\n")
		for _, note := range plan.Notes {
			fmt.Fprintf(&builder, "  - %s\n", note)
		}
	}
	return builder.String()
}

// splitLines splits text into lines without their line breaks; empty text has
// no lines.
func splitLines(text string) []string {
	if text == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(text, "\n"), "\n")
}

// renderChangedRegion returns a unified-style listing of the lines that differ
// between the two texts, with a few unchanged lines around them.
func renderChangedRegion(beforeText, afterText string) string {
	beforeLines, afterLines := splitLines(beforeText), splitLines(afterText)
	commonPrefixLength := 0
	for commonPrefixLength < len(beforeLines) && commonPrefixLength < len(afterLines) && beforeLines[commonPrefixLength] == afterLines[commonPrefixLength] {
		commonPrefixLength++
	}
	commonSuffixLength := 0
	for commonSuffixLength < len(beforeLines)-commonPrefixLength && commonSuffixLength < len(afterLines)-commonPrefixLength &&
		beforeLines[len(beforeLines)-1-commonSuffixLength] == afterLines[len(afterLines)-1-commonSuffixLength] {
		commonSuffixLength++
	}
	changedBeforeLines := beforeLines[commonPrefixLength : len(beforeLines)-commonSuffixLength]
	changedAfterLines := afterLines[commonPrefixLength : len(afterLines)-commonSuffixLength]

	var builder strings.Builder
	contextStart := max(0, commonPrefixLength-renderedContextLineCount)
	fmt.Fprintf(&builder, "  @@ from line %d @@\n", contextStart+1)
	for _, contextLine := range beforeLines[contextStart:commonPrefixLength] {
		builder.WriteString("   " + contextLine + "\n")
	}
	for _, diffLine := range diffLines(changedBeforeLines, changedAfterLines) {
		builder.WriteString("  " + diffLine + "\n")
	}
	suffixStart := len(beforeLines) - commonSuffixLength
	for _, contextLine := range beforeLines[suffixStart:min(len(beforeLines), suffixStart+renderedContextLineCount)] {
		builder.WriteString("   " + contextLine + "\n")
	}
	if strings.HasSuffix(beforeText, "\n") != strings.HasSuffix(afterText, "\n") && beforeText != "" && afterText != "" {
		builder.WriteString("  (the line break at the end of the file also changes)\n")
	}
	return builder.String()
}

// diffLines returns the two line lists merged into one listing in which
// removed lines start with "-", added lines with "+" and common lines with a
// space, using a longest-common-subsequence comparison.
func diffLines(beforeLines, afterLines []string) []string {
	var listing []string
	if len(beforeLines)*len(afterLines) > maximumDiffTableCells {
		for _, beforeLine := range beforeLines {
			listing = append(listing, "-"+beforeLine)
		}
		for _, afterLine := range afterLines {
			listing = append(listing, "+"+afterLine)
		}
		return listing
	}
	// commonLengths[i][j] is the length of the longest common subsequence of
	// beforeLines[i:] and afterLines[j:].
	commonLengths := make([][]int, len(beforeLines)+1)
	for rowIndex := range commonLengths {
		commonLengths[rowIndex] = make([]int, len(afterLines)+1)
	}
	for beforeIndex := len(beforeLines) - 1; beforeIndex >= 0; beforeIndex-- {
		for afterIndex := len(afterLines) - 1; afterIndex >= 0; afterIndex-- {
			if beforeLines[beforeIndex] == afterLines[afterIndex] {
				commonLengths[beforeIndex][afterIndex] = commonLengths[beforeIndex+1][afterIndex+1] + 1
			} else {
				commonLengths[beforeIndex][afterIndex] = max(commonLengths[beforeIndex+1][afterIndex], commonLengths[beforeIndex][afterIndex+1])
			}
		}
	}
	beforeIndex, afterIndex := 0, 0
	for beforeIndex < len(beforeLines) && afterIndex < len(afterLines) {
		switch {
		case beforeLines[beforeIndex] == afterLines[afterIndex]:
			listing = append(listing, " "+beforeLines[beforeIndex])
			beforeIndex++
			afterIndex++
		case commonLengths[beforeIndex+1][afterIndex] >= commonLengths[beforeIndex][afterIndex+1]:
			listing = append(listing, "-"+beforeLines[beforeIndex])
			beforeIndex++
		default:
			listing = append(listing, "+"+afterLines[afterIndex])
			afterIndex++
		}
	}
	for ; beforeIndex < len(beforeLines); beforeIndex++ {
		listing = append(listing, "-"+beforeLines[beforeIndex])
	}
	for ; afterIndex < len(afterLines); afterIndex++ {
		listing = append(listing, "+"+afterLines[afterIndex])
	}
	return listing
}
