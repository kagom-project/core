package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/kagom-project/core/internal/outbox"
)

func main() {
	inbox := flag.String("inbox", "", "receiver SQLite file")
	address := flag.String("listen", "127.0.0.1:8081", "loopback listener")
	tokenFile := flag.String("token-file", "", "Bearer token file")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, *inbox, *address, *tokenFile); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
func run(ctx context.Context, path, address, tokenFile string) error {
	token, err := outbox.LoadToken(tokenFile)
	if err != nil {
		return err
	}
	inbox, err := outbox.OpenInbox(ctx, path)
	if err != nil {
		return err
	}
	defer inbox.Close()
	handler, err := outbox.NewHTTPReceiver(inbox, token)
	if err != nil {
		return err
	}
	listener, err := outbox.ListenLoopback(address)
	if err != nil {
		return err
	}
	defer listener.Close()
	server := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second, ReadTimeout: 3 * time.Second, WriteTimeout: 3 * time.Second, IdleTimeout: 10 * time.Second, MaxHeaderBytes: 8 * 1024}
	done := make(chan struct{})
	stopped := make(chan struct{})
	defer func() { close(done); <-stopped }()
	go func() {
		defer close(stopped)
		select {
		case <-ctx.Done():
			stop, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if server.Shutdown(stop) != nil {
				_ = server.Close()
			}
		case <-done:
		}
	}()
	if err := json.NewEncoder(os.Stdout).Encode(map[string]string{"endpoint": "http://" + listener.Addr().String() + "/events"}); err != nil {
		return err
	}
	err = server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
