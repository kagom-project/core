package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"game-platform-poc/core/internal/engine"
	"game-platform-poc/core/internal/outbox"
)

func main() {
	db := flag.String("db", "", "Core SQLite file")
	inbox := flag.String("inbox", "", "separate local receiver SQLite file")
	once := flag.Bool("once", false, "process at most one due event, then exit")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, *db, *inbox, *once); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
func run(ctx context.Context, dbPath, inboxPath string, once bool) error {
	if dbPath == "" || inboxPath == "" {
		return errors.New("--db and --inbox required")
	}
	producer, _ := filepath.Abs(dbPath)
	receiver, _ := filepath.Abs(inboxPath)
	if producer == receiver {
		return errors.New("producer and receiver databases must differ")
	}
	producerInfo, producerErr := os.Stat(producer)
	receiverInfo, receiverErr := os.Stat(receiver)
	if producerErr == nil && receiverErr == nil && os.SameFile(producerInfo, receiverInfo) {
		return errors.New("producer and receiver databases must differ")
	}
	// A worker may migrate an existing producer database but never seeds a game.
	if _, err := os.Stat(dbPath); err != nil {
		return err
	}
	store, err := engine.OpenSQLite(ctx, dbPath, nil)
	if err != nil {
		return err
	}
	defer store.Close()
	sink, err := outbox.OpenInbox(ctx, inboxPath)
	if err != nil {
		return err
	}
	defer sink.Close()
	worker := outbox.NewWorker(store, sink)
	for {
		result, err := worker.Step(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if result.State != "idle" || once {
			counts, err := store.DeliveryCounts(ctx, time.Now())
			if err != nil {
				return err
			}
			received, err := sink.Counts(ctx)
			if err != nil {
				return err
			}
			if err := json.NewEncoder(os.Stdout).Encode(map[string]any{"delivery": result, "outbox": counts, "inbox": received}); err != nil {
				return err
			}
		}
		if once {
			return nil
		}
		if result.State == "delivered" {
			continue
		}
		timer := time.NewTimer(250 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}
