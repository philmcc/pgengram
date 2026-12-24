package cli

import (
	"fmt"
	"strings"
	"testing"

	"github.com/philmcc/pgengram/internal/migrate"
)

func TestDescribeAMissingMigrationAdvisesTheBackup(t *testing.T) {
	code, message, fixSuggestion := describe(fmt.Errorf("%w: 011_probe is missing and 013 is applied", migrate.ErrMissingMigration))
	if code != "schema_incomplete" || !strings.Contains(message, "011_probe") || !strings.Contains(fixSuggestion, "Restore a backup") {
		t.Errorf("got %s, %s, %s", code, message, fixSuggestion)
	}
}
