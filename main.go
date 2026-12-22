package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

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
	advertise := flag.String("advertise", "", "SIP Contact and Via host:port (defaults to listen)")
	addr := flag.String("listen", "127.0.0.1:5060", "SIP UDP address")
	rtpStart := flag.Int("rtp-start", 16000, "first RTP port (even)")
	rtpEnd := flag.Int("rtp-end", 16199, "last port in the RTP range, inclusive")
	domain := flag.String("domain", "branch1.pbx.test", "allowed SIP domain")
	webAddress := flag.String("http", "127.0.0.1:8080", "web control address")
	configPath := flag.String("config", "pbx-config.json", "persistent configuration path")
	recordURL := flag.String("recorder", os.Getenv("DO_ZVON_RECORDER_URL"), "branch Recorder service URL")
	eventURL := flag.String("event-logger", os.Getenv("DO_ZVON_EVENT_URL"), "branch Event Logger service URL")
	eventLimit := flag.Int64("outbox-limit", 10000, "maximum pending CEL events")
	pickup := flag.String("pickup-group", os.Getenv("DO_ZVON_PICKUP_GROUP"), "comma-separated extensions allowed to pick up one another's calls")
	planPath := flag.String("plan", "", "read-only company plan JSON")
	companyID := flag.String("company-id", "", "company identifier in the plan")
	branchID := flag.String("branch-id", "", "branch identifier in the plan")
	flag.Parse()
	c := &control{Domain: *domain, path: *configPath}
	if *pickup != "" {
		c.pickup = make(map[string]bool)
		for _, item := range strings.Split(*pickup, ",") {
			n := strings.TrimSpace(item)
			if !numberPattern.MatchString(n) {
				log.Fatal("invalid pickup group")
			}
			c.pickup[n] = true
		}
	}
	if data, err := os.ReadFile(*configPath); err == nil {
		if err := json.Unmarshal(data, c); err != nil {
			log.Fatal(err)
		}
	} else if !os.IsNotExist(err) {
		log.Fatal(err)
	}
	if !domainPattern.MatchString(c.domain()) {
		log.Fatal("invalid SIP domain")
	}
	token := os.Getenv("DO_ZVON_ADMIN_TOKEN")
	if len(token) < 32 {
		log.Fatal("set DO_ZVON_ADMIN_TOKEN to at least 32 characters")
	}
	allocation, err := readPlan(*planPath, *companyID, *branchID)
	if err != nil {
		log.Fatal(err)
	}
	if err := c.bind(allocation); err != nil {
		log.Fatal(err)
	}
	if *eventURL != "" {
		scope := "standalone"
		if c.CompanyID != "" {
			scope = c.CompanyID + "/" + c.BranchID
		}
		c.events, err = newEventClient(*eventURL, os.Getenv("DO_ZVON_EVENT_TOKEN"), scope, *configPath+".outbox.db", *eventLimit)
		if err != nil {
			log.Printf("Event Logger disabled: %v", err)
		} else {
			defer c.events.close()
		}
	}
	if *recordURL != "" {
		c.records, err = newRecordClient(*recordURL, os.Getenv("DO_ZVON_RECORDER_TOKEN"))
		if err != nil {
			log.Fatal(err)
		}
		defer c.records.stop()
	}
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
		c.requests.Add(1)
		var res *sip.Response
		if req.Method == sip.REGISTER {
			res = c.register(req, time.Now())
		} else {
			res = response(req, c.domain())
		}
		if res.StatusCode >= 400 && res.StatusCode != 401 {
			c.rejected.Add(1)
		}
		if err := tx.Respond(res); err != nil {
			log.Print(err)
		}
	}
	srv.OnOptions(handler)
	srv.OnRegister(handler)
	if *advertise == "" {
		*advertise = *addr
	}
	media, err := newMediaPool(*addr, *advertise, *rtpStart, *rtpEnd)
	if err != nil {
		log.Fatal(err)
	}
	c.gateway, err = newGateway(*addr, media)
	if err != nil {
		log.Fatal(err)
	}
	defer c.gateway.mux.Close()
	if err := installCalls(ua, srv, c, *addr, *advertise, 30*time.Second, media); err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	web := &http.Server{Addr: *webAddress, Handler: c.handler(token, *advertise), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
	go func() {
		if err := web.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Print(err)
			stop()
		}
	}()
	defer web.Close()
	log.Printf("do-zvon web: http://%s", *webAddress)
	log.Printf("experimental SIP node %s domain=%s", *addr, c.domain())
	if err := srv.ListenAndServe(ctx, "udp4", *addr); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}
