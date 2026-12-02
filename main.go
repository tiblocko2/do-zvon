package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"strings"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
)

// Each instance serves exactly one branch. Unknown domains fail closed.
func response(req *sip.Request, domain string) *sip.Response {
	code, reason := 501, "Not Implemented"
	if !strings.EqualFold(req.Recipient.Host, domain) {
		code, reason = 403, "Forbidden"
	} else if req.Method == sip.OPTIONS {
		code, reason = 200, "OK"
	}
	return sip.NewResponseFromRequest(req, code, reason, nil)
}

func main() {
	addr := flag.String("listen", "127.0.0.1:5060", "SIP UDP address")
	domain := flag.String("domain", "branch1.pbx.test", "allowed SIP domain")
	flag.Parse()
	ua, err := sipgo.NewUA()
	if err != nil {
		log.Fatal(err)
	}
	defer ua.Close()
	srv, err := sipgo.NewServer(ua)
	if err != nil {
		log.Fatal(err)
	}
	handler := func(req *sip.Request, tx sip.ServerTransaction) {
		if err := tx.Respond(response(req, *domain)); err != nil {
			log.Print(err)
		}
	}
	srv.OnOptions(handler)
	srv.OnRegister(handler)
	srv.OnInvite(handler)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	log.Printf("experimental SIP node %s domain=%s", *addr, *domain)
	if err := srv.ListenAndServe(ctx, "udp", *addr); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}
