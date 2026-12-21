package main

import (
	"flag"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/tiblocko2/do-zvon/internal/recorder"
)

func main() {
	addr := flag.String("http", "127.0.0.1:8090", "Recorder listen address")
	dir := flag.String("dir", "recordings", "private recording directory for one branch")
	flag.Parse()
	handler, err := recorder.New(*dir, os.Getenv("DO_ZVON_RECORDER_TOKEN"))
	if err != nil {
		log.Fatal(err)
	}
	srv := http.Server{Addr: *addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: time.Minute}
	log.Fatal(srv.ListenAndServe())
}
