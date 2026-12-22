package main

import (
	"flag"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/tiblocko2/do-zvon/internal/events"
)

func main() {
	addr := flag.String("http", "127.0.0.1:8091", "Event Logger listen address")
	path := flag.String("db", "events.db", "private CEL and CDR database")
	scope := flag.String("scope", "standalone", "company-id/branch-id or standalone")
	flag.Parse()
	logger, err := events.New(*path, *scope, os.Getenv("DO_ZVON_EVENT_TOKEN"))
	if err != nil {
		log.Fatal(err)
	}
	defer logger.Close()
	server := http.Server{Addr: *addr, Handler: logger, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: time.Minute}
	log.Fatal(server.ListenAndServe())
}
