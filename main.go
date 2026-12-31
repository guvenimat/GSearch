package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/guvenimat/GSearch/internal/httpapi"
	"github.com/guvenimat/GSearch/internal/search"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:9200", "listen address")
	data := flag.String("data", "data", "data directory")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	engine, err := search.Open(*data)
	if err != nil {
		log.Fatal(err)
	}
	server := &http.Server{
		Handler:           httpapi.New(engine),
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Printf("GSearch listening on http://%s", listener.Addr())
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(listener) }()

	select {
	case err := <-failed:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	case <-ctx.Done():
		log.Print("shutting down")
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			log.Printf("shutdown: %v", err)
		}
		if err := engine.Close(); err != nil {
			log.Fatal(err)
		}
	}
}
