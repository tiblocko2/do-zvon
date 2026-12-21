package main

import (
	"encoding/json"
	"os"
	"runtime"
	"testing"
	"time"
)

func TestBranchURL(t *testing.T) {
	for _, invalid := range []string{"http://office.test", "http://localhost@untrusted.test", "https://office.test/path", "file:///test", "https://user:pass@office.test", "https://office.test/?key=x"} {
		if phoneURL(invalid) != "" {
			t.Error("invalid origin accepted")
		}
	}
	for _, origin := range []string{"http://127.0.0.1:18080", "https://office.test"} {
		if phoneURL(origin) != origin+"/phone.html" {
			t.Error(origin)
		}
	}
}

// Optional local test. A second client calls this test extension, hangs up,
// then answers the return call. The test never requests microphone access.
func TestWindowsPhone(t *testing.T) {
	pass := os.Getenv("DO_ZVON_TEST_102_PASSWORD")
	if pass == "" {
		t.Skip("local WebView2 test disabled")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	w := newPhoneWindow()
	if w == nil {
		t.Fatal("WebView2 unavailable")
	}
	defer w.Destroy()
	result := make(chan string, 1)
	if err := w.Bind("reportTest", func(status string) {
		if status == "ok" {
			select {
			case result <- status:
			default:
			}
		} else {
			t.Log(status)
		}
	}); err != nil {
		t.Fatal(err)
	}
	secret, _ := json.Marshal(pass)
	w.Init(`if(location.href === 'http://127.0.0.1:18080/phone.html') window.addEventListener('load', async () => {
 const byId = id => document.getElementById(id);
 const wait = ms => new Promise(r => setTimeout(r,ms));
 async function until(fn){while(!fn()) await wait(60)}
 byId("user").value="102";
 byId("pass").value=` + string(secret) + `;
 byId("login-button").click();
 await until(()=>!byId("line").hidden);
 byId("tone").checked=true;
 await window.reportTest("ready");
 for(let i=0;i<2;i++){
 if(i===0){
 await until(()=>!byId("answer").hidden && !byId("call").hidden && byId("peer").textContent==="101");
 byId("answer").click();
 }else{
 await wait(650);
 byId("target").value="101";
 byId("dial").click();
 }
 await until(()=>!byId("mute").hidden && !byId("call").hidden);
 if (call.node) {
   const meter = call.audio.createAnalyser();
   call.node.connect(meter);
   await wait(1400);
   const samples = new Float32Array(meter.fftSize);
   meter.getFloatTimeDomainData(samples);
   if (!samples.some(v => Math.abs(v) > 0.001)) return window.reportTest("no sound");
   await window.reportTest("received WebSocket audio");
 } else {
   await wait(1400);
   const stats=await call.pc.getStats();
   const audio=Array.from(stats.values()).find(r=>r.type==="inbound-rtp" && r.totalAudioEnergy>0);
   if(!audio)return window.reportTest("no sound");
   await window.reportTest("received "+audio.packetsReceived+" packets");
 }
 await until(()=>byId("call").hidden);
 }
 byId("exit").click();
 window.reportTest("ok");
});`)
	w.Navigate(phoneURL("http://127.0.0.1:18080"))
	go func() {
		select {
		case <-result:
		case <-time.After(30 * time.Second):
			t.Error("Windows phone timed out")
		}
		w.Dispatch(func() { w.Terminate() })
	}()
	w.Run()
}
