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
	flag.Parse()
	if err := run(*manifest); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
func run(manifest string) error {
	manager, err := addonmanager.Start(context.Background(), manifest)
	if err != nil {
		return err
	}
	defer manager.Close()
	e := engine.New(manager.Client, engine.InitialActors())
	r := engine.Request{RequestID: "req-001", Principal: "actor-001", ActorID: "actor-001", TargetID: "actor-002", ExpectedVersions: map[string]uint64{"actor-001": 1, "actor-002": 1}}
	result, err := e.Execute(context.Background(), r)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"addon": manager.Description, "result": result, "state": e.State()})
}
