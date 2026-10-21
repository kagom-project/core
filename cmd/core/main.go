package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"os"

	"game-platform-poc/core/internal/addonmanager"
	"game-platform-poc/core/internal/engine"
)

func main() {
	manifest := flag.String("manifest", "/addons/combat/manifest.json", "installed addon manifest")
	db := flag.String("db", "", "SQLite file; empty keeps the original memory-only mode")
	requestID := flag.String("request-id", "req-001", "idempotency key")
	actorVersion := flag.Uint64("actor-version", 1, "expected actor version")
	targetVersion := flag.Uint64("target-version", 1, "expected target version")
	flag.Parse()
	if err := run(*manifest, *db, *requestID, *actorVersion, *targetVersion); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
func run(manifest, dbPath, requestID string, actorVersion, targetVersion uint64) error {
	manager, err := addonmanager.Start(context.Background(), manifest)
	if err != nil {
		return err
	}
	defer manager.Close()
	e := engine.New(manager.Client, engine.InitialActors())
	if dbPath != "" {
		store, err := engine.OpenSQLite(context.Background(), dbPath, engine.InitialActors())
		if err != nil {
			return err
		}
		defer store.Close()
		e = engine.NewWithStore(manager.Client, store)
	}
	r := engine.Request{RequestID: requestID, Principal: "actor-001", ActorID: "actor-001", TargetID: "actor-002", ExpectedVersions: map[string]uint64{"actor-001": actorVersion, "actor-002": targetVersion}}
	result, err := e.Execute(context.Background(), r)
	if err != nil {
		return err
	}
	state, err := e.State(context.Background())
	if err != nil {
		return err
	}
	counts, err := e.Counts(context.Background())
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"addon": manager.Description, "result": result, "state": state, "counts": counts})
}
