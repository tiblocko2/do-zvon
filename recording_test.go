package main

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"github.com/tiblocko2/do-zvon/internal/recorder"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zaf/g711"
)

func checkRecording(t *testing.T, c *control, ulaw bool) {
	t.Helper()
	h := c.handler("key", "")
	get := func(path, token string, code int) []byte {
		t.Helper()
		r := httptest.NewRequest("GET", "/api/recordings"+path, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("recordings %s: %d", path, w.Code)
		}
		return w.Body.Bytes()
	}
	get("", "", 401)
	get("/config.json", "key", 404)
	var rows []recorder.Info
	deadline := time.Now().Add(2 * time.Second)
	for len(rows) == 0 && time.Now().Before(deadline) {
		if err := json.Unmarshal(get("", "key", 200), &rows); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(rows) != 1 || rows[0].From != "101" || rows[0].To != "102" || rows[0].Packets[0] == 0 || rows[0].Packets[1] == 0 || rows[0].Dropped != 0 {
		t.Fatalf("missing or incomplete recording: %+v", rows)
	}
	path := "/" + rows[0].ID
	get(path, "", 401)
	wav := get(path, "key", 200)
	le := binary.LittleEndian
	if len(wav) < 44 || string(wav[:4]) != "RIFF" || string(wav[8:12]) != "WAVE" || le.Uint16(wav[22:]) != 2 ||
		le.Uint32(wav[24:]) != 8000 || int(le.Uint32(wav[40:])) != len(wav)-44 || int(le.Uint32(wav[4:])) != len(wav)-8 {
		t.Fatal("bad WAV header")
	}
	decode := g711.DecodeAlawFrame
	if ulaw {
		decode = g711.DecodeUlawFrame
	}
	for ch, value := range []byte{0x32, 0x51} {
		found := 0
		for i := 44 + 2*ch; i < len(wav); i += 4 {
			v := int16(le.Uint16(wav[i:]))
			if v == 0 {
				continue
			}
			if v != decode(value) && v != decode(value+1) {
				t.Fatalf("unexpected audio %d on channel %d", v, ch)
			}
			found++
		}
		if found < 160 {
			t.Fatalf("short channel %d: %d", ch, found)
		}
	}
}

func testRecorder(t *testing.T) *recordClient {
	key := rand.Text() + rand.Text()
	h, err := recorder.New(t.TempDir(), key)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	c, err := newRecordClient(server.URL, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.stop)
	return c
}
func testRows(t *testing.T, c *control) []recorder.Info {
	w := httptest.NewRecorder()
	c.records.proxy(w, httptest.NewRequest("GET", "/api/recordings", nil))
	var rows []recorder.Info
	if json.Unmarshal(w.Body.Bytes(), &rows) != nil {
		t.Fatal(w.Code)
	}
	return rows
}
func TestRecorderTiming(t *testing.T) {
	s := testRecorder(t)
	r := s.start("101", "102")
	for _, i := range []uint32{0, 3, 1, 110} {
		if i == 3 {
			sendTimed(r, 1, 5555, 40)
		}
		sendTimed(r, 0, 0xffffff00+160*i, i*20)
	}
	sendTimed(r, 1, 5715, 60)
	close(r.frames)
	s.wg.Wait()
	rows := testRows(t, &control{records: s})
	if len(rows) != 1 || rows[0].Dropped != 1 || rows[0].Duration != 2220 || rows[0].Packets != [2]int{4, 1} {
		t.Fatal(rows)
	}
}
func sendTimed(r *recording, ch byte, ts, ms uint32) {
	frame := append(make([]byte, 9), packet(0, 0x32)...)
	frame[0] = ch
	binary.BigEndian.PutUint64(frame[1:], uint64(ms)*1000000)
	binary.BigEndian.PutUint32(frame[13:], ts)
	r.frames <- frame
}
func TestRecorderFailure(t *testing.T) {
	s := testRecorder(t)
	s.token = rand.Text() + rand.Text()
	r := s.start("101", "102")
	for range 1000 {
		r.push(0, packet(0, 0x55))
	}
	close(r.frames)
	s.wg.Wait()
	if s.errors() != 1 || r.drops.Load() == 0 {
		t.Fatal("missing failure diagnostics")
	}
}
