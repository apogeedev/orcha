package main

import (
	"context"
	"fmt"

	"github.com/apogeedev/bdd"
)

// checkBDDSchema opens the project's bdd workspace and reports schema drift.
// Schema upgrades are intentionally explicit because they modify the workspace.
func checkBDDSchema(projectDir string) Result {
	db, err := bdd.Open(context.Background(), bdd.OpenOptions{Workspace: projectDir, ReadOnly: true})
	if err != nil {
		return Result{Level: levelFail, Message: fmt.Sprintf("could not open bdd workspace: %v", err)}
	}
	defer db.Close()

	onDisk, current, err := db.SchemaVersions(context.Background())
	if err != nil {
		return Result{Level: levelFail, Message: fmt.Sprintf("could not read bdd schema version: %v", err)}
	}
	if onDisk != current {
		return Result{
			Level:   levelFail,
			Message: fmt.Sprintf("bdd schema is version %d; this orcha build expects %d; run 'bdd status --upgrade'", onDisk, current),
		}
	}
	return Result{Level: levelOK, Message: fmt.Sprintf("bdd schema is current (version %d)", current)}
}
