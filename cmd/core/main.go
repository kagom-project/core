package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"reflect"
	"strconv"

	"github.com/kagom-project/addons-sdk/combatconfig"
	"github.com/kagom-project/core/internal/addonmanager"
	"github.com/kagom-project/core/internal/engine"
)

func main() {
	manifest := flag.String("manifest", "/addons/combat/manifest.json", "installed addon manifest")
	db := flag.String("db", "", "SQLite file; empty keeps the original memory-only mode")
	requestID := flag.String("request-id", "req-001", "idempotency key")
	expectedRevision := flag.String("expected-revision", "", "optional expected Active Revision")
	actorVersion := flag.Uint64("actor-version", 1, "expected actor version")
	targetVersion := flag.Uint64("target-version", 1, "expected target version")
	definition := flag.String("definition", "", "immutable development combat definition")
	flag.Parse()
	if *expectedRevision != "" && *definition == "" {
		log.Fatal("--expected-revision requires --definition")
	}
	var err error
	if *definition != "" {
		err = runConfiguredRevision(*manifest, *db, *definition, *requestID, *actorVersion, *targetVersion, *expectedRevision)
	} else {
		err = run(*manifest, *db, *requestID, *actorVersion, *targetVersion)
	}
	if err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func runConfigured(manifest, dbPath, path, requestID string, actorVersion, targetVersion uint64) error {
	return runConfiguredRevision(manifest, dbPath, path, requestID, actorVersion, targetVersion, "")
}
func runConfiguredRevision(manifest, dbPath, path, requestID string, actorVersion, targetVersion uint64, expectedRevision string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	d, err := engine.LoadDefinition(f)
	f.Close()
	if err != nil {
		return err
	}
	manager, err := addonmanager.Start(context.Background(), manifest)
	if err != nil {
		return err
	}
	defer manager.Close()
	if !reflect.DeepEqual(manager.Manifest.Capabilities, []string{"stats.read", "stats.adjust"}) {
		return fmt.Errorf("configured combat requires stats.read/stats.adjust manifest")
	}
	e, err := engine.NewConfigured(manager.Client, d)
	if err != nil {
		return err
	}
	if dbPath != "" {
		store, err := engine.OpenConfiguredSQLite(context.Background(), dbPath, d)
		if err != nil {
			return err
		}
		defer store.Close()
		e = engine.NewWithStore(manager.Client, store)
	}
	r := engine.Request{ExpectedRevision: expectedRevision, RequestID: requestID, Principal: "actor-001", ActorID: "actor-001", TargetID: "actor-002", ExpectedVersions: map[string]uint64{"actor-001": actorVersion, "actor-002": targetVersion}}
	result, err := e.Execute(context.Background(), r)
	if err != nil {
		return err
	}
	inspected, err := e.Inspect(context.Background())
	if err != nil {
		return err
	}
	state, counts := inspected.Actors, inspected.Counts
	if inspected.Definition != nil {
		d = *inspected.Definition
	}
	// The configured diagnostic JSON also preserves integer precision. It is
	// an internal CLI report, not a Player API or a visibility-filtered result.
	wireState := map[string]any{}
	for id, a := range state {
		stats := map[string]combatconfig.Integer{}
		for name, value := range a.Stats {
			stats[name] = combatconfig.Integer(value)
		}
		wireState[id] = map[string]any{"Version": strconv.FormatUint(a.Version, 10), "Stats": stats}
	}
	versions := map[string]string{}
	for id, version := range result.Versions {
		versions[id] = strconv.FormatUint(version, 10)
	}
	wireResult := map[string]any{"RequestID": result.RequestID, "Outcome": result.Outcome, "Rejection": result.Rejection, "Versions": versions, "Events": result.Events}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"definition": d, "result": wireResult, "state": wireState, "counts": counts})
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
