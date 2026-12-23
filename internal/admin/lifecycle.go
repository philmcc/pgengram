package admin

import (
	"context"
	"encoding/json"
	"fmt"
)

// ErasureTarget names what to erase. Kind is "case", "claim" or "project";
// for "project", TargetID must equal ProjectID.
type ErasureTarget struct {
	WorkspaceID string
	ProjectID   string
	Kind        string
	TargetID    string
}

// ErasureResult is the ledger entry id and the row counts removed. It never
// holds erased content.
type ErasureResult struct {
	ErasureID string         `json:"erasure_id"`
	Removed   map[string]int `json:"removed"`
}

// ReapplyResult reports how many ledger entries were read and how many of
// their targets were present again and erased.
type ReapplyResult struct {
	Entries     int `json:"entries"`
	ErasedAgain int `json:"erased_again"`
}

// ExportProject streams every stored record of one project to write, one JSON
// object per record, and returns the number of records.
//
// Example:
//
//	count, err := administrator.ExportProject(ctx, workspaceID, projectID, func(record json.RawMessage) error {
//		_, err := file.Write(append(record, '\n'))
//		return err
//	})
func (a *Administrator) ExportProject(ctx context.Context, workspaceID, projectID string, write func(record json.RawMessage) error) (int, error) {
	recordCount := 0
	// Memory first, then recorded agent sessions and their events.
	for _, statement := range []string{
		`SELECT engram_admin.export_project($1::uuid, $2::uuid)`,
		`SELECT engram_admin.export_project_sessions($1::uuid, $2::uuid)`,
	} {
		if err := a.exportRows(ctx, statement, workspaceID, projectID, write, &recordCount); err != nil {
			return recordCount, err
		}
	}
	return recordCount, nil
}

func (a *Administrator) exportRows(ctx context.Context, statement, workspaceID, projectID string, write func(record json.RawMessage) error, recordCount *int) error {
	rows, err := a.installerConnection.Query(ctx, statement, workspaceID, projectID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var record []byte
		if err := rows.Scan(&record); err != nil {
			return err
		}
		if err := write(json.RawMessage(record)); err != nil {
			return fmt.Errorf("writing export record %d: %w", *recordCount+1, err)
		}
		*recordCount++
	}
	return rows.Err()
}

// Erase permanently removes a case, a claim or a whole project's content,
// with everything derived from it, and records a non-content ledger entry.
// It cannot be undone.
func (a *Administrator) Erase(ctx context.Context, target ErasureTarget) (*ErasureResult, error) {
	var resultJSON []byte
	if err := a.installerConnection.QueryRow(ctx, `SELECT engram_admin.erase($1::uuid, $2::uuid, $3, $4::uuid)`,
		target.WorkspaceID, target.ProjectID, target.Kind, target.TargetID).Scan(&resultJSON); err != nil {
		return nil, err
	}
	result := &ErasureResult{}
	return result, json.Unmarshal(resultJSON, result)
}

// ErasureLedger returns the deletion ledger as a JSON array of identifiers
// and times. Keep it apart from database backups.
func (a *Administrator) ErasureLedger(ctx context.Context) (json.RawMessage, error) {
	var ledger []byte
	err := a.installerConnection.QueryRow(ctx, `SELECT engram_admin.erasure_ledger()`).Scan(&ledger)
	return json.RawMessage(ledger), err
}

// ReapplyErasures erases again every ledger target that is present in this
// database, as happens after restoring a backup taken before the erasure.
func (a *Administrator) ReapplyErasures(ctx context.Context, ledger json.RawMessage) (*ReapplyResult, error) {
	var resultJSON []byte
	if err := a.installerConnection.QueryRow(ctx, `SELECT engram_admin.reapply_erasures($1::jsonb)`, string(ledger)).Scan(&resultJSON); err != nil {
		return nil, err
	}
	result := &ReapplyResult{}
	return result, json.Unmarshal(resultJSON, result)
}
