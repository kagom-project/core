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

	"github.com/kagom-project/core/internal/engine"
	"github.com/kagom-project/core/internal/outbox"
)

func main() {
	db := flag.String("db", "", "Core SQLite file")
	inbox := flag.String("inbox", "", "separate local receiver SQLite file")
	endpoint := flag.String("endpoint", "", "loopback HTTP delivery URL; exclusive with --inbox")
	tokenFile := flag.String("token-file", "", "HTTP Bearer token file")
	once := flag.Bool("once", false, "process at most one due event, then exit")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, *db, *inbox, *endpoint, *tokenFile, *once); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
func run(ctx context.Context, dbPath, inboxPath, endpoint, tokenFile string, once bool) error {
	if dbPath == "" || (inboxPath == "") == (endpoint == "") {
		return errors.New("--db and exactly one of --inbox or --endpoint required")
	}
	if endpoint == "" && tokenFile != "" {
		return errors.New("--token-file requires --endpoint")
	}
	if inboxPath != "" {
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
	var sink outbox.Sink
	var local *outbox.Inbox
	if endpoint != "" {
		token, err := outbox.LoadToken(tokenFile)
		if err != nil {
			return err
		}
		httpSink, err := outbox.NewHTTPSink(endpoint, token)
		if err != nil {
			return err
		}
		defer httpSink.Close()
		sink = httpSink
	} else {
		local, err = outbox.OpenInbox(ctx, inboxPath)
		if err != nil {
			return err
		}
		defer local.Close()
		sink = local
	}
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
			output := map[string]any{"delivery": result, "outbox": counts}
			if local != nil {
				received, err := local.Counts(ctx)
				if err != nil {
					return err
				}
				output["inbox"] = received
			}
			if err := json.NewEncoder(os.Stdout).Encode(output); err != nil {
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
