package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/philmcc/pgengram/internal/admin"
	"github.com/philmcc/pgengram/internal/binding"
)

// exportHeader is the first line of an export file. It says which single
// project the file holds, so exports of different workspaces are never mixed.
type exportHeader struct {
	ExportFormatVersion int       `json:"pgengram_export"`
	DeploymentID        string    `json:"deployment_id"`
	WorkspaceID         string    `json:"workspace_id"`
	ProjectID           string    `json:"project_id"`
	ExportedAt          time.Time `json:"exported_at"`
}

// erasureLedgerFile is the deletion ledger as written to disk: identifiers
// and times only.
type erasureLedgerFile struct {
	LedgerFormatVersion int             `json:"pgengram_erasure_ledger"`
	DeploymentID        string          `json:"deployment_id"`
	Entries             json.RawMessage `json:"entries"`
}

// refuseUnsafeOutputPath rejects an output file that exists already or that
// sits inside a git work tree, where it could be committed by accident.
func (c *invocation) refuseUnsafeOutputPath(outputPath, what string) error {
	if _, err := os.Lstat(outputPath); err == nil {
		return usagef("the --out file already exists; choose a new path for the %s", what)
	}
	directory := filepath.Dir(outputPath)
	if info, err := os.Stat(directory); err != nil || !info.IsDir() {
		return usagef("the directory for --out does not exist")
	}
	if binding.InsideRepository(c.ctx, directory) {
		return usagef("the %s holds memory content or identifiers and its path is inside a git repository; choose a path outside every checkout", what)
	}
	return nil
}

// otherWorkspaceExportIn reports whether the directory already holds an
// export of a different workspace. One destination holds one workspace, so
// employer and personal exports never sit side by side.
func otherWorkspaceExportIn(directory, workspaceID string) (bool, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		file, err := os.Open(filepath.Join(directory, entry.Name()))
		if err != nil {
			continue
		}
		reader := bufio.NewReaderSize(file, 4096)
		firstLine, _ := reader.ReadString('\n')
		file.Close()
		header := exportHeader{}
		if json.Unmarshal([]byte(firstLine), &header) == nil && header.ExportFormatVersion > 0 && header.WorkspaceID != workspaceID {
			return true, nil
		}
	}
	return false, nil
}

// runLifecycle handles the owner's export and erasure commands.
func (c *invocation) runLifecycle(name string, arguments []string) error {
	flags := c.flagSet(name)
	source := &secretSource{}
	source.register(flags)
	workspaceID := flags.String("workspace", "", "workspace id")
	projectID := flags.String("project", "", "project id")
	caseID := flags.String("case", "", "case id to erase")
	claimID := flags.String("claim", "", "claim id to erase")
	sessionID := flags.String("session", "", "recorded agent session id to erase")
	wholeProject := flags.Bool("whole-project", false, "erase every record of the project")
	confirm := flags.String("confirm", "", "erase: repeat the id being erased; erasure reapply: repeat the entry count. Erasure cannot be undone")
	outputPath := flags.String("out", "", "file to create (0600), outside every git checkout")
	ledgerPath := flags.String("ledger", "", "ledger file written by `pgengram erasure export`")
	if err := parse(flags, arguments); err != nil {
		return err
	}

	target := admin.ErasureTarget{WorkspaceID: *workspaceID, ProjectID: *projectID}
	switch name {
	case "export":
		if *workspaceID == "" || *projectID == "" || *outputPath == "" {
			return usagef("export: --workspace, --project and --out are required")
		}
		if err := c.refuseUnsafeOutputPath(*outputPath, "export"); err != nil {
			return err
		}
		mixed, err := otherWorkspaceExportIn(filepath.Dir(*outputPath), *workspaceID)
		if err != nil {
			return err
		}
		if mixed {
			return usagef("that directory already holds an export of a different workspace; use one directory per workspace")
		}
	case "erase":
		selected := 0
		for kind, identifier := range map[string]string{"case": *caseID, "claim": *claimID, "session": *sessionID} {
			if identifier != "" {
				selected++
				target.Kind, target.TargetID = kind, identifier
			}
		}
		if *wholeProject {
			selected++
			target.Kind, target.TargetID = "project", *projectID
		}
		if *workspaceID == "" || *projectID == "" || selected != 1 {
			return usagef("erase: --workspace and --project are required, with exactly one of --case, --claim, --session or --whole-project")
		}
		if *confirm != target.TargetID {
			return usagef("erase: erasure cannot be undone; repeat the id being erased with --confirm (for --whole-project, the project id)")
		}
	case "erasure export":
		if *outputPath == "" {
			return usagef("erasure export: --out is required")
		}
		if err := c.refuseUnsafeOutputPath(*outputPath, "ledger"); err != nil {
			return err
		}
	case "erasure reapply":
		if *ledgerPath == "" {
			return usagef("erasure reapply: --ledger is required")
		}
	default:
		return usagef("unknown command (not echoed); run `pgengram help`")
	}

	connection, _, err := c.openAdmin(source)
	if err != nil {
		return err
	}
	defer connection.Close(c.ctx)
	administrator := admin.New(connection)
	deploymentID, err := administrator.DeploymentID(c.ctx)
	if err != nil {
		return fmt.Errorf("read deployment: %w", err)
	}
	c.Logger.Info("lifecycle_command_started", "lifecycle_command", name)

	switch name {
	case "export":
		recordCount, err := c.writeExport(administrator, exportHeader{ExportFormatVersion: 1, DeploymentID: deploymentID,
			WorkspaceID: *workspaceID, ProjectID: *projectID, ExportedAt: time.Now().UTC()}, *outputPath)
		if err != nil {
			return err
		}
		return c.emit(map[string]any{"export_file": *outputPath, "records": recordCount,
			"note": "The file holds this project's memory in clear text. Keep it with the same care as the database."})
	case "erase":
		result, err := administrator.Erase(c.ctx, target)
		if err != nil {
			return err
		}
		return c.emit(map[string]any{"erasure_id": result.ErasureID, "removed": result.Removed,
			"next_step": "Run `pgengram erasure export` and keep the ledger apart from backups: a backup taken before now still holds this content."})
	case "erasure export":
		entries, err := administrator.ErasureLedger(c.ctx)
		if err != nil {
			return err
		}
		encoded, err := json.MarshalIndent(erasureLedgerFile{LedgerFormatVersion: 1, DeploymentID: deploymentID, Entries: entries}, "", "  ")
		if err != nil {
			return err
		}
		// Created exclusively: a file or link put there since the check above is never written through.
		ledgerFile, err := os.OpenFile(*outputPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return errors.New("cannot create the ledger file; it must not exist already")
		}
		if _, err := ledgerFile.Write(append(encoded, '\n')); err != nil {
			ledgerFile.Close()
			return err
		}
		if err := ledgerFile.Close(); err != nil {
			return err
		}
		return c.emit(map[string]any{"ledger_file": *outputPath})
	default: // erasure reapply
		contents, err := os.ReadFile(*ledgerPath)
		if err != nil {
			return errors.New("cannot read the ledger file")
		}
		ledger := erasureLedgerFile{}
		if err := json.Unmarshal(contents, &ledger); err != nil || ledger.LedgerFormatVersion != 1 {
			return errors.New("this is not a pgengram erasure ledger (version 1)")
		}
		if ledger.DeploymentID != deploymentID {
			return errors.New("this ledger belongs to a different deployment; nothing was erased")
		}
		// The ledger file is an order to delete. Whoever can change the file
		// could add entries, so the owner is shown what it holds and must
		// repeat the entry count before anything is erased.
		var entries []struct {
			TargetKind string `json:"target_kind"`
		}
		if err := json.Unmarshal(ledger.Entries, &entries); err != nil {
			return errors.New("the ledger's entries are not a list; nothing was erased")
		}
		entriesByKind := map[string]int{}
		for _, entry := range entries {
			if entry.TargetKind != "case" && entry.TargetKind != "claim" && entry.TargetKind != "project" && entry.TargetKind != "session" {
				return errors.New("the ledger holds an entry of an unknown kind; nothing was erased")
			}
			entriesByKind[entry.TargetKind]++
		}
		if *confirm != strconv.Itoa(len(entries)) {
			return c.emit(map[string]any{"dry_run": true, "entries": len(entries), "entries_by_kind": entriesByKind, "erased": 0,
				"note": fmt.Sprintf("Nothing was erased. Check these counts against what you expect (a \"project\" entry erases a whole project), then repeat with --confirm %d.", len(entries))})
		}
		result, err := administrator.ReapplyErasures(c.ctx, ledger.Entries)
		if err != nil {
			return err
		}
		return c.emit(map[string]any{"entries": result.Entries, "entries_by_kind": entriesByKind, "erased_again": result.ErasedAgain})
	}
}

// writeExport streams the project to a private temporary file and renames it
// into place, so a failed export never leaves a partial file under the
// requested name.
func (c *invocation) writeExport(administrator *admin.Administrator, header exportHeader, outputPath string) (int, error) {
	temporaryFile, err := os.CreateTemp(filepath.Dir(outputPath), ".pgengram-export-*")
	if err != nil {
		return 0, err
	}
	temporaryPath := temporaryFile.Name()
	defer os.Remove(temporaryPath)
	if err := temporaryFile.Chmod(0o600); err != nil {
		temporaryFile.Close()
		return 0, err
	}
	writer := bufio.NewWriter(temporaryFile)
	encodedHeader, err := json.Marshal(header)
	if err != nil {
		temporaryFile.Close()
		return 0, err
	}
	writer.Write(append(encodedHeader, '\n'))
	recordCount, err := administrator.ExportProject(c.ctx, header.WorkspaceID, header.ProjectID, func(record json.RawMessage) error {
		_, writeErr := writer.Write(append(record, '\n'))
		return writeErr
	})
	if err == nil {
		err = writer.Flush()
	}
	if closeErr := temporaryFile.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return 0, err
	}
	return recordCount, os.Rename(temporaryPath, outputPath)
}
