package main

import (
	"encoding/binary"
	"encoding/json"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/pion/rtp"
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
	var rows []recordInfo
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

func TestRecorderTiming(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "audio")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	now := time.Now()
	r := &recording{recordInfo: recordInfo{Started: now}, frames: make(chan audioFrame, 6)}
	for _, i := range []uint32{0, 3, 1, 110} {
		if i == 3 {
			r.push(1, &rtp.Packet{Header: rtp.Header{Timestamp: 5555}, Payload: []byte{0x51}}, now.Add(40*time.Millisecond))
		}
		// Cross timestamp wraparound, reorder two packets and leave a gap.
		r.push(0, &rtp.Packet{Header: rtp.Header{Timestamp: 0xffffff00 + 160*i}, Payload: []byte{0x32}}, now.Add(time.Duration(i)*20*time.Millisecond))
	}
	// A frame queued after the first second has been flushed must be counted.
	r.push(1, &rtp.Packet{Header: rtp.Header{Timestamp: 5715}, Payload: []byte{0x51}}, now.Add(60*time.Millisecond))
	close(r.frames)
	w := &stereoWriter{out: f}
	if err = w.stream(r, nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	sample := func(i, ch int) int16 { return int16(binary.LittleEndian.Uint16(data[44+4*i+2*ch:])) }
	if r.Dropped != 1 || sample(0, 0) != g711.DecodeUlawFrame(0x32) || sample(160, 0) == 0 || sample(320, 0) != 0 ||
		sample(320, 1) != g711.DecodeUlawFrame(0x51) || sample(480, 0) == 0 || sample(17600, 0) == 0 {
		t.Fatal("channel timing is wrong")
	}
}

func TestRecorderFailure(t *testing.T) {
	s, err := newRecordStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(s.dir); err != nil {
		t.Fatal(err)
	}
	r := s.start("101", "102")
	for range 1000 {
		r.push(0, &rtp.Packet{Payload: []byte{0x55}}, time.Now())
	}
	close(r.frames)
	s.stop()
	if s.errors() != 1 || r.drops.Load() == 0 {
		t.Fatal("missing failure diagnostics")
	}
}
