package main

import (
	"github.com/emiago/sipgo/sip"
	"testing"
)

func TestDomainIsolation(t *testing.T) {
	for _, tc := range []struct {
		host   string
		method sip.RequestMethod
		code   int
	}{
		{"branch1.pbx.test", sip.OPTIONS, 200},
		{"BRANCH1.PBX.TEST", sip.OPTIONS, 200},
		{"branch2.pbx.test", sip.OPTIONS, 403},
		{"branch1.pbx.test.evil", sip.OPTIONS, 403},
		{"branch1.pbx.test", sip.INVITE, 501},
		{"branch1.pbx.test", sip.REGISTER, 501},
	} {
		req := sip.NewRequest(tc.method, sip.Uri{Scheme: "sip", Host: tc.host})
		if got := response(req, "branch1.pbx.test").StatusCode; got != tc.code {
			t.Fatalf("%s %s: %d", tc.method, tc.host, got)
		}
	}
}

func BenchmarkOptionsResponse(b *testing.B) {
	req := sip.NewRequest(sip.OPTIONS, sip.Uri{Scheme: "sip", Host: "branch1.pbx.test"})
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			response(req, "branch1.pbx.test")
		}
	})
}
